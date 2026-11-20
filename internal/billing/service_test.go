package billing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

func TestAuthorizeMapsPlatformResult(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)

	result, err := svc.Authorize(context.Background(), "sk-test")
	requireNoError(t, err, "Authorize")
	if result.SubjectRef != "subject-1" || result.UserID != "user-1" || result.BalanceMinor != 1_000_000 || result.Currency != "CREDIT" {
		t.Fatalf("unexpected auth result: %+v", result)
	}
	if !result.AsOf.Equal(testNow) {
		t.Fatalf("unexpected as_of: %v", result.AsOf)
	}
}

func TestAuthorizeReturnsTypedError(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.authFn = func(string) (AuthResult, error) {
		return AuthResult{}, &PlatformError{Kind: PlatformKindUnauthorized, Code: "invalid_api_key", HTTPStatus: 401}
	}
	svc := newTestService(t, store, platform, fakeClock)

	_, err := svc.Authorize(context.Background(), "sk-bad")
	if !IsKind(err, PlatformKindUnauthorized) {
		t.Fatalf("expected unauthorized PlatformError, got %v", err)
	}
}

func TestReserveSuccessRecordsReservation(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)

	// The gateway transitions received -> reserve_pending before calling.
	seedRequest(t, store, "req-1", usage.RequestReservePending, nil)

	reservation, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:   "req-1",
		SubjectRef:  "subject-1",
		AmountMinor: 5000,
		Currency:    "CREDIT",
		Reason:      "chat max_tokens upper bound",
	})
	requireNoError(t, err, "Reserve")
	if reservation.ReservationID == "" {
		t.Fatal("reservation id is empty")
	}
	if reservation.AmountMinor != 5000 {
		t.Fatalf("reservation amount = %d, want 5000", reservation.AmountMinor)
	}

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReserved {
		t.Fatalf("request state = %s, want reserved", request.State)
	}
	if request.ReservationID != reservation.ReservationID {
		t.Fatalf("request reservation id = %q, want %q", request.ReservationID, reservation.ReservationID)
	}
	if request.ReservedAmountMinor == nil || *request.ReservedAmountMinor != 5000 {
		t.Fatalf("reserved amount not recorded: %+v", request.ReservedAmountMinor)
	}
	if request.ReservedAt == nil || request.ReservationExpiresAt == nil {
		t.Fatal("reserved_at/reservation_expires_at not recorded")
	}

	calls := platform.callsFor("reserve")
	if len(calls) != 1 {
		t.Fatalf("reserve calls = %d, want 1", len(calls))
	}
	if calls[0].Key != "reserve:req-1" {
		t.Fatalf("reserve idempotency key = %q, want reserve:req-1", calls[0].Key)
	}
	if calls[0].AmountMinor != 5000 {
		t.Fatalf("reserve amount sent = %d, want 5000", calls[0].AmountMinor)
	}
}

func TestReserveUnknownRecoveredByOperationQuery(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.reserveFn = func(ReserveRequest) (Reservation, error) {
		return Reservation{}, &PlatformError{Kind: PlatformKindUnknown, Retryable: true, Message: "timeout"}
	}
	platform.operationFn = func(key string) (OperationResult, error) {
		if key != "reserve:req-1" {
			t.Fatalf("operation key = %q, want reserve:req-1", key)
		}
		return OperationResult{
			Found:         true,
			Operation:     "reserve",
			Status:        "succeeded",
			ReservationID: "res-recovered",
			AmountMinor:   5000,
		}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReservePending, nil)

	reservation, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:   "req-1",
		SubjectRef:  "subject-1",
		AmountMinor: 5000,
		Currency:    "CREDIT",
	})
	requireNoError(t, err, "Reserve after unknown")
	if reservation.ReservationID != "res-recovered" {
		t.Fatalf("reservation id = %q, want res-recovered", reservation.ReservationID)
	}
	if platform.callCount("operation") != 1 {
		t.Fatalf("operation queries = %d, want 1", platform.callCount("operation"))
	}
	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReserved || request.ReservationID != "res-recovered" {
		t.Fatalf("request = %+v, want reserved with res-recovered", request)
	}
	if request.ReservationExpiresAt == nil || !request.ReservationExpiresAt.Equal(testNow.Add(15*time.Minute)) {
		t.Fatalf("recovered reservation expiry = %v, want testNow+ttl", request.ReservationExpiresAt)
	}
}

func TestReserveSuccessFromReceivedState(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	// A caller that skipped the documented reserve_pending pre-transition must
	// still get its successful platform hold recorded.
	seedRequest(t, store, "req-1", usage.RequestReceived, nil)

	_, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:   "req-1",
		SubjectRef:  "subject-1",
		AmountMinor: 5000,
		Currency:    "CREDIT",
	})
	requireNoError(t, err, "Reserve from received")
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestReserved {
		t.Fatalf("request state = %s, want reserved", got)
	}
}

func TestReserveUnknownNotRecoverableReturnsErrReservationUnknown(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.reserveFn = func(ReserveRequest) (Reservation, error) {
		return Reservation{}, &PlatformError{Kind: PlatformKindUnknown, Retryable: true, Message: "timeout"}
	}
	platform.operationFn = func(string) (OperationResult, error) {
		return OperationResult{Found: false}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReservePending, nil)

	_, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:   "req-1",
		SubjectRef:  "subject-1",
		AmountMinor: 5000,
		Currency:    "CREDIT",
	})
	requireErrorIs(t, err, ErrReservationUnknown, "Reserve unknown")
	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReservePending {
		t.Fatalf("request state = %s, want unchanged reserve_pending", request.State)
	}
	if request.ReservationID != "" || request.ReservedAmountMinor != nil {
		t.Fatalf("reservation fields must stay empty on failure: %+v", request)
	}
}

func TestReserveRejectedWritesNoState(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	platform.reserveFn = func(ReserveRequest) (Reservation, error) {
		return Reservation{}, &PlatformError{Kind: PlatformKindRejected, Code: "insufficient_balance", HTTPStatus: 402}
	}
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReservePending, nil)

	_, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:   "req-1",
		SubjectRef:  "subject-1",
		AmountMinor: 5000,
		Currency:    "CREDIT",
	})
	if !IsKind(err, PlatformKindRejected) {
		t.Fatalf("expected rejected PlatformError, got %v", err)
	}
	if platform.callCount("operation") != 0 {
		t.Fatal("a rejected reserve must not query the operation")
	}
	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReservePending {
		t.Fatalf("request state = %s, want unchanged reserve_pending", request.State)
	}
}

func TestReserveIsIdempotentWhenAlreadyReserved(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReserved, func(r *usage.Request) {
		r.ReservationID = "res-1"
		r.ReservedAmountMinor = int64Ptr(5000)
	})

	reservation, err := svc.Reserve(context.Background(), ReservePlan{
		RequestID:   "req-1",
		SubjectRef:  "subject-1",
		AmountMinor: 5000,
		Currency:    "CREDIT",
	})
	requireNoError(t, err, "Reserve idempotent")
	if reservation.ReservationID != "res-1" {
		t.Fatalf("reservation id = %q, want res-1", reservation.ReservationID)
	}
	if platform.callCount("reserve") != 0 {
		t.Fatal("already-reserved request must not call reserve again")
	}
}

func TestSettleKnownUsageWritesSettlementAndOutbox(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	outcome, err := svc.Settle(context.Background(), exampleSettlePlan("req-1"))
	requireNoError(t, err, "Settle")
	if outcome.AmountMinor != 2400 {
		t.Fatalf("settlement amount = %d, want 2400", outcome.AmountMinor)
	}
	if outcome.SettlementID == "" || !outcome.Enqueued {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if outcome.Status != usage.ChargePending {
		t.Fatalf("outcome status = %s, want pending", outcome.Status)
	}

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestSettlePending {
		t.Fatalf("request state = %s, want settle_pending", request.State)
	}
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 2400 {
		t.Fatalf("downstream revenue = %v, want 2400", request.DownstreamRevenueMinor)
	}
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 2000 {
		t.Fatalf("upstream cost = %v, want 2000", request.UpstreamCostMinor)
	}
	if request.MarginStatus != usage.MarginComplete {
		t.Fatalf("margin status = %s, want complete", request.MarginStatus)
	}

	settlements := store.Settlements()
	if len(settlements) != 1 {
		t.Fatalf("settlements = %d, want 1", len(settlements))
	}
	settlement, ok := settlements["req-1"]
	if !ok {
		t.Fatal("settlement for req-1 not found")
	}
	if settlement.AmountMinor != 2400 || settlement.IdempotencyKey != "settle:req-1" ||
		settlement.ReservationID != "res-req-1" {
		t.Fatalf("unexpected settlement: %+v", settlement)
	}
	if settlement.SettlementID != outcome.SettlementID {
		t.Fatalf("settlement id mismatch: %+v", settlement)
	}

	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.State != usage.OutboxStatePending || outbox.Op != usage.OutboxOpSettle {
		t.Fatalf("unexpected outbox: %+v", outbox)
	}
	if outbox.AmountMinor == nil || *outbox.AmountMinor != 2400 {
		t.Fatalf("outbox amount = %v, want 2400", outbox.AmountMinor)
	}
	if outbox.SettlementID != outcome.SettlementID {
		t.Fatalf("outbox settlement id = %q, want %q", outbox.SettlementID, outcome.SettlementID)
	}
	if platform.callCount("settle") != 0 {
		t.Fatal("Settle must not call the platform before the outbox worker")
	}
}

func TestSettleUsesUpstreamCostOverride(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UpstreamCostMinor = int64Ptr(2500)
	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle with override")
	if outcome.AmountMinor != 2400 {
		t.Fatalf("charge = %d, want 2400", outcome.AmountMinor)
	}
	request := mustRequest(t, store, "req-1")
	if request.UpstreamCostMinor == nil || *request.UpstreamCostMinor != 2500 {
		t.Fatalf("upstream cost = %v, want override 2500", request.UpstreamCostMinor)
	}
}

func TestSettleUnknownUsageRecordsReconciliationWithoutAmount(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UsageKnown = false
	outcome, err := svc.Settle(context.Background(), plan)
	requireNoError(t, err, "Settle unknown usage")
	if outcome.Status != usage.ChargePendingReconciliation {
		t.Fatalf("outcome status = %s, want pending_reconciliation", outcome.Status)
	}
	if outcome.Enqueued || outcome.SettlementID != "" {
		t.Fatalf("unknown usage must not enqueue a settlement: %+v", outcome)
	}

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReconcilePending {
		t.Fatalf("request state = %s, want reconcile_pending", request.State)
	}
	if request.DownstreamRevenueMinor != nil {
		t.Fatalf("downstream revenue = %v, want nil (unknown is never 0)", *request.DownstreamRevenueMinor)
	}
	if request.UpstreamCostMinor != nil {
		t.Fatalf("upstream cost = %v, want nil", *request.UpstreamCostMinor)
	}
	if request.ChargeStatus != usage.ChargePendingReconciliation {
		t.Fatalf("charge status = %s, want pending_reconciliation", request.ChargeStatus)
	}
	if len(store.Settlements()) != 0 {
		t.Fatal("unknown usage must not write a settlement row")
	}
	if len(store.Reconciled()) != 1 {
		t.Fatalf("reconciliation items = %d, want 1", len(store.Reconciled()))
	}
	if got := store.Reconciled()[0].Kind; got != usage.ReconcileUnknownCost {
		t.Fatalf("reconciliation kind = %q, want %q", got, usage.ReconcileUnknownCost)
	}
	counts, err := svc.PendingCounts(context.Background())
	requireNoError(t, err, "PendingCounts")
	if counts.ReconciliationPending != 1 || counts.OutboxPending != 0 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
}

func TestSettleKnownUsageFromReconcilePending(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReconcilePending, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	_, err := svc.Settle(context.Background(), exampleSettlePlan("req-1"))
	requireNoError(t, err, "Settle from reconcile_pending")
	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestSettlePending {
		t.Fatalf("request state = %s, want settle_pending", request.State)
	}
	if len(store.Settlements()) != 1 {
		t.Fatalf("settlements = %d, want 1", len(store.Settlements()))
	}
}

func TestSettleIsIdempotentWhenAlreadySettled(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	first, err := svc.Settle(context.Background(), exampleSettlePlan("req-1"))
	requireNoError(t, err, "first Settle")
	// Simulate the outbox worker confirming the settlement.
	requireNoError(t, store.Commit(context.Background(), func(tx usage.Tx) error {
		request, ok, getErr := tx.GetRequest("req-1")
		if getErr != nil || !ok {
			t.Fatalf("GetRequest in commit: ok=%v err=%v", ok, getErr)
		}
		request.State = usage.RequestSettled
		request.ChargeStatus = usage.ChargeSettled
		if err := tx.PutRequest(request); err != nil {
			return err
		}
		return tx.AckOutbox("settle:req-1")
	}), "ack settle")

	second, err := svc.Settle(context.Background(), exampleSettlePlan("req-1"))
	requireNoError(t, err, "second Settle")
	if second.Enqueued {
		t.Fatal("second Settle must not enqueue another settlement")
	}
	if second.AmountMinor != first.AmountMinor {
		t.Fatalf("second amount = %d, want %d", second.AmountMinor, first.AmountMinor)
	}
	if len(store.Settlements()) != 1 {
		t.Fatalf("settlements = %d, want 1", len(store.Settlements()))
	}
}

func TestSettleIllegalStartingStateRejected(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	// A reserved request has not attempted anything: settle_pending is not a
	// legal transition from reserved.
	seedRequest(t, store, "req-1", usage.RequestReserved, func(r *usage.Request) {
		r.ReservationID = "res-1"
	})

	_, err := svc.Settle(context.Background(), exampleSettlePlan("req-1"))
	requireErrorIs(t, err, usage.ErrInvalidTransition, "Settle from reserved")
	if len(store.Settlements()) != 0 {
		t.Fatal("illegal settle must not write a settlement")
	}
}

func TestReleaseWithNoAttempts(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReserved, func(r *usage.Request) {
		r.ReservationID = "res-1"
	})

	requireNoError(t, svc.Release(context.Background(), ReleasePlan{RequestID: "req-1"}), "Release")

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReleasePending {
		t.Fatalf("request state = %s, want release_pending", request.State)
	}
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 0 {
		t.Fatalf("downstream revenue = %v, want known zero", request.DownstreamRevenueMinor)
	}
	if request.ErrorCode != "not_sent" {
		t.Fatalf("error code = %q, want not_sent", request.ErrorCode)
	}
	outbox := mustOutbox(t, store, "release:req-1")
	if outbox.Op != usage.OutboxOpRelease || outbox.State != usage.OutboxStatePending {
		t.Fatalf("unexpected outbox: %+v", outbox)
	}
	if outbox.AmountMinor != nil {
		t.Fatalf("release outbox must not carry an amount: %v", *outbox.AmountMinor)
	}

	// Idempotent repeat must not add a second outbox row.
	requireNoError(t, svc.Release(context.Background(), ReleasePlan{RequestID: "req-1"}), "second Release")
	if platform.callCount("release") != 0 {
		t.Fatal("Release must not call the platform directly")
	}
}

func TestReleaseWithPreConnectFailedAttemptsAllowed(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-1"
	})
	requireNoError(t, store.AppendAttempt(context.Background(), usage.Attempt{
		AttemptID:  "attempt-1",
		RequestID:  "req-1",
		Phase:      usage.PhasePreConnectFailed,
		CostStatus: usage.CostNotApplicable,
	}), "AppendAttempt")

	requireNoError(t, svc.Release(context.Background(), ReleasePlan{RequestID: "req-1"}), "Release")
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestReleasePending {
		t.Fatalf("request state = %s, want release_pending", got)
	}
}

func TestReleaseRefusedWhenAttemptMayHaveBeenSent(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-1"
	})
	requireNoError(t, store.AppendAttempt(context.Background(), usage.Attempt{
		AttemptID:  "attempt-1",
		RequestID:  "req-1",
		Phase:      usage.PhaseExecutionUnknown,
		CostStatus: usage.CostUnknown,
	}), "AppendAttempt")

	err := svc.Release(context.Background(), ReleasePlan{RequestID: "req-1"})
	requireErrorIs(t, err, ErrAttemptAlreadySent, "Release with sent attempt")
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestAttemptInProgress {
		t.Fatalf("request state = %s, want unchanged attempt_in_progress", got)
	}
	if _, ok := store.OutboxItem("release:req-1"); ok {
		t.Fatal("refused release must not enqueue an outbox row")
	}
}

func TestReleaseIllegalStateRejected(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestReceived, nil)

	err := svc.Release(context.Background(), ReleasePlan{RequestID: "req-1"})
	requireErrorIs(t, err, usage.ErrInvalidTransition, "Release from received")
}

func TestReconcileMovesRequestToReconcilePending(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, nil)

	requireNoError(t, svc.Reconcile(context.Background(), usage.ReconciliationItem{
		RequestID: "req-1",
		Kind:      usage.ReconcileLateSettlement,
		Detail:    "late settlement from platform",
	}), "Reconcile")

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestReconcilePending {
		t.Fatalf("request state = %s, want reconcile_pending", request.State)
	}
	if len(store.Reconciled()) != 1 {
		t.Fatalf("reconciliation items = %d, want 1", len(store.Reconciled()))
	}
}

func TestReconcileOnSettledRequestKeepsAmount(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestSettled, func(r *usage.Request) {
		r.DownstreamRevenueMinor = int64Ptr(2400)
		r.ChargeStatus = usage.ChargeSettled
	})

	requireNoError(t, svc.Reconcile(context.Background(), usage.ReconciliationItem{
		RequestID: "req-1",
		Kind:      usage.ReconcileLateSettlement,
		Detail:    "adjustment contract only",
	}), "Reconcile settled")

	request := mustRequest(t, store, "req-1")
	if request.State != usage.RequestSettled {
		t.Fatalf("settled request must not change state, got %s", request.State)
	}
	if request.DownstreamRevenueMinor == nil || *request.DownstreamRevenueMinor != 2400 {
		t.Fatalf("confirmed amount mutated: %v", request.DownstreamRevenueMinor)
	}
	if len(store.Reconciled()) != 1 {
		t.Fatalf("reconciliation items = %d, want 1", len(store.Reconciled()))
	}
}

func TestNewServiceRequiresDependencies(t *testing.T) {
	_, err := NewService(ServiceDeps{})
	if !errors.Is(err, ErrMissingDependency) {
		t.Fatalf("expected ErrMissingDependency, got %v", err)
	}
	fakeClock, store := testClockAndStore()
	if _, err := NewService(ServiceDeps{Store: store, Platform: newFakePlatform(), Clock: fakeClock}); err != nil {
		t.Fatalf("valid deps rejected: %v", err)
	}
}

func TestServiceUsesDefaultTTLAndBackoff(t *testing.T) {
	fakeClock, store := testClockAndStore()
	svc, err := NewService(ServiceDeps{Store: store, Platform: newFakePlatform(), Clock: fakeClock})
	requireNoError(t, err, "NewService defaults")
	impl := svc.(*service)
	if impl.reservationTTL != DefaultReservationTTL {
		t.Fatalf("ttl = %v, want %v", impl.reservationTTL, DefaultReservationTTL)
	}
	if impl.retryBase != DefaultOutboxRetryBase || impl.retryMax != DefaultOutboxRetryMax {
		t.Fatalf("backoff defaults not applied: %v %v", impl.retryBase, impl.retryMax)
	}
}

func TestConcurrentSettleWritesOneSettlement(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	var wg sync.WaitGroup
	start := make(chan struct{})
	outcomes := make([]SettleOutcome, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			outcomes[index], errs[index] = svc.Settle(context.Background(), exampleSettlePlan("req-1"))
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		requireNoError(t, err, "concurrent Settle")
	}
	if len(store.Settlements()) != 1 {
		t.Fatalf("settlements = %d, want exactly 1", len(store.Settlements()))
	}
	enqueued := 0
	for _, outcome := range outcomes {
		if outcome.AmountMinor != 2400 {
			t.Fatalf("outcome amount = %d, want 2400", outcome.AmountMinor)
		}
		if outcome.Enqueued {
			enqueued++
		}
	}
	if enqueued != 1 {
		t.Fatalf("enqueued settlements = %d, want exactly 1", enqueued)
	}
	if _, ok := store.OutboxItem("settle:req-1"); !ok {
		t.Fatal("settle outbox row missing")
	}
}

func TestConcurrentUnknownCostSettleRecordsOneReconciliation(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, nil)

	plan := exampleSettlePlan("req-1")
	plan.UsageKnown = false
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			_, errs[index] = svc.Settle(context.Background(), plan)
		}(i)
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		requireNoError(t, err, "concurrent unknown-cost Settle")
	}
	if got := len(store.Reconciled()); got != 1 {
		t.Fatalf("reconciliation items = %d, want 1", got)
	}
	if got := mustRequest(t, store, "req-1").State; got != usage.RequestReconcilePending {
		t.Fatalf("request state = %s, want reconcile_pending", got)
	}
}
