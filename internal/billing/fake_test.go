package billing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// testNow is a fixed instant so retry schedules and timestamps are assertable.
var testNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// platformCall records one platform invocation made by the service.
type platformCall struct {
	Op            string
	Key           string
	RequestID     string
	AmountMinor   int64
	ReservationID string
}

// fakePlatform is a PlatformClient used by the billing tests. It deduplicates
// mutating calls by idempotency key exactly as the proposed platform contract
// requires (replay returns the first result), and can be scripted per method.
type fakePlatform struct {
	mu sync.Mutex

	calls   []platformCall
	applied map[string]int
	results map[string]OperationResult

	auth        AuthResult
	authFn      func(apiKey string) (AuthResult, error)
	reserveFn   func(ReserveRequest) (Reservation, error)
	settleFn    func(SettleRequest) (OperationResult, error)
	releaseFn   func(ReleaseRequest) (OperationResult, error)
	operationFn func(idempotencyKey string) (OperationResult, error)

	// settleDelay widens the window in which two outbox workers call settle
	// concurrently.
	settleDelay time.Duration
}

func newFakePlatform() *fakePlatform {
	return &fakePlatform{
		applied: make(map[string]int),
		results: make(map[string]OperationResult),
		auth: AuthResult{
			SubjectRef:   "subject-1",
			UserID:       "user-1",
			BalanceMinor: 1_000_000,
			Currency:     "CREDIT",
			AsOf:         testNow,
		},
	}
}

func (f *fakePlatform) record(call platformCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakePlatform) Introspect(_ context.Context, apiKey string) (AuthResult, error) {
	f.record(platformCall{Op: "introspect"})
	if f.authFn != nil {
		return f.authFn(apiKey)
	}
	return f.auth, nil
}

func (f *fakePlatform) Reserve(_ context.Context, req ReserveRequest) (Reservation, error) {
	f.record(platformCall{Op: "reserve", Key: req.IdempotencyKey, RequestID: req.RequestID, AmountMinor: req.AmountMinor})
	if f.reserveFn != nil {
		return f.reserveFn(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if stored, ok := f.results[req.IdempotencyKey]; ok {
		return Reservation{
			ReservationID: stored.ReservationID,
			AmountMinor:   stored.AmountMinor,
			Currency:      req.Currency,
		}, nil
	}
	f.applied[req.IdempotencyKey]++
	result := OperationResult{
		Found:         true,
		Operation:     "reserve",
		Status:        "succeeded",
		ReservationID: "res-" + req.RequestID,
		AmountMinor:   req.AmountMinor,
	}
	f.results[req.IdempotencyKey] = result
	return Reservation{
		ReservationID: result.ReservationID,
		AmountMinor:   result.AmountMinor,
		Currency:      req.Currency,
	}, nil
}

func (f *fakePlatform) Settle(_ context.Context, req SettleRequest) (OperationResult, error) {
	f.record(platformCall{Op: "settle", Key: req.IdempotencyKey, RequestID: req.RequestID, AmountMinor: req.AmountMinor, ReservationID: req.ReservationID})
	if f.settleFn != nil {
		return f.settleFn(req)
	}
	if f.settleDelay > 0 {
		time.Sleep(f.settleDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if stored, ok := f.results[req.IdempotencyKey]; ok {
		return stored, nil
	}
	f.applied[req.IdempotencyKey]++
	result := OperationResult{
		Found:         true,
		Operation:     "settle",
		Status:        "settled",
		ReservationID: req.ReservationID,
		AmountMinor:   req.AmountMinor,
	}
	f.results[req.IdempotencyKey] = result
	return result, nil
}

func (f *fakePlatform) Release(_ context.Context, req ReleaseRequest) (OperationResult, error) {
	f.record(platformCall{Op: "release", Key: req.IdempotencyKey, RequestID: req.RequestID, ReservationID: req.ReservationID})
	if f.releaseFn != nil {
		return f.releaseFn(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if stored, ok := f.results[req.IdempotencyKey]; ok {
		return stored, nil
	}
	f.applied[req.IdempotencyKey]++
	result := OperationResult{
		Found:         true,
		Operation:     "release",
		Status:        "released",
		ReservationID: req.ReservationID,
	}
	f.results[req.IdempotencyKey] = result
	return result, nil
}

func (f *fakePlatform) GetOperation(_ context.Context, idempotencyKey string) (OperationResult, error) {
	f.record(platformCall{Op: "operation", Key: idempotencyKey})
	if f.operationFn != nil {
		return f.operationFn(idempotencyKey)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if stored, ok := f.results[idempotencyKey]; ok {
		return stored, nil
	}
	return OperationResult{Found: false}, nil
}

func (f *fakePlatform) appliedCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied[key]
}

func (f *fakePlatform) callCount(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, call := range f.calls {
		if call.Op == op {
			count++
		}
	}
	return count
}

func (f *fakePlatform) callsFor(op string) []platformCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]platformCall, 0, len(f.calls))
	for _, call := range f.calls {
		if call.Op == op {
			out = append(out, call)
		}
	}
	return out
}

// testClockAndStore returns a fake clock and a MemoryStore that uses the same
// clock, so outbox scheduling and store timestamps stay consistent.
func testClockAndStore() (*clock.Fake, *usage.MemoryStore) {
	fakeClock := clock.NewFake(testNow)
	return fakeClock, usage.NewMemoryStore(usage.WithMemoryClock(fakeClock.Now))
}

func newTestService(t *testing.T, store usage.Store, platform PlatformClient, fakeClock clock.Clock) Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Store:           store,
		Platform:        platform,
		Clock:           fakeClock,
		ReservationTTL:  15 * time.Minute,
		OutboxRetryBase: 100 * time.Millisecond,
		OutboxRetryMax:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// seedRequest inserts a request row directly at the given state. The memory
// store accepts the initial state, which keeps tests independent of the full
// transition ladder.
func seedRequest(t *testing.T, store *usage.MemoryStore, requestID string, state usage.RequestState, mutate func(*usage.Request)) {
	t.Helper()
	request := usage.Request{
		RequestID:     requestID,
		SubjectRef:    "subject-1",
		Model:         "placeholder-chat",
		ConfigVersion: "cfg-1",
		State:         state,
		Currency:      "CREDIT",
		CreatedAt:     testNow,
		UpdatedAt:     testNow,
		Deadline:      testNow.Add(time.Minute),
	}
	if mutate != nil {
		mutate(&request)
	}
	if err := store.CreateRequest(context.Background(), request); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
}

func mustRequest(t *testing.T, store *usage.MemoryStore, requestID string) usage.Request {
	t.Helper()
	request, ok, err := store.GetRequest(context.Background(), requestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if !ok {
		t.Fatalf("request %s not found", requestID)
	}
	return request
}

func mustOutbox(t *testing.T, store *usage.MemoryStore, key string) usage.OutboxItem {
	t.Helper()
	item, ok := store.OutboxItem(key)
	if !ok {
		t.Fatalf("outbox item %s not found", key)
	}
	return item
}

func int64Ptr(v int64) *int64 { return &v }

// examplePrice and exampleUsage are the fictional numbers from
// docs/billing-state-machine.md: 1000 input tokens at 1_000_000 minor per
// million and 500 output tokens at 2_000_000 minor per million, charged at
// 12000 bps. Upstream cost 2000, downstream charge 2400.
func examplePrice() pricing.Price {
	return pricing.Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000}
}

func exampleUsage() pricing.Usage {
	return pricing.Usage{Input: 1000, Output: 500}
}

func exampleMode() pricing.Mode {
	return pricing.Mode{Kind: pricing.ModeMultiplier, MultiplierBPS: 12000}
}

func exampleSettlePlan(requestID string) SettlePlan {
	return SettlePlan{
		RequestID:     requestID,
		SubjectRef:    "subject-1",
		ReservationID: "res-" + requestID,
		Currency:      "CREDIT",
		UsageKnown:    true,
		Usage:         exampleUsage(),
		Price:         examplePrice(),
		Mode:          exampleMode(),
	}
}

func requireNoError(t *testing.T, err error, context string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", context, err)
	}
}

func requireErrorIs(t *testing.T, err, target error, context string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error, got nil", context)
	}
	if !errors.Is(err, target) {
		t.Fatalf("%s: expected error %v, got %v", context, target, err)
	}
}
