package billing

import (
	"context"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// TestComputeAmountsSplitsRetailChargeAndCost verifies billing V2 item 2: the
// client is charged the retail price while upstream_cost_minor is computed from
// the CNY cost price, even when the settlement carries no precomputed cost.
func TestComputeAmountsSplitsRetailChargeAndCost(t *testing.T) {
	retailCard := pricing.RateCard{Base: pricing.Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000}}
	costCard := pricing.RateCard{Base: pricing.Price{Currency: "CNY", Input: 500_000, Output: 1_000_000}}
	plan := SettlePlan{
		Usage:        pricing.Usage{Input: 1_000, Output: 500},
		RateCard:     &retailCard,
		CostRateCard: &costCard,
		Mode:         pricing.Mode{Kind: pricing.ModeRetail},
	}
	upstreamCost, charge, price, err := computeAmounts(plan)
	if err != nil {
		t.Fatalf("computeAmounts: %v", err)
	}
	if upstreamCost != 1_000 {
		t.Fatalf("upstream cost = %d, want 500 + 500 = 1000 from the cost card", upstreamCost)
	}
	if charge != 2_000 {
		t.Fatalf("charge = %d, want 1000 + 1000 = 2000 from the retail card", charge)
	}
	if price.Input != 1_000_000 {
		t.Fatalf("selected retail price = %+v", price)
	}

	// Without any cost card the cost defaults to retail (pre-V2 identity).
	plan.CostRateCard = nil
	plan.CostPrice = pricing.Price{}
	upstreamCost, charge, _, err = computeAmounts(plan)
	if err != nil {
		t.Fatalf("computeAmounts (default cost): %v", err)
	}
	if upstreamCost != charge {
		t.Fatalf("default cost = %d, charge = %d; cost must equal retail when unconfigured", upstreamCost, charge)
	}
}

// TestSettleOutboxReplaysSettleV2 proves the committed settlement carries the
// v2 facts through the outbox to the platform adapter: model, upstream id,
// started_at, price_version, contract token usage (pre-compression input) and
// the basis object; the amount stays alongside for the 409 comparison.
func TestSettleOutboxReplaysSettleV2(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	var captured SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		captured = req
		return OperationResult{Found: true, Operation: "settle", Status: "settled", ReservationID: req.ReservationID, AmountMinor: req.AmountMinor}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)

	seedRequest(t, store, "req-v2", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-v2"
		r.Model = "claude-sonnet-5.5"
		r.PriceVersion = "2026-11-25.1"
	})
	retail := pricing.RateCard{Base: pricing.Price{Currency: "CREDIT", Input: 1_122_500, Output: 5_610_000}}
	costCard := pricing.RateCard{Base: pricing.Price{Currency: "CNY", Input: 544_000, Output: 4_080_000}}
	plan := SettlePlan{
		RequestID:     "req-v2",
		SubjectRef:    "subject-1",
		ReservationID: "res-req-v2",
		Currency:      "CREDIT",
		UsageKnown:    true,
		Usage:         pricing.Usage{Input: 137_250, Output: 2_000},
		Model:         "claude-sonnet-5.5",
		UpstreamID:    "fyt",
		Mode:          pricing.Mode{Kind: pricing.ModeRetail},
		RateCard:      &retail,
		CostRateCard:  &costCard,
		BillableUsage: &pricing.Usage{Input: 150_000, Output: 2_000},
		UpstreamUsage: &pricing.Usage{Input: 90_000, Output: 2_000},
		Compression: &CompressionAccounting{
			Applied: true, BillingMode: "original",
			OriginalInputTokens: 150_000, CompressedInputTokens: 90_000,
			SavedTokens: 63_000, UserShareTokens: 15_750,
		},
		CompressionChargeMinor: 20,
		CacheLossMinor:         10,
	}
	outcome, err := svc.Settle(context.Background(), plan)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if outcome.AmountMinor != 165_283 {
		// 137250×1.1225 + 2000×5.61 + 20 summary = 165283 (the contract golden).
		t.Fatalf("settled amount = %d, want 165283", outcome.AmountMinor)
	}
	request := mustRequest(t, store, "req-v2")
	if request.UpstreamCostMinor == nil {
		t.Fatal("request upstream cost is nil")
	}
	// 137250 charged tokens are retail; the upstream cost is priced from the
	// actual upstream usage (90000 input + 2000 output) at the cost card.
	wantCost := int64(90_000*544_000/1_000_000 + 2_000*4_080_000/1_000_000)
	if *request.UpstreamCostMinor != wantCost {
		t.Fatalf("upstream cost = %d, want %d from the cost card", *request.UpstreamCostMinor, wantCost)
	}

	if _, err := svc.ProcessOutbox(context.Background(), 10); err != nil {
		t.Fatalf("ProcessOutbox: %v", err)
	}
	if captured.V2 == nil {
		t.Fatal("platform settle request lacks the v2 payload")
	}
	v2 := captured.V2
	if v2.Model != "claude-sonnet-5.5" || v2.UpstreamID != "fyt" {
		t.Fatalf("v2 model/upstream = %q/%q", v2.Model, v2.UpstreamID)
	}
	if v2.PriceVersion != "2026-11-25.1" {
		t.Fatalf("v2 price_version = %q, want the lease version", v2.PriceVersion)
	}
	if !v2.StartedAt.Equal(testNow) {
		t.Fatalf("v2 started_at = %v, want %v", v2.StartedAt, testNow)
	}
	if v2.Usage.Input != 150_000 || v2.Usage.Output != 2_000 {
		t.Fatalf("v2 usage = %+v, want the pre-compression input 150000", v2.Usage)
	}
	if v2.Basis == nil {
		t.Fatal("v2 basis is nil for a compressed settlement")
	}
	if v2.Basis.Mode != "original" || v2.Basis.BeforeInputTokens != 150_000 ||
		v2.Basis.AfterInputTokens != 90_000 || v2.Basis.SummaryCostMinor != 20 ||
		v2.Basis.CacheLossMinor != 10 {
		t.Fatalf("v2 basis = %+v", v2.Basis)
	}
	if captured.AmountMinor != 165_283 {
		t.Fatalf("settle amount_minor = %d, want the transitional comparison amount", captured.AmountMinor)
	}
	_ = time.Now
}

// TestComputeAmountsSelectsTierFromPreCompressionInput proves the tier is
// selected from the pre-compression billable input (contract usage.input),
// while the charged token count is the compressed charge_in. A compressed
// request whose billable input crossed a tier boundary must be priced at the
// higher tier exactly like the console's replay.
func TestComputeAmountsSelectsTierFromPreCompressionInput(t *testing.T) {
	card := pricing.RateCard{
		Tiers: []pricing.Tier{
			{MaxInputTokens: 200_000, Price: pricing.Price{Currency: "CREDIT", Input: 1_000_000}},
			{MaxInputTokens: 0, Price: pricing.Price{Currency: "CREDIT", Input: 2_000_000}},
		},
	}
	plan := SettlePlan{
		// Charged input 180k would select the first tier on its own.
		Usage:         pricing.Usage{Input: 180_000},
		BillableUsage: &pricing.Usage{Input: 200_001},
		Compression:   &CompressionAccounting{Applied: true},
		RateCard:      &card,
		Mode:          pricing.Mode{Kind: pricing.ModeRetail},
	}
	_, charge, price, err := computeAmounts(plan)
	if err != nil {
		t.Fatalf("computeAmounts: %v", err)
	}
	if price.Input != 2_000_000 {
		t.Fatalf("selected tier price = %d, want the second tier", price.Input)
	}
	if charge != 360_000 {
		t.Fatalf("charge = %d, want 180000 × 2.0 = 360000 at the higher tier", charge)
	}
}
