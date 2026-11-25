// Package router selects an upstream from an immutable in-memory snapshot.
// It performs no network calls, no disk reads and no price parsing; the
// decision is a pure function of the snapshot and the request.
package router

import (
	"context"
	"errors"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// Sentinel reasons.
var (
	ErrPriceUnavailable   = errors.New("router: price unavailable")
	ErrNoEligibleUpstream = errors.New("router: no eligible upstream")
	ErrUnknownStrategy    = errors.New("router: unknown strategy")
)

// Decision reason values used as metric labels.
const (
	ReasonSelected           = "selected"
	ReasonCacheAffinity      = "cache_affinity"
	ReasonPriceUnavailable   = "price_unavailable"
	ReasonNoEligibleUpstream = "no_eligible_upstream"
)

// Request is the routing question for one request.
type Request struct {
	Model               string
	Currency            string
	Strategy            string
	InputEstimateTokens int64
	MaxOutputTokens     int64
	Deadline            time.Time
	// RequestStartedAt is the instant the downstream request started. Pricing
	// comparisons use it for peak windows; the zero value falls back to
	// Snapshot.Now.
	RequestStartedAt time.Time
	// ExcludeUpstreams is the read-only set of upstream ids that already
	// failed for this request and must not be selected again while retrying.
	// The decider only reads it; callers must not mutate it after passing it.
	ExcludeUpstreams []string
	// CacheKey is the request's cache_prefix_key (the forwarded prompt
	// prefix hash). It is consulted only when CacheAffinity is true.
	CacheKey string
	// CacheAffinity asks the router to select among the otherwise eligible
	// candidates by rendezvous (consistent) hashing over CacheKey instead of
	// the strategy's primary ranking. The same key keeps an upstream across
	// retries and requests; a different key is spread deterministically.
	CacheAffinity bool
}

// Snapshot is the immutable routing input: catalog, health and policy
// coefficients bound to one config version.
type Snapshot struct {
	Catalog          upstream.Snapshot
	Health           upstream.HealthSnapshot
	PriceSnapshotTTL time.Duration
	LatencyWeights   config.LatencyWeightsConfig
	Now              time.Time
}

// Decision is the routing result.
type Decision struct {
	UpstreamID       string
	Strategy         string
	Reason           string
	CompareCostMinor int64
	CandidateCount   int
}

// Decider selects an upstream. It may return ErrPriceUnavailable or
// ErrNoEligibleUpstream with a zero Decision.
type Decider interface {
	Decide(ctx context.Context, snap Snapshot, req Request) (Decision, error)
}
