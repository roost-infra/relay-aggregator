// Package store implements session.Store with PostgreSQL (pgx v5) and with an
// in-process adapter, plus the at-rest encryption used for message content.
//
// # PostgreSQL
//
// PostgresStore uses the tables created by migrations/0002_context.sql in the
// "context" schema. State is stored as JSON with an explicit schema_version;
// summaries and block metadata are plaintext; the raw text of every message is
// encrypted with AES-256-GCM before it is written to context_messages.
//
// The encryption key is supplied by the caller or read from CONTEXT_STORE_KEY
// (base64 of exactly 32 bytes). A store that is asked to encrypt without a key
// fails at construction: silently writing plaintext would defeat the plan's
// at-rest requirement. NoopCipher exists only for tests and local development.
//
// # Redis
//
// No Redis implementation is provided, and this module deliberately adds no
// go-redis dependency (see redis.go for the command contract a future backend
// would need). The engine uses Postgres first; sessions are small enough that
// the hot path can be served from Postgres by primary key.
//
// # Tenancy
//
// Backends address rows by Key.StorageKey(), a tenant-scoped digest, not by the
// client-visible Key.SessionID. Two tenants that choose the same explicit
// session id therefore cannot read or overwrite each other's state.
package store
