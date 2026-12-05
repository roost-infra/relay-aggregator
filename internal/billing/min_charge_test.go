package billing

import (
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// TestComputeAmountsFloorsTinyBillableRequest covers the rounding hole: with a
// cheap model one token prices to zero, so a request that really consumed tokens
// settled for free. A billable request must cost at least one minor unit.
func TestComputeAmountsFloorsTinyBillableRequest(t *testing.T) {
	plan := SettlePlan{
		Usage: pricing.Usage{Input: 1},
		Price: pricing.Price{
			Currency: "CNY",
			Input:    1_000, // 0.001 CNY per million: one token rounds to zero
		},
		Mode: pricing.Mode{Kind: pricing.ModeRetail},
	}
	_, charge, _, err := computeAmounts(plan)
	if err != nil {
		t.Fatalf("computeAmounts: %v", err)
	}
	if charge != minBillableChargeMinor {
		t.Fatalf("a one-token request must floor at %d minor units, got %d", minBillableChargeMinor, charge)
	}
}

// TestComputeAmountsLeavesZeroUsageFree keeps a request that billed no tokens
// (for example a request that never reached upstream) free.
func TestComputeAmountsLeavesZeroUsageFree(t *testing.T) {
	plan := SettlePlan{
		Usage: pricing.Usage{},
		Price: pricing.Price{Currency: "CNY", Input: 1_000_000},
		Mode:  pricing.Mode{Kind: pricing.ModeRetail},
	}
	_, charge, _, err := computeAmounts(plan)
	if err != nil {
		t.Fatalf("computeAmounts: %v", err)
	}
	if charge != 0 {
		t.Fatalf("zero usage must stay free, got %d", charge)
	}
}

// TestComputeAmountsKeepsLargerCharges does not disturb a normal priced request.
func TestComputeAmountsKeepsLargerCharges(t *testing.T) {
	plan := SettlePlan{
		Usage: pricing.Usage{Input: 1_000_000},
		Price: pricing.Price{Currency: "CNY", Input: 2_000_000},
		Mode:  pricing.Mode{Kind: pricing.ModeRetail},
	}
	_, charge, _, err := computeAmounts(plan)
	if err != nil {
		t.Fatalf("computeAmounts: %v", err)
	}
	if charge != 2_000_000 {
		t.Fatalf("normal charge must be preserved, got %d", charge)
	}
}
