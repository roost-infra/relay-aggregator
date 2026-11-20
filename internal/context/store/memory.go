package store

import (
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// Memory is the in-process session.Store adapter. It is the "Redis-shaped"
// adapter for local development and tests: same interface, per-key locks with a
// lease and timeout, TTL-aware state, deep-copied state and transcript.
//
// It is a type alias so callers can pass it anywhere a *session.MemoryStore is
// expected. The engine uses Postgres first; Memory is not a durable store.
type Memory = session.MemoryStore

var _ session.Store = (*Memory)(nil)

// NewMemory returns an empty in-memory store. Options are the session package's
// MemoryOption values (clock, TTL, lock timeout).
func NewMemory(opts ...session.MemoryOption) *Memory {
	return session.NewMemoryStore(opts...)
}
