package store

import (
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/migrations"
)

func TestStatementsCoverEveryContextTable(t *testing.T) {
	sql := newStatements(DefaultSchema)
	statements := map[string]string{
		"loadSession":       sql.loadSession,
		"upsertSession":     sql.upsertSession,
		"deleteAllBlocks":   sql.deleteAllBlocks,
		"deleteStaleBlocks": sql.deleteStaleBlocks,
		"upsertBlock":       sql.upsertBlock,
		"loadMessages":      sql.loadMessages,
		"upsertMessage":     sql.upsertMessage,
		"insertCompression": sql.insertCompression,
	}
	for name, stmt := range statements {
		if strings.TrimSpace(stmt) == "" {
			t.Errorf("%s is empty", name)
			continue
		}
		if !strings.Contains(stmt, DefaultSchema+".context_") {
			t.Errorf("%s is not schema-qualified: %s", name, stmt)
		}
		if strings.Contains(stmt, "%s") || strings.Contains(stmt, "?") {
			t.Errorf("%s does not use pgx placeholders: %s", name, stmt)
		}
	}

	tables := []string{
		DefaultSchema + ".context_sessions",
		DefaultSchema + ".context_blocks",
		DefaultSchema + ".context_messages",
		DefaultSchema + ".context_compressions",
	}
	all := strings.Join([]string{
		sql.loadSession, sql.upsertSession, sql.deleteAllBlocks, sql.deleteStaleBlocks,
		sql.upsertBlock, sql.loadMessages, sql.upsertMessage, sql.insertCompression,
	}, "\n")
	for _, table := range tables {
		if !strings.Contains(all, table) {
			t.Errorf("no statement references %s", table)
		}
	}
}

func TestStatementsPlaceholderCounts(t *testing.T) {
	sql := newStatements("ctx")
	cases := []struct {
		name  string
		stmt  string
		count int
	}{
		{"loadSession", sql.loadSession, 4},
		{"upsertSession", sql.upsertSession, 8},
		{"deleteAllBlocks", sql.deleteAllBlocks, 1},
		{"deleteStaleBlocks", sql.deleteStaleBlocks, 2},
		{"upsertBlock", sql.upsertBlock, 7},
		{"loadMessages", sql.loadMessages, 1},
		{"upsertMessage", sql.upsertMessage, 7},
		{"insertCompression", sql.insertCompression, 9},
		{"tryLock", sql.tryLock, 1},
		{"unlock", sql.unlock, 1},
	}
	for _, tc := range cases {
		for i := 1; i <= tc.count; i++ {
			if !strings.Contains(tc.stmt, "$"+itoa(i)) {
				t.Errorf("%s is missing placeholder $%d", tc.name, i)
			}
		}
		if strings.Contains(tc.stmt, "$"+itoa(tc.count+1)) {
			t.Errorf("%s has more than %d placeholders", tc.name, tc.count)
		}
	}
}

func TestSchemaNameValidation(t *testing.T) {
	valid := []string{"context", "ctx", "ctx_1", "a"}
	for _, name := range valid {
		if !schemaNameRE.MatchString(name) {
			t.Errorf("%q should be a valid schema name", name)
		}
	}
	invalid := []string{"", "Context", "1ctx", "ctx;drop table x", "ctx-name", "ctx name", strings.Repeat("a", 64)}
	for _, name := range invalid {
		if schemaNameRE.MatchString(name) {
			t.Errorf("%q should be rejected", name)
		}
	}
}

func TestAdvisoryLockID(t *testing.T) {
	a := advisoryLockID("aaaa")
	b := advisoryLockID("bbbb")
	if a == b {
		t.Fatal("different sessions mapped to the same advisory lock id")
	}
	if a != advisoryLockID("aaaa") {
		t.Fatal("advisory lock id is not deterministic")
	}
}

func TestNonNilStrings(t *testing.T) {
	if got := nonNilStrings(nil); got == nil || len(got) != 0 {
		t.Fatalf("nonNilStrings(nil) = %#v", got)
	}
	in := []string{"a"}
	if got := nonNilStrings(in); len(got) != 1 || got[0] != "a" {
		t.Fatalf("nonNilStrings = %#v", got)
	}
}

func TestMigration0002Static(t *testing.T) {
	body, err := migrations.FS.ReadFile("0002_context.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	schema := string(body)
	for _, want := range []string{
		"CREATE SCHEMA IF NOT EXISTS context",
		"CREATE TABLE IF NOT EXISTS context.context_sessions",
		"CREATE TABLE IF NOT EXISTS context.context_blocks",
		"CREATE TABLE IF NOT EXISTS context.context_messages",
		"CREATE TABLE IF NOT EXISTS context.context_compressions",
		"content_cipher bytea",
		"PRIMARY KEY (session_id, ref)",
		"request_id            text        NOT NULL UNIQUE",
		"REFERENCES context.context_sessions",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("0002_context.sql is missing %q", want)
		}
	}
	upper := strings.ToUpper(schema)
	for _, forbidden := range []string{"DROP TABLE", "DROP SCHEMA", "TRUNCATE", "DELETE FROM"} {
		if strings.Contains(upper, forbidden) {
			t.Errorf("0002_context.sql contains destructive statement %q", forbidden)
		}
	}
	if got := strings.Count(schema, "("); got != strings.Count(schema, ")") {
		t.Errorf("unbalanced parentheses: %d open, %d close", got, strings.Count(schema, ")"))
	}
}

func TestNewPostgresWithPoolRejectsNil(t *testing.T) {
	if _, err := NewPostgresWithPool(nil); err != ErrNilPool {
		t.Fatalf("error = %v, want ErrNilPool", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
