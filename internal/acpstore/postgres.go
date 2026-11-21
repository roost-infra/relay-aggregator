package acpstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

// SessionsTable is the table created by migrations/0008_acp_sessions.sql.
// The DDL is unqualified, so the connection's search_path selects the schema;
// that keeps the store usable from a dedicated schema without a second option.
const SessionsTable = "acp_sessions"

// ErrNilPool reports a nil pgx pool.
var ErrNilPool = errors.New("acpstore: nil pgx pool")

// SQL is a package variable so the static test can inspect the exact
// statements that ship. The table name is a constant, never interpolated from
// caller input.
var (
	loadSessionSQL   = `SELECT state, expires_at, version FROM ` + SessionsTable + ` WHERE org_id = $1 AND user_id = $2 AND session_id = $3`
	insertSessionSQL = `INSERT INTO ` + SessionsTable + ` (
	org_id, user_id, session_id, state, updated_at, expires_at, version
) VALUES ($1, $2, $3, $4, $5, $6, 1)
ON CONFLICT (org_id, user_id, session_id) DO NOTHING
RETURNING version`
	updateSessionSQL = `UPDATE ` + SessionsTable + ` SET
	state = $4,
	updated_at = $5,
	expires_at = $6,
	version = version + 1
WHERE org_id = $1 AND user_id = $2 AND session_id = $3 AND version = $7
RETURNING version`
	// saveSessionSQL remains for static inspection of the fenced update shape.
	saveSessionSQL   = updateSessionSQL
	deleteSessionSQL = `DELETE FROM ` + SessionsTable + ` WHERE org_id = $1 AND user_id = $2 AND session_id = $3`
	deleteExpiredSQL = `DELETE FROM ` + SessionsTable + ` WHERE expires_at <= $1`
)

// PostgresStore is the pgx/v5-backed Store. It never runs migrations itself:
// callers apply the embedded migrations (0008_acp_sessions.sql) first.
//
// expires_at filtering is done in Go against the store clock rather than in SQL
// against the server clock. That keeps expiry deterministic in tests and means a
// clock-skewed replica follows the same policy for reads and writes; expired
// rows are reclaimed by DeleteExpired, which callers may run on a timer.
type PostgresStore struct {
	pool          *pgxpool.Pool
	now           func() time.Time
	maxStateBytes int
	lastCleanup   time.Time
}

// PostgresOption customizes PostgresStore.
type PostgresOption func(*postgresOptions)

type postgresOptions struct {
	now           func() time.Time
	maxStateBytes int
}

// WithPostgresMaxStateBytes caps the encoded JSON accepted by SaveRecord.
func WithPostgresMaxStateBytes(limit int) PostgresOption {
	return func(options *postgresOptions) {
		if limit > 0 {
			options.maxStateBytes = limit
		}
	}
}

// WithPostgresClock overrides the clock used for updated_at/expires_at and the
// client-side expiry check. Tests use it; production leaves it nil.
func WithPostgresClock(now func() time.Time) PostgresOption {
	return func(options *postgresOptions) {
		if now != nil {
			options.now = now
		}
	}
}

// NewPostgres opens a pgx pool, verifies connectivity and returns the store.
// The caller owns the store and should call Close when done.
func NewPostgres(ctx context.Context, dsn string, options ...PostgresOption) (*PostgresStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("acpstore: empty postgres DSN")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("acpstore: parse postgres DSN: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(contextOrBackground(ctx), cfg)
	if err != nil {
		return nil, fmt.Errorf("acpstore: create pool: %w", err)
	}
	if err := pool.Ping(contextOrBackground(ctx)); err != nil {
		pool.Close()
		return nil, fmt.Errorf("acpstore: ping: %w", err)
	}
	store, err := NewPostgresWithPool(pool, options...)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return store, nil
}

// NewPostgresWithPool wraps an existing pool. Close releases the pool; a caller
// that shares the pool with other components should not call Close.
func NewPostgresWithPool(pool *pgxpool.Pool, options ...PostgresOption) (*PostgresStore, error) {
	if pool == nil {
		return nil, ErrNilPool
	}
	settings := postgresOptions{now: time.Now, maxStateBytes: DefaultMaxStateBytes}
	for _, option := range options {
		if option != nil {
			option(&settings)
		}
	}
	return &PostgresStore{pool: pool, now: settings.now, maxStateBytes: settings.maxStateBytes}, nil
}

var _ Store = (*PostgresStore)(nil)

// Close releases the connection pool.
func (store *PostgresStore) Close() {
	if store != nil && store.pool != nil {
		store.pool.Close()
	}
}

// Ping checks that the pool can reach PostgreSQL.
func (store *PostgresStore) Ping(ctx context.Context) error {
	if store == nil || store.pool == nil {
		return ErrNilPool
	}
	return store.pool.Ping(contextOrBackground(ctx))
}

// Load returns the stored state. An expired row is reported as absent; it is
// not deleted on the read path.
func (store *PostgresStore) Load(ctx context.Context, key SessionKey) (acp.CompressionState, bool, error) {
	record, found, err := store.LoadRecord(ctx, key)
	if err != nil || !found {
		return acp.CompressionState{}, false, err
	}
	return record.State, true, nil
}

// LoadRecord returns the snapshot and its fencing version. An expired row is
// reported as absent and is not deleted on the read path.
func (store *PostgresStore) LoadRecord(ctx context.Context, key SessionKey) (StateRecord, bool, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return StateRecord{}, false, err
	}
	normalized, err := key.Normalize()
	if err != nil {
		return StateRecord{}, false, err
	}
	if store == nil || store.pool == nil {
		return StateRecord{}, false, ErrNilPool
	}
	var (
		raw       []byte
		expiresAt time.Time
		version   int64
	)
	err = store.pool.QueryRow(ctx, loadSessionSQL, normalized.OrgID, normalized.UserID, normalized.SessionID).Scan(&raw, &expiresAt, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return StateRecord{}, false, nil
	}
	if err != nil {
		return StateRecord{}, false, fmt.Errorf("acpstore: load session: %w", err)
	}
	if !store.now().Before(expiresAt) {
		return StateRecord{}, false, nil
	}
	var state acp.CompressionState
	if err := json.Unmarshal(raw, &state); err != nil {
		return StateRecord{}, false, fmt.Errorf("acpstore: decode postgres state: %w", err)
	}
	return StateRecord{State: state, Version: version}, true, nil
}

// Save writes state at the version currently stored. It is not a cross-process
// fence. Gateway turns must call SaveRecord with the version they loaded.
func (store *PostgresStore) Save(ctx context.Context, key SessionKey, state acp.CompressionState, ttl time.Duration) error {
	record, found, err := store.LoadRecord(ctx, key)
	if err != nil {
		return err
	}
	version := int64(0)
	if found {
		version = record.Version
	}
	_, err = store.SaveRecord(ctx, key, StateRecord{State: state, Version: version}, ttl)
	return err
}

// SaveRecord inserts version 1 when expected is 0 and the key is absent, or
// increments the stored version when it equals record.Version. A mismatch
// returns ErrVersionConflict and does not modify the row.
func (store *PostgresStore) SaveRecord(ctx context.Context, key SessionKey, record StateRecord, ttl time.Duration) (StateRecord, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return StateRecord{}, err
	}
	normalized, err := key.Normalize()
	if err != nil {
		return StateRecord{}, err
	}
	if store == nil || store.pool == nil {
		return StateRecord{}, ErrNilPool
	}
	raw, err := json.Marshal(record.State)
	if err != nil {
		return StateRecord{}, fmt.Errorf("acpstore: encode postgres state: %w", err)
	}
	limit := store.maxStateBytes
	if limit <= 0 {
		limit = DefaultMaxStateBytes
	}
	if len(raw) > limit {
		return StateRecord{}, fmt.Errorf("%w: %d bytes > %d", ErrStateTooLarge, len(raw), limit)
	}
	now := store.now()
	expiresAt := now.Add(TTLOrDefault(ttl))
	store.maybeCleanup(ctx, now)

	var version int64
	if record.Version == 0 {
		err = store.pool.QueryRow(ctx, insertSessionSQL,
			normalized.OrgID, normalized.UserID, normalized.SessionID, string(raw), now, expiresAt,
		).Scan(&version)
	} else {
		err = store.pool.QueryRow(ctx, updateSessionSQL,
			normalized.OrgID, normalized.UserID, normalized.SessionID, string(raw), now, expiresAt, record.Version,
		).Scan(&version)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return StateRecord{}, ErrVersionConflict
	}
	if err != nil {
		return StateRecord{}, fmt.Errorf("acpstore: save session: %w", err)
	}
	return StateRecord{State: record.State, Version: version}, nil
}

// maybeCleanup deletes a bounded batch of expired rows at most once a minute.
func (store *PostgresStore) maybeCleanup(ctx context.Context, now time.Time) {
	if store == nil {
		return
	}
	if !store.lastCleanup.IsZero() && now.Sub(store.lastCleanup) < time.Minute {
		return
	}
	store.lastCleanup = now
	_, _ = store.pool.Exec(ctx, `DELETE FROM `+SessionsTable+` WHERE ctid IN (SELECT ctid FROM `+SessionsTable+` WHERE expires_at <= $1 LIMIT 64)`, now)
}

// Delete removes the key. Deleting an absent key is not an error.
func (store *PostgresStore) Delete(ctx context.Context, key SessionKey) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	normalized, err := key.Normalize()
	if err != nil {
		return err
	}
	if store == nil || store.pool == nil {
		return ErrNilPool
	}
	if _, err := store.pool.Exec(ctx, deleteSessionSQL, normalized.OrgID, normalized.UserID, normalized.SessionID); err != nil {
		return fmt.Errorf("acpstore: delete session: %w", err)
	}
	return nil
}

// DeleteExpired removes every row whose expires_at is at or before the store's
// current time and reports how many rows were removed. It is optional: Load
// already hides expired rows. A host may schedule it, or call it from an idle
// maintenance path; it is deliberately not a goroutine inside the store.
func (store *PostgresStore) DeleteExpired(ctx context.Context) (int64, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if store == nil || store.pool == nil {
		return 0, ErrNilPool
	}
	tag, err := store.pool.Exec(ctx, deleteExpiredSQL, store.now())
	if err != nil {
		return 0, fmt.Errorf("acpstore: delete expired sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}
