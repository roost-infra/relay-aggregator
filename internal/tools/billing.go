package tools

import (
	"fmt"
	"math"
	"strings"
)

// microPerMinor is the fixed exchange rate of the console billing contract:
// one minor unit is 1000 micro-credit (1 credit = 1,000,000 micro).
const microPerMinor int64 = 1000

// ToolChargeStatusSucceeded is the only status the settlement contract bills.
// A failed or retried tool call never produces a Charge.
const ToolChargeStatusSucceeded = "succeeded"

// Price is the configured per-unit price of one tool. Amounts are in
// micro-credit so a sub-minor unit price (for example OCR per page) can be
// represented exactly. ProviderCostMicro is the relay's own upstream cost and
// is reported for margin accounting; it never reaches the downstream charge.
type Price struct {
	Unit              Unit
	UnitPriceMicro    int64
	ProviderCostMicro int64
}

// Validate reports whether the price can be used for billing. A zero unit price
// is valid at this layer (it means "free"), but the registry only advertises a
// priced tool when its unit price is positive: an enabled tool without a price
// must not execute silently.
func (p Price) Validate() error {
	switch p.Unit {
	case UnitCall, UnitPage, UnitSecond, UnitCharacter:
	case "":
		return fmt.Errorf("tools: price unit must not be empty")
	default:
		return fmt.Errorf("tools: unknown price unit %q", p.Unit)
	}
	if p.UnitPriceMicro < 0 {
		return fmt.Errorf("tools: unit price micro must be >= 0, got %d", p.UnitPriceMicro)
	}
	if p.ProviderCostMicro < 0 {
		return fmt.Errorf("tools: provider cost micro must be >= 0, got %d", p.ProviderCostMicro)
	}
	return nil
}

// Quantity returns the metered quantity of a successful usage in p.Unit.
func (p Price) Quantity(usage Usage) int64 {
	switch p.Unit {
	case UnitCall:
		return usage.Calls
	case UnitPage:
		return usage.Pages
	case UnitSecond:
		return usage.Seconds
	case UnitCharacter:
		return usage.Characters
	default:
		return 0
	}
}

// Charge computes the settlement line for one successful call. ok is false when
// the usage carries no metered quantity for the price unit.
func (p Price) Charge(tool string, usage Usage) (Charge, bool) {
	quantity := p.Quantity(usage)
	if quantity <= 0 {
		return Charge{}, false
	}
	micro, ok := MulMicro(quantity, p.UnitPriceMicro)
	if !ok {
		return Charge{}, false
	}
	cost, ok := MulMicro(quantity, p.ProviderCostMicro)
	if !ok {
		return Charge{}, false
	}
	return Charge{
		Tool:              tool,
		Unit:              p.Unit,
		Quantity:          quantity,
		UnitPriceMicro:    p.UnitPriceMicro,
		AmountMinor:       MinorFromMicro(micro),
		ProviderCostMicro: cost,
		Status:            ToolChargeStatusSucceeded,
	}, true
}

// Charge is the metering record of one executed successful tool call. Its JSON
// shape is the shared console settlement contract.
type Charge struct {
	Tool              string `json:"tool"`
	Unit              Unit   `json:"unit"`
	Quantity          int64  `json:"quantity"`
	UnitPriceMicro    int64  `json:"unit_price_micro"`
	AmountMinor       int64  `json:"amount_minor"`
	ProviderCostMicro int64  `json:"provider_cost_micro"`
	Status            string `json:"status"`
}

// AddAmount sums the downstream minor amounts. ok is false on overflow.
func AddAmount(total, amount int64) (int64, bool) {
	if amount > 0 && total > math.MaxInt64-amount {
		return 0, false
	}
	if amount < 0 && total < math.MinInt64-amount {
		return 0, false
	}
	return total + amount, true
}

// MinorFromMicro converts micro-credit to minor units with half-away-from-zero
// rounding. Negative inputs are not part of the billing contract.
func MinorFromMicro(micro int64) int64 {
	if micro <= 0 {
		return 0
	}
	return (micro + microPerMinor/2) / microPerMinor
}

// MicroPerMinor exposes the contract rate for callers that format or validate
// prices.
func MicroPerMinor() int64 { return microPerMinor }

// MulMicro multiplies a non-negative quantity by a non-negative unit amount,
// reporting false on overflow.
func MulMicro(quantity, unit int64) (int64, bool) {
	if quantity < 0 || unit < 0 {
		return 0, false
	}
	if quantity == 0 || unit == 0 {
		return 0, true
	}
	if quantity > math.MaxInt64/unit {
		return 0, false
	}
	return quantity * unit, true
}

// reservationMinor converts a per-call price into a conservative minor-unit
// reservation. It rounds up, because a reservation must never be smaller than
// the worst-case settlement.
func reservationMinor(unitPriceMicro, calls int64) (int64, bool) {
	if calls < 0 || unitPriceMicro < 0 {
		return 0, false
	}
	micro, ok := MulMicro(unitPriceMicro, calls)
	if !ok {
		return 0, false
	}
	if micro == 0 {
		return 0, true
	}
	return (micro + microPerMinor - 1) / microPerMinor, true
}

// normalizePriceName trims a tool name.
func normalizePriceName(name string) string { return strings.TrimSpace(name) }
