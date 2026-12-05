package billing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// Defaults applied by NewService when the corresponding dependency is unset.
// The values are policy placeholders, not tuned production settings.
const (
	// minBillableChargeMinor is the smallest amount a request that consumed
	// tokens can settle for. Per-component rounding can otherwise price a tiny
	// request at zero, making it free.
	minBillableChargeMinor int64 = 1
	// DefaultReservationTTL is the reservation lifetime used when ServiceDeps
	// does not provide one.
	DefaultReservationTTL = 15 * time.Minute
	// DefaultOutboxRetryBase is the first outbox retry delay.
	DefaultOutboxRetryBase = 1 * time.Second
	// DefaultOutboxRetryMax caps the exponential outbox retry delay.
	DefaultOutboxRetryMax = 60 * time.Second
	// DefaultOutboxBatch is the ProcessOutbox batch size when limit <= 0.
	DefaultOutboxBatch = 50
	// DefaultAuthCacheTTL bounds how long a key introspect result (subject and
	// a stale balance) may be reused. Reserve still checks the authoritative
	// balance, so the cache only removes a platform round trip; revocation
	// takes effect within this TTL.
	DefaultAuthCacheTTL = 30 * time.Second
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
		authCache:      make(map[string]authCacheEntry),
		authTTL:        DefaultAuthCacheTTL,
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

	authMu    sync.Mutex
	authCache map[string]authCacheEntry
	authTTL   time.Duration
}

type authCacheEntry struct {
	result  AuthResult
	expires time.Time
}

var _ Service = (*service)(nil)

// Authorize maps a platform key introspect result. It is a pure read: nothing
// is written locally and the platform remains the source of truth for balance.
func (s *service) Authorize(ctx context.Context, apiKey string) (AuthResult, error) {
	cacheKey := authCacheKey(apiKey)
	now := s.clock.Now()
	s.authMu.Lock()
	if entry, ok := s.authCache[cacheKey]; ok && now.Before(entry.expires) {
		s.authMu.Unlock()
		return entry.result, nil
	}
	s.authMu.Unlock()

	result, err := s.platform.Introspect(ctx, apiKey)
	if err != nil {
		return AuthResult{}, err
	}
	if result.SubjectRef != "" {
		s.authMu.Lock()
		s.authCache[cacheKey] = authCacheEntry{result: result, expires: now.Add(s.authTTL)}
		// Keep the cache bounded under key churn.
		if len(s.authCache) > 4096 {
			for k := range s.authCache {
				delete(s.authCache, k)
				if len(s.authCache) <= 2048 {
					break
				}
			}
		}
		s.authMu.Unlock()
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
		if !reservationExpired(request, s.clock.Now()) {
			return reservationFromRequest(request, plan), nil
		}
		// The local lease expired. The platform lease may have expired too (and
		// the console must not refuse a re-reservation of the same run_ref with
		// a unique-key conflict). Re-reserve under the next generation key: the
		// generation becomes part of the reserve idempotency key, so the new
		// lease is a fresh console run_ref and can never collide with the
		// expired one. The previous local reservation is replaced on success.
		return s.reserveGeneration(ctx, plan, request, request.ReservationGeneration+1)
	}

	// Any earlier local reservation (of any state) still bounds the generation:
	// a retry after an expired lease keeps counting up.
	generation := request.ReservationGeneration
	reservation, err := s.reserveOnPlatform(ctx, plan, request, generation)
	if err != nil {
		// Defensive fallback for consoles that still reject a re-reservation of
		// the same run_ref with a conflict (the historical 23505 -> conflict):
		// when the previous lease is expired, retry once under the next
		// generation key.
		if IsKind(err, PlatformKindConflict) && reservationExpired(request, s.clock.Now()) {
			return s.reserveGeneration(ctx, plan, request, generation+1)
		}
		return Reservation{}, err
	}
	if err := s.recordReservation(ctx, plan, reservation, generation); err != nil {
		return Reservation{}, err
	}
	return reservation, nil
}

// reservationExpired reports whether the request's recorded lease has expired.
// A request without a recorded expiry is never considered expired: an unknown
// expiry must not trigger an unbounded re-reservation loop.
func reservationExpired(request usage.Request, now time.Time) bool {
	if request.ReservationExpiresAt == nil {
		return false
	}
	return !now.Before(*request.ReservationExpiresAt)
}

// reserveGeneration performs a re-reservation under an explicit generation and
// records the new lease on the local request.
func (s *service) reserveGeneration(ctx context.Context, plan ReservePlan, request usage.Request, generation int) (Reservation, error) {
	reservation, err := s.reserveOnPlatform(ctx, plan, request, generation)
	if err != nil {
		return Reservation{}, err
	}
	if err := s.recordReservation(ctx, plan, reservation, generation); err != nil {
		return Reservation{}, err
	}
	return reservation, nil
}

func (s *service) reserveOnPlatform(ctx context.Context, plan ReservePlan, request usage.Request, generation int) (Reservation, error) {
	key := IdempotencyKeyReserveGeneration(plan.RequestID, generation)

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
		PriceVersion:   plan.PriceVersion,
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

func (s *service) recordReservation(ctx context.Context, plan ReservePlan, reservation Reservation, generation int) error {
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
		// A request already in "reserved" is a re-reservation after an expired
		// lease (a plain replay returns before this point): replace the local
		// lease facts and advance the generation. Any other state must be a
		// legal transition into reserved.
		if r.State != usage.RequestReserved && !usage.CanTransition(r.State, usage.RequestReserved) {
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
		r.ReservationGeneration = generation
		if reservation.Currency != "" {
			r.Currency = reservation.Currency
		}
		if reservation.PriceVersion != "" {
			r.PriceVersion = reservation.PriceVersion
		}
		if reservation.SettingsVersion != "" {
			r.SettingsVersion = reservation.SettingsVersion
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
	if plan.RequestStartedAt.IsZero() {
		// The gateway passes the original start instant explicitly. CreatedAt
		// is the durable fallback so a crash/retry path still evaluates peak
		// windows at request start rather than at settle time.
		plan.RequestStartedAt = request.CreatedAt
	}
	if plan.Model == "" {
		plan.Model = request.Model
	}
	if plan.PriceVersion == "" {
		plan.PriceVersion = request.PriceVersion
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
	upstreamCost, charge, price, err := computeAmounts(plan)
	if err != nil {
		return SettleOutcome{}, err
	}
	compression, err := compressionForSettle(plan, price)
	if err != nil {
		return SettleOutcome{}, err
	}
	usageStats, err := normalizeUsageStats(plan.UsageStats)
	if err != nil {
		return SettleOutcome{}, err
	}
	s.logSettlementPricing(ctx, plan)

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
		ToolCharges:    cloneToolCharges(plan.ToolCharges),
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
		ToolCharges:    cloneToolCharges(plan.ToolCharges),
		Compression:    compression,
		Usage:          usageStats,
		SettleV2:       settleV2Payload(plan, compression),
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

// logSettlementPricing records how the charge was derived. The tokenizer
// provenance and the billing-fallback reason are log/reconciliation fields: they
// are never sent to the console platform, whose request shape is unchanged.
func (s *service) logSettlementPricing(ctx context.Context, plan SettlePlan) {
	mode := ""
	if plan.Compression != nil {
		mode = plan.Compression.BillingMode
	}
	var toolAmount, providerCost int64
	for _, charge := range plan.ToolCharges {
		toolAmount += charge.AmountMinor
		providerCost += charge.ProviderCostMicro
	}
	s.logger.Log(ctx, observability.LevelInfo, "settlement priced", observability.Fields{
		RequestID:             plan.RequestID,
		Status:                "settled",
		BillingMode:           mode,
		TokenizerSource:       plan.TokenizerSource,
		TokenizerConfidence:   plan.TokenizerConfidence,
		TokenizerFactor:       plan.TokenizerFactor,
		BillingFallback:       plan.BillingFallback,
		ToolChargeAmountMinor: toolAmount,
		ToolProviderCostMicro: providerCost,
	})
}

// computeAmounts returns the upstream cost, the downstream charge and the
// effective price used for both. The price is returned so callers can price
// derived values (the compression user share) against exactly the same rate
// card tier and peak window as the charge.
func computeAmounts(plan SettlePlan) (upstreamCost, charge int64, price pricing.Price, err error) {
	price = plan.Price
	if plan.RateCard != nil {
		// Tier selection uses the input the console re-prices: the contract's
		// usage.input. For a compressed request that is the pre-compression
		// billable input (the console applies the basis itself), not the charged
		// input; picking the tier from the charged value could cross a tier
		// boundary and disagree with the console. Peak matching always uses the
		// original request start, never the settle instant.
		tierInput := plan.Usage.Input
		if plan.Compression != nil && plan.Compression.Applied && plan.BillableUsage != nil {
			tierInput = plan.BillableUsage.Input
		}
		selected, selectErr := plan.RateCard.PriceFor(tierInput, plan.RequestStartedAt)
		if selectErr != nil {
			return 0, 0, pricing.Price{}, fmt.Errorf("billing: select tier/peak price: %w", selectErr)
		}
		price = selected
	}
	if plan.UpstreamCostMinor != nil {
		upstreamCost = *plan.UpstreamCostMinor
	} else {
		// Dual accounting: the cost is always computed from the actual upstream
		// usage, never from the billable (possibly pre-compression) view. The
		// cost price is the CNY cost column (billing V2 §4), defaulting to the
		// retail price so a single-price configuration keeps the old margin.
		costUsage := plan.Usage
		if plan.UpstreamUsage != nil {
			costUsage = *plan.UpstreamUsage
		}
		costPrice := plan.CostPrice
		if plan.CostRateCard != nil {
			selected, selectErr := plan.CostRateCard.PriceFor(costUsage.Input, plan.RequestStartedAt)
			if selectErr != nil {
				return 0, 0, pricing.Price{}, fmt.Errorf("billing: select cost tier/peak price: %w", selectErr)
			}
			costPrice = selected
		}
		if plan.CostPrice == (pricing.Price{}) && plan.CostRateCard == nil {
			// Callers that do not know the cost price keep the retail price as
			// the cost (cost defaults to retail).
			costPrice = price
		}
		costs, costErr := pricing.UpstreamCost(costUsage, costPrice)
		if costErr != nil {
			return 0, 0, pricing.Price{}, fmt.Errorf("billing: compute upstream cost: %w", costErr)
		}
		total, totalErr := costs.Total()
		if totalErr != nil {
			return 0, 0, pricing.Price{}, fmt.Errorf("billing: sum upstream cost: %w", totalErr)
		}
		upstreamCost = total
	}
	charge, err = pricing.Charge(plan.Usage, price, plan.Mode)
	if err != nil {
		return 0, 0, pricing.Price{}, fmt.Errorf("billing: compute downstream charge: %w", err)
	}
	if plan.CompressionChargeMinor < 0 {
		return 0, 0, pricing.Price{}, fmt.Errorf("%w: compression_charge_minor must be non-negative, got %d", ErrInvalidPlan, plan.CompressionChargeMinor)
	}
	// Billing V2 contract §6 totals the per-component charge and tool charges
	// only: the compression summary cost is an upstream cost (it lowers the
	// counterfactual net gain and the margin) and is NOT added to the user
	// amount. It is still reported in basis.summary_cost_minor.
	toolTotal, err := toolChargesTotal(plan.ToolCharges)
	if err != nil {
		return 0, 0, pricing.Price{}, err
	}
	if total, ok := addMinor(charge, toolTotal); ok {
		charge = total
	} else {
		return 0, 0, pricing.Price{}, fmt.Errorf("billing: downstream charge overflow")
	}
	// A request that really consumed tokens must never settle to zero just
	// because every priced component rounded down to nothing (one token at a low
	// price, or a very cheap model). pricing.CreditsForMinor documents the same
	// intent for the credit conversion; without this floor the floor never
	// applied because nothing called it.
	if charge == 0 && usageHasTokens(plan.Usage) {
		charge = minBillableChargeMinor
	}
	return upstreamCost, charge, price, nil
}

// usageHasTokens reports whether the usage actually bills any token component.
func usageHasTokens(usage pricing.Usage) bool {
	return usage.Input > 0 || usage.Output > 0 || usage.CacheRead > 0 || usage.CacheWrite > 0
}

// normalizeUsageStats validates the optional per-settlement usage object and
// returns a defensive copy with the model trimmed. A nil object, or an
// all-zero default object, means "no usage was reported": the field is omitted
// so the settle wire shape stays backward compatible.
func normalizeUsageStats(stats *UsageStats) (*UsageStats, error) {
	if stats == nil {
		return nil, nil
	}
	normalized := *stats
	normalized.Model = strings.TrimSpace(stats.Model)
	normalized.SessionID = strings.TrimSpace(stats.SessionID)
	if usageStatsIsZero(&normalized) {
		return nil, nil
	}
	if normalized.Model == "" {
		return nil, fmt.Errorf("%w: usage.model is required", ErrInvalidPlan)
	}
	if utf8.RuneCountInString(normalized.Model) > usage.MaxUsageModelLength {
		return nil, fmt.Errorf("%w: usage.model must be at most %d characters, got %d", ErrInvalidPlan, usage.MaxUsageModelLength, utf8.RuneCountInString(normalized.Model))
	}
	if utf8.RuneCountInString(normalized.SessionID) > usage.MaxUsageSessionLength {
		return nil, fmt.Errorf("%w: usage.session_id must be at most %d characters, got %d", ErrInvalidPlan, usage.MaxUsageSessionLength, utf8.RuneCountInString(normalized.SessionID))
	}
	if normalized.Requests < 1 {
		return nil, fmt.Errorf("%w: usage.requests must be at least 1, got %d", ErrInvalidPlan, normalized.Requests)
	}
	for _, field := range []struct {
		name  string
		value int64
	}{
		{"input_tokens", normalized.InputTokens},
		{"output_tokens", normalized.OutputTokens},
		{"cache_read_tokens", normalized.CacheReadTokens},
		{"cache_write_tokens", normalized.CacheWriteTokens},
	} {
		if field.value < 0 {
			return nil, fmt.Errorf("%w: usage.%s must be non-negative, got %d", ErrInvalidPlan, field.name, field.value)
		}
	}
	if normalized.UpstreamCostMinor != nil {
		if *normalized.UpstreamCostMinor < 0 {
			return nil, fmt.Errorf("%w: usage.upstream_cost_minor must be non-negative, got %d", ErrInvalidPlan, *normalized.UpstreamCostMinor)
		}
		cost := *normalized.UpstreamCostMinor
		normalized.UpstreamCostMinor = &cost
	}
	return &normalized, nil
}

// usageStatsIsZero reports whether an object carries no information at all, so
// it can be omitted instead of serialised as a meaningless record.
func usageStatsIsZero(stats *UsageStats) bool {
	return stats.Model == "" &&
		stats.Requests == 0 &&
		stats.InputTokens == 0 &&
		stats.OutputTokens == 0 &&
		stats.CacheReadTokens == 0 &&
		stats.CacheWriteTokens == 0 &&
		stats.UpstreamCostMinor == nil
}

// compressionForSettle finalises the optional console compression object. It is
// derived from the plan's compression audit plus the effective input price, so
// the user-share value matches the same rate card tier/peak selection as the
// charge. It returns nil when compression was not applied, which keeps the
// settle request and outbox row byte-for-byte compatible with Phase 1.
func compressionForSettle(plan SettlePlan, price pricing.Price) (*CompressionAccounting, error) {
	if plan.Compression == nil || !plan.Compression.Applied {
		return nil, nil
	}
	accounting := *plan.Compression
	if accounting.OriginalInputTokens < 0 || accounting.CompressedInputTokens < 0 ||
		accounting.SavedTokens < 0 || accounting.UserShareTokens < 0 || accounting.SummaryCostMinor < 0 {
		return nil, fmt.Errorf("%w: compression token counts and summary cost must be non-negative", ErrInvalidPlan)
	}
	if accounting.OriginalInputTokens == 0 && plan.BillableUsage != nil {
		accounting.OriginalInputTokens = plan.BillableUsage.Input
	}
	if accounting.CompressedInputTokens == 0 && plan.UpstreamUsage != nil {
		accounting.CompressedInputTokens = plan.UpstreamUsage.Input
	}
	if accounting.SavedTokens == 0 && accounting.OriginalInputTokens > accounting.CompressedInputTokens {
		accounting.SavedTokens = accounting.OriginalInputTokens - accounting.CompressedInputTokens
	}
	shareMinor, err := pricing.ComponentCost(accounting.UserShareTokens, price.Input)
	if err != nil {
		return nil, fmt.Errorf("billing: price compression user share: %w", err)
	}
	accounting.UserShareMinor = shareMinor
	// The gateway passes the known preflight/summary cost through this field.
	// It is already part of amount_minor and is never added again here.
	accounting.SummaryCostMinor = plan.CompressionChargeMinor
	if plan.CacheLossMinor < 0 {
		return nil, fmt.Errorf("%w: cache_loss_minor must be non-negative, got %d", ErrInvalidPlan, plan.CacheLossMinor)
	}
	accounting.CacheLossMinor = plan.CacheLossMinor
	return &accounting, nil
}

// settleV2Payload builds the additive settle v2 contract object from the
// settled plan. It is nil only when the request carries no v2 facts at all; a
// normal settlement always has a model and a start instant, so callers get the
// token usage and (when compression applied) the basis object.
func settleV2Payload(plan SettlePlan, compression *CompressionAccounting) *usage.SettleV2 {
	settleUsage := plan.Usage
	if plan.SettleUsage != nil {
		settleUsage = *plan.SettleUsage
	}
	payload := &usage.SettleV2{
		Model:          plan.Model,
		UpstreamID:     plan.UpstreamID,
		ProviderID:     plan.ProviderID,
		ProviderPlanID: plan.ProviderPlanID,
		StartedAt:      plan.RequestStartedAt,
		PriceVersion:   plan.PriceVersion,
		Usage: usage.SettleUsage{
			Input:      settleUsage.Input,
			Output:     settleUsage.Output,
			CacheRead:  settleUsage.CacheRead,
			CacheWrite: settleUsage.CacheWrite,
		},
	}
	if plan.UpstreamUsage != nil {
		payload.UpstreamUsage = &usage.SettleUsage{
			Input:      plan.UpstreamUsage.Input,
			Output:     plan.UpstreamUsage.Output,
			CacheRead:  plan.UpstreamUsage.CacheRead,
			CacheWrite: plan.UpstreamUsage.CacheWrite,
		}
	}
	if compression != nil && compression.Applied {
		before := compression.OriginalInputTokens
		if plan.BillableUsage != nil {
			before = plan.BillableUsage.Input
		}
		after := compression.CompressedInputTokens
		if after <= 0 && plan.UpstreamUsage != nil {
			after = plan.UpstreamUsage.Input
		}
		// Contract section 3: usage is the pre-compression input the console re-prices
		// with basis; basis carries before/after/summary/cache loss.
		if before > 0 {
			payload.Usage.Input = before
		}
		mode := compression.BillingMode
		if mode == "" {
			mode = "original"
		}
		payload.Basis = &usage.CompressionBasis{
			Mode:              mode,
			BeforeInputTokens: before,
			AfterInputTokens:  after,
			SummaryCostMinor:  compression.SummaryCostMinor,
			CacheLossMinor:    compression.CacheLossMinor,
		}
	}
	return payload
}

// toolChargesTotal validates and sums the tool breakdown. Only a successful
// call is billable; amount_minor is already the per-line downstream charge, so
// it is summed as-is. The token charge and the tool total are added once each.
func toolChargesTotal(charges []ToolCharge) (int64, error) {
	var total int64
	for i, charge := range charges {
		if strings.TrimSpace(charge.Tool) == "" {
			return 0, fmt.Errorf("%w: tool_charges[%d].tool is required", ErrInvalidPlan, i)
		}
		if charge.Status != "succeeded" {
			return 0, fmt.Errorf("%w: tool_charges[%d].status = %q, only succeeded calls are billable", ErrInvalidPlan, i, charge.Status)
		}
		switch charge.Unit {
		case "call", "page", "second", "character":
		default:
			return 0, fmt.Errorf("%w: tool_charges[%d].unit = %q", ErrInvalidPlan, i, charge.Unit)
		}
		if charge.Quantity <= 0 {
			return 0, fmt.Errorf("%w: tool_charges[%d].quantity must be > 0, got %d", ErrInvalidPlan, i, charge.Quantity)
		}
		if charge.UnitPriceMicro < 0 || charge.AmountMinor < 0 || charge.ProviderCostMicro < 0 {
			return 0, fmt.Errorf("%w: tool_charges[%d] has a negative amount", ErrInvalidPlan, i)
		}
		sum, ok := addMinor(total, charge.AmountMinor)
		if !ok {
			return 0, fmt.Errorf("billing: tool charge total overflow")
		}
		total = sum
	}
	return total, nil
}

// addMinor adds two minor amounts, reporting false on int64 overflow.
func addMinor(total, amount int64) (int64, bool) {
	if amount > 0 && total > math.MaxInt64-amount {
		return 0, false
	}
	if amount < 0 && total < math.MinInt64-amount {
		return 0, false
	}
	return total + amount, true
}

// cloneToolCharges defensively copies a breakdown before persisting it.
func cloneToolCharges(charges []ToolCharge) []ToolCharge {
	if charges == nil {
		return nil
	}
	return append([]ToolCharge(nil), charges...)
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

// authCacheKey keeps raw API keys out of the cache map.
func authCacheKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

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
