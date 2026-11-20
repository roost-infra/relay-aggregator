package acpstore

import (
	"context"
	"errors"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

// DefaultTTL is applied when Save receives a non-positive ttl. A bounded
// default is a production-safety property: an accidental zero must not create
// an immortal per-session payload.
const DefaultTTL = time.Hour

// DefaultMaxStateBytes is the largest JSON state a store will persist.
// Oversized snapshots are rejected instead of being written.
const DefaultMaxStateBytes = 1 << 20

// ErrVersionConflict is returned when SaveRecord's expected version is not the
// version currently stored. Callers must reload; they must not overwrite.
var ErrVersionConflict = errors.New("acpstore: version conflict")

// ErrStateTooLarge is returned when the encoded state exceeds the store cap.
var ErrStateTooLarge = errors.New("acpstore: state exceeds max bytes")

// StateRecord is one stored snapshot plus the fencing version that produced it.
// Version is 0 when the key is absent. The first successful insert becomes 1.
type StateRecord struct {
	State   acp.CompressionState
	Version int64
}

// Store persists one acp.CompressionState per (OrgID, UserID, SessionID)
// triple.
//
// The interface is intentionally auth-agnostic. The caller authenticates the
// request, derives OrgID and UserID, resolves SessionID from an explicit header
// and then passes the resulting SessionKey. The store never reads headers,
// identity tokens or request bodies. An empty UserID addresses the legacy
// org-scoped bucket only.
//
// Load reports found=false for a key that never existed or whose per-key TTL
// elapsed. Implementations must copy the state on both sides of the boundary:
// callers are free to mutate the returned value, and mutating the value passed
// to Save must not change what a later Load observes.
type Store interface {
	Load(ctx context.Context, key SessionKey) (state acp.CompressionState, found bool, err error)
	Save(ctx context.Context, key SessionKey, state acp.CompressionState, ttl time.Duration) error
	Delete(ctx context.Context, key SessionKey) error
}

// TTLOrDefault returns ttl, or DefaultTTL when ttl is non-positive.
func TTLOrDefault(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultTTL
	}
	return ttl
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
