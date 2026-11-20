package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/migrations"
)

// TestPostgresChainStoreIntegration exercises session_chains against a real
// PostgreSQL. It is skipped unless CONTEXT_TEST_DATABASE_URL points at a
// disposable database (same gate as TestPostgresStoreIntegration).
func TestPostgresChainStoreIntegration(t *testing.T) {
	dsn := os.Getenv("CONTEXT_TEST_DATABASE_URL")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("CONTEXT_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	for _, file := range []string{"0002_context.sql", "0004_session_chains.sql"} {
		body, err := migrations.FS.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", file, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	store, err := NewPostgresWithPool(pool, WithPlaintext(), WithClock(clock))
	if err != nil {
		t.Fatalf("NewPostgresWithPool: %v", err)
	}
	scope := session.ChainScope{
		OrgID:      "org-chain-integration",
		APIKeyHash: "keyhash-" + time.Now().Format("150405.000000000"),
	}
	sessionID := "aff_integration_" + time.Now().Format("150405.000000000")
	hashes := []string{"h1", "h2", "h3", "h4"}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx,
			`DELETE FROM context.session_chains WHERE org_id = $1 AND api_key_hash = $2`,
			scope.OrgID, scope.APIKeyHash)
	})

	if err := store.SaveChain(ctx, scope, session.Chain{SessionID: sessionID, Depth: len(hashes), Hashes: hashes}, time.Hour); err != nil {
		t.Fatalf("SaveChain: %v", err)
	}
	// Idempotent re-save must not duplicate rows.
	if err := store.SaveChain(ctx, scope, session.Chain{SessionID: sessionID, Depth: len(hashes), Hashes: hashes}, time.Hour); err != nil {
		t.Fatalf("SaveChain again: %v", err)
	}
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM context.session_chains WHERE org_id = $1 AND api_key_hash = $2 AND session_id = $3`,
		scope.OrgID, scope.APIKeyHash, sessionID,
	).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != len(hashes) {
		t.Fatalf("rows = %d, want %d", rows, len(hashes))
	}

	match, found, err := store.LookupChain(ctx, scope, hashes)
	if err != nil || !found || match.SessionID != sessionID || match.Depth != len(hashes) {
		t.Fatalf("full lookup = %+v, %v, %v", match, found, err)
	}
	// A shorter prefix is a branch, not a replay.
	if match, found, err := store.LookupChain(ctx, scope, hashes[:3]); err != nil || found {
		t.Fatalf("truncated lookup = %+v, %v, %v; want no match", match, found, err)
	}
	// Scope isolation.
	other := session.ChainScope{OrgID: scope.OrgID, APIKeyHash: scope.APIKeyHash + "-other"}
	if _, found, err := store.LookupChain(ctx, other, hashes); err != nil || found {
		t.Fatalf("other-scope lookup = found %v, err %v", found, err)
	}

	// Expiry is evaluated on the read path.
	now = now.Add(2 * time.Hour)
	if _, found, err := store.LookupChain(ctx, scope, hashes); err != nil || found {
		t.Fatalf("expired lookup = found %v, err %v; want no match", found, err)
	}
}
