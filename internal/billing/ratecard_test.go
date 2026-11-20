package billing

import (
	"context"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// shanghaiZone is the zone used by the peak-window settlement tests.
func shanghaiZone(t *testing.T) *time.Location {
	t.Helper()
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	return location
}

// peakCard is the fictional card from docs/billing-state-machine.md (1000 input
// at 1_000_000 and 500 output at 2_000_000 minor per million) with a 2x peak
// window on weekdays 09:00-12:00 Asia/Shanghai.
func peakCard(t *testing.T) pricing.RateCard {
	t.Helper()
	return pricing.RateCard{
		Base: examplePrice(),
		Peak: []pricing.PeakWindow{{
			Weekdays:      []int{1, 2, 3, 4, 5},
			StartMinute:   9 * 60,
			EndMinute:     12 * 60,
			Location:      shanghaiZone(t),
			MultiplierBPS: 20_000,
		}},
	}
}

func TestSettleRateCardUsesRequestStartForPeak(t *testing.T) {
	// The clock is outside the peak window (Thursday 08:00 Asia/Shanghai) while
	// the request started inside it (Monday 09:30 Asia/Shanghai). Settlement
	// must use the request start, not the settle instant.
	fakeClock := clock.NewFake(testNow)
	store := usage.NewMemoryStore(usage.WithMemoryClock(fakeClock.Now))
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	card := peakCard(t)
	plan := exampleSettlePlan("req-1")
	plan.RateCard = &card
	plan.RequestStartedAt = time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC) // Mon 09:30 CST

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle at peak start")
	if outcome.AmountMinor != 4800 {
		t.Fatalf("settlement amount = %d, want 4800 (2x peak on 2400)", outcome.AmountMinor)
	}
	request := mustRequest(t, store, "req-1")
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 4000 {
		t.Fatalf("upstream cost = %v, want 4000 (2x peak on 2000)", request.UpstreamCostMinor)
	}
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 4800 {
		t.Fatalf("downstream revenue = %v, want 4800", request.DownstreamRevenueMinor)
	}
}

func TestSettleRateCardDoesNotApplyPeakAfterWindow(t *testing.T) {
	fakeClock := clock.NewFake(testNow)
	store := usage.NewMemoryStore(usage.WithMemoryClock(fakeClock.Now))
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	card := peakCard(t)
	plan := exampleSettlePlan("req-1")
	plan.RateCard = &card
	// Monday 12:30 Asia/Shanghai: the window ended at 12:00.
	plan.RequestStartedAt = time.Date(2026, time.January, 5, 4, 30, 0, 0, time.UTC)

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle outside peak")
	if outcome.AmountMinor != 2400 {
		t.Fatalf("settlement amount = %d, want flat 2400", outcome.AmountMinor)
	}
}

func TestSettleRateCardFallsBackToRequestCreatedAt(t *testing.T) {
	fakeClock := clock.NewFake(testNow)
	store := usage.NewMemoryStore(usage.WithMemoryClock(fakeClock.Now))
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	// A retry or outbox replay path may not carry the start instant; the
	// durable request CreatedAt is the documented fallback.
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
		r.CreatedAt = time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC) // Mon 09:30 CST
	})

	card := peakCard(t)
	plan := exampleSettlePlan("req-1")
	plan.RateCard = &card

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle with CreatedAt fallback")
	if outcome.AmountMinor != 4800 {
		t.Fatalf("settlement amount = %d, want 4800 from CreatedAt peak", outcome.AmountMinor)
	}
}

func TestSettleRateCardTierUsesActualPromptTokens(t *testing.T) {
	fakeClock := clock.NewFake(testNow)
	store := usage.NewMemoryStore(usage.WithMemoryClock(fakeClock.Now))
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	card := pricing.RateCard{
		Base: examplePrice(),
		Tiers: []pricing.Tier{
			{MaxInputTokens: 1000, Price: pricing.Price{Input: 2_000_000, Output: 2_000_000}},
			{MaxInputTokens: 0, Price: pricing.Price{Input: 4_000_000, Output: 4_000_000}},
		},
	}
	plan := exampleSettlePlan("req-1")
	plan.RateCard = &card

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle at tier boundary")
	// 1000 input * 2.0 + 500 output * 2.0 = 3000 upstream; 1.2x => 3600.
	if outcome.AmountMinor != 3600 {
		t.Fatalf("settlement amount = %d, want 3600 for the boundary tier", outcome.AmountMinor)
	}
	request := mustRequest(t, store, "req-1")
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 3000 {
		t.Fatalf("upstream cost = %v, want 3000", request.UpstreamCostMinor)
	}
}

func TestSettleRateCardTierAboveBoundary(t *testing.T) {
	fakeClock := clock.NewFake(testNow)
	store := usage.NewMemoryStore(usage.WithMemoryClock(fakeClock.Now))
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	card := pricing.RateCard{
		Base: examplePrice(),
		Tiers: []pricing.Tier{
			{MaxInputTokens: 1000, Price: pricing.Price{Input: 2_000_000, Output: 2_000_000}},
			{MaxInputTokens: 0, Price: pricing.Price{Input: 4_000_000, Output: 4_000_000}},
		},
	}
	plan := exampleSettlePlan("req-1")
	plan.RateCard = &card
	plan.Usage = pricing.Usage{Input: 1001, Output: 500}

	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle above tier boundary")
	// 1001*4 + 500*4 = 6004 upstream; 1.2x = 7204.8 -> 7205.
	if outcome.AmountMinor != 7205 {
		t.Fatalf("settlement amount = %d, want 7205 for the long-context tier", outcome.AmountMinor)
	}
}

func TestSettleRateCardInvalidReturnsError(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	card := pricing.RateCard{
		Base: examplePrice(),
		Tiers: []pricing.Tier{
			{MaxInputTokens: 200, Price: pricing.Price{Input: 1}},
			{MaxInputTokens: 100, Price: pricing.Price{Input: 2}},
		},
	}
	plan := exampleSettlePlan("req-1")
	plan.RateCard = &card

	if _, err := svc.Settle(context.Background(), plan); err == nil {
		t.Fatal("Settle with an unsorted rate card = nil error, want rejection")
	}
	if len(store.Settlements()) != 0 {
		t.Fatal("an invalid rate card must not write a settlement")
	}
}
