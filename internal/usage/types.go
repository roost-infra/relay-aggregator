// Package usage defines the local request and attempt facts and the store that
// commits them. It never stores conversation content, user profiles or a
// balance: amounts here are settlement state, not the user's credit ledger.
//
// Request state transitions come from docs/billing-state-machine.md. The store
// accepts only transitions listed in CanTransition, and the outbox is written
// in the same store transaction as the state change it belongs to.
package usage

import (
	"context"
	"errors"
	"time"
)

// RequestState is the state of one downstream request.
type RequestState string

const (
	RequestReceived            RequestState = "received"
	RequestAuthRejected        RequestState = "auth_rejected"
	RequestPlatformUnavailable RequestState = "platform_unavailable"
	RequestBalanceRejected     RequestState = "balance_rejected"
	RequestReservePending      RequestState = "reserve_pending"
	RequestReserveUnknown      RequestState = "reserve_unknown"
	RequestReserveRejected     RequestState = "reserve_rejected"
	RequestReserved            RequestState = "reserved"
	RequestReleasePending      RequestState = "release_pending"
	RequestReleased            RequestState = "released"
	RequestReleaseUnknown      RequestState = "release_unknown"
	RequestAttemptInProgress   RequestState = "attempt_in_progress"
	RequestReconcilePending    RequestState = "reconcile_pending"
	RequestSettlePending       RequestState = "settle_pending"
	RequestSettled             RequestState = "settled"
	RequestSettleUnknown       RequestState = "settle_unknown"
)

// AttemptPhase is the furthest stage an upstream attempt reached.
type AttemptPhase string

const (
	PhasePreConnectFailed AttemptPhase = "pre_connect_failed"
	PhaseExecutionUnknown AttemptPhase = "execution_unknown"
	PhaseResponseStarted  AttemptPhase = "response_started"
	PhaseCompleted        AttemptPhase = "completed"
)

// CostStatus describes whether an attempt's cost is known.
type CostStatus string

const (
	CostKnown                 CostStatus = "known"
	CostNotApplicable         CostStatus = "not_applicable"
	CostUnknown               CostStatus = "unknown"
	CostPendingReconciliation CostStatus = "pending_reconciliation"
)

// ChargeStatus describes the downstream charge state.
type ChargeStatus string

const (
	ChargePending               ChargeStatus = "pending"
	ChargeSettled               ChargeStatus = "settled"
	ChargeReleased              ChargeStatus = "released"
	ChargeUnknown               ChargeStatus = "unknown"
	ChargePendingReconciliation ChargeStatus = "pending_reconciliation"
	ChargeNotCharged            ChargeStatus = "not_charged"
)

// MarginStatus describes whether the gross margin can be computed.
type MarginStatus string

const (
	MarginComplete   MarginStatus = "complete"
	MarginIncomplete MarginStatus = "incomplete"
)

// OutboxOp is the platform operation queued in the outbox.
type OutboxOp string

const (
	OutboxOpSettle  OutboxOp = "settle"
	OutboxOpRelease OutboxOp = "release"
)

// OutboxState is the state of one outbox row.
type OutboxState string

const (
	OutboxStatePending  OutboxState = "pending"
	OutboxStateAcked    OutboxState = "acked"
	OutboxStateTerminal OutboxState = "terminal_failed"
)

// Reconciliation kinds.
const (
	ReconcileUnknownCost        = "unknown_cost"
	ReconcileReservationExpired = "reservation_expired"
	ReconcileAmountConflict     = "amount_conflict"
	ReconcileLateSettlement     = "late_settlement"
	ReconcileProbeCost          = "probe_cost"
	// ReconcileAmountMismatch is the relay's local amount_minor disagreeing
	// with the console's recomputation (409 amount_mismatch). The settlement is
	// never retried with the same key: the row is parked for a human.
	ReconcileAmountMismatch = "amount_mismatch"
	// ReconcilePriceVersionMismatch is a settle whose price_version does not
	// match the lease (409 price_version_mismatch). Also never retried.
	ReconcilePriceVersionMismatch = "price_version_mismatch"
)

// Sentinel store errors.
var (
	ErrNotFound          = errors.New("usage: record not found")
	ErrAlreadyExists     = errors.New("usage: record already exists")
	ErrInvalidTransition = errors.New("usage: invalid request state transition")
	ErrConflict          = errors.New("usage: concurrent modification")
)

// Request is one downstream request's local state. It never contains prompt or
// completion content.
type Request struct {
	RequestID            string
	ClientIdempotencyKey string
	SubjectRef           string
	Model                string
	ConfigVersion        string
	State                RequestState

	Currency               string
	ReservationID          string
	ReservedAmountMinor    *int64
	ReservedAt             *time.Time
	ReservationExpiresAt   *time.Time
	DownstreamRevenueMinor *int64
	UpstreamCostMinor      *int64
	MarginStatus           MarginStatus
	ChargeStatus           ChargeStatus
	ErrorCode              string
	// PriceVersion and SettingsVersion are the console lease versions recorded
	// by reserve (billing V2 contract §4). Settle echoes PriceVersion so the
	// console can reject a mismatch with 409 instead of silently repricing.
	PriceVersion string
	// ReservationGeneration counts re-reservations after an expired lease. The
	// generation is part of the reserve idempotency key, so a re-reservation
	// never collides with the expired one.
	ReservationGeneration int
	SettingsVersion       string

	CreatedAt time.Time
	UpdatedAt time.Time
	Deadline  time.Time
}

// Attempt is one upstream attempt fact.
type Attempt struct {
	AttemptID        string
	RequestID        string
	UpstreamID       string
	Model            string
	Phase            AttemptPhase
	HTTPStatus       int
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// CachePrefixKey is the exact forwarded prompt-prefix hash used for
	// upstream cache affinity. It is a local audit field for now: the attempts
	// table has no column for it yet, so it survives in the in-memory store
	// and in process, but a Postgres restart does not replay it.
	CachePrefixKey    string
	UpstreamCostMinor *int64
	CostStatus        CostStatus
	ErrorClass        string
	ErrorCode         string
	LatencyMS         int64
	StartedAt         time.Time
	FinishedAt        time.Time
}

// ToolCharge is one billable successful tool call. Its JSON shape is the shared
// console settlement contract and is persisted with the settlement/outbox row
// so an outbox retry replays exactly the same breakdown.
type ToolCharge struct {
	Tool              string `json:"tool"`
	Unit              string `json:"unit"`
	Quantity          int64  `json:"quantity"`
	UnitPriceMicro    int64  `json:"unit_price_micro"`
	AmountMinor       int64  `json:"amount_minor"`
	ProviderCostMicro int64  `json:"provider_cost_micro"`
	Status            string `json:"status"`
}

// CompressionAccounting is the optional content-free compression object of the
// console settle contract. When Applied is false the settle request omits the
// object entirely, so requests without compression keep the Phase 1 wire shape.
//
// It is persisted with the outbox row so a retry replays the exact same
// accounting. The local-only audit fields (BillingMode, rounds, before/after
// sizes, tokenizer context) are intentionally not serialised.
type CompressionAccounting struct {
	Applied bool `json:"applied"`
	// OriginalInputTokens is the pre-compression input estimate that the
	// client's charge was based on.
	OriginalInputTokens int64 `json:"original_input_tokens"`
	// CompressedInputTokens is the actual upstream input meter.
	CompressedInputTokens int64 `json:"compressed_input_tokens"`
	SavedTokens           int64 `json:"saved_tokens"`
	UserShareTokens       int64 `json:"user_share_tokens"`
	// UserShareMinor is the priced value of UserShareTokens at the effective
	// input price (rate card tier/peak, or the flat price).
	UserShareMinor int64 `json:"user_share_minor"`
	// SummaryCostMinor is the pass-through cost of compression summary calls
	// (already included in amount_minor, never added twice).
	SummaryCostMinor int64 `json:"summary_cost_minor"`

	// CacheLossMinor is the measured invalidation premium of the fold in minor
	// units (billing V2 contract basis.cache_loss_minor). It is subtracted from
	// the compression net gain.
	CacheLossMinor int64 `json:"cache_loss_minor,omitempty"`
	// NetGainMinor is the counterfactual net gain attribution of this fold
	// (saved×cost − share×retail − summary − cache_loss). It is reporting only:
	// the revenue is already booked on the token charge, so it is never added to
	// the settlement amount again.
	NetGainMinor int64 `json:"net_gain_minor,omitempty"`

	// Local audit fields, excluded from the console JSON.
	BillingMode          string `json:"-"`
	Rounds               int    `json:"-"`
	BeforeTokens         int64  `json:"-"`
	AfterTokens          int64  `json:"-"`
	UpstreamOutputTokens int64  `json:"-"`
	CacheReadTokens      int64  `json:"-"`
}

// MaxUsageModelLength is the console contract limit on UsageStats.Model. The
// model name is trimmed before the length is checked.
const MaxUsageModelLength = 200

// MaxUsageSessionLength is the console contract limit on UsageStats.SessionID.
const MaxUsageSessionLength = 200

// UsageStats is the optional per-settlement usage object of the console settle
// contract. It gives the console a content-free daily usage dashboard: one
// object per successful settlement, with the exact token usage the money was
// computed from and the upstream cost when it is known.
//
// A nil object (or an all-zero object) omits the field from the platform JSON,
// so callers that do not report usage keep the pre-usage-stats wire shape. It
// is persisted with the outbox row so a retry replays exactly the same facts.
type UsageStats struct {
	Model string `json:"model"`
	// SessionID is the client's explicit session header (X-Roost-Session by
	// default). Empty means the request was not session-scoped; the console
	// stores null and excludes it from per-session reporting.
	SessionID        string `json:"session_id,omitempty"`
	Requests         int64  `json:"requests"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	// UpstreamCostMinor is the relay's upstream cost in minor units. It is
	// omitted when the cost is unknown; an unknown cost is never reported as 0.
	UpstreamCostMinor *int64 `json:"upstream_cost_minor,omitempty"`
}

// SettleUsage is the console settle v2 token usage object (contract §3). It is
// the usage the console re-prices, not a precomputed amount.
type SettleUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// CompressionBasis is the console settle v2 compression basis object (contract
// §3). It is only sent when compression applied; the user share is computed by
// the console from its settings, never from a client value.
type CompressionBasis struct {
	Mode              string `json:"mode"`
	BeforeInputTokens int64  `json:"before_input_tokens"`
	AfterInputTokens  int64  `json:"after_input_tokens"`
	SummaryCostMinor  int64  `json:"summary_cost_minor"`
	CacheLossMinor    int64  `json:"cache_loss_minor"`
}

// SettleV2 is the additive settle v2 payload carried from the settlement
// commit to the outbox replay. AmountMinor stays alongside it for the
// transition-period comparison (409 amount_mismatch).
type SettleV2 struct {
	Model          string      `json:"model"`
	UpstreamID     string      `json:"upstream_id,omitempty"`
	ProviderID     string      `json:"provider_id,omitempty"`
	ProviderPlanID string      `json:"provider_plan_id,omitempty"`
	StartedAt      time.Time   `json:"started_at"`
	PriceVersion   string      `json:"price_version,omitempty"`
	Usage          SettleUsage `json:"usage"`
	// UpstreamUsage is the actual compressed/provider-reported view for shadow
	// provider accounting; it never changes the user charge.
	UpstreamUsage *SettleUsage      `json:"upstream_usage,omitempty"`
	Basis         *CompressionBasis `json:"basis,omitempty"`
}

// Settlement is one downstream settlement record. It is separate from attempt
// cost rows.
type Settlement struct {
	SettlementID   string
	RequestID      string
	ReservationID  string
	IdempotencyKey string
	AmountMinor    int64
	Currency       string
	Status         ChargeStatus
	ToolCharges    []ToolCharge
	CreatedAt      time.Time
}

// OutboxItem is a pending platform operation. It carries identifiers and
// amounts only.
type OutboxItem struct {
	IdempotencyKey string
	RequestID      string
	Op             OutboxOp
	ReservationID  string
	SettlementID   string
	AmountMinor    *int64
	Currency       string
	// ToolCharges is the billable breakdown carried alongside the settle
	// amount. The amount already includes these lines; they are never added a
	// second time.
	ToolCharges []ToolCharge
	// Compression is the optional compression accounting object replayed to the
	// console settle endpoint. Nil means the request was not compressed and the
	// field is omitted.
	Compression *CompressionAccounting
	// Usage is the optional per-settlement usage object replayed to the console
	// settle endpoint. Nil means the caller did not report usage and the field
	// is omitted.
	Usage *UsageStats
	// SettleV2 is the additive settle v2 payload replayed to the console. Nil
	// means the request did not carry the v2 facts and the legacy wire shape is
	// kept.
	SettleV2      *SettleV2
	State         OutboxState
	Attempts      int
	LastError     string
	NextAttemptAt time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ReconciliationItem is a record that needs manual or asynchronous repair. It
// never changes an already confirmed amount in place.
type ReconciliationItem struct {
	RequestID string
	AttemptID string
	Kind      string
	Detail    string
	CreatedAt time.Time
}

// Counts is the backlog gauge pair.
type Counts struct {
	OutboxPending         int64
	ReconciliationPending int64
}

// CostSummary aggregates attempt costs and the downstream revenue.
type CostSummary struct {
	UpstreamCostMinor      *int64
	UpstreamCostComplete   bool
	DownstreamRevenueMinor *int64
	MarginMinor            *int64
	MarginStatus           MarginStatus
}

// Store is the local state store. Implementations must make Commit atomic:
// either every record written through the transaction is visible or none is.
type Store interface {
	CreateRequest(ctx context.Context, r Request) error
	GetRequest(ctx context.Context, requestID string) (Request, bool, error)
	FindRequestByClientKey(ctx context.Context, subjectRef, clientKey string) (Request, bool, error)
	UpdateRequest(ctx context.Context, requestID string, mutate func(*Request) error) (Request, error)
	AppendAttempt(ctx context.Context, a Attempt) error
	ListAttempts(ctx context.Context, requestID string) ([]Attempt, error)
	AddReconciliation(ctx context.Context, item ReconciliationItem) error
	Commit(ctx context.Context, fn func(Tx) error) error
	PendingOutbox(ctx context.Context, now time.Time, limit int) ([]OutboxItem, error)
	Counts(ctx context.Context) (Counts, error)
}

// Tx is a single atomic store transaction.
type Tx interface {
	GetRequest(requestID string) (Request, bool, error)
	PutRequest(r Request) error
	AppendAttempt(a Attempt) error
	PutSettlement(s Settlement) error
	PutOutbox(item OutboxItem) error
	PutReconciliation(item ReconciliationItem) error
	AckOutbox(idempotencyKey string) error
	FailOutbox(idempotencyKey string, terminal bool, detail string, nextAttemptAt time.Time) error
}
