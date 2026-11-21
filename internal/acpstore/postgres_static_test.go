package acpstore

import (
	"strings"
	"testing"
	"unicode"

	"github.com/JingxuanC/relay-aggregator/migrations"
)

// TestMigration0008Static pins the schema contract without a database. The
// migration is additive and must stay idempotent: operators may apply it before
// the gateway imports the store, and a database that applied the pre-user
// revision of this migration must upgrade in place.
func TestMigration0008Static(t *testing.T) {
	t.Parallel()

	body, err := migrations.FS.ReadFile("0008_acp_sessions.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	schema := string(body)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS acp_sessions",
		"org_id     text        NOT NULL",
		"user_id    text        NOT NULL DEFAULT ''",
		"session_id text        NOT NULL",
		"state      jsonb       NOT NULL",
		"updated_at timestamptz NOT NULL DEFAULT now()",
		"expires_at timestamptz NOT NULL",
		"PRIMARY KEY (org_id, user_id, session_id)",
		"CREATE INDEX IF NOT EXISTS acp_sessions_expires_at_idx",
		"ALTER TABLE acp_sessions ADD COLUMN IF NOT EXISTS user_id text NOT NULL DEFAULT ''",
		"ALTER TABLE acp_sessions ADD PRIMARY KEY (org_id, user_id, session_id)",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("0008_acp_sessions.sql is missing %q", want)
		}
	}
	upper := strings.ToUpper(schema)
	for _, forbidden := range []string{"DROP TABLE", "DROP SCHEMA", "TRUNCATE", "DELETE FROM", "DROP COLUMN"} {
		if strings.Contains(upper, forbidden) {
			t.Errorf("0008_acp_sessions.sql contains destructive or lossy statement %q", forbidden)
		}
	}
	// The only allowed drop is the guarded primary-key swap for a table created
	// by the pre-user revision of this migration; it is inside a conditional DO
	// block and loses no column data.
	if strings.Contains(upper, "DROP CONSTRAINT") && !strings.Contains(upper, "IF PRIMARY_KEY_COLUMNS IS DISTINCT FROM") {
		t.Error("DROP CONSTRAINT is not guarded by the primary-key shape check")
	}
	if strings.Count(schema, "(") != strings.Count(schema, ")") {
		t.Errorf("unbalanced parentheses: %d open, %d close", strings.Count(schema, "("), strings.Count(schema, ")"))
	}
}

func TestMigration0009RepairsRecorded0008(t *testing.T) {
	t.Parallel()
	body, err := migrations.FS.ReadFile("0009_acp_sessions_version.sql")
	if err != nil {
		t.Fatal(err)
	}
	schema := string(body)
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS user_id",
		"ADD COLUMN IF NOT EXISTS version bigint NOT NULL DEFAULT 1",
		"PRIMARY KEY (org_id, user_id, session_id)",
		"IF primary_key_columns IS DISTINCT FROM 'org_id,user_id,session_id'",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("0009 is missing %q", want)
		}
	}
	if strings.Contains(strings.ToUpper(schema), "DROP TABLE") || strings.Contains(strings.ToUpper(schema), "DELETE FROM") {
		t.Fatal("0009 deletes data")
	}
}

func TestPostgresStatementsStatic(t *testing.T) {
	t.Parallel()

	statements := map[string]string{
		"load":           loadSessionSQL,
		"save":           saveSessionSQL,
		"delete":         deleteSessionSQL,
		"delete expired": deleteExpiredSQL,
	}
	for name, statement := range statements {
		if strings.TrimSpace(statement) == "" {
			t.Errorf("%s statement is empty", name)
			continue
		}
		if !strings.Contains(statement, SessionsTable) {
			t.Errorf("%s statement does not name %s: %s", name, SessionsTable, statement)
		}
		if strings.Contains(statement, "?") || strings.Contains(statement, "%s") {
			t.Errorf("%s does not use pgx placeholders: %s", name, statement)
		}
		if containsNonASCII(statement) {
			t.Errorf("%s contains non-ASCII SQL", name)
		}
	}

	// Every key-scoped statement addresses all three key parts.
	for _, placeholder := range []string{"$1", "$2", "$3"} {
		for _, name := range []string{"load", "delete"} {
			if !strings.Contains(statements[name], placeholder) {
				t.Errorf("%s is missing %s", name, placeholder)
			}
		}
	}
	if strings.Contains(loadSessionSQL, "$4") || strings.Contains(deleteSessionSQL, "$4") {
		t.Error("key-scoped statement has more than three placeholders")
	}
	if !strings.Contains(loadSessionSQL, "org_id = $1") ||
		!strings.Contains(loadSessionSQL, "user_id = $2") ||
		!strings.Contains(loadSessionSQL, "session_id = $3") {
		t.Errorf("load does not key on (org_id, user_id, session_id): %s", loadSessionSQL)
	}
	if !strings.Contains(deleteSessionSQL, "org_id = $1") ||
		!strings.Contains(deleteSessionSQL, "user_id = $2") ||
		!strings.Contains(deleteSessionSQL, "session_id = $3") {
		t.Errorf("delete does not key on (org_id, user_id, session_id): %s", deleteSessionSQL)
	}

	for _, placeholder := range []string{"$1", "$2", "$3", "$4", "$5", "$6", "$7"} {
		if !strings.Contains(updateSessionSQL, placeholder) {
			t.Errorf("versioned update is missing %s", placeholder)
		}
	}
	if !strings.Contains(updateSessionSQL, "version = version + 1") || !strings.Contains(updateSessionSQL, "version = $7") {
		t.Error("update is not fenced on the stored version")
	}
	if !strings.Contains(insertSessionSQL, "ON CONFLICT (org_id, user_id, session_id) DO NOTHING") {
		t.Error("insert does not refuse to clobber an existing key")
	}
	if !strings.Contains(saveSessionSQL, "user_id") {
		t.Error("save does not write user_id")
	}
	if !strings.Contains(loadSessionSQL, "SELECT state, expires_at, version") {
		t.Error("load does not read state, expires_at and version")
	}
	if !strings.Contains(deleteExpiredSQL, "expires_at <= $1") {
		t.Error("delete expired does not use the deadline parameter")
	}
}

func containsNonASCII(text string) bool {
	for _, r := range text {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return false
}
