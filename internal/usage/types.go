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

	CreatedAt time.Time
	UpdatedAt time.Time
	Deadline  time.Time
}

// Attempt is one upstream attempt fact.
type Attempt struct {
	AttemptID         string
	RequestID         string
	UpstreamID        string
	Model             string
	Phase             AttemptPhase
	HTTPStatus        int
	InputTokens       int64
	OutputTokens      int64
	CacheReadTokens   int64
	CacheWriteTokens  int64
	UpstreamCostMinor *int64
	CostStatus        CostStatus
	ErrorClass        string
	ErrorCode         string
	LatencyMS         int64
	StartedAt         time.Time
	FinishedAt        time.Time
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
	State          OutboxState
	Attempts       int
	LastError      string
	NextAttemptAt  time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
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
