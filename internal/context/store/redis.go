package store

import (
	"context"
	"time"
)

// Redis is the command surface a Redis-backed session.Store would need. No Redis
// implementation ships today: this module deliberately does not add go-redis
// (plan §6.2 lists Redis as an option, not a requirement) and the engine uses
// Postgres first. The interface is documented here so a future backend can be
// added behind an injected client without changing the engine, and so the
// in-memory adapter (Memory) can be replaced later without touching callers.
//
// A Redis backend would map the session contract as follows:
//
//   - Key:        "ctx:state:{StorageKey}" -> encoded state JSON (+ schema
//     version in the value envelope), TTL = session ttl,
//     sliding on every Save.
//   - Messages:   "ctx:msgs:{StorageKey}" -> list of encrypted message envelopes,
//     RPUSH on append, LRANGE on load, EXPIRE refreshed with the session.
//   - Compression:"ctx:comp:{StorageKey}" -> list of JSON audit records (or a
//     stream) with an idempotency SETNX on request_id.
//   - Lock:       SET "ctx:lock:{StorageKey}" <token> NX PX <ttl>; unlock is a
//     Lua compare-and-delete so a holder whose lease expired cannot release the
//     next holder's lock. Lock acquisition polls until ctx/WithLockWait.
//
// Implementations must return the same sentinel errors as the Postgres store
// (session.ErrLockTimeout) and must never store raw API keys.
type Redis interface {
	// Get returns the value for key and whether it existed.
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	// Set stores value with a TTL (zero means no expiry).
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// SetNX stores value only when the key is absent, with a TTL, and reports
	// whether it won.
	SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	// Del removes keys.
	Del(ctx context.Context, keys ...string) error
	// Close releases the client.
	Close() error
}
