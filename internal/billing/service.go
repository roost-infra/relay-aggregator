package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// Defaults applied by NewService when the corresponding dependency is unset.
// The values are policy placeholders, not tuned production settings.
const (
	// DefaultReservationTTL is the reservation lifetime used when ServiceDeps
	// does not provide one.
	DefaultReservationTTL = 15 * time.Minute
	// DefaultOutboxRetryBase is the first outbox retry delay.
	DefaultOutboxRetryBase = 1 * time.Second
	// DefaultOutboxRetryMax caps the exponential outbox retry delay.
	DefaultOutboxRetryMax = 60 * time.Second
	// DefaultOutboxBatch is the ProcessOutbox batch size when limit <= 0.
	DefaultOutboxBatch = 50
)

// Service-side sentinel errors. Platform failures are returned as
// *PlatformError and can be inspected with IsKind.
var (
	// ErrInvalidPlan is returned when the caller passes an incomplete plan.
	ErrInvalidPlan = errors.New("billing: invalid plan")
	// ErrAttemptAlreadySent is returned by Release when at least one recorded
	// attempt may have reached the upstream. Release must never run then: the
	// request has to be settled or reconciled instead.
	ErrAttemptAlreadySent = errors.New("billing: an upstream attempt may have been sent")
	// ErrMissingDependency is returned by NewService on nil required deps.
	ErrMissingDependency = errors.New("billing: missing dependency")
)

// ServiceDeps is the dependency set of the billing service.
//
// Store, Platform are required. Clock, Logger and Metrics are optional: zero
// values fall back to the real clock and no-op observability so a partially
// wired simulate mode still runs.
type ServiceDeps struct {
	Store    usage.Store
	Platform PlatformClient
	Clock    clock.Clock
	Logger   observability.Logger
	Metrics  observability.Metrics

	// ReservationTTL is sent to the platform with every reserve call and used
	// as the local reservation expiry when the platform omits expires_at.
	ReservationTTL time.Duration
	// OutboxRetryBase and OutboxRetryMax configure the exponential backoff of
	// platform retries. Suggested source: routing.backoff_initial and
	// routing.backoff_max.
	OutboxRetryBase time.Duration
	OutboxRetryMax  time.Duration
}

// NewService returns the billing service. It performs no I/O and starts no
// goroutine: the caller owns the outbox worker loop and the process lifecycle.
func NewService(deps ServiceDeps) (Service, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("%w: usage.Store is required", ErrMissingDependency)
	}
	if deps.Platform == nil {
		return nil, fmt.Errorf("%w: PlatformClient is required", ErrMissingDependency)
	}
	s := &service{
		store:    deps.Store,
		platform: deps.Platform,
		clock:    deps.Clock,
		logger:   deps.Logger,
		metrics:  deps.Metrics,

		reservationTTL: deps.ReservationTTL,
		retryBase:      deps.OutboxRetryBase,
		retryMax:       deps.OutboxRetryMax,
	}
	if s.clock == nil {
		s.clock = clock.Real{}
	}
	if s.logger == nil {
		s.logger = nopLogger{}
	}
	if s.metrics == nil {
		s.metrics = nopMetrics{}
	}
	if s.reservationTTL <= 0 {
		s.reservationTTL = DefaultReservationTTL
	}
	if s.retryBase <= 0 {
		s.retryBase = DefaultOutboxRetryBase
	}
	if s.retryMax <= 0 {
		s.retryMax = DefaultOutboxRetryMax
	}
	if s.retryMax < s.retryBase {
		s.retryMax = s.retryBase
	}
	return s, nil
}

type service struct {
	store    usage.Store
	platform PlatformClient
	clock    clock.Clock
	logger   observability.Logger
	metrics  observability.Metrics

	reservationTTL time.Duration
	retryBase      time.Duration
	retryMax       time.Duration
}

var _ Service = (*service)(nil)

// Authorize maps a platform key introspect result. It is a pure read: nothing
// is written locally and the platform remains the source of truth for balance.
func (s *service) Authorize(ctx context.Context, apiKey string) (AuthResult, error) {
	result, err := s.platform.Introspect(ctx, apiKey)
	if err != nil {
		return AuthResult{}, err
	}
	if strings.TrimSpace(result.SubjectRef) == "" {
		return AuthResult{}, invalidPlatformResult("introspect returned an empty subject_ref")
	}
	return result, nil
}

// Reserve performs the platform reservation before any routing decision.
//
// The gateway transitions the request to reserve_pending before calling. On
// success this method records the reservation on the request and moves it to
// reserved. On failure it deliberately writes no local state: the gateway maps
// the typed error to reserve_rejected or reserve_unknown. An unknown platform
// result is resolved by an operation query with the same idempotency key; when
// the query cannot confirm the reservation this method returns
// ErrReservationUnknown and the request must not be routed.
func (s *service) Reserve(ctx context.Context, plan ReservePlan) (Reservation, error) {
	if err := validateReservePlan(plan); err != nil {
		return Reservation{}, err
	}
	request, ok, err := s.store.GetRequest(ctx, plan.RequestID)
	if err != nil {
		return Reservation{}, fmt.Errorf("billing: load request: %w", err)
	}
	if !ok {
		return Reservation{}, fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
	}
	if request.State == usage.RequestReserved {
		return reservationFromRequest(request, plan), nil
	}

	reservation, err := s.reserveOnPlatform(ctx, plan, request)
	if err != nil {
		return Reservation{}, err
	}
	if err := s.recordReservation(ctx, plan, reservation); err != nil {
		return Reservation{}, err
	}
	return reservation, nil
}

func (s *service) reserveOnPlatform(ctx context.Context, plan ReservePlan, request usage.Request) (Reservation, error) {
	key := IdempotencyKeyReserve(plan.RequestID)

	// A previous result was unknown: the operation query comes first, no second
	// reserve call is issued before the query resolves.
	if request.State == usage.RequestReserveUnknown {
		operation, err := s.platform.GetOperation(ctx, key)
		if err != nil {
			return Reservation{}, reservationUnknownError(err)
		}
		reservation, err := reservationFromOperation(plan, operation)
		if err != nil {
			return Reservation{}, err
		}
		return normalizeReservation(reservation, plan, s.clock.Now(), s.reservationTTL)
	}

	reservation, err := s.platform.Reserve(ctx, ReserveRequest{
		RequestID:      plan.RequestID,
		IdempotencyKey: key,
		SubjectRef:     plan.SubjectRef,
		AmountMinor:    plan.AmountMinor,
		Currency:       plan.Currency,
		TTL:            s.reservationTTL,
		Reason:         plan.Reason,
	})
	if err == nil {
		return normalizeReservation(reservation, plan, s.clock.Now(), s.reservationTTL)
	}

	perr, ok := asPlatformError(err)
	if !ok || perr.Kind != PlatformKindUnknown {
		return Reservation{}, err
	}

	operation, queryErr := s.platform.GetOperation(ctx, key)
	if queryErr != nil {
		return Reservation{}, reservationUnknownError(queryErr)
	}
	reservation, queryErr = reservationFromOperation(plan, operation)
	if queryErr != nil {
		return Reservation{}, queryErr
	}
	return normalizeReservation(reservation, plan, s.clock.Now(), s.reservationTTL)
}

func (s *service) recordReservation(ctx context.Context, plan ReservePlan, reservation Reservation) error {
	now := s.clock.Now()
	// The gateway is expected to transition received -> reserve_pending before
	// calling Reserve. Tolerate a caller that skipped it so a successful
	// platform hold is never lost; the documented intermediate state is still
	// written first.
	request, ok, err := s.store.GetRequest(ctx, plan.RequestID)
	if err != nil {
		return fmt.Errorf("billing: load request: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
	}
	if request.State == usage.RequestReceived {
		if _, err := s.store.UpdateRequest(ctx, plan.RequestID, func(r *usage.Request) error {
			if r.State == usage.RequestReceived && usage.CanTransition(r.State, usage.RequestReservePending) {
				r.State = usage.RequestReservePending
			}
			return nil
		}); err != nil {
			return fmt.Errorf("billing: enter reserve_pending: %w", err)
		}
	}
	_, err = s.store.UpdateRequest(ctx, plan.RequestID, func(r *usage.Request) error {
		if r.State == usage.RequestReserved {
			return nil
		}
		if !usage.CanTransition(r.State, usage.RequestReserved) {
			return fmt.Errorf("%w: %s -> reserved", usage.ErrInvalidTransition, r.State)
		}
		amount := reservation.AmountMinor
		expires := reservation.ExpiresAt
		reservedAt := now
		r.State = usage.RequestReserved
		r.ReservationID = reservation.ReservationID
		r.ReservedAmountMinor = &amount
		r.ReservedAt = &reservedAt
		r.ReservationExpiresAt = &expires
		if reservation.Currency != "" {
			r.Currency = reservation.Currency
		}
		r.ErrorCode = ""
		return nil
	})
	if err != nil {
		return fmt.Errorf("billing: record reservation: %w", err)
	}
	return nil
}

// Settle commits the local settlement state machine for one completed
// request.
//
// UsageKnown=true computes the upstream cost and the downstream charge with
// internal/pricing and atomically writes request state settle_pending, the
// Settlement row and the settle outbox row. Settle then returns; only the
// outbox worker talks to the platform, so a crash between commit and platform
// ack is recoverable with the same idempotency key.
//
// UsageKnown=false must never write an amount (in particular never zero). It
// commits reconcile_pending plus a reconciliation item of kind unknown_cost.
func (s *service) Settle(ctx context.Context, plan SettlePlan) (SettleOutcome, error) {
	plan, request, err := s.prepareSettle(ctx, plan)
	if err != nil {
		return SettleOutcome{}, err
	}

	// Idempotent replay: a settlement was already decided for this request.
	switch request.State {
	case usage.RequestSettled, usage.RequestSettlePending, usage.RequestSettleUnknown:
		return existingSettleOutcome(request), nil
	}

	if !plan.UsageKnown {
		if request.State == usage.RequestReconcilePending {
			return SettleOutcome{Status: usage.ChargePendingReconciliation}, nil
		}
		return s.commitUnknownCost(ctx, plan, request)
	}
	return s.commitSettlement(ctx, plan, request)
}

func (s *service) prepareSettle(ctx context.Context, plan SettlePlan) (SettlePlan, usage.Request, error) {
	if plan.RequestID == "" {
		return plan, usage.Request{}, fmt.Errorf("%w: request_id is required", ErrInvalidPlan)
	}
	request, ok, err := s.store.GetRequest(ctx, plan.RequestID)
	if err != nil {
		return plan, usage.Request{}, fmt.Errorf("billing: load request: %w", err)
	}
	if !ok {
		return plan, usage.Request{}, fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
	}
	if plan.SubjectRef == "" {
		plan.SubjectRef = request.SubjectRef
	}
	if plan.Currency == "" {
		plan.Currency = request.Currency
	}
	if plan.ReservationID == "" {
		plan.ReservationID = request.ReservationID
	}
	return plan, request, nil
}

func existingSettleOutcome(request usage.Request) SettleOutcome {
	out := SettleOutcome{Status: request.ChargeStatus, Enqueued: false}
	if out.Status == "" {
		out.Status = usage.ChargePending
	}
	if request.DownstreamRevenueMinor != nil {
		out.AmountMinor = *request.DownstreamRevenueMinor
	}
	return out
}

func (s *service) commitUnknownCost(ctx context.Context, plan SettlePlan, request usage.Request) (SettleOutcome, error) {
	if !usage.CanTransition(request.State, usage.RequestReconcilePending) {
		return SettleOutcome{}, fmt.Errorf("%w: %s -> reconcile_pending", usage.ErrInvalidTransition, request.State)
	}
	now := s.clock.Now()
	item := usage.ReconciliationItem{
		RequestID: plan.RequestID,
		Kind:      usage.ReconcileUnknownCost,
		Detail:    "usage or upstream cost unknown; amount left empty until reconciliation",
		CreatedAt: now,
	}
	err := s.store.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(plan.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
		}
		if current.State == usage.RequestReconcilePending {
			// A concurrent Settle already recorded the unknown cost.
			return nil
		}
		if !usage.CanTransition(current.State, usage.RequestReconcilePending) {
			return fmt.Errorf("%w: %s -> reconcile_pending", usage.ErrInvalidTransition, current.State)
		}
		current.State = usage.RequestReconcilePending
		current.UpdatedAt = now
		// The amount columns stay nil: an unknown cost is never written as 0.
		current.ChargeStatus = usage.ChargePendingReconciliation
		current.UpstreamCostMinor = nil
		current.MarginStatus = usage.MarginIncomplete
		if err := tx.PutRequest(current); err != nil {
			return err
		}
		return tx.PutReconciliation(item)
	})
	if err != nil {
		return SettleOutcome{}, fmt.Errorf("billing: commit reconcile_pending: %w", err)
	}
	return SettleOutcome{Status: usage.ChargePendingReconciliation, Enqueued: false}, nil
}

func (s *service) commitSettlement(ctx context.Context, plan SettlePlan, request usage.Request) (SettleOutcome, error) {
	if !usage.CanTransition(request.State, usage.RequestSettlePending) {
		return SettleOutcome{}, fmt.Errorf("%w: %s -> settle_pending", usage.ErrInvalidTransition, request.State)
	}
	upstreamCost, charge, err := computeAmounts(plan)
	if err != nil {
		return SettleOutcome{}, err
	}

	now := s.clock.Now()
	settlementID := id.NewSettlementID()
	key := IdempotencyKeySettle(plan.RequestID)
	settlement := usage.Settlement{
		SettlementID:   settlementID,
		RequestID:      plan.RequestID,
		ReservationID:  plan.ReservationID,
		IdempotencyKey: key,
		AmountMinor:    charge,
		Currency:       plan.Currency,
		Status:         usage.ChargePending,
		CreatedAt:      now,
	}
	outbox := usage.OutboxItem{
		IdempotencyKey: key,
		RequestID:      plan.RequestID,
		Op:             usage.OutboxOpSettle,
		ReservationID:  plan.ReservationID,
		SettlementID:   settlementID,
		AmountMinor:    &charge,
		Currency:       plan.Currency,
		State:          usage.OutboxStatePending,
		CreatedAt:      now,
		NextAttemptAt:  now,
	}

	var alreadyCommitted bool
	err = s.store.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(plan.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
		}
		switch current.State {
		case usage.RequestSettlePending, usage.RequestSettleUnknown:
			// A concurrent Settle already committed the settlement and outbox
			// row; the settlement unique constraint would otherwise reject a
			// second row for the same request.
			alreadyCommitted = true
			return nil
		}
		if !usage.CanTransition(current.State, usage.RequestSettlePending) {
			return fmt.Errorf("%w: %s -> settle_pending", usage.ErrInvalidTransition, current.State)
		}
		current.State = usage.RequestSettlePending
		revenue := charge
		cost := upstreamCost
		current.DownstreamRevenueMinor = &revenue
		current.UpstreamCostMinor = &cost
		current.MarginStatus = usage.MarginComplete
		current.ChargeStatus = usage.ChargePending
		if plan.Currency != "" {
			current.Currency = plan.Currency
		}
		if current.ReservationID == "" {
			current.ReservationID = plan.ReservationID
		}
		current.ErrorCode = ""
		current.UpdatedAt = now
		if err := tx.PutRequest(current); err != nil {
			return err
		}
		if err := tx.PutSettlement(settlement); err != nil {
			return err
		}
		return tx.PutOutbox(outbox)
	})
	if err != nil {
		return SettleOutcome{}, fmt.Errorf("billing: commit settlement: %w", err)
	}
	if alreadyCommitted {
		return SettleOutcome{AmountMinor: charge, Status: usage.ChargePending, Enqueued: false}, nil
	}
	return SettleOutcome{
		SettlementID: settlementID,
		AmountMinor:  charge,
		Status:       usage.ChargePending,
		Enqueued:     true,
	}, nil
}

func computeAmounts(plan SettlePlan) (upstreamCost, charge int64, err error) {
	if plan.UpstreamCostMinor != nil {
		upstreamCost = *plan.UpstreamCostMinor
	} else {
		costs, costErr := pricing.UpstreamCost(plan.Usage, plan.Price)
		if costErr != nil {
			return 0, 0, fmt.Errorf("billing: compute upstream cost: %w", costErr)
		}
		total, totalErr := costs.Total()
		if totalErr != nil {
			return 0, 0, fmt.Errorf("billing: sum upstream cost: %w", totalErr)
		}
		upstreamCost = total
	}
	charge, err = pricing.Charge(plan.Usage, plan.Price, plan.Mode)
	if err != nil {
		return 0, 0, fmt.Errorf("billing: compute downstream charge: %w", err)
	}
	return upstreamCost, charge, nil
}

// Release enqueues a reservation release. It is allowed only when no attempt
// may have reached the upstream: every recorded attempt must be
// pre_connect_failed, and an attempt-free request may have been reserved but
// never routed. A request with a sent attempt is refused with
// ErrAttemptAlreadySent rather than silently released.
func (s *service) Release(ctx context.Context, plan ReleasePlan) error {
	if plan.RequestID == "" {
		return fmt.Errorf("%w: request_id is required", ErrInvalidPlan)
	}
	request, ok, err := s.store.GetRequest(ctx, plan.RequestID)
	if err != nil {
		return fmt.Errorf("billing: load request: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
	}
	switch request.State {
	case usage.RequestReleased, usage.RequestReleasePending, usage.RequestReleaseUnknown:
		return nil
	case usage.RequestReserved, usage.RequestAttemptInProgress:
		// allowed starting points
	default:
		return fmt.Errorf("%w: %s -> release_pending", usage.ErrInvalidTransition, request.State)
	}

	attempts, err := s.store.ListAttempts(ctx, plan.RequestID)
	if err != nil {
		return fmt.Errorf("billing: list attempts: %w", err)
	}
	for _, attempt := range attempts {
		if attempt.Phase != usage.PhasePreConnectFailed {
			return fmt.Errorf("%w: attempt %s phase %s", ErrAttemptAlreadySent, attempt.AttemptID, attempt.Phase)
		}
	}

	if plan.ReservationID == "" {
		plan.ReservationID = request.ReservationID
	}
	now := s.clock.Now()
	key := IdempotencyKeyRelease(plan.RequestID)
	currency := request.Currency
	outbox := usage.OutboxItem{
		IdempotencyKey: key,
		RequestID:      plan.RequestID,
		Op:             usage.OutboxOpRelease,
		ReservationID:  plan.ReservationID,
		Currency:       currency,
		State:          usage.OutboxStatePending,
		CreatedAt:      now,
		NextAttemptAt:  now,
	}

	err = s.store.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(plan.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: request %s", usage.ErrNotFound, plan.RequestID)
		}
		switch current.State {
		case usage.RequestReleased, usage.RequestReleasePending, usage.RequestReleaseUnknown:
			return nil
		}
		if !usage.CanTransition(current.State, usage.RequestReleasePending) {
			return fmt.Errorf("%w: %s -> release_pending", usage.ErrInvalidTransition, current.State)
		}
		current.State = usage.RequestReleasePending
		current.ChargeStatus = usage.ChargePending
		// No request bytes were sent: the downstream revenue is a known zero.
		zero := int64(0)
		current.DownstreamRevenueMinor = &zero
		current.ErrorCode = "not_sent"
		current.UpdatedAt = now
		if err := tx.PutRequest(current); err != nil {
			return err
		}
		return tx.PutOutbox(outbox)
	})
	if err != nil {
		return fmt.Errorf("billing: commit release_pending: %w", err)
	}
	return nil
}

// Reconcile appends a reconciliation item and, when the state machine allows
// it, moves the request to reconcile_pending. A confirmed amount is never
// changed in place.
func (s *service) Reconcile(ctx context.Context, item usage.ReconciliationItem) error {
	if item.RequestID == "" {
		return fmt.Errorf("%w: request_id is required", ErrInvalidPlan)
	}
	now := s.clock.Now()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	}
	err := s.store.Commit(ctx, func(tx usage.Tx) error {
		request, ok, err := tx.GetRequest(item.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: request %s", usage.ErrNotFound, item.RequestID)
		}
		if request.State != usage.RequestReconcilePending && usage.CanTransition(request.State, usage.RequestReconcilePending) {
			request.State = usage.RequestReconcilePending
			request.ChargeStatus = usage.ChargePendingReconciliation
			request.MarginStatus = usage.MarginIncomplete
			request.UpdatedAt = now
			if err := tx.PutRequest(request); err != nil {
				return err
			}
		}
		return tx.PutReconciliation(item)
	})
	if err != nil {
		return fmt.Errorf("billing: append reconciliation: %w", err)
	}
	return nil
}

// PendingCounts returns the outbox and reconciliation backlog gauges.
func (s *service) PendingCounts(ctx context.Context) (usage.Counts, error) {
	counts, err := s.store.Counts(ctx)
	if err != nil {
		return usage.Counts{}, fmt.Errorf("billing: read counts: %w", err)
	}
	s.metrics.OutboxPending(counts.OutboxPending)
	s.metrics.ReconciliationPending(counts.ReconciliationPending)
	return counts, nil
}

// --- helpers -------------------------------------------------------------

func validateReservePlan(plan ReservePlan) error {
	if plan.RequestID == "" {
		return fmt.Errorf("%w: request_id is required", ErrInvalidPlan)
	}
	if plan.SubjectRef == "" {
		return fmt.Errorf("%w: subject_ref is required", ErrInvalidPlan)
	}
	if plan.Currency == "" {
		return fmt.Errorf("%w: currency is required", ErrInvalidPlan)
	}
	if plan.AmountMinor < 0 {
		return fmt.Errorf("%w: amount_minor must be non-negative, got %d", ErrInvalidPlan, plan.AmountMinor)
	}
	return nil
}

func normalizeReservation(reservation Reservation, plan ReservePlan, now time.Time, ttl time.Duration) (Reservation, error) {
	if reservation.ReservationID == "" {
		// A 2xx without a reservation id is not a confirmation: the result is
		// unknown and the caller must query by idempotency key.
		return Reservation{}, invalidPlatformResult("reserve returned an empty reservation_id")
	}
	if reservation.AmountMinor < 0 {
		return Reservation{}, invalidPlatformResult("reserve returned a negative amount_minor")
	}
	if reservation.Currency == "" {
		reservation.Currency = plan.Currency
	}
	if reservation.ExpiresAt.IsZero() {
		reservation.ExpiresAt = now.Add(ttl)
	}
	return reservation, nil
}

func reservationFromOperation(plan ReservePlan, operation OperationResult) (Reservation, error) {
	if !operation.Found {
		return Reservation{}, ErrReservationUnknown
	}
	if operation.ReservationID != "" {
		amount := operation.AmountMinor
		if amount == 0 {
			amount = plan.AmountMinor
		}
		return Reservation{ReservationID: operation.ReservationID, AmountMinor: amount, Currency: plan.Currency}, nil
	}
	switch strings.ToLower(operation.Status) {
	case "rejected", "failed", "declined", "insufficient_balance":
		return Reservation{}, &PlatformError{
			Kind:    PlatformKindRejected,
			Code:    operation.ErrorCode,
			Message: "reserve operation status " + operation.Status,
		}
	case "expired":
		return Reservation{}, &PlatformError{
			Kind:    PlatformKindExpired,
			Code:    operation.ErrorCode,
			Message: "reserve operation status " + operation.Status,
		}
	}
	return Reservation{}, ErrReservationUnknown
}

func reservationFromRequest(request usage.Request, plan ReservePlan) Reservation {
	amount := plan.AmountMinor
	if request.ReservedAmountMinor != nil {
		amount = *request.ReservedAmountMinor
	}
	currency := request.Currency
	if currency == "" {
		currency = plan.Currency
	}
	var expires time.Time
	if request.ReservationExpiresAt != nil {
		expires = *request.ReservationExpiresAt
	}
	return Reservation{
		ReservationID: request.ReservationID,
		AmountMinor:   amount,
		Currency:      currency,
		ExpiresAt:     expires,
	}
}

func reservationUnknownError(cause error) error {
	if cause == nil {
		return ErrReservationUnknown
	}
	return fmt.Errorf("%w: %w", ErrReservationUnknown, cause)
}

func invalidPlatformResult(message string) error {
	return &PlatformError{
		Kind:      PlatformKindUnknown,
		Retryable: true,
		Message:   "invalid platform response: " + message,
	}
}

func asPlatformError(err error) (*PlatformError, bool) {
	var perr *PlatformError
	if errors.As(err, &perr) {
		return perr, true
	}
	return nil, false
}

// --- no-op observability -------------------------------------------------

// nopLogger and nopMetrics keep the service usable when the composition root
// has not wired the observability package yet.
type nopLogger struct{}

func (nopLogger) Log(context.Context, observability.Level, string, observability.Fields) {}

type nopMetrics struct{}

func (nopMetrics) RouteDecision(string, string)    {}
func (nopMetrics) UpstreamRequest(string, string)  {}
func (nopMetrics) UpstreamLatency(string, float64) {}
func (nopMetrics) OutboxPending(int64)             {}
func (nopMetrics) ReconciliationPending(int64)     {}
func (nopMetrics) PlatformCall(string, string)     {}
