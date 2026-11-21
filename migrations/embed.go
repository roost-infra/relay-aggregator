// Package migrations embeds the PostgreSQL schema migration files that live in
// this directory. The files are plain SQL and are applied in lexical filename
// order by internal/storage/postgres.
//
// Embedding the schema here keeps exactly one copy of the DDL in the
// repository: the migration files are the canonical schema, and the
// Postgres store never reads them from the filesystem at runtime.
package migrations

import "embed"

// FS holds the schema migration files, one file per version. The schema
// migrations package is also the place where a new migration file is added:
// append a higher-numbered .sql file with CREATE TABLE IF NOT EXISTS /
// ALTER TABLE statements, never edit an already released migration.
//
//go:embed *.sql
var FS embed.FS
