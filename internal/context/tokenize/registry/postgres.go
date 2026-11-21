package registry

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The calibration table lives in the same "context" schema as the conversation
// state (migrations/0002_context.sql) and is created by
// migrations/0003_tokenizer_calibration.sql. It is intentionally separate from
// the billing facts in 0001_init.sql: calibration is derived operational
// telemetry, not a ledger.
const (
	// DefaultCalibrationSchema is the schema created by the context migrations.
	DefaultCalibrationSchema = "context"
	// DefaultCalibrationTable is the schema-qualified calibration table used by
	// the default schema.
	DefaultCalibrationTable = DefaultCalibrationSchema + ".context_calibrations"
)

// CalibrationTableForSchema returns the schema-qualified calibration table name.
// Names must satisfy the same lower-case identifier rule as the store.
func CalibrationTableForSchema(schema string) string {
	if !calibrationSchemaRE.MatchString(schema) {
		schema = DefaultCalibrationSchema
	}
	return schema + ".context_calibrations"
}

// ErrNilCalibrationPool reports a nil pgx pool.
var ErrNilCalibrationPool = errors.New("registry: nil calibration pool")

var calibrationSchemaRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// PostgresCalibrationStore persists EWMA calibration keyed by
// provider|model|protocol.
//
// It implements CalibrationStore with the interface's fail-soft contract:
// Load reports a miss on any error (a broken database must degrade billing to
// the conservative path, never fail a request), while Save returns the error so
// the caller can log it. Save is an upsert, so concurrent instances converge on
// the last writer instead of growing unbounded rows.
//
// The caller owns the pool. NewPostgresCalibrationStore opens and owns one; use
// NewPostgresCalibrationStoreWithPool to share an existing pool.
type PostgresCalibrationStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
	sql  calibrationStatements
}

var _ CalibrationStore = (*PostgresCalibrationStore)(nil)

// PostgresCalibrationOption customises a PostgresCalibrationStore.
type PostgresCalibrationOption func(*postgresCalibrationOptions)

type postgresCalibrationOptions struct {
	schema string
	now    func() time.Time
}

// WithCalibrationSchema overrides the default "context" schema. The name must be
// a plain lower-case SQL identifier; it is interpolated into statements because
// placeholders cannot be used for identifiers.
func WithCalibrationSchema(schema string) PostgresCalibrationOption {
	return func(o *postgresCalibrationOptions) {
		if schema != "" {
			o.schema = schema
		}
	}
}

// WithCalibrationClock overrides the clock used for updated_at. It exists for
// tests.
func WithCalibrationClock(now func() time.Time) PostgresCalibrationOption {
	return func(o *postgresCalibrationOptions) {
		if now != nil {
			o.now = now
		}
	}
}

// NewPostgresCalibrationStore opens a pgx pool, verifies connectivity and
// returns the store. The store owns the pool; call Close when done.
func NewPostgresCalibrationStore(ctx context.Context, dsn string, opts ...PostgresCalibrationOption) (*PostgresCalibrationStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("registry: empty postgres DSN")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("registry: parse postgres DSN: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("registry: create calibration pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("registry: ping calibration database: %w", err)
	}
	store, err := NewPostgresCalibrationStoreWithPool(pool, opts...)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return store, nil
}

// NewPostgresCalibrationStoreWithPool wraps an existing pool. Close releases it,
// so callers that share a pool must not reuse it after Close.
func NewPostgresCalibrationStoreWithPool(pool *pgxpool.Pool, opts ...PostgresCalibrationOption) (*PostgresCalibrationStore, error) {
	if pool == nil {
		return nil, ErrNilCalibrationPool
	}
	o := postgresCalibrationOptions{
		schema: DefaultCalibrationSchema,
		now:    time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if !calibrationSchemaRE.MatchString(o.schema) {
		return nil, fmt.Errorf("registry: invalid calibration schema %q", o.schema)
	}
	return &PostgresCalibrationStore{
		pool: pool,
		now:  o.now,
		sql:  newCalibrationStatements(o.schema),
	}, nil
}

// Close releases the connection pool.
func (s *PostgresCalibrationStore) Close() {
	if s == nil || s.pool == nil {
		return
	}
	s.pool.Close()
}

// Ping checks that the pool can reach PostgreSQL.
func (s *PostgresCalibrationStore) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return ErrNilCalibrationPool
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.pool.Ping(ctx)
}

// Load implements CalibrationStore. A malformed key, a missing row, a database
// error or an invalid stored factor all report ok=false so the registry falls
// back to its default factor.
func (s *PostgresCalibrationStore) Load(ctx context.Context, key string) (int64, float64, bool) {
	if s == nil || s.pool == nil {
		return 0, 0, false
	}
	provider, model, protocol, ok := splitCalibrationKey(key)
	if !ok {
		return 0, 0, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		samples int64
		factor  float64
	)
	err := s.pool.QueryRow(ctx, s.sql.load, provider, model, protocol).Scan(&samples, &factor)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return 0, 0, false
	}
	if samples < 0 {
		samples = 0
	}
	if !validFactor(factor) {
		return 0, 0, false
	}
	return samples, factor, true
}

// Save implements CalibrationStore. The registry treats it as best-effort and
// logs failures; a failed Save must never fail a request.
func (s *PostgresCalibrationStore) Save(ctx context.Context, key string, samples int64, factor float64) error {
	if s == nil || s.pool == nil {
		return ErrNilCalibrationPool
	}
	provider, model, protocol, ok := splitCalibrationKey(key)
	if !ok {
		return fmt.Errorf("registry: invalid calibration key %q", key)
	}
	if samples < 0 {
		samples = 0
	}
	if !validFactor(factor) {
		factor = 1
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	if _, err := s.pool.Exec(ctx, s.sql.save, provider, model, protocol, samples, factor, now()); err != nil {
		return fmt.Errorf("registry: save calibration: %w", err)
	}
	return nil
}

// splitCalibrationKey parses the provider|model|protocol key built by
// CalibrationKey. Protocols may be empty (the aggregate key), so only the first
// two separators are significant.
func splitCalibrationKey(key string) (provider, model, protocol string, ok bool) {
	parts := strings.SplitN(key, "|", 3)
	if len(parts) != 3 {
		return "", "", "", false
	}
	if strings.TrimSpace(parts[0]) == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// calibrationStatements holds the SQL of one store instance. Table names are
// interpolated from the validated schema, never from user input.
type calibrationStatements struct {
	load string
	save string
}

func newCalibrationStatements(schema string) calibrationStatements {
	table := schema + ".context_calibrations"
	return calibrationStatements{
		load: `SELECT samples, factor FROM ` + table + `
	WHERE provider = $1 AND model = $2 AND protocol = $3`,
		// samples is the accumulated observation count computed by the
		// registry's EWMA, so the upsert overwrites rather than increments.
		save: `INSERT INTO ` + table + ` (provider, model, protocol, samples, factor, updated_at)
	VALUES ($1, $2, $3, $4, $5, $6)
	ON CONFLICT (provider, model, protocol) DO UPDATE SET
	samples = EXCLUDED.samples,
	factor = EXCLUDED.factor,
	updated_at = EXCLUDED.updated_at`,
	}
}
