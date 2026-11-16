package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"

	"github.com/JingxuanC/relay-aggregator/migrations"
)

// migrateAdvisoryLockID is an arbitrary application-wide advisory lock key that
// serialises concurrent Migrate calls (for example two service instances
// starting at once). It has no meaning outside this project.
const migrateAdvisoryLockID int64 = 0x72656c61795f6d67

const createSchemaMigrationsSQL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version    text        PRIMARY KEY,
	applied_at timestamptz NOT NULL DEFAULT now()
)`

// Migrate applies every embedded migration file that has not been applied yet,
// in lexical filename order, inside one transaction guarded by a PostgreSQL
// advisory lock. It is safe to call repeatedly; already applied versions are
// skipped. The schema version table is schema_migrations (not part of the
// business schema).
func (s *Store) Migrate(ctx context.Context) error {
	versions, err := migrationVersions()
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrateAdvisoryLockID); err != nil {
		return fmt.Errorf("postgres: acquire migration lock: %w", err)
	}
	if _, err := tx.Exec(ctx, createSchemaMigrationsSQL); err != nil {
		return fmt.Errorf("postgres: create schema_migrations: %w", err)
	}
	for _, version := range versions {
		var applied bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`,
			version,
		).Scan(&applied); err != nil {
			return fmt.Errorf("postgres: check migration %s: %w", version, err)
		}
		if applied {
			continue
		}
		body, err := migrations.FS.ReadFile(version)
		if err != nil {
			return fmt.Errorf("postgres: read migration %s: %w", version, err)
		}
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("postgres: apply migration %s: %w", version, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (version) VALUES ($1)`, version,
		); err != nil {
			return fmt.Errorf("postgres: record migration %s: %w", version, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit migrations: %w", err)
	}
	return nil
}

// migrationVersions returns the embedded migration filenames in apply order.
func migrationVersions() ([]string, error) {
	entries, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("postgres: list migrations: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("postgres: no embedded migration files")
	}
	sort.Strings(entries)
	return entries, nil
}
