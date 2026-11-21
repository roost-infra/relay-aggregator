package store

import (
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/migrations"
)

func TestMigration0004SessionChainsStatic(t *testing.T) {
	body, err := migrations.FS.ReadFile("0004_session_chains.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	schema := string(body)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS context.session_chains",
		"org_id       text        NOT NULL",
		"api_key_hash text        NOT NULL",
		"session_id   text        NOT NULL",
		"depth        integer     NOT NULL CHECK (depth >= 1)",
		"chain_depth  integer     NOT NULL CHECK (chain_depth >= depth)",
		"hash         text        NOT NULL",
		"PRIMARY KEY (org_id, api_key_hash, session_id, depth)",
		"CREATE INDEX IF NOT EXISTS session_chains_lookup_idx",
		"ON context.session_chains (org_id, api_key_hash, hash)",
		"CREATE INDEX IF NOT EXISTS session_chains_expires_at_idx",
		"expires_at   timestamptz NOT NULL",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("0004_session_chains.sql is missing %q", want)
		}
	}
	upper := strings.ToUpper(schema)
	for _, forbidden := range []string{"DROP TABLE", "DROP SCHEMA", "TRUNCATE", "DELETE FROM"} {
		if strings.Contains(upper, forbidden) {
			t.Errorf("0004_session_chains.sql contains destructive statement %q", forbidden)
		}
	}
	if got := strings.Count(schema, "("); got != strings.Count(schema, ")") {
		t.Errorf("unbalanced parentheses: %d open, %d close", got, strings.Count(schema, ")"))
	}
}

// The chain hot path must be an index probe, schema-qualified, with pgx
// placeholders and no string interpolation of caller values.
func TestChainStatementsAreIndexedAndSafe(t *testing.T) {
	sql := newStatements(DefaultSchema)
	cases := []struct {
		name  string
		stmt  string
		count int
	}{
		{"lookupChain", sql.lookupChain, 4},
		{"deleteChain", sql.deleteChain, 3},
		{"upsertChainRows", sql.upsertChainRows, 8},
		{"pruneChains", sql.pruneChains, 1},
	}
	for _, tc := range cases {
		if strings.TrimSpace(tc.stmt) == "" {
			t.Errorf("%s is empty", tc.name)
			continue
		}
		if !strings.Contains(tc.stmt, DefaultSchema+".session_chains") {
			t.Errorf("%s is not schema-qualified: %s", tc.name, tc.stmt)
		}
		if strings.Contains(tc.stmt, "%s") || strings.Contains(tc.stmt, "?") {
			t.Errorf("%s does not use pgx placeholders: %s", tc.name, tc.stmt)
		}
		for i := 1; i <= tc.count; i++ {
			if !strings.Contains(tc.stmt, "$"+itoa(i)) {
				t.Errorf("%s is missing placeholder $%d", tc.name, i)
			}
		}
		if strings.Contains(tc.stmt, "$"+itoa(tc.count+1)) {
			t.Errorf("%s has more than %d placeholders", tc.name, tc.count)
		}
	}
	if !strings.Contains(sql.lookupChain, "c.hash = i.hash") {
		t.Error("lookupChain does not join on the hash index")
	}
	// unnest WITH ORDINALITY is 1-based, and chain depth is 1-based. Subtracting
	// one makes the full chain miss every stored level.
	if !strings.Contains(sql.lookupChain, "c.depth = i.ord::integer") {
		t.Error("lookupChain does not pin the stored depth to the 1-based incoming position")
	}
	if !strings.Contains(sql.lookupChain, "c.depth = c.chain_depth") {
		t.Error("lookupChain does not require the full stored chain depth")
	}
	if !strings.Contains(sql.lookupChain, "LIMIT 1") {
		t.Error("lookupChain does not bound the candidate rows")
	}
	if !strings.Contains(sql.upsertChainRows, "ON CONFLICT (org_id, api_key_hash, session_id, depth)") {
		t.Error("upsertChainRows does not upsert idempotently")
	}
}

func TestPostgresStoreImplementsChainStore(t *testing.T) {
	var store *PostgresStore
	if _, ok := any(store).(session.ChainStore); !ok {
		t.Fatal("*PostgresStore does not implement session.ChainStore")
	}
}
