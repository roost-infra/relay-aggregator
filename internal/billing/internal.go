package billing

import (
	"context"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// internalKey marks a request that is served for another Roost product
// (dsalpha). That product meters and charges its own users, so the relay must
// route and log the call without reserving or settling relay credits.
type internalKey struct{}

// WithInternal marks ctx as an internal, zero-billed relay call.
func WithInternal(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalKey{}, true)
}

// IsInternal reports whether ctx was marked by WithInternal.
func IsInternal(ctx context.Context) bool {
	ok, _ := ctx.Value(internalKey{}).(bool)
	return ok
}

// InternalService wraps a Service and makes it a no-op for internal calls.
// Non-internal calls delegate unchanged.
type InternalService struct {
	next Service
}

// WithInternalBilling wraps a billing Service with the internal bypass.
func WithInternalBilling(next Service) Service {
	if next == nil {
		return nil
	}
	return &InternalService{next: next}
}

func (s *InternalService) Authorize(ctx context.Context, apiKey string) (AuthResult, error) {
	if IsInternal(ctx) {
		return AuthResult{
			SubjectRef:   "internal:dsalpha",
			UserID:       "dsalpha",
			BalanceMinor: 1<<62 - 1,
			Currency:     "CREDIT",
			AsOf:         time.Now(),
		}, nil
	}
	return s.next.Authorize(ctx, apiKey)
}

func (s *InternalService) Reserve(ctx context.Context, plan ReservePlan) (Reservation, error) {
	if IsInternal(ctx) {
		return Reservation{ReservationID: "internal-" + plan.RequestID}, nil
	}
	return s.next.Reserve(ctx, plan)
}

func (s *InternalService) Settle(ctx context.Context, plan SettlePlan) (SettleOutcome, error) {
	if IsInternal(ctx) {
		return SettleOutcome{}, nil
	}
	return s.next.Settle(ctx, plan)
}

func (s *InternalService) Release(ctx context.Context, plan ReleasePlan) error {
	if IsInternal(ctx) {
		return nil
	}
	return s.next.Release(ctx, plan)
}

func (s *InternalService) Reconcile(ctx context.Context, item usage.ReconciliationItem) error {
	return s.next.Reconcile(ctx, item)
}

func (s *InternalService) PendingCounts(ctx context.Context) (usage.Counts, error) {
	return s.next.PendingCounts(ctx)
}

func (s *InternalService) ProcessOutbox(ctx context.Context, limit int) (int, error) {
	return s.next.ProcessOutbox(ctx, limit)
}
