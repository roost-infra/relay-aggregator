package billing

import (
	"context"
	"errors"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

func testToolCharges() []ToolCharge {
	return []ToolCharge{
		{
			Tool:              "search",
			Unit:              "call",
			Quantity:          1,
			UnitPriceMicro:    7000,
			AmountMinor:       7,
			ProviderCostMicro: 750,
			Status:            "succeeded",
		},
		{
			Tool:              "fetch",
			Unit:              "call",
			Quantity:          2,
			UnitPriceMicro:    1500,
			AmountMinor:       3,
			ProviderCostMicro: 300,
			Status:            "succeeded",
		},
	}
}

func TestSettleIncludesToolChargesOnce(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.ToolCharges = testToolCharges()
	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle")
	if outcome.AmountMinor != 2410 {
		t.Fatalf("outcome amount = %d, want token 2400 + tools 10", outcome.AmountMinor)
	}

	request := mustRequest(t, store, "req-1")
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 2410 {
		t.Fatalf("downstream revenue = %v, want 2410", request.DownstreamRevenueMinor)
	}
	// Tool provider cost is reported separately, never folded into the token
	// upstream cost.
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 2000 {
		t.Fatalf("upstream cost = %v, want token-only 2000", request.UpstreamCostMinor)
	}

	settlement := store.Settlements()["req-1"]
	if len(settlement.ToolCharges) != 2 {
		t.Fatalf("settlement tool charges = %d, want 2", len(settlement.ToolCharges))
	}
	if settlement.ToolCharges[0].Tool != "search" || settlement.ToolCharges[0].AmountMinor != 7 {
		t.Fatalf("settlement breakdown = %+v", settlement.ToolCharges)
	}

	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.AmountMinor == nil || *outbox.AmountMinor != 2410 {
		t.Fatalf("outbox amount = %v, want 2410", outbox.AmountMinor)
	}
	if len(outbox.ToolCharges) != 2 {
		t.Fatalf("outbox tool charges = %d, want 2", len(outbox.ToolCharges))
	}

	var sent SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		sent = req
		return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
	}
	processed, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if processed != 1 {
		t.Fatalf("processed = %d, want 1", processed)
	}
	if sent.AmountMinor != 2410 {
		t.Fatalf("platform settle amount = %d, want 2410", sent.AmountMinor)
	}
	if len(sent.ToolCharges) != 2 || sent.ToolCharges[0].Status != "succeeded" {
		t.Fatalf("platform settle tool_charges = %+v", sent.ToolCharges)
	}
}

func TestSettleToolChargesAreIdempotent(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.ToolCharges = testToolCharges()
	first, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "first Settle")
	second, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "second Settle")
	if first.AmountMinor != 2410 || second.AmountMinor != 2410 {
		t.Fatalf("amounts = %d/%d, want 2410 twice", first.AmountMinor, second.AmountMinor)
	}
	if len(store.Settlements()) != 1 {
		t.Fatalf("settlements = %d, want 1", len(store.Settlements()))
	}
	if outbox := mustOutbox(t, store, "settle:req-1"); len(outbox.ToolCharges) != 2 {
		t.Fatalf("outbox tool charges = %+v", outbox.ToolCharges)
	}
}

func TestSettleRejectsFailedToolCharge(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.ToolCharges = []ToolCharge{{
		Tool: "search", Unit: "call", Quantity: 1, UnitPriceMicro: 7000,
		AmountMinor: 7, Status: "failed",
	}}
	if _, err := svc.Settle(context.Background(), plan); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("Settle error = %v, want ErrInvalidPlan", err)
	}
	if _, ok := store.Settlements()["req-1"]; ok {
		t.Fatal("a failed tool charge was settled")
	}
	if request := mustRequest(t, store, "req-1"); request.State != usage.RequestAttemptInProgress {
		t.Fatalf("request state changed to %s", request.State)
	}
}

func TestSettleRejectsInvalidToolChargeShape(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	tests := []ToolCharge{
		{Tool: "", Unit: "call", Quantity: 1, Status: "succeeded"},
		{Tool: "search", Unit: "token", Quantity: 1, Status: "succeeded"},
		{Tool: "search", Unit: "call", Quantity: 0, Status: "succeeded"},
		{Tool: "search", Unit: "call", Quantity: 1, AmountMinor: -1, Status: "succeeded"},
	}
	for i, charge := range tests {
		plan := exampleSettlePlan("req-1")
		plan.ToolCharges = []ToolCharge{charge}
		if _, err := svc.Settle(context.Background(), plan); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("case %d: error = %v, want ErrInvalidPlan", i, err)
		}
	}
}
