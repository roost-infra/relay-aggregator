package usage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func testRequest(id string) Request {
	now := time.Now()
	return Request{
		RequestID:     id,
		SubjectRef:    "subject-1",
		Model:         "placeholder-chat",
		ConfigVersion: "v1",
		State:         RequestReceived,
		Currency:      "CREDIT",
		ChargeStatus:  ChargePending,
		MarginStatus:  MarginIncomplete,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

func TestCanTransitionDocumentedGraph(t *testing.T) {
	t.Parallel()
	allowed := [][2]RequestState{
		{RequestReceived, RequestAuthRejected},
		{RequestReceived, RequestPlatformUnavailable},
		{RequestReceived, RequestBalanceRejected},
		{RequestReceived, RequestReservePending},
		{RequestReservePending, RequestReserveUnknown},
		{RequestReservePending, RequestReserveRejected},
		{RequestReservePending, RequestReserved},
		{RequestReserveUnknown, RequestReserved},
		{RequestReserved, RequestReleasePending},
		{RequestReserved, RequestAttemptInProgress},
		{RequestAttemptInProgress, RequestReleasePending},
		{RequestAttemptInProgress, RequestReconcilePending},
		{RequestAttemptInProgress, RequestSettlePending},
		{RequestSettlePending, RequestSettled},
		{RequestSettlePending, RequestSettleUnknown},
		{RequestSettleUnknown, RequestSettled},
		{RequestReconcilePending, RequestSettlePending},
		{RequestReleasePending, RequestReleased},
		{RequestReleasePending, RequestReleaseUnknown},
		{RequestReleaseUnknown, RequestReleased},
	}
	for _, pair := range allowed {
		if !CanTransition(pair[0], pair[1]) {
			t.Fatalf("CanTransition(%s, %s) = false, want true", pair[0], pair[1])
		}
	}
	rejected := [][2]RequestState{
		{RequestSettled, RequestSettlePending},
		{RequestReleased, RequestReservePending},
		{RequestAuthRejected, RequestReserved},
		{RequestAttemptInProgress, RequestReserved},
		{RequestBalanceRejected, RequestReservePending},
		{RequestReservePending, RequestSettled},
	}
	for _, pair := range rejected {
		if CanTransition(pair[0], pair[1]) {
			t.Fatalf("CanTransition(%s, %s) = true, want false", pair[0], pair[1])
		}
	}
}

func TestMemoryStoreRequestLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.CreateRequest(ctx, testRequest("req-1")); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if err := store.CreateRequest(ctx, testRequest("req-1")); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateRequest error = %v, want ErrAlreadyExists", err)
	}
	got, ok, err := store.GetRequest(ctx, "req-1")
	if err != nil || !ok {
		t.Fatalf("GetRequest: ok=%v err=%v", ok, err)
	}
	if got.State != RequestReceived {
		t.Fatalf("state = %s, want received", got.State)
	}
	if _, err := store.UpdateRequest(ctx, "req-1", func(r *Request) error {
		r.State = RequestReserved
		return nil
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("invalid transition error = %v, want ErrInvalidTransition", err)
	}
	updated, err := store.UpdateRequest(ctx, "req-1", func(r *Request) error {
		r.State = RequestReservePending
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateRequest: %v", err)
	}
	if updated.State != RequestReservePending {
		t.Fatalf("state = %s, want reserve_pending", updated.State)
	}
}

func TestMemoryStoreClientIdempotencyKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	first := testRequest("req-1")
	first.ClientIdempotencyKey = "client-key"
	if err := store.CreateRequest(ctx, first); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	second := testRequest("req-2")
	second.ClientIdempotencyKey = "client-key"
	if err := store.CreateRequest(ctx, second); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate client key error = %v, want ErrAlreadyExists", err)
	}
	found, ok, err := store.FindRequestByClientKey(ctx, "subject-1", "client-key")
	if err != nil || !ok || found.RequestID != "req-1" {
		t.Fatalf("FindRequestByClientKey = %+v ok=%v err=%v", found, ok, err)
	}
}

func TestMemoryStoreCommitIsAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.CreateRequest(ctx, testRequest("req-1")); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	err := store.Commit(ctx, func(tx Tx) error {
		r, ok, _ := tx.GetRequest("req-1")
		if !ok {
			t.Fatal("tx.GetRequest did not find request")
		}
		r.State = RequestReservePending
		if err := tx.PutRequest(r); err != nil {
			return err
		}
		if err := tx.PutOutbox(OutboxItem{IdempotencyKey: "reserve:req-1", RequestID: "req-1", Op: OutboxOpSettle}); err != nil {
			return err
		}
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("Commit error = nil, want boom")
	}
	got, _, _ := store.GetRequest(ctx, "req-1")
	if got.State != RequestReceived {
		t.Fatalf("state = %s, want received after rolled back commit", got.State)
	}
	if _, ok := store.OutboxItem("reserve:req-1"); ok {
		t.Fatal("outbox row leaked from rolled back commit")
	}
}

func TestMemoryStoreCommitSettlementAndOutbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.CreateRequest(ctx, testRequest("req-1")); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if _, err := store.UpdateRequest(ctx, "req-1", func(r *Request) error {
		r.State = RequestReservePending
		return nil
	}); err != nil {
		t.Fatalf("UpdateRequest: %v", err)
	}
	if _, err := store.UpdateRequest(ctx, "req-1", func(r *Request) error {
		r.State = RequestReserved
		return nil
	}); err != nil {
		t.Fatalf("UpdateRequest: %v", err)
	}
	if _, err := store.UpdateRequest(ctx, "req-1", func(r *Request) error {
		r.State = RequestAttemptInProgress
		return nil
	}); err != nil {
		t.Fatalf("UpdateRequest: %v", err)
	}
	amount := int64(2400)
	err := store.Commit(ctx, func(tx Tx) error {
		r, ok, _ := tx.GetRequest("req-1")
		if !ok {
			t.Fatal("missing request")
		}
		r.State = RequestSettlePending
		r.DownstreamRevenueMinor = &amount
		if err := tx.PutRequest(r); err != nil {
			return err
		}
		if err := tx.PutSettlement(Settlement{
			SettlementID: "set-1", RequestID: "req-1", AmountMinor: amount,
			Currency: "CREDIT", Status: ChargePending, IdempotencyKey: "settle:req-1",
		}); err != nil {
			return err
		}
		return tx.PutOutbox(OutboxItem{
			IdempotencyKey: "settle:req-1", RequestID: "req-1", Op: OutboxOpSettle,
			AmountMinor: &amount, SettlementID: "set-1", State: OutboxStatePending,
		})
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, ok := store.Settlements()["req-1"]; !ok {
		t.Fatal("settlement missing")
	}
	pending, err := store.PendingOutbox(ctx, time.Now(), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("PendingOutbox = %d items, err=%v; want 1", len(pending), err)
	}
	// Re-writing the same settlement must be rejected by the unique constraint.
	err = store.Commit(ctx, func(tx Tx) error {
		return tx.PutSettlement(Settlement{
			SettlementID: "set-2", RequestID: "req-1", AmountMinor: 1,
			Currency: "CREDIT", Status: ChargePending,
		})
	})
	if !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second settlement error = %v, want ErrAlreadyExists", err)
	}
	// Duplicate outbox key must be rejected too.
	err = store.Commit(ctx, func(tx Tx) error {
		return tx.PutOutbox(OutboxItem{IdempotencyKey: "settle:req-1", RequestID: "req-1"})
	})
	if !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate outbox error = %v, want ErrAlreadyExists", err)
	}
}

func TestMemoryStoreCountsAndAck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.CreateRequest(ctx, testRequest("req-1")); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	amount := int64(10)
	if err := store.Commit(ctx, func(tx Tx) error {
		if err := tx.PutOutbox(OutboxItem{IdempotencyKey: "settle:req-1", RequestID: "req-1", Op: OutboxOpSettle, AmountMinor: &amount}); err != nil {
			return err
		}
		return tx.PutReconciliation(ReconciliationItem{RequestID: "req-1", Kind: ReconcileUnknownCost})
	}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	counts, err := store.Counts(ctx)
	if err != nil || counts.OutboxPending != 1 || counts.ReconciliationPending != 1 {
		t.Fatalf("Counts = %+v err=%v", counts, err)
	}
	if err := store.Commit(ctx, func(tx Tx) error { return tx.AckOutbox("settle:req-1") }); err != nil {
		t.Fatalf("AckOutbox: %v", err)
	}
	counts, _ = store.Counts(ctx)
	if counts.OutboxPending != 0 {
		t.Fatalf("OutboxPending = %d, want 0", counts.OutboxPending)
	}
}

func TestSummarizeUnknownCostStaysNil(t *testing.T) {
	t.Parallel()
	known := int64(2000)
	attempts := []Attempt{
		{CostStatus: CostKnown, UpstreamCostMinor: &known},
		{CostStatus: CostNotApplicable},
	}
	revenue := int64(2400)
	summary := Summarize(attempts, &revenue)
	if summary.MarginStatus != MarginComplete || summary.UpstreamCostMinor == nil || *summary.UpstreamCostMinor != 2000 {
		t.Fatalf("complete summary = %+v", summary)
	}
	if summary.MarginMinor == nil || *summary.MarginMinor != 400 {
		t.Fatalf("margin = %v, want 400", summary.MarginMinor)
	}

	unknown := []Attempt{
		{CostStatus: CostKnown, UpstreamCostMinor: &known},
		{CostStatus: CostUnknown},
	}
	summary = Summarize(unknown, &revenue)
	if summary.MarginStatus != MarginIncomplete {
		t.Fatalf("margin status = %s, want incomplete", summary.MarginStatus)
	}
	if summary.UpstreamCostMinor != nil || summary.MarginMinor != nil {
		t.Fatalf("unknown cost must not be zero-filled: %+v", summary)
	}
}

func TestMemoryStoreConcurrentUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.CreateRequest(ctx, testRequest("req-1")); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = store.UpdateRequest(ctx, "req-1", func(r *Request) error {
				r.ErrorCode = "concurrent"
				return nil
			})
		}()
	}
	wg.Wait()
	got, _, _ := store.GetRequest(ctx, "req-1")
	if got.ErrorCode != "concurrent" {
		t.Fatalf("ErrorCode = %q", got.ErrorCode)
	}
}
