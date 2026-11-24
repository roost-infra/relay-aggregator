// Package pricing implements the integer money arithmetic shared by routing
// and billing.
//
// All amounts are int64 minor units. Prices are quoted in minor units per one
// million tokens per component. No floating point is used: every division is
// rounded half away from zero, and any intermediate value that cannot be
// represented as int64 is rejected with ErrOverflow instead of being truncated.
package pricing

import (
	"errors"
	"fmt"
	"math/big"
)

const (
	// MinorPerMillion is the price denominator: prices are quoted per million
	// tokens.
	MinorPerMillion int64 = 1_000_000
	// BPSDenominator is the denominator for basis points.
	BPSDenominator int64 = 10_000
	// MinorPerCredit is the number of minor units in one credit (billing V2
	// contract §0: 1000 minor = 1 credit).
	MinorPerCredit int64 = 1_000
)

// CreditsForMinor converts a minor amount to whole credits: the amount is
// rounded up to the next credit and clamped to at least minCredits (the
// contract's minimum charge, normally 1). A non-positive amount still yields
// minCredits so a billable request can never be free by rounding.
func CreditsForMinor(minor, minCredits int64) int64 {
	if minCredits < 0 {
		minCredits = 0
	}
	if minor <= 0 {
		return minCredits
	}
	credits := (minor + MinorPerCredit - 1) / MinorPerCredit
	if credits < minCredits {
		return minCredits
	}
	return credits
}

// ErrOverflow is returned when an amount would not fit in an int64.
var ErrOverflow = errors.New("pricing: amount overflows int64")

// Price is an upstream configured price, in minor units per million tokens for
// each normalized component.
type Price struct {
	Currency   string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// Usage is a token count per normalized component.
type Usage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// ModeKind is the downstream pricing mode. Exactly one mode applies; stacking
// is not supported.
type ModeKind string

const (
	// ModeMultiplier charges the upstream configured cost multiplied by bps.
	ModeMultiplier ModeKind = "multiplier"
	// ModeSpread charges the upstream configured price plus a per-component
	// spread.
	ModeSpread ModeKind = "spread"
	// ModeCommission charges the upstream configured cost plus commission bps.
	ModeCommission ModeKind = "commission"
	// ModeRetail charges the configured per-component price directly. Under
	// billing V2 the upstream configured price IS the retail (user-paid) price,
	// so no multiplier or spread is applied: charge == configured cost. The
	// mode exists so generated configurations can omit downstream_multiplier_bps
	// while still demanding an explicit pricing_mode.
	ModeRetail ModeKind = "retail"
)

// ComponentAmounts is a per-component amount in minor units.
type ComponentAmounts struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// Total adds the components. It returns ErrOverflow on overflow.
func (c ComponentAmounts) Total() (int64, error) {
	var total int64
	for _, part := range []int64{c.Input, c.Output, c.CacheRead, c.CacheWrite} {
		sum, err := Add(total, part)
		if err != nil {
			return 0, err
		}
		total = sum
	}
	return total, nil
}

// Mode is the resolved downstream pricing policy.
type Mode struct {
	Kind          ModeKind
	MultiplierBPS int64
	CommissionBPS int64
	// Spread is used by ModeSpread only: additional minor units per million
	// tokens added to each component before charging.
	Spread ComponentAmounts
}

// Validate reports whether the mode is complete for its kind.
func (m Mode) Validate() error {
	switch m.Kind {
	case ModeMultiplier:
		if m.MultiplierBPS <= 0 {
			return fmt.Errorf("pricing: multiplier mode requires positive multiplier_bps, got %d", m.MultiplierBPS)
		}
	case ModeCommission:
		if m.CommissionBPS < 0 {
			return fmt.Errorf("pricing: commission mode requires non-negative commission_bps, got %d", m.CommissionBPS)
		}
	case ModeSpread:
		if m.Spread.Input < 0 || m.Spread.Output < 0 || m.Spread.CacheRead < 0 || m.Spread.CacheWrite < 0 {
			return fmt.Errorf("pricing: spread mode requires non-negative spread amounts")
		}
		if m.Spread.Input == 0 && m.Spread.Output == 0 && m.Spread.CacheRead == 0 && m.Spread.CacheWrite == 0 {
			return fmt.Errorf("pricing: spread mode requires at least one non-zero spread amount")
		}
	case ModeRetail:
		// No policy parameters: the configured price is charged as-is.
	default:
		return fmt.Errorf("pricing: unknown pricing mode %q", m.Kind)
	}
	return nil
}

// Add returns a+b or ErrOverflow.
func Add(a, b int64) (int64, error) {
	if b > 0 && a > int64(^uint64(0)>>1)-b {
		return 0, ErrOverflow
	}
	if b < 0 && a < -int64(^uint64(0)>>1)-1-b {
		return 0, ErrOverflow
	}
	return a + b, nil
}

// RoundRatio returns num/den rounded half away from zero.
func RoundRatio(num, den int64) (int64, error) {
	if den <= 0 {
		return 0, fmt.Errorf("pricing: denominator must be positive, got %d", den)
	}
	if num == 0 {
		return 0, nil
	}
	if den == 1 {
		return num, nil
	}

	q, r := new(big.Int).QuoRem(big.NewInt(num), big.NewInt(den), new(big.Int))
	twice := new(big.Int).Abs(r)
	twice.Lsh(twice, 1)
	if twice.Cmp(big.NewInt(den)) >= 0 {
		if num > 0 {
			q.Add(q, big.NewInt(1))
		} else {
			q.Sub(q, big.NewInt(1))
		}
	}
	if !q.IsInt64() {
		return 0, ErrOverflow
	}
	return q.Int64(), nil
}

// MulDiv returns round(a*b/den) without overflowing intermediate values.
func MulDiv(a, b, den int64) (int64, error) {
	if den <= 0 {
		return 0, fmt.Errorf("pricing: denominator must be positive, got %d", den)
	}
	if a == 0 || b == 0 {
		return 0, nil
	}
	product := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	q, r := new(big.Int).QuoRem(product, big.NewInt(den), new(big.Int))
	twice := new(big.Int).Abs(r)
	twice.Lsh(twice, 1)
	if twice.Cmp(big.NewInt(den)) >= 0 {
		if product.Sign() > 0 {
			q.Add(q, big.NewInt(1))
		} else {
			q.Sub(q, big.NewInt(1))
		}
	}
	if !q.IsInt64() {
		return 0, ErrOverflow
	}
	return q.Int64(), nil
}

// ComponentCost returns round(tokens*minorPerMillion/MinorPerMillion), the
// configured cost of one component.
func ComponentCost(tokens, minorPerMillion int64) (int64, error) {
	if tokens < 0 {
		return 0, fmt.Errorf("pricing: token count must be non-negative, got %d", tokens)
	}
	if minorPerMillion < 0 {
		return 0, fmt.Errorf("pricing: price must be non-negative, got %d", minorPerMillion)
	}
	return MulDiv(tokens, minorPerMillion, MinorPerMillion)
}

// UpstreamCost returns the configured upstream cost split by component.
func UpstreamCost(u Usage, p Price) (ComponentAmounts, error) {
	if u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 {
		return ComponentAmounts{}, fmt.Errorf("pricing: usage must be non-negative")
	}
	input, err := ComponentCost(u.Input, p.Input)
	if err != nil {
		return ComponentAmounts{}, err
	}
	output, err := ComponentCost(u.Output, p.Output)
	if err != nil {
		return ComponentAmounts{}, err
	}
	cacheRead, err := ComponentCost(u.CacheRead, p.CacheRead)
	if err != nil {
		return ComponentAmounts{}, err
	}
	cacheWrite, err := ComponentCost(u.CacheWrite, p.CacheWrite)
	if err != nil {
		return ComponentAmounts{}, err
	}
	return ComponentAmounts{Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite}, nil
}

// Charge computes the downstream amount for a usage under a pricing mode.
//
// multiplier and commission apply their basis points to the sum of the
// per-component upstream configured costs (the multiplier is applied last, as
// documented in docs/billing-state-machine.md). spread adds the configured
// per-component spread to the upstream configured price before charging.
func Charge(u Usage, p Price, m Mode) (int64, error) {
	if err := m.Validate(); err != nil {
		return 0, err
	}
	upstream, err := UpstreamCost(u, p)
	if err != nil {
		return 0, err
	}
	switch m.Kind {
	case ModeMultiplier:
		total, err := upstream.Total()
		if err != nil {
			return 0, err
		}
		return MulDiv(total, m.MultiplierBPS, BPSDenominator)
	case ModeCommission:
		total, err := upstream.Total()
		if err != nil {
			return 0, err
		}
		bps, err := Add(BPSDenominator, m.CommissionBPS)
		if err != nil {
			return 0, err
		}
		return MulDiv(total, bps, BPSDenominator)
	case ModeRetail:
		// The configured price is the retail price: charge it directly.
		return upstream.Total()
	case ModeSpread:
		spreadPrice := Price{
			Currency:   p.Currency,
			Input:      m.Spread.Input,
			Output:     m.Spread.Output,
			CacheRead:  m.Spread.CacheRead,
			CacheWrite: m.Spread.CacheWrite,
		}
		// downstream price = upstream + spread, charged per component.
		downstreamPrice, err := addPrice(p, spreadPrice)
		if err != nil {
			return 0, err
		}
		charged, err := UpstreamCost(u, downstreamPrice)
		if err != nil {
			return 0, err
		}
		return charged.Total()
	default:
		return 0, fmt.Errorf("pricing: unknown pricing mode %q", m.Kind)
	}
}

func addPrice(a, b Price) (Price, error) {
	input, err := Add(a.Input, b.Input)
	if err != nil {
		return Price{}, err
	}
	output, err := Add(a.Output, b.Output)
	if err != nil {
		return Price{}, err
	}
	cacheRead, err := Add(a.CacheRead, b.CacheRead)
	if err != nil {
		return Price{}, err
	}
	cacheWrite, err := Add(a.CacheWrite, b.CacheWrite)
	if err != nil {
		return Price{}, err
	}
	return Price{Currency: a.Currency, Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite}, nil
}

// CompareCost estimates the configured upstream cost used only for routing.
// It covers the input estimate and the output token cap; it is not a
// settlement amount.
func CompareCost(inputTokens, maxOutputTokens int64, p Price) (int64, error) {
	input, err := ComponentCost(inputTokens, p.Input)
	if err != nil {
		return 0, err
	}
	output, err := ComponentCost(maxOutputTokens, p.Output)
	if err != nil {
		return 0, err
	}
	return Add(input, output)
}

// AddHeadroom applies reservation_headroom_bps to a reservation upper bound.
func AddHeadroom(amount, headroomBPS int64) (int64, error) {
	if amount < 0 {
		return 0, fmt.Errorf("pricing: negative amount %d", amount)
	}
	if headroomBPS < 0 {
		return 0, fmt.Errorf("pricing: negative headroom bps %d", headroomBPS)
	}
	den, err := Add(BPSDenominator, headroomBPS)
	if err != nil {
		return 0, err
	}
	return MulDiv(amount, den, BPSDenominator)
}

// Max returns the larger of a and b.
func Max(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// Min returns the smaller of a and b.
func Min(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
