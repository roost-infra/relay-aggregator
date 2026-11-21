package billing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// beginSettle seeds a request and commits the local settlement + outbox, which
// is the crash-recovery starting point: the platform has not been called yet.
func beginSettle(t *testing.T, store *usage.MemoryStore, svc Service) usage.OutboxItem {
	t.Helper()
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})
	_, err := svc.Settle(context.Background(), exampleSettlePlan("req-1"))
	requireNoError(t, err, "Settle")
	return mustOutbox(t, store, "settle:req-1")
}

func TestProcessOutboxEmptyReturnsErrOutboxDrained(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)

	count, err := svc.ProcessOutbox(context.Background(), 10)
	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}
	if !errors.Is(err, ErrOutboxDrained) {
		t.Fatalf("expected ErrOutboxDrained, got %v", err)
	}
}

func TestProcessOutboxSettleSuccess(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	outbox := beginSettle(t, store, svc)

	count, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}

	if applied := platform.appliedCount(outbox.IdempotencyKey); applied != 1 {
		t.Fatalf("platform settle effects = %d, want 1", applied)
	}
	if platform.callCount("settle") != 1 {
		t.Fatalf("settle calls = %d, want 1", platform.callCount("settle"))
	}
	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestSettled {
		t.Fatalf("request state = %s, want settled", request.State)
	}
	if request.ChargeStatus != usage.ChargeSettled {
		t.Fatalf("charge status = %s, want settled", request.ChargeStatus)
	}
	acked := mustOutbox(t, store, outbox.IdempotencyKey)
	if acked.State != usage.OutboxStateAcked {
		t.Fatalf("outbox state = %s, want acked", acked.State)
	}
	counts, err := svc.PendingCounts(context.Background())
	requireNoError(t, err, "PendingCounts")
	if counts.OutboxPending != 0 {
		t.Fatalf("outbox pending = %d, want 0", counts.OutboxPending)
	}
}

// TestOutboxPersistsCompressionAccounting verifies that the console object is
// stored on the outbox row (not just the in-memory plan) and replayed verbatim
// on the platform settle call. user_share_minor is priced from the effective
// input price and summary_cost_minor is the gateway pass-through.
func TestOutboxPersistsCompressionAccounting(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	var sent *SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		copied := req
		sent = &copied
		return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.Compression = &CompressionAccounting{
		Applied:               true,
		OriginalInputTokens:   1000,
		CompressedInputTokens: 400,
		SavedTokens:           600,
		UserShareTokens:       180,
	}
	plan.CompressionChargeMinor = 7
	_, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle with compression")

	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.Compression == nil {
		t.Fatal("outbox row lacks compression accounting")
	}
	// examplePrice.Input is 1_000_000 micro-minor per million tokens = 1
	// minor per token.
	if outbox.Compression.UserShareMinor != 180 {
		t.Fatalf("outbox user_share_minor = %d, want 180", outbox.Compression.UserShareMinor)
	}
	if outbox.Compression.SummaryCostMinor != 7 {
		t.Fatalf("outbox summary_cost_minor = %d, want 7", outbox.Compression.SummaryCostMinor)
	}

	_, err = svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if sent == nil || sent.Compression == nil {
		t.Fatalf("platform settle request lacks compression: %+v", sent)
	}
	if sent.Compression.UserShareTokens != 180 || sent.Compression.UserShareMinor != 180 ||
		sent.Compression.OriginalInputTokens != 1000 || sent.Compression.CompressedInputTokens != 400 ||
		sent.Compression.SavedTokens != 600 || sent.Compression.SummaryCostMinor != 7 {
		t.Fatalf("unexpected compression on the platform call: %+v", sent.Compression)
	}
}

// TestOutboxOmitsCompressionWhenNotApplied keeps the pre-compression settle
// shape: a zero/nil accounting object must not reach the platform.
func TestOutboxOmitsCompressionWhenNotApplied(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	var sent *SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		copied := req
		sent = &copied
		return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)

	plan := exampleSettlePlan("req-1")
	plan.Compression = &CompressionAccounting{Applied: false, UserShareTokens: 180}
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})
	_, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle without applied compression")

	if outbox := mustOutbox(t, store, "settle:req-1"); outbox.Compression != nil {
		t.Fatalf("outbox compression = %+v, want nil", outbox.Compression)
	}
	_, err = svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if sent == nil {
		t.Fatal("platform settle was not called")
	}
	if sent.Compression != nil {
		t.Fatalf("platform compression = %+v, want omitted", sent.Compression)
	}
}

// TestOutboxPricesCompressionShareFromRateCard checks that user_share_minor
// uses the same effective (tier-selected) input price as the charge, not the
// flat compatibility price.
func TestOutboxPricesCompressionShareFromRateCard(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.Price = pricing.Price{Currency: "CREDIT", Input: 1, Output: 1}
	plan.Usage = pricing.Usage{Input: 1001, Output: 10}
	plan.RateCard = &pricing.RateCard{
		Base: pricing.Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000},
		Tiers: []pricing.Tier{
			{MaxInputTokens: 1000, Price: pricing.Price{Input: 1_000_000, Output: 2_000_000}},
			{MaxInputTokens: 0, Price: pricing.Price{Input: 3_000_000, Output: 6_000_000}},
		},
	}
	plan.Compression = &CompressionAccounting{
		Applied:               true,
		OriginalInputTokens:   2000,
		CompressedInputTokens: 1000,
		SavedTokens:           1000,
		UserShareTokens:       100,
	}
	_, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle with long-context rate card")

	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.Compression == nil {
		t.Fatal("outbox row lacks compression accounting")
	}
	// 1001 prompt tokens select the 3.0 minor/token long-context tier, so 100
	// saved-share tokens are worth 300 minor.
	if outbox.Compression.UserShareMinor != 300 {
		t.Fatalf("user_share_minor = %d, want 300 from the long-context tier", outbox.Compression.UserShareMinor)
	}
}

func TestProcessOutboxReleaseSuccess(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReserved, func(r *usage.Request) {
		r.ReservationID = "res-1"
	})
	requireNoError(t, svc.Release(context.Background(), ReleasePlan{RequestID: "req-1"}), "Release")

	count, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReleased {
		t.Fatalf("request state = %s, want released", request.State)
	}
	if request.ChargeStatus != usage.ChargeReleased {
		t.Fatalf("charge status = %s, want released", request.ChargeStatus)
	}
	if first := platform.callsFor("release"); len(first) != 1 || first[0].Key != "release:req-1" {
		t.Fatalf("unexpected release calls: %+v", first)
	}
	acked := mustOutbox(t, store, "release:req-1")
	if acked.State != usage.OutboxStateAcked {
		t.Fatalf("outbox state = %s, want acked", acked.State)
	}
}

func TestProcessOutboxConflictBecomesTerminalReconciliation(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.settleFn = func(SettleRequest) (OperationResult, error) {
		return OperationResult{}, &PlatformError{Kind: PlatformKindConflict, Code: "amount_exceeds_reservation", HTTPStatus: 409}
	}
	svc := newTestService(t, store, platform, fakeClock)
	outbox := beginSettle(t, store, svc)

	count, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestSettleUnknown {
		t.Fatalf("request state = %s, want settle_unknown", request.State)
	}
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 2400 {
		t.Fatalf("local amount must be kept for reconciliation: %v", request.DownstreamRevenueMinor)
	}
	terminal := mustOutbox(t, store, outbox.IdempotencyKey)
	if terminal.State != usage.OutboxStateTerminal {
		t.Fatalf("outbox state = %s, want terminal_failed", terminal.State)
	}
	if terminal.Attempts != 1 {
		t.Fatalf("outbox attempts = %d, want 1", terminal.Attempts)
	}
	reconciled := store.Reconciled()
	if len(reconciled) != 1 {
		t.Fatalf("reconciliation items = %d, want 1", len(reconciled))
	}
	if reconciled[0].Kind != usage.ReconcileAmountConflict {
		t.Fatalf("reconciliation kind = %q, want amount_conflict", reconciled[0].Kind)
	}

	// A terminal row is not retried.
	count, err = svc.ProcessOutbox(context.Background(), 10)
	if count != 0 || !errors.Is(err, ErrOutboxDrained) {
		t.Fatalf("second ProcessOutbox = (%d, %v), want (0, ErrOutboxDrained)", count, err)
	}
}

func TestProcessOutboxExpiredReservationBecomesReconciliation(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.settleFn = func(SettleRequest) (OperationResult, error) {
		return OperationResult{}, &PlatformError{Kind: PlatformKindExpired, Code: "reservation_expired", HTTPStatus: 410}
	}
	svc := newTestService(t, store, platform, fakeClock)
	beginSettle(t, store, svc)

	_, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")

	if got := mustRequest(t, store, "req-1").State; got != usage.RequestSettleUnknown {
		t.Fatalf("request state = %s, want settle_unknown", got)
	}
	reconciled := store.Reconciled()
	if len(reconciled) != 1 || reconciled[0].Kind != usage.ReconcileReservationExpired {
		t.Fatalf("unexpected reconciliation: %+v", reconciled)
	}
}

func TestProcessOutboxRetriesWithExponentialBackoff(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.settleFn = func(SettleRequest) (OperationResult, error) {
		return OperationResult{}, &PlatformError{Kind: PlatformKindUnavailable, HTTPStatus: 503, Retryable: true}
	}
	svc := newTestService(t, store, platform, fakeClock)
	key := beginSettle(t, store, svc).IdempotencyKey

	count, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "first ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	item := mustOutbox(t, store, key)
	if item.State != usage.OutboxStatePending {
		t.Fatalf("outbox state = %s, want pending", item.State)
	}
	if item.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", item.Attempts)
	}
	if !item.NextAttemptAt.Equal(testNow.Add(100 * time.Millisecond)) {
		t.Fatalf("next attempt = %v, want %v", item.NextAttemptAt, testNow.Add(100*time.Millisecond))
	}
	if item.LastError == "" {
		t.Fatal("last error must be recorded")
	}
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestSettlePending {
		t.Fatalf("request state = %s, want settle_pending", got)
	}

	// Not due yet: the backoff keeps the row out of the next batch.
	count, err = svc.ProcessOutbox(context.Background(), 10)
	if count != 0 || !errors.Is(err, ErrOutboxDrained) {
		t.Fatalf("early retry = (%d, %v), want (0, ErrOutboxDrained)", count, err)
	}

	fakeClock.Advance(100 * time.Millisecond)
	_, err = svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "second ProcessOutbox")
	item = mustOutbox(t, store, key)
	if item.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", item.Attempts)
	}
	if !item.NextAttemptAt.Equal(fakeClock.Now().Add(200 * time.Millisecond)) {
		t.Fatalf("next attempt = %v, want exponential backoff %v", item.NextAttemptAt, fakeClock.Now().Add(200*time.Millisecond))
	}

	// The platform recovers; the same idempotency key settles exactly once.
	platform.settleFn = nil
	fakeClock.Advance(200 * time.Millisecond)
	count, err = svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "recovering ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	if applied := platform.appliedCount(key); applied != 1 {
		t.Fatalf("platform settle effects = %d, want 1", applied)
	}
	if got := mustOutbox(t, store, key).State; got != usage.OutboxStateAcked {
		t.Fatalf("outbox state = %s, want acked", got)
	}
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestSettled {
		t.Fatalf("request state = %s, want settled", got)
	}
}

func TestConcurrentWorkersSettleOnce(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.settleDelay = 5 * time.Millisecond
	svc := newTestService(t, store, platform, fakeClock)
	key := beginSettle(t, store, svc).IdempotencyKey

	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			_, errs[index] = svc.ProcessOutbox(context.Background(), 10)
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		if err != nil && !errors.Is(err, ErrOutboxDrained) {
			t.Fatalf("unexpected worker error: %v", err)
		}
	}
	if applied := platform.appliedCount(key); applied != 1 {
		t.Fatalf("platform settle effects = %d, want exactly 1", applied)
	}
	if len(store.Settlements()) != 1 {
		t.Fatalf("settlements = %d, want exactly 1", len(store.Settlements()))
	}
	if got := mustOutbox(t, store, key).State; got != usage.OutboxStateAcked {
		t.Fatalf("outbox state = %s, want acked", got)
	}
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestSettled {
		t.Fatalf("request state = %s, want settled", got)
	}
}

func TestCrashRecoverySecondServiceSettlesOnce(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	first := newTestService(t, store, platform, fakeClock)
	key := beginSettle(t, store, first).IdempotencyKey

	if platform.callCount("settle") != 0 {
		t.Fatal("the first service must not have contacted the platform before the crash")
	}

	// Simulate a process restart: same durable store, brand new Service.
	second := newTestService(t, store, platform, fakeClock)
	count, err := second.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "recovery ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	if applied := platform.appliedCount(key); applied != 1 {
		t.Fatalf("platform settle effects = %d, want 1", applied)
	}
	if platform.callCount("settle") != 1 {
		t.Fatalf("settle calls = %d, want 1", platform.callCount("settle"))
	}
	if got := mustOutbox(t, store, key).State; got != usage.OutboxStateAcked {
		t.Fatalf("outbox state = %s, want acked", got)
	}
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestSettled {
		t.Fatalf("request state = %s, want settled", got)
	}

	// The stale service must not produce a second platform effect.
	if count, err := first.ProcessOutbox(context.Background(), 10); count != 0 || !errors.Is(err, ErrOutboxDrained) {
		t.Fatalf("stale worker = (%d, %v), want (0, ErrOutboxDrained)", count, err)
	}
	if applied := platform.appliedCount(key); applied != 1 {
		t.Fatalf("platform settle effects after stale worker = %d, want 1", applied)
	}
}

func TestProcessOutboxUnknownOperationBecomesTerminal(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})
	requireNoError(t, store.Commit(context.Background(), func(tx usage.Tx) error {
		return tx.PutOutbox(usage.OutboxItem{
			IdempotencyKey: "weird:req-1",
			RequestID:      "req-1",
			Op:             usage.OutboxOp("weird"),
			State:          usage.OutboxStatePending,
			CreatedAt:      testNow,
			NextAttemptAt:  testNow,
		})
	}), "PutOutbox")

	count, err := svc.ProcessOutbox(context.Background(), 10)
	requireNoError(t, err, "ProcessOutbox")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	if got := mustOutbox(t, store, "weird:req-1").State; got != usage.OutboxStateTerminal {
		t.Fatalf("outbox state = %s, want terminal_failed", got)
	}
}

func TestBackoffForCapsAtMax(t *testing.T) {
	fakeClock, store := testClockAndStore()
	svc := newTestService(t, store, newFakePlatform(), fakeClock)
	impl := svc.(*service)
	if got := impl.backoffFor(0); got != 100*time.Millisecond {
		t.Fatalf("backoff(0) = %v, want 100ms", got)
	}
	if got := impl.backoffFor(1); got != 200*time.Millisecond {
		t.Fatalf("backoff(1) = %v, want 200ms", got)
	}
	if got := impl.backoffFor(10); got != 2*time.Second {
		t.Fatalf("backoff(10) = %v, want cap 2s", got)
	}
	if got := impl.backoffFor(1000); got != 2*time.Second {
		t.Fatalf("backoff(1000) = %v, want cap 2s", got)
	}
}
