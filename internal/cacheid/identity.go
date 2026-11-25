package cacheid

import (
	"context"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/affinity"
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// DefaultSessionChainTTL is how long an anonymous prefix chain stays matchable.
// The underlying memory chain store is also LRU-bounded (session.DefaultMaxMemoryChains),
// so an adversarial stream of one-shot prompts can never grow the resolver
// without bound.
const DefaultSessionChainTTL = 24 * time.Hour

// SessionResolver resolves an anonymous request (no explicit/standard session
// carrier) to a stable session id by replaying the wire-neutral message chain.
//
// The match rule is the strict longest-prefix rule from the reference
// implementation: the stored chain must be a byte-exact head-anchored prefix of
// the incoming chain, and only the deepest such stored chain counts. A stored
// chain is never adopted at a shallower depth than it was recorded at, so an
// edited or truncated history mints a fresh session instead of borrowing
// another conversation's identity. System/tools/model never enter the chain:
// session affinity is content-only.
type SessionResolver struct {
	resolver *affinity.Resolver
}

// NewSessionResolver builds an in-process resolver. A nil chain store is
// replaced with the bounded in-memory chain store; ttl <= 0 falls back to
// DefaultSessionChainTTL.
func NewSessionResolver(chains session.ChainStore, ttl time.Duration) *SessionResolver {
	if ttl <= 0 {
		ttl = DefaultSessionChainTTL
	}
	if chains == nil {
		chains = session.NewMemoryStore(session.WithMemoryTTL(ttl))
	}
	return &SessionResolver{resolver: affinity.NewResolver(chains, ttl)}
}

// Resolve returns the affinity session id for body, or "" when the request
// carries no usable conversation signal (no user turn, malformed body). It
// records the incoming chain on every successful resolution so the next append
// attaches to the same session even before a response settles. A store error is
// fail-open: the id is still returned because it is deterministic from the
// content, and the caller only uses it for analytics attribution.
func (r *SessionResolver) Resolve(ctx context.Context, scope session.ChainScope, protocol core.Protocol, body []byte) (string, error) {
	if r == nil || r.resolver == nil {
		return "", nil
	}
	messages, err := affinity.ExtractMessages(protocol, body)
	if err != nil {
		return "", err
	}
	turns := affinity.ProjectMessages(messages)
	resolution, ok, err := r.resolver.Resolve(ctx, scope, turns)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	if recordErr := r.resolver.Record(ctx, scope, resolution); recordErr != nil {
		return resolution.SessionID, recordErr
	}
	return resolution.SessionID, nil
}
