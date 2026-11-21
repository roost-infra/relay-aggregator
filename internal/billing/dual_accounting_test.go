package billing

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// TestSettleDualAccountingOriginalMode verifies that billing_mode=original
// charges the billable (pre-compression) usage while upstream cost is computed
// from the actual compressed usage.
func TestSettleDualAccountingOriginalMode(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	billable := pricing.Usage{Input: 2000, Output: 500}
	actual := pricing.Usage{Input: 800, Output: 500}
	plan := exampleSettlePlan("req-1")
	plan.Usage = billable
	plan.BillableUsage = &billable
	plan.UpstreamUsage = &actual
	plan.Compression = &CompressionAccounting{
		Applied:               true,
		BillingMode:           "original",
		Rounds:                1,
		OriginalInputTokens:   2000,
		CompressedInputTokens: 800,
	}

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle dual accounting")
	// Charge: (2000 * 1_000_000 + 500 * 2_000_000) / 1_000_000 = 3000,
	// multiplied by 12000 bps = 3600.
	if outcome.AmountMinor != 3600 {
		t.Fatalf("charge = %d, want 3600 (billable usage)", outcome.AmountMinor)
	}
	request := mustRequest(t, store, "req-1")
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 3600 {
		t.Fatalf("downstream revenue = %v", request.DownstreamRevenueMinor)
	}
	// Upstream cost: (800 * 1_000_000 + 500 * 2_000_000) / 1_000_000 = 1800.
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 1800 {
		t.Fatalf("upstream cost = %v, want 1800 (actual usage)", request.UpstreamCostMinor)
	}
}

// TestSettleDualAccountingCompressedMode verifies that billing_mode=compressed
// applies the same actual usage to both the charge and the cost.
func TestSettleDualAccountingCompressedMode(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	billable := pricing.Usage{Input: 2000, Output: 500}
	actual := pricing.Usage{Input: 800, Output: 500}
	plan := exampleSettlePlan("req-1")
	plan.Usage = actual
	plan.BillableUsage = &billable
	plan.UpstreamUsage = &actual
	plan.Compression = &CompressionAccounting{
		Applied:               true,
		BillingMode:           "compressed",
		Rounds:                1,
		OriginalInputTokens:   2000,
		CompressedInputTokens: 800,
	}

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle compressed mode")
	// Charge: (800 * 1_000_000 + 500 * 2_000_000) / 1_000_000 = 1800,
	// multiplied by 12000 bps = 2160.
	if outcome.AmountMinor != 2160 {
		t.Fatalf("charge = %d, want 2160 (compressed usage)", outcome.AmountMinor)
	}
	request := mustRequest(t, store, "req-1")
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 1800 {
		t.Fatalf("upstream cost = %v, want 1800", request.UpstreamCostMinor)
	}
}

// TestSettleDualAccountingCostOverrideWins checks that an explicit aggregate
// cost (multiple compression rounds) is never recomputed from the final usage.
func TestSettleDualAccountingCostOverrideWins(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	billable := pricing.Usage{Input: 2000, Output: 500}
	actual := pricing.Usage{Input: 800, Output: 500}
	plan := exampleSettlePlan("req-1")
	plan.Usage = billable
	plan.BillableUsage = &billable
	plan.UpstreamUsage = &actual
	plan.UpstreamCostMinor = int64Ptr(4321)

	_, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle with aggregate cost")
	request := mustRequest(t, store, "req-1")
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 4321 {
		t.Fatalf("upstream cost = %v, want aggregate override 4321", request.UpstreamCostMinor)
	}
}
