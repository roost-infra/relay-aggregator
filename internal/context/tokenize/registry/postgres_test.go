package registry

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/migrations"
)

func TestSplitCalibrationKey(t *testing.T) {
	provider, model, protocol, ok := splitCalibrationKey(CalibrationKey(" Anthropic ", "Claude-3", "Messages"))
	if !ok || provider != "anthropic" || model != "claude-3" || protocol != "messages" {
		t.Fatalf("split = %q/%q/%q/%v", provider, model, protocol, ok)
	}
	// The aggregate key (empty protocol) is valid.
	if _, _, protocol, ok := splitCalibrationKey("anthropic|claude-3|"); !ok || protocol != "" {
		t.Fatalf("aggregate key rejected: %q ok=%v", protocol, ok)
	}
	for _, key := range []string{"", "provider", "provider|model", "|model|chat"} {
		if _, _, _, ok := splitCalibrationKey(key); ok {
			t.Errorf("key %q should be rejected", key)
		}
	}
}

func TestCalibrationStatementsStatic(t *testing.T) {
	sql := newCalibrationStatements(DefaultCalibrationSchema)
	for name, stmt := range map[string]string{"load": sql.load, "save": sql.save} {
		if strings.TrimSpace(stmt) == "" {
			t.Errorf("%s is empty", name)
			continue
		}
		if !strings.Contains(stmt, DefaultCalibrationSchema+".context_calibrations") {
			t.Errorf("%s is not schema-qualified: %s", name, stmt)
		}
		if strings.Contains(stmt, "?") || strings.Contains(stmt, "%s") {
			t.Errorf("%s does not use pgx placeholders: %s", name, stmt)
		}
	}
	for _, placeholder := range []string{"$1", "$2", "$3"} {
		if !strings.Contains(sql.load, placeholder) {
			t.Errorf("load is missing %s", placeholder)
		}
	}
	for _, placeholder := range []string{"$1", "$2", "$3", "$4", "$5", "$6"} {
		if !strings.Contains(sql.save, placeholder) {
			t.Errorf("save is missing %s", placeholder)
		}
	}
	if strings.Contains(sql.save, "$7") {
		t.Error("save has more than six placeholders")
	}
	if !strings.Contains(sql.save, "ON CONFLICT (provider, model, protocol)") {
		t.Error("save is not an upsert on the calibration key")
	}
}

func TestMigration0003Static(t *testing.T) {
	body, err := migrations.FS.ReadFile("0003_tokenizer_calibration.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	schema := string(body)
	for _, want := range []string{
		"CREATE SCHEMA IF NOT EXISTS context",
		"CREATE TABLE IF NOT EXISTS context.context_calibrations",
		"provider   text             NOT NULL",
		"model      text             NOT NULL",
		"protocol   text             NOT NULL",
		"samples    bigint           NOT NULL DEFAULT 0",
		"factor     double precision NOT NULL DEFAULT 1",
		"updated_at timestamptz      NOT NULL DEFAULT now()",
		"PRIMARY KEY (provider, model, protocol)",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("0003_tokenizer_calibration.sql is missing %q", want)
		}
	}
	upper := strings.ToUpper(schema)
	for _, forbidden := range []string{"DROP TABLE", "DROP SCHEMA", "TRUNCATE", "DELETE FROM"} {
		if strings.Contains(upper, forbidden) {
			t.Errorf("0003_tokenizer_calibration.sql contains destructive statement %q", forbidden)
		}
	}
	if strings.Count(schema, "(") != strings.Count(schema, ")") {
		t.Errorf("unbalanced parentheses: %d open, %d close", strings.Count(schema, "("), strings.Count(schema, ")"))
	}
}

func TestNewPostgresCalibrationStoreWithPoolRejectsNil(t *testing.T) {
	if _, err := NewPostgresCalibrationStoreWithPool(nil); !errors.Is(err, ErrNilCalibrationPool) {
		t.Fatalf("error = %v, want ErrNilCalibrationPool", err)
	}
}

// TestPostgresCalibrationStoreIntegration exercises the real SQL against
// PostgreSQL. It is skipped unless CONTEXT_TEST_DATABASE_URL points at a
// disposable database:
//
//	CONTEXT_TEST_DATABASE_URL=postgres://... go test ./internal/context/tokenize/registry -run Integration
//
// It applies 0003_tokenizer_calibration.sql itself (idempotent) and deletes only
// its own rows.
func TestPostgresCalibrationStoreIntegration(t *testing.T) {
	dsn := os.Getenv("CONTEXT_TEST_DATABASE_URL")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("CONTEXT_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping: %v", err)
	}
	defer pool.Close()

	body, err := migrations.FS.ReadFile("0003_tokenizer_calibration.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := pool.Exec(ctx, string(body)); err != nil {
		t.Fatalf("apply 0003_tokenizer_calibration.sql: %v", err)
	}

	store, err := NewPostgresCalibrationStoreWithPool(pool)
	if err != nil {
		t.Fatalf("NewPostgresCalibrationStoreWithPool: %v", err)
	}
	provider := "integration"
	model := "cal-" + time.Now().Format("20060102-150405.000000000")
	key := CalibrationKey(provider, model, "messages")
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(cctx,
			`DELETE FROM context.context_calibrations WHERE provider = $1 AND model = $2`, provider, model,
		); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})

	if _, _, ok := store.Load(ctx, key); ok {
		t.Fatal("cold key reported a hit")
	}
	if err := store.Save(ctx, key, 3, 0.72); err != nil {
		t.Fatalf("Save: %v", err)
	}
	samples, factor, ok := store.Load(ctx, key)
	if !ok || samples != 3 || factor != 0.72 {
		t.Fatalf("Load = %d/%v/%v", samples, factor, ok)
	}
	// The upsert overwrites, never accumulates, because the registry computes
	// the accumulated sample count itself.
	if err := store.Save(ctx, key, 4, 0.8); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	samples, factor, ok = store.Load(ctx, key)
	if !ok || samples != 4 || factor != 0.8 {
		t.Fatalf("after upsert Load = %d/%v/%v", samples, factor, ok)
	}
	// The aggregate key is a distinct row.
	if _, _, ok := store.Load(ctx, CalibrationKey(provider, model, "")); ok {
		t.Fatal("aggregate key should not exist yet")
	}
	if err := store.Save(ctx, CalibrationKey(provider, model, ""), 4, 0.8); err != nil {
		t.Fatalf("aggregate Save: %v", err)
	}
	// Invalid input is sanitised, never rejected or persisted as NaN.
	if err := store.Save(ctx, CalibrationKey(provider, model, "chat"), -2, 0); err != nil {
		t.Fatalf("sanitised Save: %v", err)
	}
	samples, factor, ok = store.Load(ctx, CalibrationKey(provider, model, "chat"))
	if !ok || samples != 0 || factor != 1 {
		t.Fatalf("sanitised Load = %d/%v/%v", samples, factor, ok)
	}
	if err := store.Save(ctx, "not-a-key", 1, 1); err == nil {
		t.Fatal("Save accepted a malformed key")
	}
}

// TestSamplesMemoryStore covers the calibration sample counter used by the
// billing degradation policy without touching a database.
func TestSamplesMemoryStore(t *testing.T) {
	store := NewMemoryCalibrationStore()
	reg, err := New(DefaultConfig(), nil, WithCalibrationStore(store))
	if err != nil {
		t.Fatal(err)
	}
	if got := reg.Samples("", "claude-3", "messages"); got != 0 {
		t.Fatalf("cold samples = %d, want 0", got)
	}
	reg.ObserveActual("", "claude-3", "messages", 100, 60)
	reg.ObserveActual("", "claude-3", "messages", 100, 60)
	if got := reg.Samples("", "claude-3", "messages"); got != 2 {
		t.Fatalf("samples = %d, want 2", got)
	}
	// The provider-less aggregate key is updated in lockstep, so a Text-only
	// lookup (empty protocol) sees the same sample count.
	if got := reg.SamplesContext(context.Background(), "", "claude-3", ""); got != 2 {
		t.Fatalf("aggregate samples = %d, want 2", got)
	}
	if got := reg.Samples("", "unknown-model", "chat"); got != 0 {
		t.Fatalf("unknown model samples = %d, want 0", got)
	}
	var nilRegistry *Registry
	if got := nilRegistry.Samples("", "claude-3", "messages"); got != 0 {
		t.Fatalf("nil registry samples = %d", got)
	}
	// A stored invalid factor is treated as cold so billing degrades instead of
	// trusting a corrupt row. MemoryCalibrationStore sanitises on write, so use a
	// stub that returns the corrupt row directly.
	corrupt, err := New(DefaultConfig(), nil, WithCalibrationStore(corruptFactorStore{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := corrupt.Samples("anthropic", "claude-bad", "messages"); got != 0 {
		t.Fatalf("corrupt-factor samples = %d, want 0", got)
	}
}

// corruptFactorStore returns a stored row whose factor is invalid, to exercise
// the Samples sanitisation path.
type corruptFactorStore struct{}

func (corruptFactorStore) Load(context.Context, string) (int64, float64, bool) {
	return 9, 0, true
}

func (corruptFactorStore) Save(context.Context, string, int64, float64) error { return nil }
