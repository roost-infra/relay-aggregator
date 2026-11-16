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
	SubjectRef   string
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
}

// Reservation is a proposed platform reservation result.
type Reservation struct {
	ReservationID string
	AmountMinor   int64
	Currency      string
	ExpiresAt     time.Time
}

// SettleRequest is a proposed platform settlement.
type SettleRequest struct {
	RequestID      string
	SettlementID   string
	IdempotencyKey string
	ReservationID  string
	AmountMinor    int64
	Currency       string
	UsageStatus    string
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
}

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
