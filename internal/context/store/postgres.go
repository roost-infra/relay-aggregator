package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

const (
	// DefaultTTL is the session lifetime applied when Save is called with a
	// non-positive ttl. Plan §6.2 uses a 1h sliding window for hot state.
	DefaultTTL = time.Hour
	// DefaultLockWait bounds lock acquisition when the caller's context has no
	// earlier deadline.
	DefaultLockWait = 5 * time.Second
	// DefaultSchema is the schema created by migrations/0002_context.sql.
	DefaultSchema = "context"

	lockPollInterval = 25 * time.Millisecond
	unlockTimeout    = 5 * time.Second
)

var (
	// ErrInvalidSessionKey reports a session key that cannot address a session.
	ErrInvalidSessionKey = errors.New("store: invalid session key")
	// ErrInvalidRecord reports a compression record that cannot be stored
	// idempotently (empty request id).
	ErrInvalidRecord = errors.New("store: invalid compression record")
	// ErrNilPool reports a nil pgx pool.
	ErrNilPool = errors.New("store: nil pgx pool")
)

var schemaNameRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// PostgresStore is the pgx-backed session.Store.
//
// It never runs migrations itself; the caller runs internal/storage/postgres
// Migrate (which applies every embedded file including 0002_context.sql) before
// constructing the store.
type PostgresStore struct {
	pool   *pgxpool.Pool
	cipher Cipher
	now    func() time.Time
	wait   time.Duration
	sql    statements

	// Anonymous-affinity chain cleanup. Expired rows are filtered on the read
	// path; the write path deletes them opportunistically (throttled) so the
	// table stays bounded without a background job.
	chainMu      sync.Mutex
	chainPruneAt time.Time
}

var _ session.Store = (*PostgresStore)(nil)

// Option customises a PostgresStore.
type Option func(*postgresOptions)

type postgresOptions struct {
	cipher    Cipher
	plaintext bool
	schema    string
	now       func() time.Time
	lockWait  time.Duration
}

// WithCipher sets the content cipher explicitly (production code normally leaves
// it unset so CONTEXT_STORE_KEY is read).
func WithCipher(c Cipher) Option {
	return func(o *postgresOptions) {
		if c != nil {
			o.cipher = c
		}
	}
}

// WithPlaintext disables at-rest encryption with NoopCipher. Tests only: a
// production deployment must configure a real key.
func WithPlaintext() Option {
	return func(o *postgresOptions) {
		o.plaintext = true
	}
}

// WithSchema overrides the default "context" schema. The name must be a plain
// lower-case SQL identifier; it is interpolated into statements because
// placeholders cannot be used for identifiers.
func WithSchema(schema string) Option {
	return func(o *postgresOptions) {
		if schema != "" {
			o.schema = schema
		}
	}
}

// WithClock overrides the clock used for expires_at, updated_at and message
// created_at. It exists for tests.
func WithClock(now func() time.Time) Option {
	return func(o *postgresOptions) {
		if now != nil {
			o.now = now
		}
	}
}

// WithLockWait bounds how long Lock polls before returning session.ErrLockTimeout.
func WithLockWait(d time.Duration) Option {
	return func(o *postgresOptions) {
		if d > 0 {
			o.lockWait = d
		}
	}
}

// NewPostgres opens a pgx pool, verifies connectivity and returns the store.
// The caller owns the store and must call Close.
func NewPostgres(ctx context.Context, dsn string, opts ...Option) (*PostgresStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("store: empty postgres DSN")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse postgres DSN: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	s, err := NewPostgresWithPool(pool, opts...)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// NewPostgresWithPool wraps an existing pool. Close closes the pool.
func NewPostgresWithPool(pool *pgxpool.Pool, opts ...Option) (*PostgresStore, error) {
	if pool == nil {
		return nil, ErrNilPool
	}
	o := postgresOptions{
		schema:   DefaultSchema,
		now:      time.Now,
		lockWait: DefaultLockWait,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if !schemaNameRE.MatchString(o.schema) {
		return nil, fmt.Errorf("store: invalid schema name %q", o.schema)
	}
	c := o.cipher
	if c == nil {
		if o.plaintext {
			c = NoopCipher{}
		} else {
			var err error
			c, err = NewCipherFromEnv()
			if err != nil {
				return nil, err
			}
		}
	}
	return &PostgresStore{
		pool:   pool,
		cipher: c,
		now:    o.now,
		wait:   o.lockWait,
		sql:    newStatements(o.schema),
	}, nil
}

// Close releases the connection pool.
func (s *PostgresStore) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

// Ping checks that the pool can reach PostgreSQL.
func (s *PostgresStore) Ping(ctx context.Context) error {
	if s.pool == nil {
		return ErrNilPool
	}
	return s.pool.Ping(ctx)
}

// Cipher returns the configured content cipher (used by tests).
func (s *PostgresStore) Cipher() Cipher { return s.cipher }

// Load returns the stored state. An expired row is reported as absent; it is not
// deleted on the read path (a cleanup job owns §6.4 retention).
func (s *PostgresStore) Load(ctx context.Context, k session.Key) (core.State, bool, error) {
	if !k.Valid() {
		return core.State{}, false, fmt.Errorf("%w: empty session id", ErrInvalidSessionKey)
	}
	var (
		raw       []byte
		schemaVer int
		expiresAt time.Time
		storageID = k.StorageKey()
	)
	err := s.pool.QueryRow(ctx, s.sql.loadSession,
		storageID, k.OrgID, k.APIKeyHash, k.Model,
	).Scan(&raw, &schemaVer, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.State{}, false, nil
	}
	if err != nil {
		return core.State{}, false, fmt.Errorf("store: load session: %w", err)
	}
	if !s.now().Before(expiresAt) {
		return core.State{}, false, nil
	}
	if schemaVer < 0 || schemaVer > session.CurrentSchemaVersion {
		return core.State{}, false, fmt.Errorf("%w: got %d, this build supports <= %d",
			session.ErrUnsupportedSchemaVersion, schemaVer, session.CurrentSchemaVersion)
	}
	st, err := session.DecodeState(raw)
	if err != nil {
		return core.State{}, false, err
	}
	st.SessionID = k.SessionID
	return st, true, nil
}

// Save writes the whole state, its normalised block rows and the TTL in one
// transaction. Blocks that disappeared from the state are deleted.
func (s *PostgresStore) Save(ctx context.Context, k session.Key, st core.State, ttl time.Duration) error {
	if !k.Valid() {
		return fmt.Errorf("%w: empty session id", ErrInvalidSessionKey)
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	st.SessionID = k.SessionID
	raw, err := session.EncodeState(st)
	if err != nil {
		return err
	}
	now := s.now()
	expiresAt := now.Add(ttl)
	storageID := k.StorageKey()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin save: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, s.sql.upsertSession,
		storageID, k.OrgID, k.APIKeyHash, k.Model,
		string(raw), session.CurrentSchemaVersion, now, expiresAt,
	); err != nil {
		return fmt.Errorf("store: upsert session: %w", err)
	}

	ids := make([]string, 0, len(st.Blocks))
	for _, b := range st.Blocks {
		ids = append(ids, b.BlockID)
		if _, err := tx.Exec(ctx, s.sql.upsertBlock,
			storageID, b.BlockID, b.Tier, b.Summary,
			nonNilStrings(b.EffectiveMessageIDs), nonNilStrings(b.DirectBlockIDs), b.Active,
		); err != nil {
			return fmt.Errorf("store: upsert block %s: %w", b.BlockID, err)
		}
	}
	if len(ids) == 0 {
		if _, err := tx.Exec(ctx, s.sql.deleteAllBlocks, storageID); err != nil {
			return fmt.Errorf("store: delete blocks: %w", err)
		}
	} else if _, err := tx.Exec(ctx, s.sql.deleteStaleBlocks, storageID, ids); err != nil {
		return fmt.Errorf("store: delete stale blocks: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit save: %w", err)
	}
	return nil
}

// LoadMessages returns the transcript in append order, decrypting each content
// blob. A decryption failure fails the load: returning a partial transcript
// would silently corrupt the next turn.
func (s *PostgresStore) LoadMessages(ctx context.Context, k session.Key) ([]core.Message, error) {
	if !k.Valid() {
		return nil, fmt.Errorf("%w: empty session id", ErrInvalidSessionKey)
	}
	rows, err := s.pool.Query(ctx, s.sql.loadMessages, k.StorageKey())
	if err != nil {
		return nil, fmt.Errorf("store: load messages: %w", err)
	}
	defer rows.Close()

	var out []core.Message
	for rows.Next() {
		var (
			ref, rawID, role, contentType string
			ciphertext                    []byte
		)
		if err := rows.Scan(&ref, &rawID, &role, &contentType, &ciphertext); err != nil {
			return nil, fmt.Errorf("store: scan message: %w", err)
		}
		plaintext, err := s.cipher.Decrypt(ciphertext)
		if err != nil {
			return nil, fmt.Errorf("store: decrypt message %s: %w", ref, err)
		}
		out = append(out, core.Message{
			Ref:         ref,
			RawID:       rawID,
			Role:        role,
			ContentType: contentType,
			Text:        string(plaintext),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: load messages: %w", err)
	}
	return out, nil
}

// AppendMessages encrypts and upserts each message. Re-appending a ref replaces
// its stored row (same semantics as the memory store), and the whole batch is
// committed atomically.
func (s *PostgresStore) AppendMessages(ctx context.Context, k session.Key, msgs []core.Message) error {
	if !k.Valid() {
		return fmt.Errorf("%w: empty session id", ErrInvalidSessionKey)
	}
	if len(msgs) == 0 {
		return nil
	}
	storageID := k.StorageKey()
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin append: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, m := range msgs {
		ciphertext, err := s.cipher.Encrypt([]byte(m.Text))
		if err != nil {
			return fmt.Errorf("store: encrypt message %s: %w", m.Ref, err)
		}
		if _, err := tx.Exec(ctx, s.sql.upsertMessage,
			storageID, m.Ref, m.RawID, m.Role, m.ContentType, ciphertext, now,
		); err != nil {
			return fmt.Errorf("store: append message %s: %w", m.Ref, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit append: %w", err)
	}
	return nil
}

// SaveCompression stores one audit record. Ranges and summaries are plaintext;
// only message content is encrypted. A duplicate request id is a no-op
// (idempotent retry).
func (s *PostgresStore) SaveCompression(ctx context.Context, k session.Key, record session.CompressionRecord) error {
	if !k.Valid() {
		return fmt.Errorf("%w: empty session id", ErrInvalidSessionKey)
	}
	if strings.TrimSpace(record.RequestID) == "" {
		return fmt.Errorf("%w: empty request id", ErrInvalidRecord)
	}
	ranges := record.Ranges
	if ranges == nil {
		ranges = []core.Range{}
	}
	rangesJSON, err := json.Marshal(ranges)
	if err != nil {
		return fmt.Errorf("store: encode compression ranges: %w", err)
	}
	_, err = s.pool.Exec(ctx, s.sql.insertCompression,
		k.StorageKey(), record.RequestID, string(rangesJSON),
		record.BeforeTokens, record.AfterTokens, record.BillableTokens,
		record.UpstreamInputTokens, record.UpstreamOutputTokens, record.CacheReadTokens,
	)
	if err != nil {
		return fmt.Errorf("store: save compression: %w", err)
	}
	return nil
}

// Lock acquires a PostgreSQL session-level advisory lock on the session. The ttl
// argument is accepted for interface parity but cannot be enforced by an
// advisory lock: the lock lives until unlock, or until the connection is closed
// (which also releases it). Acquisition is bounded by ctx and WithLockWait.
func (s *PostgresStore) Lock(ctx context.Context, k session.Key, _ time.Duration) (func(), error) {
	if !k.Valid() {
		return nil, fmt.Errorf("%w: empty session id", ErrInvalidSessionKey)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", session.ErrLockTimeout, err)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: acquire lock connection: %w", err)
	}
	lockID := advisoryLockID(k.StorageKey())
	deadline := time.Now().Add(s.wait)
	for {
		var acquired bool
		if err := conn.QueryRow(ctx, s.sql.tryLock, lockID).Scan(&acquired); err != nil {
			conn.Release()
			return nil, fmt.Errorf("store: try advisory lock: %w", err)
		}
		if acquired {
			break
		}
		if time.Now().After(deadline) {
			conn.Release()
			return nil, fmt.Errorf("%w: session %s is busy", session.ErrLockTimeout, k.SessionID)
		}
		timer := time.NewTimer(lockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			conn.Release()
			return nil, fmt.Errorf("%w: %w", session.ErrLockTimeout, ctx.Err())
		case <-timer.C:
		}
	}

	var once sync.Once
	unlock := func() {
		once.Do(func() {
			uctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
			defer cancel()
			if _, err := conn.Exec(uctx, s.sql.unlock, lockID); err != nil {
				// Closing the connection is the only reliable way to release a
				// session-level advisory lock after a failed unlock.
				_ = conn.Conn().Close(uctx)
			}
			conn.Release()
		})
	}
	return unlock, nil
}

// advisoryLockID maps a storage key to a signed 64-bit advisory lock id.
func advisoryLockID(storageKey string) int64 {
	sum := sha256.Sum256([]byte(storageKey))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// statements holds the SQL of one store instance. Table names are interpolated
// from the validated schema, never from user input.
type statements struct {
	loadSession       string
	upsertSession     string
	deleteAllBlocks   string
	deleteStaleBlocks string
	upsertBlock       string
	loadMessages      string
	upsertMessage     string
	insertCompression string
	lookupChain       string
	deleteChain       string
	upsertChainRows   string
	pruneChains       string
	tryLock           string
	unlock            string
}

func newStatements(schema string) statements {
	sessions := schema + ".context_sessions"
	blocks := schema + ".context_blocks"
	messages := schema + ".context_messages"
	compressions := schema + ".context_compressions"
	chains := schema + ".session_chains"
	return statements{
		loadSession: `SELECT state_json, schema_version, expires_at FROM ` + sessions + `
	WHERE session_id = $1 AND org_id = $2 AND api_key_hash = $3 AND model = $4`,

		upsertSession: `INSERT INTO ` + sessions + ` (
	session_id, org_id, api_key_hash, model, state_json, schema_version, updated_at, expires_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (session_id) DO UPDATE SET
	org_id = EXCLUDED.org_id,
	api_key_hash = EXCLUDED.api_key_hash,
	model = EXCLUDED.model,
	state_json = EXCLUDED.state_json,
	schema_version = EXCLUDED.schema_version,
	updated_at = EXCLUDED.updated_at,
	expires_at = EXCLUDED.expires_at`,

		deleteAllBlocks: `DELETE FROM ` + blocks + ` WHERE session_id = $1`,

		deleteStaleBlocks: `DELETE FROM ` + blocks + `
	WHERE session_id = $1 AND NOT (block_id = ANY($2))`,

		upsertBlock: `INSERT INTO ` + blocks + ` (
	session_id, block_id, tier, summary, effective_message_ids, direct_block_ids, active
) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (session_id, block_id) DO UPDATE SET
	tier = EXCLUDED.tier,
	summary = EXCLUDED.summary,
	effective_message_ids = EXCLUDED.effective_message_ids,
	direct_block_ids = EXCLUDED.direct_block_ids,
	active = EXCLUDED.active`,

		loadMessages: `SELECT ref, raw_id, role, content_type, content_cipher
	FROM ` + messages + `
	WHERE session_id = $1
	ORDER BY created_at, ref`,

		upsertMessage: `INSERT INTO ` + messages + ` (
	session_id, ref, raw_id, role, content_type, content_cipher, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (session_id, ref) DO UPDATE SET
	raw_id = EXCLUDED.raw_id,
	role = EXCLUDED.role,
	content_type = EXCLUDED.content_type,
	content_cipher = EXCLUDED.content_cipher,
	created_at = EXCLUDED.created_at`,

		insertCompression: `INSERT INTO ` + compressions + ` (
	session_id, request_id, ranges, before_tokens, after_tokens, billable_tokens,
	upstream_input_tokens, upstream_output_tokens, cache_read_tokens
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (request_id) DO NOTHING`,

		// Index probe on (org_id, api_key_hash, hash). The join pins the matched
		// level to the incoming position and only the session's FULL depth
		// (depth = chain_depth) is an adoption anchor, so a shared shorter prefix
		// can never reattach a branch.
		lookupChain: `SELECT c.session_id, c.depth
	FROM ` + chains + ` c
	JOIN unnest($3::text[]) WITH ORDINALITY AS i(hash, ord)
	  ON c.hash = i.hash AND c.depth = i.ord::integer
	WHERE c.org_id = $1 AND c.api_key_hash = $2
	  AND c.expires_at > $4 AND c.depth = c.chain_depth
	ORDER BY c.depth DESC, c.updated_at DESC, c.session_id
	LIMIT 1`,

		deleteChain: `DELETE FROM ` + chains + `
	WHERE org_id = $1 AND api_key_hash = $2 AND session_id = $3`,

		upsertChainRows: `INSERT INTO ` + chains + ` (
	org_id, api_key_hash, session_id, depth, chain_depth, hash, updated_at, expires_at
) SELECT $1, $2, $3, t.depth, $8, t.hash, $4, $5
FROM unnest($6::int[], $7::text[]) AS t(depth, hash)
ON CONFLICT (org_id, api_key_hash, session_id, depth) DO UPDATE SET
	chain_depth = EXCLUDED.chain_depth,
	hash = EXCLUDED.hash,
	updated_at = EXCLUDED.updated_at,
	expires_at = EXCLUDED.expires_at`,

		pruneChains: `DELETE FROM ` + chains + `
	WHERE ctid IN (
		SELECT ctid FROM ` + chains + ` WHERE expires_at <= $1 LIMIT 500
	)`,

		tryLock: `SELECT pg_try_advisory_lock($1)`,

		unlock: `SELECT pg_advisory_unlock($1)`,
	}
}
