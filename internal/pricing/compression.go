package pricing

import "fmt"

// OriginalBufferBPS is the conservative buffer applied to the original input
// estimate when a compressed request is billed in original mode
// (billing V2 contract §6: before_b = before + ceil(before × 200 / 10000)).
// The tokenizer is an estimator; the 2% buffer keeps compression-spread billing
// from undercharging when the estimate is a few percent low. It is only applied
// to compressed requests.
const OriginalBufferBPS int64 = 200

// BufferedOriginalInput returns before_b from the billing V2 contract: the
// original input estimate rounded up by OriginalBufferBPS. A non-positive input
// is returned unchanged.
func BufferedOriginalInput(input int64) int64 {
	if input <= 0 {
		return input
	}
	buffered := input + (input*OriginalBufferBPS+BPSDenominator-1)/BPSDenominator
	if buffered < input {
		// Overflow: keep the unbuffered value rather than a wrapped number.
		return input
	}
	return buffered
}

// CompressionChargeInput applies the contract's compression charge rule to the
// buffered original input:
//
//	before_b = before + ceil(before × 200 / 10000)
//	saved    = max(0, before_b − after)
//	share    = saved × bps / 10000
//	charge   = max(after, before_b − share)
//
// A full share (bps >= 10000) is a pure pass-through: the client pays the
// actual compressed upstream meter. shareBPS is clamped to [0, 10000].
func CompressionChargeInput(beforeInput, afterInput, shareBPS int64) (chargeInput, savedTokens, userShareTokens int64) {
	if beforeInput < 0 {
		beforeInput = 0
	}
	if afterInput < 0 {
		afterInput = 0
	}
	if shareBPS < 0 {
		shareBPS = 0
	}
	if shareBPS > BPSDenominator {
		shareBPS = BPSDenominator
	}
	buffered := BufferedOriginalInput(beforeInput)
	savedTokens = buffered - afterInput
	if savedTokens < 0 {
		savedTokens = 0
	}
	userShareTokens = mulBPS(savedTokens, shareBPS)
	chargeInput = buffered - userShareTokens
	if chargeInput < afterInput {
		chargeInput = afterInput
	}
	return chargeInput, savedTokens, userShareTokens
}

// CompressionUserShareTokens returns the user's share of saved tokens under the
// configured share bps (contract §6.2: share = saved × bps / 10000, floored).
func CompressionUserShareTokens(savedTokens, shareBPS int64) int64 {
	return mulBPS(savedTokens, shareBPS)
}

// mulBPS returns tokens × bps / 10000, rounded down (the contract floors the
// user's share). The product is bounded by the int64 token space, so a plain
// multiplication is safe for every realistic usage; a negative result is
// clamped to zero.
func mulBPS(tokens, bps int64) int64 {
	if tokens <= 0 || bps <= 0 {
		return 0
	}
	if bps >= BPSDenominator {
		return tokens
	}
	// tokens × bps can overflow for pathological inputs; decompose to keep the
	// intermediate in range: tokens*bps/10000 == tokens/10000*bps + (tokens%10000)*bps/10000.
	whole := tokens / BPSDenominator * bps
	rem := tokens % BPSDenominator * bps / BPSDenominator
	sum := whole + rem
	if sum < 0 {
		return 0
	}
	return sum
}

// CompressionNetGain is the counterfactual net gain of one compressed request
// in minor units (billing V2 contract §4.3 / §6.2):
//
//	net_gain = saved × cost_input
//	         − user_share × retail_input
//	         − summary_cost − cache_loss
//
// It is attribution only: the revenue was already booked on the token charge,
// so the value is never written to the ledger a second time.
type CompressionNetGain struct {
	SavedTokens     int64
	UserShareTokens int64
	// SavedCostMinor is the upstream cost of the saved tokens.
	SavedCostMinor int64
	// UserShareMinor is the retail value of the user's share.
	UserShareMinor   int64
	SummaryCostMinor int64
	CacheLossMinor   int64
	NetGainMinor     int64
}

// ComputeCompressionNetGain prices one compressed request with the contract's
// cost/retail split. costMinorPerMillion is the model's CNY cost price and
// retailMinorPerMillion the user-paid price, both per million input tokens.
// Every component amount is rounded half away from zero, matching the rest of
// this package.
func ComputeCompressionNetGain(savedTokens, userShareTokens, retailMinorPerMillion, costMinorPerMillion, summaryCostMinor, cacheLossMinor int64) (CompressionNetGain, error) {
	out := CompressionNetGain{
		SavedTokens:      savedTokens,
		UserShareTokens:  userShareTokens,
		SummaryCostMinor: summaryCostMinor,
		CacheLossMinor:   cacheLossMinor,
	}
	if savedTokens < 0 || userShareTokens < 0 || summaryCostMinor < 0 || cacheLossMinor < 0 {
		return out, fmt.Errorf("pricing: compression net gain inputs must be non-negative")
	}
	cost, err := ComponentCost(savedTokens, costMinorPerMillion)
	if err != nil {
		return out, fmt.Errorf("pricing: compression saved cost: %w", err)
	}
	share, err := ComponentCost(userShareTokens, retailMinorPerMillion)
	if err != nil {
		return out, fmt.Errorf("pricing: compression user share: %w", err)
	}
	out.SavedCostMinor = cost
	out.UserShareMinor = share
	net := cost
	for _, subtract := range []int64{share, summaryCostMinor, cacheLossMinor} {
		if subtract < 0 {
			return out, fmt.Errorf("pricing: compression net gain subtrahend must be non-negative")
		}
		sum, err := Add(net, -subtract)
		if err != nil {
			return out, fmt.Errorf("pricing: compression net gain: %w", err)
		}
		net = sum
	}
	out.NetGainMinor = net
	return out, nil
}
