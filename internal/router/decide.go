package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// ErrLatencyWeightsInvalid is returned when the latency-aware strategy is
// requested without both non-zero coefficients, or when a candidate has
// neither an EWMA sample nor a configured default latency. Configuration
// validation should reject such a configuration at load time; the router
// fails closed if it reaches this point anyway.
var ErrLatencyWeightsInvalid = errors.New("router: latency-aware requires configurable latency and price weights")

// RNG is the random source used by the priority strategy. *math/rand.Rand does
// not implement it directly for concurrent use; the default implementation
// uses the concurrency-safe package-level math/rand functions.
type RNG interface {
	Int63n(n int64) int64
}

type globalRNG struct{}

func (globalRNG) Int63n(n int64) int64 { return rand.Int63n(n) }

// DeciderOption configures NewDecider.
type DeciderOption func(*deciderOptions)

type deciderOptions struct {
	rng RNG
}

// WithRNG injects a deterministic random source. Tests use it to assert the
// priority strategy's weighted selection.
func WithRNG(rng RNG) DeciderOption {
	return func(o *deciderOptions) {
		if rng != nil {
			o.rng = rng
		}
	}
}

type decider struct {
	rng RNG
}

// NewDecider returns the pure in-memory Decider. The decider performs no
// network call, disk read or price parse.
func NewDecider(opts ...DeciderOption) Decider {
	o := deciderOptions{rng: globalRNG{}}
	for _, opt := range opts {
		opt(&o)
	}
	return &decider{rng: o.rng}
}

// Decide implements Decider.
func (d *decider) Decide(ctx context.Context, snap Snapshot, req Request) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	strategy := req.Strategy
	if strategy == "" {
		// An empty strategy means "use the configured default", and the
		// documented default is cheapest.
		strategy = config.StrategyCheapest
	}
	switch strategy {
	case config.StrategyCheapest, config.StrategyPriority, config.StrategyLatencyAware:
	default:
		return Decision{}, fmt.Errorf("%w: %q", ErrUnknownStrategy, req.Strategy)
	}

	if priceSnapshotExpired(snap) {
		return Decision{}, ErrPriceUnavailable
	}

	excluded := make(map[string]struct{}, len(req.ExcludeUpstreams))
	for _, id := range req.ExcludeUpstreams {
		excluded[id] = struct{}{}
	}

	priced := 0
	comparable := 0
	candidates := make([]candidate, 0, len(snap.Catalog.Upstreams))
	for _, up := range snap.Catalog.Upstreams {
		price, ok := up.Models[req.Model]
		if !ok {
			continue
		}
		priced++
		if price.Currency != req.Currency {
			// No currency conversion: a different currency is not comparable.
			continue
		}
		comparable++
		if _, skip := excluded[up.ID]; skip {
			continue
		}
		health, ok := snap.Health.ByID[up.ID]
		if !ok || health.State != upstream.CircuitClosed {
			// Only closed circuits accept user traffic. A missing health entry
			// is treated as not closed: fail closed.
			continue
		}
		compareAt := snap.Now
		if !req.RequestStartedAt.IsZero() {
			compareAt = req.RequestStartedAt
		}
		compareCost, err := compareCost(req, price, compareAt)
		if err != nil {
			return Decision{}, err
		}
		candidates = append(candidates, candidate{
			upstream:    up,
			price:       price,
			health:      health,
			compareCost: compareCost,
		})
	}

	if priced == 0 || comparable == 0 {
		return Decision{}, ErrPriceUnavailable
	}
	if len(candidates) == 0 {
		return Decision{}, ErrNoEligibleUpstream
	}

	if req.CacheAffinity && req.CacheKey != "" {
		return chooseCacheAffinity(candidates, req.CacheKey, strategy), nil
	}

	switch strategy {
	case config.StrategyCheapest:
		return chooseCheapest(candidates, strategy), nil
	case config.StrategyPriority:
		return d.choosePriority(candidates, strategy), nil
	default:
		return chooseLatencyAware(candidates, strategy, snap.LatencyWeights)
	}
}

// chooseCacheAffinity applies rendezvous (highest-random-weight) hashing over
// the eligible candidates. Each candidate gets a stable score from
// hash(cacheKey + NUL + upstreamID); the highest score wins. Adding or removing
// an unhealthy upstream only remaps the keys owned by that upstream, and the
// same key always lands on the same upstream. Hash ties fall back to the
// strategy's normal tie-break (success rate, priority, id) so the decision is
// never random.
func chooseCacheAffinity(candidates []candidate, cacheKey, strategy string) Decision {
	winner := candidates[0]
	best := affinityScore(cacheKey, winner.upstream.ID)
	for _, c := range candidates[1:] {
		score := affinityScore(cacheKey, c.upstream.ID)
		switch bytes.Compare(score[:], best[:]) {
		case 1:
			winner = c
			best = score
		case 0:
			if betterTieBreak(c, winner) {
				winner = c
			}
		}
	}
	return Decision{
		UpstreamID:       winner.upstream.ID,
		Strategy:         strategy,
		Reason:           ReasonCacheAffinity,
		CompareCostMinor: winner.compareCost,
		CandidateCount:   len(candidates),
	}
}

func affinityScore(cacheKey, upstreamID string) [32]byte {
	return sha256.Sum256([]byte(cacheKey + "\x00" + upstreamID))
}

// priceSnapshotExpired reports whether the catalog snapshot may no longer be
// used for routing. A missing TTL or an unset as_of fails closed: the caller
// is expected to build the snapshot from a validated configuration.
func priceSnapshotExpired(snap Snapshot) bool {
	if snap.PriceSnapshotTTL <= 0 {
		return true
	}
	if snap.Catalog.AsOf.IsZero() {
		return true
	}
	age := snap.Now.Sub(snap.Catalog.AsOf)
	if age < 0 {
		// Clock skew: the snapshot is from the future. It is still a single
		// immutable version, so use it rather than failing routing.
		return false
	}
	return age > snap.PriceSnapshotTTL
}

// compareCost resolves the configured price at the request's estimated input
// length and the snapshot instant: a long-context tier or a peak window can
// change which upstream is cheapest. The comparison value is still an estimate,
// never a settlement amount.
func compareCost(req Request, price upstream.ModelPrice, at time.Time) (int64, error) {
	p, err := price.PriceFor(req.InputEstimateTokens, at)
	if err != nil {
		return 0, fmt.Errorf("router: select price for model %q: %w", req.Model, err)
	}
	cost, err := pricing.CompareCost(req.InputEstimateTokens, req.MaxOutputTokens, p)
	if err != nil {
		return 0, fmt.Errorf("router: compare cost for model %q: %w", req.Model, err)
	}
	return cost, nil
}

// candidate is one eligible upstream for the current request.
type candidate struct {
	upstream    upstream.Upstream
	price       upstream.ModelPrice
	health      upstream.Health
	compareCost int64
	latency     int64 // resolved EWMA latency in ns, latency-aware only
	score       int64 // integer score, latency-aware only
}

// betterTieBreak reports whether a ranks ahead of b when the strategy's primary
// value is equal: higher success rate, then lower priority, then lexicographic
// upstream id.
func betterTieBreak(a, b candidate) bool {
	if a.health.SuccessRateBPS != b.health.SuccessRateBPS {
		return a.health.SuccessRateBPS > b.health.SuccessRateBPS
	}
	if a.upstream.Priority != b.upstream.Priority {
		return a.upstream.Priority < b.upstream.Priority
	}
	return a.upstream.ID < b.upstream.ID
}

func chooseCheapest(candidates []candidate, strategy string) Decision {
	winner := candidates[0]
	for _, c := range candidates[1:] {
		if c.compareCost < winner.compareCost {
			winner = c
			continue
		}
		if c.compareCost == winner.compareCost && betterTieBreak(c, winner) {
			winner = c
		}
	}
	return Decision{
		UpstreamID:       winner.upstream.ID,
		Strategy:         strategy,
		Reason:           ReasonSelected,
		CompareCostMinor: winner.compareCost,
		CandidateCount:   len(candidates),
	}
}

// choosePriority picks the lowest priority group, then picks one member by
// weight. A group whose weights sum to zero is treated as uniform. The
// selection order follows the catalog order so results are reproducible for a
// given injected RNG.
func (d *decider) choosePriority(candidates []candidate, strategy string) Decision {
	best := candidates[0].upstream.Priority
	for _, c := range candidates[1:] {
		if c.upstream.Priority < best {
			best = c.upstream.Priority
		}
	}
	group := make([]candidate, 0, len(candidates))
	var totalWeight int64
	for _, c := range candidates {
		if c.upstream.Priority != best {
			continue
		}
		group = append(group, c)
		if c.upstream.Weight > 0 {
			totalWeight += int64(c.upstream.Weight)
		}
	}

	var winner candidate
	switch {
	case totalWeight <= 0:
		winner = group[d.rng.Int63n(int64(len(group)))]
	default:
		target := d.rng.Int63n(totalWeight)
		winner = group[len(group)-1]
		var cumulative int64
		for _, c := range group {
			if c.upstream.Weight <= 0 {
				continue
			}
			cumulative += int64(c.upstream.Weight)
			if target < cumulative {
				winner = c
				break
			}
		}
	}
	return Decision{
		UpstreamID:       winner.upstream.ID,
		Strategy:         strategy,
		Reason:           ReasonSelected,
		CompareCostMinor: winner.compareCost,
		CandidateCount:   len(candidates),
	}
}

// chooseLatencyAware scores eligible candidates with the explicit coefficients.
// Lower score wins; ties use the same rule as cheapest.
func chooseLatencyAware(candidates []candidate, strategy string, weights config.LatencyWeightsConfig) (Decision, error) {
	if weights.LatencyBPS <= 0 || weights.PriceBPS <= 0 {
		return Decision{}, fmt.Errorf("%w: latency_bps=%d price_bps=%d", ErrLatencyWeightsInvalid, weights.LatencyBPS, weights.PriceBPS)
	}
	// Resolve the latency sample for every candidate and find the normalizing
	// minima. A candidate without an EWMA sample uses default_latency.
	minLatencyNs := int64(math.MaxInt64)
	minCost := int64(math.MaxInt64)
	for i := range candidates {
		lat := candidates[i].health.EWMALatency
		if lat <= 0 {
			lat = weights.DefaultLatency
		}
		if lat <= 0 {
			return Decision{}, fmt.Errorf("%w: upstream %q has no latency sample and latency_weights.default_latency is not set",
				ErrLatencyWeightsInvalid, candidates[i].upstream.ID)
		}
		candidates[i].latency = int64(lat)
		if candidates[i].latency < minLatencyNs {
			minLatencyNs = candidates[i].latency
		}
		if candidates[i].compareCost < minCost {
			minCost = candidates[i].compareCost
		}
	}
	// Normalizing denominators must be positive; a zero minimum (a free
	// candidate or a zero latency) is clamped to 1 so the score stays defined.
	if minLatencyNs <= 0 {
		minLatencyNs = 1
	}
	if minCost <= 0 {
		minCost = 1
	}

	for i := range candidates {
		latencyScore, err := pricing.MulDiv(weights.LatencyBPS, candidates[i].latency, minLatencyNs)
		if err != nil {
			return Decision{}, fmt.Errorf("router: latency score for upstream %q: %w", candidates[i].upstream.ID, err)
		}
		priceScore, err := pricing.MulDiv(weights.PriceBPS, candidates[i].compareCost, minCost)
		if err != nil {
			return Decision{}, fmt.Errorf("router: price score for upstream %q: %w", candidates[i].upstream.ID, err)
		}
		score, err := pricing.Add(latencyScore, priceScore)
		if err != nil {
			return Decision{}, fmt.Errorf("router: score for upstream %q: %w", candidates[i].upstream.ID, err)
		}
		candidates[i].score = score
	}
	winner := candidates[0]
	for i := 1; i < len(candidates); i++ {
		c := candidates[i]
		if c.score < winner.score {
			winner = c
			continue
		}
		if c.score == winner.score && betterTieBreak(c, winner) {
			winner = c
		}
	}
	return Decision{
		UpstreamID:       winner.upstream.ID,
		Strategy:         strategy,
		Reason:           ReasonSelected,
		CompareCostMinor: winner.compareCost,
		CandidateCount:   len(candidates),
	}, nil
}
