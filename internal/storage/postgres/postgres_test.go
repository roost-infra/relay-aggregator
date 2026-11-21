package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
	"github.com/JingxuanC/relay-aggregator/migrations"
)

// Integration tests connect to the PostgreSQL instance named by
// TEST_POSTGRES_DSN. The tests drop and recreate their rows, so the DSN must
// point at a dedicated test database. Without the variable every integration
// test skips; the static migration test below always runs.
const testDSNEnv = "TEST_POSTGRES_DSN"

var errMutate = errors.New("test: mutate failed")

// --- static checks: always run -------------------------------------------

// TestEmbeddedMigrationsStatic checks the schema files that ship in the binary
// without needing a database: every table the store uses exists, money columns
// are bigint, unknown-amount columns are nullable, the uniqueness rules are
// present and the migration files contain no destructive statements.
func TestEmbeddedMigrationsStatic(t *testing.T) {
	versions, err := migrationVersions()
	if err != nil {
		t.Fatalf("migrationVersions: %v", err)
	}
	// Additional migrations may ship after 0001; this test only inspects the
	// initial schema, so require 0001 to be present rather than being the only
	// migration.
	var base string
	for _, v := range versions {
		if v == "0001_init.sql" {
			base = v
			break
		}
	}
	if base == "" {
		t.Fatalf("migration files = %v, want 0001_init.sql", versions)
	}
	body, err := migrations.FS.ReadFile(base)
	if err != nil {
		t.Fatalf("read %s: %v", versions[0], err)
	}
	schema := string(body)

	if strings.Count(schema, "(") != strings.Count(schema, ")") {
		t.Fatalf("unbalanced parentheses in %s", base)
	}
	for _, forbidden := range []string{"DROP TABLE", "TRUNCATE", "DELETE FROM"} {
		if strings.Contains(strings.ToUpper(schema), forbidden) {
			t.Fatalf("%s contains destructive statement %q", base, forbidden)
		}
	}

	// Exactly the five business tables. schema_migrations is created by
	// Migrate and intentionally not part of this file.
	tableRE := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS ([a-z_]+) \(`)
	matches := tableRE.FindAllStringSubmatch(schema, -1)
	gotTables := make(map[string]bool, len(matches))
	for _, m := range matches {
		gotTables[m[1]] = true
	}
	wantTables := []string{"requests", "attempts", "settlements", "outbox", "reconciliations"}
	if len(gotTables) != len(wantTables) {
		t.Fatalf("schema defines tables %v, want %v", gotTables, wantTables)
	}
	blocks := make(map[string]string, len(wantTables))
	for _, table := range wantTables {
		if !gotTables[table] {
			t.Fatalf("schema is missing table %q", table)
		}
		blocks[table] = tableBlock(t, schema, table)
	}

	requiredColumns := map[string][]string{
		"requests": {
			"request_id", "client_idempotency_key", "subject_ref", "model", "config_version",
			"state", "currency", "reservation_id", "reserved_amount_minor", "reserved_at",
			"reservation_expires_at", "downstream_revenue_minor", "upstream_cost_minor",
			"margin_status", "charge_status", "error_code", "created_at", "updated_at", "deadline",
		},
		"attempts": {
			"attempt_id", "request_id", "upstream_id", "model", "phase", "http_status",
			"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens",
			"upstream_cost_minor", "cost_status", "error_class", "error_code", "latency_ms",
			"started_at", "finished_at",
		},
		"settlements": {
			"settlement_id", "request_id", "reservation_id", "idempotency_key",
			"amount_minor", "currency", "status", "created_at",
		},
		"outbox": {
			"idempotency_key", "request_id", "op", "reservation_id", "settlement_id",
			"amount_minor", "currency", "state", "attempts", "last_error",
			"next_attempt_at", "created_at", "updated_at",
		},
		"reconciliations": {"id", "request_id", "attempt_id", "kind", "detail", "created_at"},
	}
	for table, columns := range requiredColumns {
		for _, column := range columns {
			columnLine(t, blocks[table], column)
		}
	}

	// Money is bigint; unknown money is NULL, never NOT NULL default 0.
	for table, columns := range map[string][]string{
		"requests": {"reserved_amount_minor", "downstream_revenue_minor", "upstream_cost_minor"},
		"attempts": {"upstream_cost_minor"},
		"outbox":   {"amount_minor"},
	} {
		for _, column := range columns {
			line := columnLine(t, blocks[table], column)
			if !strings.Contains(line, "bigint") {
				t.Fatalf("%s.%s must be bigint, got %q", table, column, line)
			}
			if strings.Contains(line, "NOT NULL") {
				t.Fatalf("%s.%s must be nullable (NULL means unknown), got %q", table, column, line)
			}
		}
	}
	for _, column := range []string{"amount_minor"} {
		if line := columnLine(t, blocks["settlements"], column); !strings.Contains(line, "NOT NULL") {
			t.Fatalf("settlements.%s is a confirmed amount and must be NOT NULL, got %q", column, line)
		}
	}
	for table, columns := range map[string][]string{
		"requests": {"created_at", "updated_at"},
		"outbox":   {"next_attempt_at", "created_at", "updated_at"},
	} {
		for _, column := range columns {
			if line := columnLine(t, blocks[table], column); !strings.Contains(line, "NOT NULL") {
				t.Fatalf("%s.%s must be NOT NULL, got %q", table, column, line)
			}
		}
	}

	// Nullable time columns: NULL means "not set".
	for table, columns := range map[string][]string{
		"requests": {"reserved_at", "reservation_expires_at", "deadline"},
		"attempts": {"started_at", "finished_at"},
	} {
		for _, column := range columns {
			if line := columnLine(t, blocks[table], column); strings.Contains(line, "NOT NULL") {
				t.Fatalf("%s.%s must be nullable, got %q", table, column, line)
			}
		}
	}

	// Reconciling a health probe may have no local request or attempt
	// reference, so both columns must accept NULL.
	for _, column := range []string{"request_id", "attempt_id"} {
		if line := columnLine(t, blocks["reconciliations"], column); strings.Contains(line, "NOT NULL") {
			t.Fatalf("reconciliations.%s must be nullable, got %q", column, line)
		}
	}

	// Primary keys and foreign key.
	for table, column := range map[string]string{
		"requests":        "request_id",
		"attempts":        "attempt_id",
		"settlements":     "settlement_id",
		"outbox":          "idempotency_key",
		"reconciliations": "id",
	} {
		if line := columnLine(t, blocks[table], column); !strings.Contains(line, "PRIMARY KEY") {
			t.Fatalf("%s.%s must be PRIMARY KEY, got %q", table, column, line)
		}
	}
	if line := columnLine(t, blocks["attempts"], "request_id"); !strings.Contains(line, "REFERENCES requests") {
		t.Fatalf("attempts.request_id must reference requests, got %q", line)
	}

	// Uniqueness rules.
	if !strings.Contains(schema, "ON requests (subject_ref, client_idempotency_key)") {
		t.Fatalf("missing unique index on (subject_ref, client_idempotency_key)")
	}
	if !strings.Contains(schema, "WHERE client_idempotency_key <> ''") {
		t.Fatalf("client idempotency key unique index must ignore empty keys")
	}
	for _, column := range []string{"request_id", "idempotency_key"} {
		if line := columnLine(t, blocks["settlements"], column); !strings.Contains(line, "UNIQUE") {
			t.Fatalf("settlements.%s must be UNIQUE, got %q", column, line)
		}
	}
	if !strings.Contains(schema, "ON outbox (state, next_attempt_at)") {
		t.Fatalf("missing outbox (state, next_attempt_at) index")
	}
}

func tableBlock(t *testing.T, schema, table string) string {
	t.Helper()
	marker := "CREATE TABLE IF NOT EXISTS " + table + " ("
	start := strings.Index(schema, marker)
	if start < 0 {
		t.Fatalf("table %q not found in schema", table)
	}
	rest := schema[start:]
	end := strings.Index(rest, "\n);")
	if end < 0 {
		t.Fatalf("table %q has no closing parenthesis", table)
	}
	return rest[:end]
}

func columnLine(t *testing.T, block, column string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(column) + `\s+[^\n]*$`)
	line := re.FindString(block)
	if line == "" {
		t.Fatalf("column %q not found in block:\n%s", column, block)
	}
	return line
}

// --- integration test helpers --------------------------------------------

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skip(testDSNEnv + " not set")
	}
	return dsn
}

// testStore opens the pool, applies migrations and clears all business tables
// so tests do not see each other's rows. Tests run sequentially.
func testStore(t *testing.T, opts ...Option) *Store {
	t.Helper()
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := New(ctx, dsn, opts...)
	if err != nil {
		t.Fatalf("postgres.New: %v", err)
	}
	t.Cleanup(s.Close)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`TRUNCATE TABLE requests, attempts, settlements, outbox, reconciliations RESTART IDENTITY`,
	); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return s
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// testClock is a controllable store clock.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(now time.Time) *testClock { return &testClock{now: now} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func int64Ptr(v int64) *int64 { return &v }

func timePtr(t time.Time) *time.Time { return &t }

// microTime returns a fixed UTC time truncated to the microsecond precision
// PostgreSQL timestamptz preserves.
func microTime(year int, month time.Month, day, hour, min, sec, micro int) time.Time {
	return time.Date(year, month, day, hour, min, sec, micro*1000, time.UTC)
}

func reachAttemptInProgress(t *testing.T, s *Store, requestID string) {
	t.Helper()
	ctx := context.Background()
	for _, state := range []usage.RequestState{
		usage.RequestReservePending,
		usage.RequestReserved,
		usage.RequestAttemptInProgress,
	} {
		err := s.Commit(ctx, func(tx usage.Tx) error {
			current, ok, err := tx.GetRequest(requestID)
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("test: request missing")
			}
			current.State = state
			return tx.PutRequest(current)
		})
		if err != nil {
			t.Fatalf("advance to %s: %v", state, err)
		}
	}
}

func baseRequest(requestID string) usage.Request {
	return usage.Request{
		RequestID:     requestID,
		SubjectRef:    "subject-1",
		Model:         "placeholder-chat",
		ConfigVersion: "cfg-1",
		State:         usage.RequestReceived,
		Currency:      "CREDIT",
		MarginStatus:  usage.MarginIncomplete,
		ChargeStatus:  usage.ChargePending,
	}
}

func requireTimeEqual(t *testing.T, label string, got, want time.Time) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func requireInt64Ptr(t *testing.T, label string, got, want *int64) {
	t.Helper()
	switch {
	case got == nil && want == nil:
		return
	case got == nil || want == nil:
		t.Fatalf("%s = %v, want %v", label, formatPtr(got), formatPtr(want))
	case *got != *want:
		t.Fatalf("%s = %d, want %d", label, *got, *want)
	}
}

func formatPtr(v *int64) string {
	if v == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%d", *v)
}

func countRows(t *testing.T, s *Store, table string) int64 {
	t.Helper()
	var n int64
	if err := s.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func readOutboxRow(t *testing.T, s *Store, key string) (usage.OutboxState, int, string, time.Time) {
	t.Helper()
	var (
		state     usage.OutboxState
		attempts  int
		lastError string
		next      time.Time
	)
	if err := s.pool.QueryRow(context.Background(),
		`SELECT state, attempts, last_error, next_attempt_at FROM outbox WHERE idempotency_key = $1`,
		key,
	).Scan(&state, &attempts, &lastError, &next); err != nil {
		t.Fatalf("read outbox %s: %v", key, err)
	}
	return state, attempts, lastError, next
}

// --- construction and migrations -----------------------------------------

func TestNewRejectsEmptyDSN(t *testing.T) {
	if _, err := New(context.Background(), "   "); err == nil {
		t.Fatal("New with blank DSN = nil error, want error")
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)
	entries, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}
	if len(entries) < 2 {
		t.Fatalf("embedded migrations = %d, want the full set", len(entries))
	}
	var before int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&before); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if before != int64(len(entries)) {
		t.Fatalf("schema_migrations rows = %d, want %d embedded files", before, len(entries))
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var applied int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if applied != before {
		t.Fatalf("schema_migrations rows = %d after second Migrate, want %d", applied, before)
	}
}

// --- request CRUD ---------------------------------------------------------

func TestCreateAndGetRequestRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	created := microTime(2026, time.February, 3, 4, 5, 6, 789123)
	r := usage.Request{
		RequestID:              "req-full",
		ClientIdempotencyKey:   "client-key-full",
		SubjectRef:             "subject-1",
		Model:                  "placeholder-chat",
		ConfigVersion:          "cfg-1",
		State:                  usage.RequestReserved,
		Currency:               "CREDIT",
		ReservationID:          "resv-1",
		ReservedAmountMinor:    int64Ptr(2500),
		ReservedAt:             timePtr(created.Add(-time.Minute)),
		ReservationExpiresAt:   timePtr(created.Add(time.Hour)),
		DownstreamRevenueMinor: int64Ptr(2400),
		UpstreamCostMinor:      int64Ptr(2000),
		MarginStatus:           usage.MarginComplete,
		ChargeStatus:           usage.ChargePending,
		ErrorCode:              "code-1",
		CreatedAt:              created,
		UpdatedAt:              created,
		Deadline:               created.Add(2 * time.Minute),
	}
	if err := s.CreateRequest(ctx, r); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}

	got, ok, err := s.GetRequest(ctx, r.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if !ok {
		t.Fatal("GetRequest ok = false, want true")
	}
	if got.RequestID != r.RequestID || got.ClientIdempotencyKey != r.ClientIdempotencyKey ||
		got.SubjectRef != r.SubjectRef || got.Model != r.Model || got.ConfigVersion != r.ConfigVersion ||
		got.State != r.State || got.Currency != r.Currency || got.ReservationID != r.ReservationID ||
		got.MarginStatus != r.MarginStatus || got.ChargeStatus != r.ChargeStatus || got.ErrorCode != r.ErrorCode {
		t.Fatalf("request scalar fields did not round trip: %+v", got)
	}
	requireInt64Ptr(t, "reserved_amount_minor", got.ReservedAmountMinor, r.ReservedAmountMinor)
	requireInt64Ptr(t, "downstream_revenue_minor", got.DownstreamRevenueMinor, r.DownstreamRevenueMinor)
	requireInt64Ptr(t, "upstream_cost_minor", got.UpstreamCostMinor, r.UpstreamCostMinor)
	requireTimeEqual(t, "created_at", got.CreatedAt, created)
	requireTimeEqual(t, "updated_at", got.UpdatedAt, created)
	requireTimeEqual(t, "reserved_at", *got.ReservedAt, *r.ReservedAt)
	requireTimeEqual(t, "reservation_expires_at", *got.ReservationExpiresAt, *r.ReservationExpiresAt)
	requireTimeEqual(t, "deadline", got.Deadline, r.Deadline)

	if _, ok, err := s.GetRequest(ctx, "req-missing"); err != nil || ok {
		t.Fatalf("GetRequest(missing) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}

func TestCreateRequestUniqueness(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	r1 := baseRequest("req-1")
	r1.ClientIdempotencyKey = "key-1"
	if err := s.CreateRequest(ctx, r1); err != nil {
		t.Fatalf("CreateRequest(req-1): %v", err)
	}
	if err := s.CreateRequest(ctx, r1); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("duplicate request id error = %v, want ErrAlreadyExists", err)
	}
	r2 := baseRequest("req-2")
	r2.ClientIdempotencyKey = "key-1"
	if err := s.CreateRequest(ctx, r2); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("duplicate client key error = %v, want ErrAlreadyExists", err)
	}

	// The same client key is fine under a different subject.
	r3 := baseRequest("req-3")
	r3.SubjectRef = "subject-2"
	r3.ClientIdempotencyKey = "key-1"
	if err := s.CreateRequest(ctx, r3); err != nil {
		t.Fatalf("same client key other subject: %v", err)
	}

	// Empty client keys never collide.
	for _, id := range []string{"req-4", "req-5"} {
		if err := s.CreateRequest(ctx, baseRequest(id)); err != nil {
			t.Fatalf("empty client key %s: %v", id, err)
		}
	}
}

func TestFindRequestByClientKey(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	r := baseRequest("req-find")
	r.ClientIdempotencyKey = "find-key"
	if err := s.CreateRequest(ctx, r); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}

	got, ok, err := s.FindRequestByClientKey(ctx, "subject-1", "find-key")
	if err != nil || !ok || got.RequestID != r.RequestID {
		t.Fatalf("FindRequestByClientKey = (%+v, %v, %v), want request %s", got, ok, err, r.RequestID)
	}
	if _, ok, err := s.FindRequestByClientKey(ctx, "other-subject", "find-key"); err != nil || ok {
		t.Fatalf("FindRequestByClientKey(other subject) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := s.FindRequestByClientKey(ctx, "subject-1", ""); err != nil || ok {
		t.Fatalf("FindRequestByClientKey(empty key) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := s.FindRequestByClientKey(ctx, "subject-1", "unknown"); err != nil || ok {
		t.Fatalf("FindRequestByClientKey(unknown) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}

func TestNullAmountsRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	r := baseRequest("req-null")
	if err := s.CreateRequest(ctx, r); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	got, ok, err := s.GetRequest(ctx, r.RequestID)
	if err != nil || !ok {
		t.Fatalf("GetRequest = (ok=%v, err=%v)", ok, err)
	}
	if got.ReservedAmountMinor != nil || got.DownstreamRevenueMinor != nil || got.UpstreamCostMinor != nil {
		t.Fatalf("unknown amounts must stay nil, got %v/%v/%v",
			formatPtr(got.ReservedAmountMinor), formatPtr(got.DownstreamRevenueMinor), formatPtr(got.UpstreamCostMinor))
	}
	if got.ReservedAt != nil || got.ReservationExpiresAt != nil || !got.Deadline.IsZero() {
		t.Fatalf("unset timestamps must read back as zero, got %v/%v/%v",
			got.ReservedAt, got.ReservationExpiresAt, got.Deadline)
	}

	// A known zero amount must stay a non-nil zero, not NULL.
	if _, err := s.UpdateRequest(ctx, r.RequestID, func(next *usage.Request) error {
		next.State = usage.RequestReservePending
		next.ReservedAmountMinor = int64Ptr(0)
		return nil
	}); err != nil {
		t.Fatalf("UpdateRequest: %v", err)
	}
	got, _, err = s.GetRequest(ctx, r.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	requireInt64Ptr(t, "reserved_amount_minor", got.ReservedAmountMinor, int64Ptr(0))
	if got.DownstreamRevenueMinor != nil || got.UpstreamCostMinor != nil {
		t.Fatalf("downstream/upstream cost must stay nil, got %v/%v",
			formatPtr(got.DownstreamRevenueMinor), formatPtr(got.UpstreamCostMinor))
	}
}

// --- UpdateRequest --------------------------------------------------------

func TestUpdateRequestValidatesTransition(t *testing.T) {
	clock := newTestClock(microTime(2026, time.March, 1, 10, 0, 0, 0))
	s := testStore(t, WithClock(clock.Now))
	ctx := testCtx(t)

	req := baseRequest("req-update")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}

	clock.Advance(2 * time.Second)
	reservedAt := clock.Now()
	next, err := s.UpdateRequest(ctx, req.RequestID, func(r *usage.Request) error {
		r.State = usage.RequestReservePending
		r.ReservedAmountMinor = int64Ptr(1234)
		r.ReservedAt = &reservedAt
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateRequest: %v", err)
	}
	if next.State != usage.RequestReservePending {
		t.Fatalf("state = %s, want %s", next.State, usage.RequestReservePending)
	}
	requireInt64Ptr(t, "reserved_amount_minor", next.ReservedAmountMinor, int64Ptr(1234))
	requireTimeEqual(t, "created_at", next.CreatedAt, clock.Now().Add(-2*time.Second))
	requireTimeEqual(t, "updated_at", next.UpdatedAt, clock.Now())

	persisted, ok, err := s.GetRequest(ctx, req.RequestID)
	if err != nil || !ok {
		t.Fatalf("GetRequest = (ok=%v, err=%v)", ok, err)
	}
	if persisted.State != usage.RequestReservePending {
		t.Fatalf("persisted state = %s, want %s", persisted.State, usage.RequestReservePending)
	}
	requireInt64Ptr(t, "persisted reserved_amount_minor", persisted.ReservedAmountMinor, int64Ptr(1234))
	requireTimeEqual(t, "persisted updated_at", persisted.UpdatedAt, clock.Now())

	// Invalid transitions are rejected and leave the row untouched.
	if _, err := s.UpdateRequest(ctx, req.RequestID, func(r *usage.Request) error {
		r.State = usage.RequestSettled
		return nil
	}); !errors.Is(err, usage.ErrInvalidTransition) {
		t.Fatalf("invalid transition error = %v, want ErrInvalidTransition", err)
	}
	persisted, _, err = s.GetRequest(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if persisted.State != usage.RequestReservePending {
		t.Fatalf("state after rejected transition = %s, want %s", persisted.State, usage.RequestReservePending)
	}

	// A mutator error is returned unchanged and writes nothing.
	if _, err := s.UpdateRequest(ctx, req.RequestID, func(*usage.Request) error {
		return errMutate
	}); !errors.Is(err, errMutate) {
		t.Fatalf("mutate error = %v, want %v", err, errMutate)
	}

	// Changing the request id is a conflict.
	if _, err := s.UpdateRequest(ctx, req.RequestID, func(r *usage.Request) error {
		r.RequestID = "other-id"
		return nil
	}); !errors.Is(err, usage.ErrConflict) {
		t.Fatalf("request id change error = %v, want ErrConflict", err)
	}

	// A missing request is not found.
	if _, err := s.UpdateRequest(ctx, "req-missing", func(*usage.Request) error { return nil }); !errors.Is(err, usage.ErrNotFound) {
		t.Fatalf("UpdateRequest(missing) error = %v, want ErrNotFound", err)
	}
}

// --- attempts -------------------------------------------------------------

func TestAttemptsRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-attempts")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	started := microTime(2026, time.April, 2, 8, 0, 0, 0)
	finished := started.Add(1500 * time.Millisecond)

	attempts := []usage.Attempt{
		{
			AttemptID:  "att-1",
			RequestID:  req.RequestID,
			UpstreamID: "up-1",
			Model:      "placeholder-chat",
			Phase:      usage.PhaseExecutionUnknown,
			HTTPStatus: 0,
			CostStatus: usage.CostUnknown,
			ErrorClass: "timeout",
			ErrorCode:  "upstream_timeout",
			LatencyMS:  1500,
			StartedAt:  started,
			FinishedAt: finished,
		},
		{
			AttemptID:         "att-2",
			RequestID:         req.RequestID,
			UpstreamID:        "up-2",
			Model:             "placeholder-chat",
			Phase:             usage.PhaseCompleted,
			HTTPStatus:        200,
			InputTokens:       1000,
			OutputTokens:      500,
			CacheReadTokens:   10,
			CacheWriteTokens:  20,
			UpstreamCostMinor: int64Ptr(0),
			CostStatus:        usage.CostKnown,
			LatencyMS:         320,
			StartedAt:         started.Add(2 * time.Second),
		},
		{
			AttemptID:  "att-3",
			RequestID:  req.RequestID,
			UpstreamID: "up-3",
			Phase:      usage.PhasePreConnectFailed,
			CostStatus: usage.CostNotApplicable,
			ErrorClass: "connect",
			StartedAt:  started.Add(3 * time.Second),
		},
	}
	for _, a := range attempts {
		if err := s.AppendAttempt(ctx, a); err != nil {
			t.Fatalf("AppendAttempt(%s): %v", a.AttemptID, err)
		}
	}

	got, err := s.ListAttempts(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("ListAttempts: %v", err)
	}
	if len(got) != len(attempts) {
		t.Fatalf("ListAttempts len = %d, want %d", len(got), len(attempts))
	}
	for i, want := range attempts {
		have := got[i]
		if have.AttemptID != want.AttemptID {
			t.Fatalf("attempt[%d] = %s, want %s (insertion order)", i, have.AttemptID, want.AttemptID)
		}
		if have.Phase != want.Phase || have.HTTPStatus != want.HTTPStatus ||
			have.InputTokens != want.InputTokens || have.OutputTokens != want.OutputTokens ||
			have.CacheReadTokens != want.CacheReadTokens || have.CacheWriteTokens != want.CacheWriteTokens ||
			have.CostStatus != want.CostStatus || have.ErrorClass != want.ErrorClass ||
			have.ErrorCode != want.ErrorCode || have.LatencyMS != want.LatencyMS {
			t.Fatalf("attempt[%d] did not round trip: %+v", i, have)
		}
		requireInt64Ptr(t, fmt.Sprintf("attempt[%d].upstream_cost_minor", i), have.UpstreamCostMinor, want.UpstreamCostMinor)
		requireTimeEqual(t, fmt.Sprintf("attempt[%d].started_at", i), have.StartedAt, want.StartedAt)
		if want.FinishedAt.IsZero() {
			if !have.FinishedAt.IsZero() {
				t.Fatalf("attempt[%d].finished_at = %v, want zero", i, have.FinishedAt)
			}
		} else {
			requireTimeEqual(t, fmt.Sprintf("attempt[%d].finished_at", i), have.FinishedAt, want.FinishedAt)
		}
	}

	// A missing request is a foreign-key violation.
	orphan := usage.Attempt{AttemptID: "att-orphan", RequestID: "req-missing", Phase: usage.PhaseCompleted, CostStatus: usage.CostKnown}
	if err := s.AppendAttempt(ctx, orphan); !errors.Is(err, usage.ErrNotFound) {
		t.Fatalf("AppendAttempt(orphan) error = %v, want ErrNotFound", err)
	}

	// Attempt ids are unique.
	if err := s.AppendAttempt(ctx, attempts[0]); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("duplicate attempt id error = %v, want ErrAlreadyExists", err)
	}

	// No attempts for an unknown request.
	empty, err := s.ListAttempts(ctx, "req-missing")
	if err != nil {
		t.Fatalf("ListAttempts(missing): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("ListAttempts(missing) = %d rows, want 0", len(empty))
	}
}

// --- reconciliation -------------------------------------------------------

func TestReconciliationAndCounts(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-reconcile")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	created := microTime(2026, time.May, 5, 9, 0, 0, 0)
	if err := s.AddReconciliation(ctx, usage.ReconciliationItem{
		RequestID: req.RequestID,
		AttemptID: "att-1",
		Kind:      usage.ReconcileUnknownCost,
		Detail:    "usage missing",
		CreatedAt: created,
	}); err != nil {
		t.Fatalf("AddReconciliation: %v", err)
	}
	// A health probe has no local request or attempt reference.
	if err := s.AddReconciliation(ctx, usage.ReconciliationItem{
		Kind:   usage.ReconcileProbeCost,
		Detail: "probe may have been charged",
	}); err != nil {
		t.Fatalf("AddReconciliation(probe): %v", err)
	}

	counts, err := s.Counts(ctx)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.ReconciliationPending != 2 {
		t.Fatalf("reconciliation count = %d, want 2", counts.ReconciliationPending)
	}
	if counts.OutboxPending != 0 {
		t.Fatalf("outbox pending = %d, want 0", counts.OutboxPending)
	}
}

// --- Commit ---------------------------------------------------------------

func TestCommitIsAtomicOnFunctionError(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-commit-rollback")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	// settle_pending is only reachable from attempt_in_progress. The rollback
	// under test is a legal transition that then fails, not a skipped one.
	reachAttemptInProgress(t, s, req.RequestID)
	created := microTime(2026, time.June, 6, 7, 8, 9, 0)
	outbox := usage.OutboxItem{
		IdempotencyKey: "settle:req-commit-rollback",
		RequestID:      req.RequestID,
		Op:             usage.OutboxOpSettle,
		ReservationID:  "resv-1",
		SettlementID:   "set-1",
		AmountMinor:    int64Ptr(2400),
		Currency:       "CREDIT",
		NextAttemptAt:  created,
		CreatedAt:      created,
	}
	settlement := usage.Settlement{
		SettlementID:   "set-1",
		RequestID:      req.RequestID,
		ReservationID:  "resv-1",
		IdempotencyKey: "settle:req-commit-rollback",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		Status:         usage.ChargeSettled,
		CreatedAt:      created,
	}
	attempt := usage.Attempt{
		AttemptID:  "att-commit",
		RequestID:  req.RequestID,
		Phase:      usage.PhaseCompleted,
		CostStatus: usage.CostKnown,
		StartedAt:  created,
	}

	err := s.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(req.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("test: request missing in transaction")
		}
		current.State = usage.RequestSettlePending
		current.DownstreamRevenueMinor = int64Ptr(2400)
		if err := tx.PutRequest(current); err != nil {
			return err
		}
		if err := tx.AppendAttempt(attempt); err != nil {
			return err
		}
		if err := tx.PutSettlement(settlement); err != nil {
			return err
		}
		if err := tx.PutOutbox(outbox); err != nil {
			return err
		}
		if err := tx.PutReconciliation(usage.ReconciliationItem{
			RequestID: req.RequestID,
			Kind:      usage.ReconcileLateSettlement,
			CreatedAt: created,
		}); err != nil {
			return err
		}
		return errMutate
	})
	if !errors.Is(err, errMutate) {
		t.Fatalf("Commit error = %v, want %v", err, errMutate)
	}

	persisted, ok, err := s.GetRequest(ctx, req.RequestID)
	if err != nil || !ok {
		t.Fatalf("GetRequest = (ok=%v, err=%v)", ok, err)
	}
	if persisted.State != usage.RequestAttemptInProgress {
		t.Fatalf("state after rollback = %s, want %s", persisted.State, usage.RequestAttemptInProgress)
	}
	requireInt64Ptr(t, "downstream_revenue_minor after rollback", persisted.DownstreamRevenueMinor, nil)
	if n := countRows(t, s, "attempts"); n != 0 {
		t.Fatalf("attempts after rollback = %d, want 0", n)
	}
	if n := countRows(t, s, "settlements"); n != 0 {
		t.Fatalf("settlements after rollback = %d, want 0", n)
	}
	counts, err := s.Counts(ctx)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.OutboxPending != 0 || counts.ReconciliationPending != 0 {
		t.Fatalf("backlog after rollback = %+v, want zero", counts)
	}

	// The same transaction now succeeds and every record becomes visible.
	if err := s.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(req.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("test: request missing in transaction")
		}
		current.State = usage.RequestSettlePending
		current.DownstreamRevenueMinor = int64Ptr(2400)
		if err := tx.PutRequest(current); err != nil {
			return err
		}
		if err := tx.AppendAttempt(attempt); err != nil {
			return err
		}
		if err := tx.PutSettlement(settlement); err != nil {
			return err
		}
		if err := tx.PutOutbox(outbox); err != nil {
			return err
		}
		return tx.PutReconciliation(usage.ReconciliationItem{
			RequestID: req.RequestID,
			Kind:      usage.ReconcileLateSettlement,
			CreatedAt: created,
		})
	}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	persisted, _, err = s.GetRequest(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if persisted.State != usage.RequestSettlePending {
		t.Fatalf("state after commit = %s, want %s", persisted.State, usage.RequestSettlePending)
	}
	if n := countRows(t, s, "attempts"); n != 1 {
		t.Fatalf("attempts after commit = %d, want 1", n)
	}
	if n := countRows(t, s, "settlements"); n != 1 {
		t.Fatalf("settlements after commit = %d, want 1", n)
	}
	counts, err = s.Counts(ctx)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.OutboxPending != 1 || counts.ReconciliationPending != 1 {
		t.Fatalf("backlog after commit = %+v, want 1/1", counts)
	}
}

func TestCommitRejectsInvalidTransition(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-commit-transition")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	err := s.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(req.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("test: request missing in transaction")
		}
		current.State = usage.RequestSettled
		return tx.PutRequest(current)
	})
	if !errors.Is(err, usage.ErrInvalidTransition) {
		t.Fatalf("Commit invalid transition error = %v, want ErrInvalidTransition", err)
	}
	persisted, _, err := s.GetRequest(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if persisted.State != usage.RequestReceived {
		t.Fatalf("state = %s, want %s", persisted.State, usage.RequestReceived)
	}
}

func TestCommitPutRequestRejectsMissingRequest(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)
	err := s.Commit(ctx, func(tx usage.Tx) error {
		missing, ok, err := tx.GetRequest("req-missing")
		if err != nil {
			return err
		}
		if ok {
			return errors.New("test: unexpected request")
		}
		missing.RequestID = "req-missing"
		missing.State = usage.RequestReceived
		return tx.PutRequest(missing)
	})
	if !errors.Is(err, usage.ErrNotFound) {
		t.Fatalf("PutRequest(missing) error = %v, want ErrNotFound", err)
	}
}

// --- uniqueness -----------------------------------------------------------

func TestSettlementUniqueness(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	r1 := baseRequest("req-settle-1")
	r2 := baseRequest("req-settle-2")
	for _, r := range []usage.Request{r1, r2} {
		if err := s.CreateRequest(ctx, r); err != nil {
			t.Fatalf("CreateRequest(%s): %v", r.RequestID, err)
		}
	}

	commitSettlement := func(settlement usage.Settlement) error {
		return s.Commit(ctx, func(tx usage.Tx) error {
			return tx.PutSettlement(settlement)
		})
	}

	if err := commitSettlement(usage.Settlement{
		SettlementID: "set-1", RequestID: r1.RequestID, IdempotencyKey: "settle:req-settle-1",
		AmountMinor: 100, Currency: "CREDIT", Status: usage.ChargeSettled,
	}); err != nil {
		t.Fatalf("first settlement: %v", err)
	}
	// One settlement per request.
	if err := commitSettlement(usage.Settlement{
		SettlementID: "set-2", RequestID: r1.RequestID, IdempotencyKey: "settle:req-settle-1:retry",
		AmountMinor: 100, Currency: "CREDIT", Status: usage.ChargeSettled,
	}); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("second settlement for request error = %v, want ErrAlreadyExists", err)
	}
	// settlement_id is globally unique.
	if err := commitSettlement(usage.Settlement{
		SettlementID: "set-1", RequestID: r2.RequestID, IdempotencyKey: "settle:req-settle-2",
		AmountMinor: 100, Currency: "CREDIT", Status: usage.ChargeSettled,
	}); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("duplicate settlement id error = %v, want ErrAlreadyExists", err)
	}
	// idempotency_key is globally unique.
	if err := commitSettlement(usage.Settlement{
		SettlementID: "set-3", RequestID: r2.RequestID, IdempotencyKey: "settle:req-settle-1",
		AmountMinor: 100, Currency: "CREDIT", Status: usage.ChargeSettled,
	}); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("duplicate idempotency key error = %v, want ErrAlreadyExists", err)
	}
	if n := countRows(t, s, "settlements"); n != 1 {
		t.Fatalf("settlements = %d, want 1", n)
	}
}

func TestOutboxIdempotencyKeyUnique(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-outbox-unique")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	item := usage.OutboxItem{
		IdempotencyKey: "settle:" + req.RequestID,
		RequestID:      req.RequestID,
		Op:             usage.OutboxOpSettle,
		NextAttemptAt:  microTime(2026, time.July, 7, 6, 5, 4, 0),
	}
	commit := func(item usage.OutboxItem) error {
		return s.Commit(ctx, func(tx usage.Tx) error { return tx.PutOutbox(item) })
	}
	if err := commit(item); err != nil {
		t.Fatalf("PutOutbox: %v", err)
	}
	if err := commit(item); !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("duplicate outbox key error = %v, want ErrAlreadyExists", err)
	}
	if n := countRows(t, s, "outbox"); n != 1 {
		t.Fatalf("outbox rows = %d, want 1", n)
	}
}

func TestCommitRollsBackOnConstraintError(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-rollback-constraint")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	reachAttemptInProgress(t, s, req.RequestID)
	item := usage.OutboxItem{
		IdempotencyKey: "settle:" + req.RequestID,
		RequestID:      req.RequestID,
		Op:             usage.OutboxOpSettle,
		NextAttemptAt:  microTime(2026, time.August, 8, 5, 4, 3, 0),
	}
	err := s.Commit(ctx, func(tx usage.Tx) error {
		current, ok, err := tx.GetRequest(req.RequestID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("test: request missing in transaction")
		}
		current.State = usage.RequestSettlePending
		if err := tx.PutRequest(current); err != nil {
			return err
		}
		if err := tx.PutOutbox(item); err != nil {
			return err
		}
		// Re-inserting the same key must fail and roll back the state change.
		return tx.PutOutbox(item)
	})
	if !errors.Is(err, usage.ErrAlreadyExists) {
		t.Fatalf("Commit error = %v, want ErrAlreadyExists", err)
	}
	persisted, _, err := s.GetRequest(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if persisted.State != usage.RequestAttemptInProgress {
		t.Fatalf("state after rollback = %s, want %s", persisted.State, usage.RequestAttemptInProgress)
	}
	if n := countRows(t, s, "outbox"); n != 0 {
		t.Fatalf("outbox rows after rollback = %d, want 0", n)
	}
}

// --- outbox pending / ack / fail -----------------------------------------

func TestPendingOutboxLimitAndOrdering(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)
	now := microTime(2026, time.September, 9, 12, 0, 0, 0)

	req := baseRequest("req-pending")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	items := []usage.OutboxItem{
		{ // newest due item
			IdempotencyKey: "settle:a", RequestID: req.RequestID, Op: usage.OutboxOpSettle,
			AmountMinor: int64Ptr(0), Currency: "CREDIT", CreatedAt: now, NextAttemptAt: now,
		},
		{ // oldest due item
			IdempotencyKey: "settle:b", RequestID: req.RequestID, Op: usage.OutboxOpSettle,
			AmountMinor: int64Ptr(100), Currency: "CREDIT", CreatedAt: now.Add(-2 * time.Second), NextAttemptAt: now,
		},
		{ // middle due item
			IdempotencyKey: "settle:c", RequestID: req.RequestID, Op: usage.OutboxOpSettle,
			AmountMinor: nil, Currency: "CREDIT", CreatedAt: now.Add(-time.Second), NextAttemptAt: now,
		},
		{ // acked rows are not pending
			IdempotencyKey: "settle:acked", RequestID: req.RequestID, Op: usage.OutboxOpSettle,
			State: usage.OutboxStateAcked, CreatedAt: now.Add(-3 * time.Second), NextAttemptAt: now,
		},
		{ // not due yet
			IdempotencyKey: "settle:future", RequestID: req.RequestID, Op: usage.OutboxOpSettle,
			CreatedAt: now.Add(-4 * time.Second), NextAttemptAt: now.Add(time.Hour),
		},
	}
	if err := s.Commit(ctx, func(tx usage.Tx) error {
		for _, item := range items {
			if err := tx.PutOutbox(item); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Commit outbox items: %v", err)
	}

	got, err := s.PendingOutbox(ctx, now, 2)
	if err != nil {
		t.Fatalf("PendingOutbox: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("PendingOutbox(limit 2) returned %d rows, want 2", len(got))
	}
	if got[0].IdempotencyKey != "settle:b" || got[1].IdempotencyKey != "settle:c" {
		t.Fatalf("PendingOutbox order = %s, %s; want settle:b, settle:c", got[0].IdempotencyKey, got[1].IdempotencyKey)
	}
	requireInt64Ptr(t, "settle:b amount", got[0].AmountMinor, int64Ptr(100))
	requireInt64Ptr(t, "settle:c amount", got[1].AmountMinor, nil)
	requireTimeEqual(t, "settle:b next_attempt_at", got[0].NextAttemptAt, now)

	all, err := s.PendingOutbox(ctx, now, 10)
	if err != nil {
		t.Fatalf("PendingOutbox(limit 10): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("PendingOutbox(limit 10) returned %d rows, want 3", len(all))
	}
	if all[0].IdempotencyKey != "settle:b" || all[1].IdempotencyKey != "settle:c" || all[2].IdempotencyKey != "settle:a" {
		t.Fatalf("PendingOutbox order = %s, %s, %s", all[0].IdempotencyKey, all[1].IdempotencyKey, all[2].IdempotencyKey)
	}

	if empty, err := s.PendingOutbox(ctx, now, 0); err != nil || len(empty) != 0 {
		t.Fatalf("PendingOutbox(limit 0) = (%v, %v), want empty", empty, err)
	}

	counts, err := s.Counts(ctx)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.OutboxPending != 4 {
		t.Fatalf("outbox pending = %d, want 4 (acked excluded)", counts.OutboxPending)
	}
}

func TestAckAndFailOutbox(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)
	now := microTime(2026, time.October, 10, 11, 0, 0, 0)

	req := baseRequest("req-ack")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	insert := func(key string, state usage.OutboxState) {
		t.Helper()
		if err := s.Commit(ctx, func(tx usage.Tx) error {
			return tx.PutOutbox(usage.OutboxItem{
				IdempotencyKey: key,
				RequestID:      req.RequestID,
				Op:             usage.OutboxOpSettle,
				State:          state,
				NextAttemptAt:  now,
				CreatedAt:      now,
			})
		}); err != nil {
			t.Fatalf("PutOutbox(%s): %v", key, err)
		}
	}
	insert("settle:ack", usage.OutboxStatePending)
	insert("settle:fail", usage.OutboxStatePending)
	insert("settle:terminal", usage.OutboxStatePending)

	// Ack one row.
	if err := s.Commit(ctx, func(tx usage.Tx) error { return tx.AckOutbox("settle:ack") }); err != nil {
		t.Fatalf("AckOutbox: %v", err)
	}
	state, _, _, _ := readOutboxRow(t, s, "settle:ack")
	if state != usage.OutboxStateAcked {
		t.Fatalf("acked state = %s, want %s", state, usage.OutboxStateAcked)
	}
	// Acking a missing row fails.
	if err := s.Commit(ctx, func(tx usage.Tx) error { return tx.AckOutbox("settle:missing") }); !errors.Is(err, usage.ErrNotFound) {
		t.Fatalf("AckOutbox(missing) error = %v, want ErrNotFound", err)
	}

	// A non-terminal failure stays pending and is rescheduled.
	next := now.Add(30 * time.Second)
	if err := s.Commit(ctx, func(tx usage.Tx) error {
		return tx.FailOutbox("settle:fail", false, "platform unavailable", next)
	}); err != nil {
		t.Fatalf("FailOutbox: %v", err)
	}
	state, attempts, lastError, nextAt := readOutboxRow(t, s, "settle:fail")
	if state != usage.OutboxStatePending {
		t.Fatalf("failed state = %s, want %s", state, usage.OutboxStatePending)
	}
	if attempts != 1 || lastError != "platform unavailable" {
		t.Fatalf("failure = attempts %d lastError %q, want 1 / %q", attempts, lastError, "platform unavailable")
	}
	requireTimeEqual(t, "next_attempt_at", nextAt, next)

	// A terminal failure stops the row.
	if err := s.Commit(ctx, func(tx usage.Tx) error {
		return tx.FailOutbox("settle:terminal", true, "rejected", now)
	}); err != nil {
		t.Fatalf("FailOutbox(terminal): %v", err)
	}
	state, _, _, _ = readOutboxRow(t, s, "settle:terminal")
	if state != usage.OutboxStateTerminal {
		t.Fatalf("terminal state = %s, want %s", state, usage.OutboxStateTerminal)
	}
	if err := s.Commit(ctx, func(tx usage.Tx) error {
		return tx.FailOutbox("settle:missing", true, "x", now)
	}); !errors.Is(err, usage.ErrNotFound) {
		t.Fatalf("FailOutbox(missing) error = %v, want ErrNotFound", err)
	}

	counts, err := s.Counts(ctx)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	// acked + terminal rows are not pending; the rescheduled row still is.
	if counts.OutboxPending != 1 {
		t.Fatalf("outbox pending = %d, want 1", counts.OutboxPending)
	}
}

// --- concurrency ----------------------------------------------------------

func TestConcurrentStateTransition(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-concurrent-state")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}

	const goroutines = 2
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = s.Commit(ctx, func(tx usage.Tx) error {
				current, ok, err := tx.GetRequest(req.RequestID)
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("test: request missing")
				}
				// Mimic a caller that only accepts the transition from the
				// state it originally observed. The row lock serialises the
				// two transactions, so the loser observes the committed state
				// and must fail instead of silently overwriting it.
				if current.State != usage.RequestReceived {
					return fmt.Errorf("%w: already %s", usage.ErrInvalidTransition, current.State)
				}
				current.State = usage.RequestReservePending
				return tx.PutRequest(current)
			})
		}(i)
	}
	wg.Wait()

	successes := 0
	for i, err := range errs {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, usage.ErrInvalidTransition) {
			t.Fatalf("goroutine %d error = %v, want nil or ErrInvalidTransition", i, err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful transitions = %d, want exactly 1", successes)
	}
	persisted, _, err := s.GetRequest(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	if persisted.State != usage.RequestReservePending {
		t.Fatalf("state = %s, want %s", persisted.State, usage.RequestReservePending)
	}
}

func TestConcurrentSettlementOnlyOneWins(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-concurrent-settle")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}

	const goroutines = 2
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = s.Commit(ctx, func(tx usage.Tx) error {
				return tx.PutSettlement(usage.Settlement{
					SettlementID:   fmt.Sprintf("set-%d", i),
					RequestID:      req.RequestID,
					ReservationID:  "resv-1",
					IdempotencyKey: fmt.Sprintf("settle:%s:%d", req.RequestID, i),
					AmountMinor:    2400,
					Currency:       "CREDIT",
					Status:         usage.ChargeSettled,
				})
			})
		}(i)
	}
	wg.Wait()

	successes := 0
	for i, err := range errs {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, usage.ErrAlreadyExists) {
			t.Fatalf("goroutine %d error = %v, want nil or ErrAlreadyExists", i, err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful settlements = %d, want exactly 1", successes)
	}
	if n := countRows(t, s, "settlements"); n != 1 {
		t.Fatalf("settlements = %d, want 1", n)
	}
}

func TestConcurrentOutboxSameKeyOnlyOneWins(t *testing.T) {
	s := testStore(t)
	ctx := testCtx(t)

	req := baseRequest("req-concurrent-outbox")
	if err := s.CreateRequest(ctx, req); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	item := usage.OutboxItem{
		IdempotencyKey: "settle:" + req.RequestID,
		RequestID:      req.RequestID,
		Op:             usage.OutboxOpSettle,
		NextAttemptAt:  microTime(2026, time.November, 11, 10, 0, 0, 0),
	}

	const goroutines = 2
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = s.Commit(ctx, func(tx usage.Tx) error { return tx.PutOutbox(item) })
		}(i)
	}
	wg.Wait()

	successes := 0
	for i, err := range errs {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, usage.ErrAlreadyExists) {
			t.Fatalf("goroutine %d error = %v, want nil or ErrAlreadyExists", i, err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful outbox inserts = %d, want exactly 1", successes)
	}
	if n := countRows(t, s, "outbox"); n != 1 {
		t.Fatalf("outbox rows = %d, want 1", n)
	}
}

// TestMigrationFilesIncludeAllTables is a small guard that the embedded FS
// holds readable, non-empty SQL and not just filenames.
func TestMigrationFilesIncludeAllTables(t *testing.T) {
	entries, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatalf("glob migrations: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no embedded migration files")
	}
	for _, name := range entries {
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if len(strings.TrimSpace(string(body))) == 0 {
			t.Fatalf("migration %s is empty", name)
		}
	}
}
