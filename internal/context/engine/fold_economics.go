package engine

import "math"

// PriceProfile is the normalized price multipliers over the input-token unit
// (billion-context kernel/src/cache-report.ts #359):
//
//	w = cache_write / input
//	r = cache_read  / input
//	q = output      / input
//
// The reference defaults are w=1, r=0.1, q=4 (Anthropic-class pricing).
type PriceProfile struct {
	// Write is w: the multiple of the input price a cache write costs.
	Write float64
	// Read is r: the multiple of the input price a cache read costs.
	Read float64
	// Output is q: the multiple of the input price an output token costs.
	Output float64
}

// DefaultPriceProfile is the reference default profile (w=1, r=0.1, q=4).
func DefaultPriceProfile() PriceProfile {
	return PriceProfile{Write: 1.0, Read: 0.1, Output: 4.0}
}

// Normalized fills a zero-valued (or invalid) component with the reference
// default so a partially specified profile stays usable.
func (p PriceProfile) Normalized() PriceProfile {
	out := p
	if out.Write <= 0 || math.IsNaN(out.Write) || math.IsInf(out.Write, 0) {
		out.Write = 1.0
	}
	if out.Read < 0 || math.IsNaN(out.Read) || math.IsInf(out.Read, 0) {
		out.Read = 0.1
	}
	if out.Output <= 0 || math.IsNaN(out.Output) || math.IsInf(out.Output, 0) {
		out.Output = 4.0
	}
	return out
}

// FoldEconomicsInput mirrors the measured inputs of computeFoldEconomics. S,
// sigma and T are token counts; ExpectedTurns is the pre-flight payback horizon
// (the reference's measured requestsAfter at report time).
type FoldEconomicsInput struct {
	// S is the tokens removed from the view by the fold.
	S int64
	// Sigma is the summary tokens that replace them.
	Sigma int64
	// T is the compression re-pay: the cached prefix the fold invalidates and
	// forces to be re-read (measured cache_read after the divergence point for
	// reports; the invalidated cached prefix for the pre-flight estimate).
	T int64
	// ExpectedTurns is how many future turns the saving is credited over.
	ExpectedTurns float64
}

// FoldEconomics is the ported economics of one fold. Every unit is an
// input-token-equivalent so cache reads, writes and output tokens are
// commensurable.
type FoldEconomics struct {
	S     int64
	Sigma int64
	T     int64

	// NetTokenDelta is the pure token delta T + sigma - S (negative = the fold
	// removed more raw tokens than it forced back).
	NetTokenDelta int64
	// SavedPerTurnTokens is S - sigma: raw tokens not sent per future turn.
	SavedPerTurnTokens int64

	// OneTimeCostUnits is (w-r)·T + q·sigma - r·S (billion-context#359).
	OneTimeCostUnits float64
	// PerTurnSavingUnits is (S-sigma)·r.
	PerTurnSavingUnits float64
	// ExpectedTurns is the horizon the pre-flight decision credits.
	ExpectedTurns float64
	// ExpectedSavingUnits is PerTurnSavingUnits × ExpectedTurns.
	ExpectedSavingUnits float64
	// BreakevenTurns is max(0, oneTimeCost)/perTurnSaving; negative means
	// undefined (no per-turn saving).
	BreakevenTurns float64
	// PaidBack reports ExpectedTurns >= BreakevenTurns.
	PaidBack bool
}

// computeFoldEconomics is the Go port of billion-context
// kernel/src/cache-report.ts computeFoldEconomics (#359):
//
//	netTokenDelta      = T + sigma - S
//	oneTimeCostUnits   = (w - r)·T + q·sigma - r·S
//	perTurnSavingUnits = (S - sigma)·r
//	breakevenTurns     = max(0, oneTimeCostUnits) / perTurnSavingUnits
func computeFoldEconomics(in FoldEconomicsInput, price PriceProfile) FoldEconomics {
	p := price.Normalized()
	expectedTurns := in.ExpectedTurns
	if expectedTurns <= 0 {
		expectedTurns = 1
	}
	out := FoldEconomics{
		S:                  in.S,
		Sigma:              in.Sigma,
		T:                  in.T,
		NetTokenDelta:      in.T + in.Sigma - in.S,
		SavedPerTurnTokens: in.S - in.Sigma,
		OneTimeCostUnits:   (p.Write-p.Read)*float64(in.T) + p.Output*float64(in.Sigma) - p.Read*float64(in.S),
		PerTurnSavingUnits: float64(in.S-in.Sigma) * p.Read,
		ExpectedTurns:      expectedTurns,
		BreakevenTurns:     -1,
	}
	out.ExpectedSavingUnits = out.PerTurnSavingUnits * expectedTurns
	if out.PerTurnSavingUnits > 0 {
		cost := out.OneTimeCostUnits
		if cost < 0 {
			cost = 0
		}
		out.BreakevenTurns = cost / out.PerTurnSavingUnits
		out.PaidBack = expectedTurns >= out.BreakevenTurns
	}
	return out
}
