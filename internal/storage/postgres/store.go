// Package postgres implements usage.Store on PostgreSQL using pgx.
//
// The store is the durable counterpart of usage.MemoryStore: it enforces the
// same contract (unique request ids and client idempotency keys, the request
// state machine from usage.CanTransition, one settlement per request, a unique
// outbox idempotency key, and NULL for unknown amounts) while making Commit a
// real database transaction.
//
// The DSN is supplied by the caller (the command reads the secret reference);
// this package never reads configuration files and never resolves secrets.
// PostgreSQL time columns are timestamptz and are written in UTC with
// microsecond precision, which is what a round trip can preserve.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// Store is the PostgreSQL implementation of usage.Store.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// Store must satisfy the same contract as usage.MemoryStore.
var _ usage.Store = (*Store)(nil)

// Option customises a Store.
type Option func(*options)

type options struct {
	now        func() time.Time
	poolConfig func(*pgxpool.Config)
}

// WithClock overrides the clock used for store-managed timestamps
// (created_at/updated_at defaults and outbox scheduling defaults). It mirrors
// usage.WithMemoryClock and exists mainly for tests.
func WithClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.now = now
		}
	}
}

// WithPoolConfig lets the caller adjust the pgx pool configuration before the
// pool is created (connection limits, tracing, runtime parameters). It is a
// test hook; production callers should only pass a DSN.
func WithPoolConfig(fn func(*pgxpool.Config)) Option {
	return func(o *options) {
		if fn != nil {
			o.poolConfig = fn
		}
	}
}

// New opens the connection pool and verifies connectivity. The caller owns the
// returned Store and must call Close. The DSN comes from the caller: this
// package does not read configuration or secrets.
func New(ctx context.Context, dsn string, opts ...Option) (*Store, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres: empty DSN")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse DSN: %w", err)
	}
	o := options{now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.poolConfig != nil {
		o.poolConfig(cfg)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping: %w", err)
	}
	return &Store{pool: pool, now: o.now}, nil
}

// Close releases the connection pool.
func (s *Store) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

// Ping checks that the pool can reach PostgreSQL.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// CreateRequest inserts the initial request row. Request ids and a non-empty
// (subject_ref, client_idempotency_key) pair are unique, so a duplicate returns
// usage.ErrAlreadyExists.
func (s *Store) CreateRequest(ctx context.Context, r usage.Request) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = s.now()
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = s.now()
	}
	_, err := s.pool.Exec(ctx, insertRequestSQL, requestArgs(r)...)
	return mapError(err)
}

// GetRequest returns one request row.
func (s *Store) GetRequest(ctx context.Context, requestID string) (usage.Request, bool, error) {
	r, err := scanRequest(s.pool.QueryRow(ctx, selectRequestSQL, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return usage.Request{}, false, nil
	}
	if err != nil {
		return usage.Request{}, false, err
	}
	return r, true, nil
}

// FindRequestByClientKey looks up a request by (subject_ref, client key). An
// empty client key never matches, exactly like the reference memory store.
func (s *Store) FindRequestByClientKey(ctx context.Context, subjectRef, clientKey string) (usage.Request, bool, error) {
	if clientKey == "" {
		return usage.Request{}, false, nil
	}
	r, err := scanRequest(s.pool.QueryRow(ctx, selectRequestByClientKeySQL, subjectRef, clientKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return usage.Request{}, false, nil
	}
	if err != nil {
		return usage.Request{}, false, err
	}
	return r, true, nil
}

// UpdateRequest reads the request row with SELECT ... FOR UPDATE, applies
// mutate to a copy, validates the state transition and writes the row back.
// Concurrent UpdateRequest calls on the same request are serialised by the row
// lock, so an invalid transition fails with usage.ErrInvalidTransition instead
// of being lost.
func (s *Store) UpdateRequest(ctx context.Context, requestID string, mutate func(*usage.Request) error) (usage.Request, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return usage.Request{}, fmt.Errorf("postgres: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := scanRequest(tx.QueryRow(ctx, selectRequestForUpdateSQL, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return usage.Request{}, fmt.Errorf("%w: request %s", usage.ErrNotFound, requestID)
	}
	if err != nil {
		return usage.Request{}, err
	}
	next := cloneRequest(current)
	if err := mutate(&next); err != nil {
		return usage.Request{}, err
	}
	if next.RequestID != current.RequestID {
		return usage.Request{}, fmt.Errorf("%w: request id must not change", usage.ErrConflict)
	}
	if next.State != current.State && !usage.CanTransition(current.State, next.State) {
		return usage.Request{}, fmt.Errorf("%w: %s -> %s", usage.ErrInvalidTransition, current.State, next.State)
	}
	next.UpdatedAt = writeTime(s.now())
	if _, err := tx.Exec(ctx, updateRequestSQL, requestArgs(next)...); err != nil {
		return usage.Request{}, mapError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return usage.Request{}, fmt.Errorf("postgres: commit: %w", err)
	}
	return next, nil
}

// AppendAttempt appends one attempt fact. The request must exist (FK), so a
// missing request returns usage.ErrNotFound.
func (s *Store) AppendAttempt(ctx context.Context, a usage.Attempt) error {
	_, err := s.pool.Exec(ctx, insertAttemptSQL, attemptArgs(a)...)
	return mapError(err)
}

// ListAttempts returns the attempts of one request in insertion order.
func (s *Store) ListAttempts(ctx context.Context, requestID string) ([]usage.Attempt, error) {
	rows, err := s.pool.Query(ctx, selectAttemptsSQL, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []usage.Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AddReconciliation appends one reconciliation item. request_id/attempt_id may
// be empty: they are stored as NULL and read back as "".
func (s *Store) AddReconciliation(ctx context.Context, item usage.ReconciliationItem) error {
	createdAt := item.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now()
	}
	_, err := s.pool.Exec(ctx, insertReconciliationSQL,
		emptyToNull(item.RequestID),
		emptyToNull(item.AttemptID),
		item.Kind,
		item.Detail,
		writeTime(createdAt),
	)
	return err
}

// PendingOutbox returns up to limit pending outbox rows due at now, oldest
// first. It does not hold locks: the worker re-reads after the platform call
// and acknowledges by idempotency key.
func (s *Store) PendingOutbox(ctx context.Context, now time.Time, limit int) ([]usage.OutboxItem, error) {
	if limit <= 0 {
		return []usage.OutboxItem{}, nil
	}
	rows, err := s.pool.Query(ctx, selectPendingOutboxSQL,
		string(usage.OutboxStatePending),
		writeTime(now),
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]usage.OutboxItem, 0, limit)
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Counts returns the outbox backlog and the accumulated reconciliation count.
func (s *Store) Counts(ctx context.Context) (usage.Counts, error) {
	var c usage.Counts
	if err := s.pool.QueryRow(ctx, countsSQL).Scan(&c.OutboxPending, &c.ReconciliationPending); err != nil {
		return usage.Counts{}, err
	}
	return c, nil
}

// --- SQL statements -------------------------------------------------------

const requestColumns = `request_id, client_idempotency_key, subject_ref, model, config_version,
	state, currency, reservation_id, reserved_amount_minor, reserved_at,
	reservation_expires_at, downstream_revenue_minor, upstream_cost_minor,
	margin_status, charge_status, error_code, created_at, updated_at, deadline,
	price_version, settings_version, reservation_generation`

const selectRequestSQL = `SELECT ` + requestColumns + ` FROM requests WHERE request_id = $1`

const selectRequestForUpdateSQL = selectRequestSQL + ` FOR UPDATE`

const selectRequestByClientKeySQL = `SELECT ` + requestColumns + `
	FROM requests WHERE subject_ref = $1 AND client_idempotency_key = $2`

const insertRequestSQL = `INSERT INTO requests (` + requestColumns + `) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19,
	$20, $21, $22
)`

const updateRequestSQL = `UPDATE requests SET
	client_idempotency_key = $2,
	subject_ref = $3,
	model = $4,
	config_version = $5,
	state = $6,
	currency = $7,
	reservation_id = $8,
	reserved_amount_minor = $9,
	reserved_at = $10,
	reservation_expires_at = $11,
	downstream_revenue_minor = $12,
	upstream_cost_minor = $13,
	margin_status = $14,
	charge_status = $15,
	error_code = $16,
	created_at = $17,
	updated_at = $18,
	deadline = $19,
	price_version = $20,
	settings_version = $21,
	reservation_generation = $22
WHERE request_id = $1`

const attemptColumns = `attempt_id, request_id, upstream_id, model, phase, http_status,
	input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
	upstream_cost_minor, cost_status, error_class, error_code, latency_ms,
	started_at, finished_at`

const insertAttemptSQL = `INSERT INTO attempts (` + attemptColumns + `) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17
)`

const selectAttemptsSQL = `SELECT ` + attemptColumns + `
	FROM attempts WHERE request_id = $1 ORDER BY seq`

const insertSettlementSQL = `INSERT INTO settlements (
	settlement_id, request_id, reservation_id, idempotency_key,
	amount_minor, currency, status, created_at, tool_charges
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`

const outboxColumns = `idempotency_key, request_id, op, reservation_id, settlement_id,
	amount_minor, currency, state, attempts, last_error, next_attempt_at,
	created_at, updated_at, tool_charges, compression, "usage", settle_v2`

const insertOutboxSQL = `INSERT INTO outbox (` + outboxColumns + `) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17
)`

const selectPendingOutboxSQL = `SELECT ` + outboxColumns + `
	FROM outbox
	WHERE state = $1 AND next_attempt_at <= $2
	ORDER BY created_at, idempotency_key
	LIMIT $3`

const insertReconciliationSQL = `INSERT INTO reconciliations (
	request_id, attempt_id, kind, detail, created_at
) VALUES ($1, $2, $3, $4, $5)`

const countsSQL = `SELECT
	(SELECT count(*) FROM outbox WHERE state = 'pending'),
	(SELECT count(*) FROM reconciliations)`

// --- scanning and argument helpers ---------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRequest(row rowScanner) (usage.Request, error) {
	var (
		r                    usage.Request
		reservedAt           *time.Time
		reservationExpiresAt *time.Time
		deadline             *time.Time
	)
	if err := row.Scan(
		&r.RequestID,
		&r.ClientIdempotencyKey,
		&r.SubjectRef,
		&r.Model,
		&r.ConfigVersion,
		&r.State,
		&r.Currency,
		&r.ReservationID,
		&r.ReservedAmountMinor,
		&reservedAt,
		&reservationExpiresAt,
		&r.DownstreamRevenueMinor,
		&r.UpstreamCostMinor,
		&r.MarginStatus,
		&r.ChargeStatus,
		&r.ErrorCode,
		&r.CreatedAt,
		&r.UpdatedAt,
		&deadline,
		&r.PriceVersion,
		&r.SettingsVersion,
		&r.ReservationGeneration,
	); err != nil {
		return usage.Request{}, err
	}
	r.ReservedAt = reservedAt
	r.ReservationExpiresAt = reservationExpiresAt
	if deadline != nil {
		r.Deadline = *deadline
	}
	return r, nil
}

func scanAttempt(row rowScanner) (usage.Attempt, error) {
	var (
		a          usage.Attempt
		startedAt  *time.Time
		finishedAt *time.Time
	)
	if err := row.Scan(
		&a.AttemptID,
		&a.RequestID,
		&a.UpstreamID,
		&a.Model,
		&a.Phase,
		&a.HTTPStatus,
		&a.InputTokens,
		&a.OutputTokens,
		&a.CacheReadTokens,
		&a.CacheWriteTokens,
		&a.UpstreamCostMinor,
		&a.CostStatus,
		&a.ErrorClass,
		&a.ErrorCode,
		&a.LatencyMS,
		&startedAt,
		&finishedAt,
	); err != nil {
		return usage.Attempt{}, err
	}
	if startedAt != nil {
		a.StartedAt = *startedAt
	}
	if finishedAt != nil {
		a.FinishedAt = *finishedAt
	}
	return a, nil
}

func scanOutbox(row rowScanner) (usage.OutboxItem, error) {
	var (
		item        usage.OutboxItem
		toolCharges []byte
		compression []byte
		usageStats  []byte
		settleV2    []byte
	)
	if err := row.Scan(
		&item.IdempotencyKey,
		&item.RequestID,
		&item.Op,
		&item.ReservationID,
		&item.SettlementID,
		&item.AmountMinor,
		&item.Currency,
		&item.State,
		&item.Attempts,
		&item.LastError,
		&item.NextAttemptAt,
		&item.CreatedAt,
		&item.UpdatedAt,
		&toolCharges,
		&compression,
		&usageStats,
		&settleV2,
	); err != nil {
		return usage.OutboxItem{}, err
	}
	if len(toolCharges) > 0 {
		if err := json.Unmarshal(toolCharges, &item.ToolCharges); err != nil {
			return usage.OutboxItem{}, fmt.Errorf("postgres: decode outbox tool_charges: %w", err)
		}
	}
	if len(compression) > 0 {
		var accounting usage.CompressionAccounting
		if err := json.Unmarshal(compression, &accounting); err != nil {
			return usage.OutboxItem{}, fmt.Errorf("postgres: decode outbox compression: %w", err)
		}
		item.Compression = &accounting
	}
	if len(usageStats) > 0 {
		var stats usage.UsageStats
		if err := json.Unmarshal(usageStats, &stats); err != nil {
			return usage.OutboxItem{}, fmt.Errorf("postgres: decode outbox usage: %w", err)
		}
		item.Usage = &stats
	}
	if len(settleV2) > 0 {
		var payload usage.SettleV2
		if err := json.Unmarshal(settleV2, &payload); err != nil {
			return usage.OutboxItem{}, fmt.Errorf("postgres: decode outbox settle_v2: %w", err)
		}
		item.SettleV2 = &payload
	}
	return item, nil
}

// encodeCompression serialises the optional compression object for a nullable
// JSONB column. Nil means "not compressed" and is written as SQL NULL, so the
// platform adapter omits the field on a retry.
func encodeCompression(accounting *usage.CompressionAccounting) []byte {
	if accounting == nil {
		return nil
	}
	encoded, err := json.Marshal(accounting)
	if err != nil {
		// CompressionAccounting is a flat scalar struct; marshal cannot fail
		// for a valid value. Fall back to NULL rather than invalid JSONB.
		return nil
	}
	return encoded
}

// encodeUsageStats serialises the optional per-settlement usage object for a
// nullable JSONB column. Nil means "usage was not reported" and is written as
// SQL NULL, so the platform adapter omits the field on a retry.
func encodeUsageStats(stats *usage.UsageStats) []byte {
	if stats == nil {
		return nil
	}
	encoded, err := json.Marshal(stats)
	if err != nil {
		// UsageStats is a flat scalar struct; marshal cannot fail for a valid
		// value. Fall back to NULL rather than invalid JSONB.
		return nil
	}
	return encoded
}

// encodeSettleV2 serialises the optional settle v2 payload for a nullable JSONB
// column. Nil keeps the legacy settle wire shape on a retry.
func encodeSettleV2(payload *usage.SettleV2) []byte {
	if payload == nil {
		return nil
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return encoded
}

// encodeToolCharges serialises the breakdown for a JSONB column. An empty
// breakdown is "[]", never "null", so the platform always receives an array.
func encodeToolCharges(charges []usage.ToolCharge) []byte {
	if len(charges) == 0 {
		return []byte("[]")
	}
	encoded, err := json.Marshal(charges)
	if err != nil {
		// ToolCharge is a flat scalar struct; marshal cannot fail for a valid
		// value. Fall back to an empty breakdown instead of writing invalid
		// JSONB.
		return []byte("[]")
	}
	return encoded
}

func requestArgs(r usage.Request) []any {
	return []any{
		r.RequestID,
		r.ClientIdempotencyKey,
		r.SubjectRef,
		r.Model,
		r.ConfigVersion,
		string(r.State),
		r.Currency,
		r.ReservationID,
		argInt64(r.ReservedAmountMinor),
		argTimePtr(r.ReservedAt),
		argTimePtr(r.ReservationExpiresAt),
		argInt64(r.DownstreamRevenueMinor),
		argInt64(r.UpstreamCostMinor),
		string(r.MarginStatus),
		string(r.ChargeStatus),
		r.ErrorCode,
		writeTime(r.CreatedAt),
		writeTime(r.UpdatedAt),
		argTime(r.Deadline),
		r.PriceVersion,
		r.SettingsVersion,
		r.ReservationGeneration,
	}
}

func attemptArgs(a usage.Attempt) []any {
	return []any{
		a.AttemptID,
		a.RequestID,
		a.UpstreamID,
		a.Model,
		string(a.Phase),
		a.HTTPStatus,
		a.InputTokens,
		a.OutputTokens,
		a.CacheReadTokens,
		a.CacheWriteTokens,
		argInt64(a.UpstreamCostMinor),
		string(a.CostStatus),
		a.ErrorClass,
		a.ErrorCode,
		a.LatencyMS,
		argTime(a.StartedAt),
		argTime(a.FinishedAt),
	}
}

// argInt64 writes an unknown amount as NULL, never as zero.
func argInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// argTime writes the zero time as NULL.
func argTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return writeTime(t)
}

// argTimePtr writes a nil or zero pointer as NULL.
func argTimePtr(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return writeTime(*t)
}

// emptyToNull maps the Go zero string to SQL NULL.
func emptyToNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// writeTime normalises a timestamp to the precision timestamptz stores and to
// a stable UTC location, so a value read back equals the value written.
func writeTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// cloneRequest copies the pointer fields so a mutator cannot alias the row it
// was derived from.
func cloneRequest(r usage.Request) usage.Request {
	if r.ReservedAmountMinor != nil {
		v := *r.ReservedAmountMinor
		r.ReservedAmountMinor = &v
	}
	if r.DownstreamRevenueMinor != nil {
		v := *r.DownstreamRevenueMinor
		r.DownstreamRevenueMinor = &v
	}
	if r.UpstreamCostMinor != nil {
		v := *r.UpstreamCostMinor
		r.UpstreamCostMinor = &v
	}
	if r.ReservedAt != nil {
		v := *r.ReservedAt
		r.ReservedAt = &v
	}
	if r.ReservationExpiresAt != nil {
		v := *r.ReservationExpiresAt
		r.ReservationExpiresAt = &v
	}
	return r
}
