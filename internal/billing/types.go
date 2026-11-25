// Package billing adapts the existing Kamer platform and maintains the local
// settlement state machine and outbox.
//
// Every platform operation is idempotent by an explicit key:
// reserve:{request_id}, settle:{request_id}, release:{request_id},
// adjust:{request_id}:{seq}. The package never keeps a second balance ledger;
// the platform is the truth. Unknown-cost attempts are recorded without an
// amount, never as zero.
package billing

import (
	"context"
	"errors"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// PlatformErrorKind classifies a platform call failure.
type PlatformErrorKind string

const (
	PlatformKindRejected     PlatformErrorKind = "rejected"
	PlatformKindUnavailable  PlatformErrorKind = "unavailable"
	PlatformKindUnknown      PlatformErrorKind = "unknown_result"
	PlatformKindUnauthorized PlatformErrorKind = "unauthorized"
	PlatformKindConflict     PlatformErrorKind = "conflict"
	PlatformKindExpired      PlatformErrorKind = "expired"
)

// PlatformError is the typed platform adapter error.
type PlatformError struct {
	Kind       PlatformErrorKind
	Code       string
	HTTPStatus int
	Retryable  bool
	Message    string
}

// Error implements error.
func (e *PlatformError) Error() string {
	return "billing: platform error: " + string(e.Kind) + ": " + e.Message
}

// IsKind reports whether err is a PlatformError of the given kind.
func IsKind(err error, kind PlatformErrorKind) bool {
	var platformErr *PlatformError
	if !errors.As(err, &platformErr) {
		return false
	}
	return platformErr.Kind == kind
}

// AuthResult is the proposed platform introspect result.
type AuthResult struct {
	SubjectRef string
	// UserID is the console user bound to the presented API key when the
	// platform returns one. It is empty for a legacy token issued before user
	// binding: callers must fall back to subject_ref (org) scoping rather than
	// rejecting the request.
	UserID       string
	BalanceMinor int64
	Currency     string
	AsOf         time.Time
}

// ReserveRequest is a proposed platform reservation.
type ReserveRequest struct {
	RequestID      string
	IdempotencyKey string
	SubjectRef     string
	AmountMinor    int64
	Currency       string
	TTL            time.Duration
	Reason         string
	// PriceVersion is the price book version the relay was generated from
	// (billing V2 contract §4). Empty lets the console pin its current version.
	PriceVersion string
}

// Reservation is a proposed platform reservation result.
type Reservation struct {
	ReservationID string
	AmountMinor   int64
	Currency      string
	ExpiresAt     time.Time
	// PriceVersion and SettingsVersion are the versions the console wrote on
	// the lease. They are echoed on settle so the console rejects a mismatch
	// with 409 price_version_mismatch instead of silently repricing.
	PriceVersion    string
	SettingsVersion string
}

// ToolCharge is one billable successful tool call. It is the shared console
// contract shape: amount_minor is already included in the settle amount, never
// added twice. The alias keeps one definition across the local store and the
// platform adapter.
type ToolCharge = usage.ToolCharge

// UsageStats is the optional per-settlement usage object of the console settle
// contract. The alias keeps one definition across the local outbox and the
// platform adapter.
type UsageStats = usage.UsageStats

// SettleRequest is a proposed platform settlement.
type SettleRequest struct {
	RequestID      string
	SettlementID   string
	IdempotencyKey string
	ReservationID  string
	AmountMinor    int64
	Currency       string
	UsageStatus    string
	ToolCharges    []ToolCharge
	// Compression is the optional compression accounting object. Nil omits the
	// field from the platform JSON, preserving the pre-compression contract.
	Compression *CompressionAccounting
	// Usage is the optional per-settlement usage object. With the v2 payload it
	// is sent as the additive "usage_stats" field; without it, it keeps the
	// historical "usage" field so the legacy wire shape is unchanged.
	Usage *UsageStats
	// V2 is the additive settle v2 payload (model/upstream_id/started_at/
	// price_version/usage/basis). Nil keeps the legacy settle wire shape.
	V2 *usage.SettleV2
}

// ReleaseRequest is a proposed platform release.
type ReleaseRequest struct {
	RequestID      string
	IdempotencyKey string
	ReservationID  string
}

// OperationResult is the response of a platform operation or an operation
// query by idempotency key.
type OperationResult struct {
	Found         bool
	Operation     string
	Status        string
	ReservationID string
	AmountMinor   int64
	ErrorCode     string
}

// PlatformClient is the adapter boundary to the existing platform. The paths
// and payloads are proposals: no real platform endpoint exists yet.
type PlatformClient interface {
	Introspect(ctx context.Context, apiKey string) (AuthResult, error)
	Reserve(ctx context.Context, req ReserveRequest) (Reservation, error)
	Settle(ctx context.Context, req SettleRequest) (OperationResult, error)
	Release(ctx context.Context, req ReleaseRequest) (OperationResult, error)
	GetOperation(ctx context.Context, idempotencyKey string) (OperationResult, error)
}

// ReservePlan is the billing input for a reservation.
type ReservePlan struct {
	RequestID   string
	SubjectRef  string
	AmountMinor int64
	Currency    string
	Reason      string
	// PriceVersion is the price book version the relay configuration was
	// generated from (billing.price_version). Empty lets the console pin its
	// current version on the lease.
	PriceVersion string
}

// SettlePlan is the billing input for a settlement. Amounts are computed by
// billing from the attempt usage and the model pricing; the gateway does not
// send a precomputed price.
type SettlePlan struct {
	RequestID         string
	SubjectRef        string
	ReservationID     string
	Currency          string
	UsageKnown        bool
	Usage             pricing.Usage
	Price             pricing.Price
	Mode              pricing.Mode
	UpstreamCostMinor *int64
	// Model and UpstreamID identify the priced facts sent to the console settle
	// v2 endpoint. They are attribution fields only.
	Model          string
	UpstreamID     string
	ProviderID     string
	ProviderPlanID string
	// PriceVersion is the lease price version recorded by reserve; empty means
	// the request never recorded one and the field is omitted.
	PriceVersion string
	// RateCard, when set, is the authoritative pricing policy for this
	// settlement: billing selects the effective Price from Usage.Input and
	// RequestStartedAt (long-context tier first, then the peak-window
	// multiplier). Price remains a compatibility fallback for callers that do
	// not have a rate card.
	RateCard *pricing.RateCard
	// CostPrice and CostRateCard describe the upstream's CNY cost price. The
	// client is charged RateCard/Price (retail); upstream_cost_minor is computed
	// from the cost card. A zero CostPrice means "cost defaults to retail".
	CostPrice    pricing.Price
	CostRateCard *pricing.RateCard
	// CacheLossMinor is the measured cache-invalidation premium of the
	// compression fold (contract basis.cache_loss_minor). It is subtracted from
	// the net gain and never from the charge.
	CacheLossMinor int64
	// RequestStartedAt is the instant the downstream request started. Peak
	// windows are evaluated at this instant, not at settle time, so a request
	// that started inside a peak window stays peak even when it settles after
	// the window closed. A zero value falls back to the request's CreatedAt.
	RequestStartedAt time.Time

	// BillableUsage and UpstreamUsage are the additive dual-accounting views.
	// Usage above remains the compatibility field and is what billing charges:
	// callers set it to BillableUsage for billing_mode=original and to
	// UpstreamUsage for billing_mode=compressed. A nil value means the caller
	// did not use dual accounting; the legacy fields then fully describe the
	// settlement.
	BillableUsage *pricing.Usage
	UpstreamUsage *pricing.Usage
	// Compression carries the compression accounting attached to the settle
	// request. It is persisted on the outbox row so a retry replays it, and it
	// is sent to the console as the optional "compression" object. Nil keeps
	// the Phase 1 settle shape.
	Compression *CompressionAccounting
	// TokenizerSource, TokenizerConfidence and TokenizerFactor describe how the
	// billable input estimate was produced. They are log/reconciliation fields
	// only and are never serialised to the platform.
	TokenizerSource     string
	TokenizerConfidence string
	TokenizerFactor     float64
	// BillingFallback is the reason code recorded when the tokenizer could not
	// vouch for its estimate and Usage was forced to the compressed upstream
	// view. Empty means the requested billing mode was charged as-is.
	BillingFallback string
	// CompressionChargeMinor is the known cost of compression summary calls
	// (preflight or tool-driven). Billing V2 treats it as an upstream cost: it
	// is reported as basis.summary_cost_minor, lowers the net gain and margin,
	// and is NOT added to the user's amount (contract §6 totals exclude it).
	CompressionChargeMinor int64
	// ToolCharges is the breakdown of successful tool calls whose amounts are
	// already included in the settlement amount. Failed or retried calls never
	// appear here.
	ToolCharges []ToolCharge
	// UsageStats is the optional per-settlement usage object sent to the
	// console. It is persisted on the outbox row so a retry replays it. Nil (or
	// an all-zero object) omits the field and keeps the pre-usage-stats settle
	// shape.
	UsageStats *UsageStats
	// SettleUsage is the token usage the console re-prices under settle v2
	// (contract usage.input/output/cache_read/cache_write). Nil derives it from
	// Usage and the dual-accounting views.
	SettleUsage *pricing.Usage
}

// CompressionAccounting is the content-free compression object of the shared
// console settle contract. The alias keeps one definition across the local
// outbox and the platform adapter.
type CompressionAccounting = usage.CompressionAccounting

// SettleOutcome is the local settlement result.
type SettleOutcome struct {
	SettlementID string
	AmountMinor  int64
	Status       usage.ChargeStatus
	Enqueued     bool
}

// ReleasePlan is the billing input for a release.
type ReleasePlan struct {
	RequestID     string
	SubjectRef    string
	ReservationID string
}

// Service is the billing business boundary used by the gateway.
//
// Implementations:
//   - Authorize maps the platform introspect result.
//   - Reserve performs reserve with idempotency and operation queries on
//     unknown results; it never routes before the reservation succeeds.
//   - Settle commits settle_pending + settlement + outbox atomically, or
//     reconcile_pending when the usage is unknown.
//   - Release commits release_pending + outbox atomically only when no attempt
//     has been sent.
//   - ProcessOutbox drains pending platform operations with the same
//     idempotency keys after a crash.
type Service interface {
	Authorize(ctx context.Context, apiKey string) (AuthResult, error)
	Reserve(ctx context.Context, plan ReservePlan) (Reservation, error)
	Settle(ctx context.Context, plan SettlePlan) (SettleOutcome, error)
	Release(ctx context.Context, plan ReleasePlan) error
	Reconcile(ctx context.Context, item usage.ReconciliationItem) error
	PendingCounts(ctx context.Context) (usage.Counts, error)
	ProcessOutbox(ctx context.Context, limit int) (int, error)
}

// Sentinel errors surfaced by the billing service.
var (
	ErrReservationUnknown = errors.New("billing: reservation result unknown")
	ErrSettlementConflict = errors.New("billing: settlement conflict")
	ErrOutboxDrained      = errors.New("billing: outbox empty")
)
