package affinity

import (
	"context"
	"errors"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// Resolution is the outcome of one anonymous resolve. Via is ViaPrefix when a
// stored chain was adopted, ViaNew when the full prefix minted a fresh session.
type Resolution struct {
	SessionID     string
	Via           string
	MatchedDepth  int
	IncomingDepth int
	// ChainHashes is the incoming progressive chain. The engine records it
	// after a successful Prepare so the next replay can match.
	ChainHashes []string
}

// Resolution routes.
const (
	ViaPrefix = "prefix"
	ViaNew    = "new"
)

// Resolver matches anonymous requests against stored chains. It performs no IO
// beyond the injected ChainStore and is safe for concurrent use.
type Resolver struct {
	chains session.ChainStore
	ttl    time.Duration
}

// ErrNilChainStore reports a resolver without a backing store.
var ErrNilChainStore = errors.New("affinity: nil chain store")

// NewResolver builds a resolver. A non-positive ttl falls back to 24h.
func NewResolver(chains session.ChainStore, ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Resolver{chains: chains, ttl: ttl}
}

// Resolve derives the session for an anonymous request.
//
// The second result is false when the request carries no usable conversation
// signal (no user turn, or an empty projection); the caller then keeps the
// legacy resolve behavior. A store error is returned so the caller can fail
// open to the legacy path without fragmenting state on a transient outage —
// the resolver itself never guesses.
func (r *Resolver) Resolve(ctx context.Context, scope session.ChainScope, turns []Turn) (Resolution, bool, error) {
	if r == nil || r.chains == nil {
		return Resolution{}, false, ErrNilChainStore
	}
	if len(turns) == 0 || !hasUserTurn(turns) {
		return Resolution{}, false, nil
	}
	hashes := ChainHashes(turns)
	match, found, err := r.chains.LookupChain(ctx, scope, hashes)
	if err != nil {
		return Resolution{}, false, err
	}
	if found {
		return Resolution{
			SessionID:     match.SessionID,
			Via:           ViaPrefix,
			MatchedDepth:  match.Depth,
			IncomingDepth: len(hashes),
			ChainHashes:   hashes,
		}, true, nil
	}
	return Resolution{
		SessionID:     mintSessionID(hashes),
		Via:           ViaNew,
		IncomingDepth: len(hashes),
		ChainHashes:   hashes,
	}, true, nil
}

// Record re-anchors the session's stored chain on the incoming history. It is
// idempotent (the store replaces the chain) and is called only after a
// successful Prepare has saved session state.
func (r *Resolver) Record(ctx context.Context, scope session.ChainScope, res Resolution) error {
	if r == nil || r.chains == nil {
		return ErrNilChainStore
	}
	if res.SessionID == "" || len(res.ChainHashes) == 0 {
		return session.ErrInvalidChain
	}
	return r.chains.SaveChain(ctx, scope, session.Chain{
		SessionID: res.SessionID,
		Depth:     len(res.ChainHashes),
		Hashes:    res.ChainHashes,
	}, r.ttl)
}

// hasUserTurn is the reference's degenerate-request guard: a chain is only
// evidence when the requester actually holds a user turn. System-only or
// assistant-only probes cannot claim a session.
func hasUserTurn(turns []Turn) bool {
	for _, turn := range turns {
		if turn.Kind == "user" {
			return true
		}
	}
	return false
}
