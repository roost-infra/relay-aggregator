package billing

import (
	"context"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// TestReserveAfterExpiredLeaseUsesNewGeneration proves an expired local lease is
// re-reserved under a fresh generation idempotency key (the old 23505 -> conflict
// case) and that the console lease versions are recorded on the request.
func TestReserveAfterExpiredLeaseUsesNewGeneration(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.reserveFn = func(req ReserveRequest) (Reservation, error) {
		if req.IdempotencyKey != "reserve:req-expired:g1" {
			t.Errorf("reserve key = %q, want the generation key", req.IdempotencyKey)
		}
		if req.PriceVersion != "2026-11-25.1" {
			t.Errorf("reserve price_version = %q", req.PriceVersion)
		}
		return Reservation{
			ReservationID:   "res-new",
			AmountMinor:     req.AmountMinor,
			Currency:        req.Currency,
			ExpiresAt:       testNow.Add(15 * time.Minute),
			PriceVersion:    "2026-11-25.1",
			SettingsVersion: "2026-11-25.1",
		}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)

	expired := testNow.Add(-time.Minute)
	reservedAt := testNow.Add(-16 * time.Minute)
	amount := int64(500)
	seedRequest(t, store, "req-expired", usage.RequestReserved, func(r *usage.Request) {
		r.ReservationID = "res-old"
		r.ReservedAmountMinor = &amount
		r.ReservedAt = &reservedAt
		r.ReservationExpiresAt = &expired
		r.ReservationGeneration = 0
	})

	reservation, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:    "req-expired",
		SubjectRef:   "subject-1",
		AmountMinor:  500,
		Currency:     "CREDIT",
		Reason:       "chat_completion",
		PriceVersion: "2026-11-25.1",
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if reservation.ReservationID != "res-new" || reservation.PriceVersion != "2026-11-25.1" {
		t.Fatalf("reservation = %+v, want the fresh lease with versions", reservation)
	}
	request := mustRequest(t, store, "req-expired")
	if request.ReservationID != "res-new" || request.ReservationGeneration != 1 {
		t.Fatalf("request = id %q gen %d, want res-new/1", request.ReservationID, request.ReservationGeneration)
	}
	if request.PriceVersion != "2026-11-25.1" || request.SettingsVersion != "2026-11-25.1" {
		t.Fatalf("request versions = %q/%q", request.PriceVersion, request.SettingsVersion)
	}
	if got := platform.callCount("reserve"); got != 1 {
		t.Fatalf("reserve calls = %d, want 1", got)
	}

	// A second reserve while the new lease is still valid replays it without a
	// platform round trip.
	replay, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID: "req-expired", SubjectRef: "subject-1", AmountMinor: 500, Currency: "CREDIT",
	})
	if err != nil {
		t.Fatalf("replayed Reserve: %v", err)
	}
	if replay.ReservationID != "res-new" {
		t.Fatalf("replayed reservation = %+v", replay)
	}
	if got := platform.callCount("reserve"); got != 1 {
		t.Fatalf("reserve calls after replay = %d, want 1", got)
	}
}

func TestIdempotencyKeyReserveGeneration(t *testing.T) {
	if got := IdempotencyKeyReserveGeneration("req-1", 0); got != "reserve:req-1" {
		t.Fatalf("generation 0 key = %q", got)
	}
	if got := IdempotencyKeyReserveGeneration("req-1", 1); got != "reserve:req-1:g1" {
		t.Fatalf("generation 1 key = %q", got)
	}
}
