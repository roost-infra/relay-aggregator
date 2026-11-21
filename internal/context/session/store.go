package session

import (
	"context"
	"errors"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// ErrLockTimeout is returned by Store.Lock when the per-session lock could not
// be acquired before the caller's context expired or the store's wait budget
// elapsed. Callers should treat it as "another request owns this session" and
// fall back to the uncompressed path (fail-open).
var ErrLockTimeout = errors.New("session: lock timeout")

// CompressionRecord is the audit fact of one applied compression. It carries
// both billing views: BillableTokens (the client's original input, what we
// charge) and the upstream usage of the compressed request (what we pay).
// Ranges are the compressed ranges in the order the core applied them.
type CompressionRecord struct {
	RequestID            string
	Ranges               []core.Range
	BeforeTokens         int64
	AfterTokens          int64
	BillableTokens       int64
	UpstreamInputTokens  int64
	UpstreamOutputTokens int64
	CacheReadTokens      int64
}

// Store persists conversation state, the message transcript and compression
// audit records for one conversation key.
//
// Implementations must be safe for concurrent use. Load returns (State{}, false,
// nil) when no live session exists; an expired session is treated as absent.
// Save replaces the whole state atomically and refreshes the TTL. Lock
// serialises compression work per key and returns an idempotent unlock; the lock
// itself need not be re-entrant. AppendMessages is append-only in spirit (a
// re-appended ref replaces the stored row in durable backends) and
// SaveCompression must be idempotent per RequestID.
type Store interface {
	Load(ctx context.Context, k Key) (core.State, bool, error)
	Save(ctx context.Context, k Key, st core.State, ttl time.Duration) error
	Lock(ctx context.Context, k Key, ttl time.Duration) (unlock func(), err error)
	LoadMessages(ctx context.Context, k Key) ([]core.Message, error)
	AppendMessages(ctx context.Context, k Key, msgs []core.Message) error
	SaveCompression(ctx context.Context, k Key, record CompressionRecord) error
}
