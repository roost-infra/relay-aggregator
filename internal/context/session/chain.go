package session

import (
	"context"
	"time"
)

// Anonymous session affinity (billion-context src/prefix-affinity.ts,
// docs/session-identity.md §"Full-prefix match — the only adoption path").
//
// A client that sends no session id (Claude Code, Codex, Cline, dsh, ...)
// replays its whole conversation on every request. The relay can recognise
// that replay by matching the progressive hashes of the replayed history
// against the chain stored for a session:
//
//	h_i = sha256(h_{i-1} || "\n" || canon(message_i)),  h_0 = domain
//
// Only a HEAD-ANCHORED match counts, and only at the longest stored depth. A
// truncated or edited history therefore forges a new session instead of
// adopting someone else's (the reference removed the old tail-window reattach
// because a mid-chain match is symmetric evidence, not ownership).
//
// Chain rows are irreversible content digests, not prompt text. They are
// tenant-scoped by (OrgID, APIKeyHash) so two tenants that happen to replay
// identical bytes can never adopt each other's session. The model is
// deliberately NOT part of the scope: model rotation is exactly what must not
// split a conversation.

// ChainScope is the tenant partition of a chain table. Tenant scoping is a
// relay-availability requirement the reference does not need (it is a
// single-tenant sidecar); content identity stays the matching rule inside it.
type ChainScope struct {
	OrgID      string
	APIKeyHash string
}

// MaxStoredChainLevels bounds the number of progressive hashes retained per
// session. The deepest stored level still covers the whole prefix (the
// progressive hash is cumulative), so a long conversation is matched by its
// trailing levels; older levels are dropped, which only limits how much of the
// chain can serve as a match anchor — never the correctness of a match.
const MaxStoredChainLevels = 128

// DefaultMaxMemoryChains bounds the in-process chain table (LRU eviction). The
// durable store bounds per-session levels by MaxStoredChainLevels and rows by
// the TTL.
const DefaultMaxMemoryChains = 4096

// Chain is one session's progressive hash chain. Hashes[i] covers messages
// 0..i (1-based depth i+1), so Depth == len(Hashes).
type Chain struct {
	SessionID string
	Depth     int
	Hashes    []string
	UpdatedAt time.Time
}

// ChainMatch is the result of a chain lookup: the stored session and the depth
// of its stored chain. Only a match against the chain's FULL depth counts
// (head-anchored, byte-exact); a shared shorter prefix is a branch, not a
// replay, and mints a new session.
type ChainMatch struct {
	SessionID string
	Depth     int
}

// ChainStore persists progressive session chains and resolves an incoming
// chain to the deepest stored prefix. Implementations must be safe for
// concurrent use.
//
// LookupChain must be an index lookup, not a scan over every tracked session:
// the durable backend indexes (org_id, api_key_hash, hash). It returns the
// deepest stored chain whose FULL depth d satisfies incoming[d-1] == its depth-d
// progressive hash. A stored chain is never matched at a shorter depth than the
// depth it was recorded at, so an edited or truncated history cannot adopt it.
// Implementations return (ChainMatch{}, false, nil) when no stored chain is a
// head-anchored prefix of incoming.
//
// SaveChain is idempotent and replaces the session's stored chain. It must
// retain only the trailing MaxStoredChainLevels levels and refresh the TTL.
type ChainStore interface {
	LookupChain(ctx context.Context, scope ChainScope, incoming []string) (ChainMatch, bool, error)
	SaveChain(ctx context.Context, scope ChainScope, chain Chain, ttl time.Duration) error
}

// ChainLevelWindow returns the trailing window of chain.Hashes that a backend
// stores, with the 1-based depth of its first element. Keeping the window
// bounded is what makes one row per chain level affordable.
func ChainLevelWindow(hashes []string) (levels []string, baseDepth int) {
	if len(hashes) <= MaxStoredChainLevels {
		return hashes, 0
	}
	start := len(hashes) - MaxStoredChainLevels
	return hashes[start:], start
}
