package router

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

var testNow = time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)

func testPrice(input, output int64) upstream.ModelPrice {
	return upstream.ModelPrice{
		PublicName: "test-model",
		Currency:   "CREDIT",
		Input:      input,
		Output:     output,
		CacheRead:  input / 2,
		CacheWrite: input / 4,
	}
}

type upstreamSpec struct {
	id         string
	priority   int
	weight     int
	state      upstream.CircuitState
	successBPS int64
	ewma       time.Duration
	models     map[string]upstream.ModelPrice
}

func closedSpec(id string, input, output int64) upstreamSpec {
	return upstreamSpec{
		id:         id,
		priority:   10,
		weight:     100,
		state:      upstream.CircuitClosed,
		successBPS: 10_000,
		models:     map[string]upstream.ModelPrice{"test-model": testPrice(input, output)},
	}
}

func buildSnapshot(now time.Time, ttl time.Duration, specs ...upstreamSpec) Snapshot {
	ups := make([]upstream.Upstream, 0, len(specs))
	health := make(map[string]upstream.Health, len(specs))
	for _, spec := range specs {
		ups = append(ups, upstream.Upstream{
			ID:       spec.id,
			BaseURL:  "https://" + spec.id + ".example.invalid/v1",
			Priority: spec.priority,
			Weight:   spec.weight,
			Timeout:  30 * time.Second,
			Models:   spec.models,
		})
		state := spec.state
		if state == "" {
			state = upstream.CircuitClosed
		}
		health[spec.id] = upstream.Health{
			UpstreamID:     spec.id,
			State:          state,
			EWMALatency:    spec.ewma,
			SuccessRateBPS: spec.successBPS,
		}
	}
	return Snapshot{
		Catalog: upstream.Snapshot{
			Version:   "test-config",
			AsOf:      now,
			Upstreams: ups,
		},
		Health:           upstream.HealthSnapshot{AsOf: now, ByID: health},
		PriceSnapshotTTL: ttl,
		Now:              now.Add(time.Second),
	}
}

func testRequest() Request {
	return Request{
		Model:               "test-model",
		Currency:            "CREDIT",
		Strategy:            config.StrategyCheapest,
		InputEstimateTokens: 1000,
		MaxOutputTokens:     1000,
	}
}

func mustDecide(t *testing.T, d Decider, snap Snapshot, req Request) Decision {
	t.Helper()
	decision, err := d.Decide(context.Background(), snap, req)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	return decision
}

func TestCheapestSelectsLowestCost(t *testing.T) {
	snap := buildSnapshot(testNow, 5*time.Minute,
		closedSpec("expensive", 3_000_000, 6_000_000),
		closedSpec("cheap", 1_000_000, 2_000_000),
		closedSpec("middle", 2_000_000, 4_000_000),
	)
	d := NewDecider()
	decision := mustDecide(t, d, snap, testRequest())
	if decision.UpstreamID != "cheap" {
		t.Fatalf("upstream = %q, want cheap", decision.UpstreamID)
	}
	if decision.Strategy != config.StrategyCheapest {
		t.Fatalf("strategy = %q", decision.Strategy)
	}
	if decision.Reason != ReasonSelected {
		t.Fatalf("reason = %q, want selected", decision.Reason)
	}
	if decision.CandidateCount != 3 {
		t.Fatalf("candidate count = %d, want 3", decision.CandidateCount)
	}
	// Input 1000 at 1_000_000/M and output 1000 at 2_000_000/M = 1000 + 2000.
	if decision.CompareCostMinor != 3000 {
		t.Fatalf("compare cost = %d, want 3000", decision.CompareCostMinor)
	}
}

func TestCheapestTieBreaks(t *testing.T) {
	t.Run("higher success rate first", func(t *testing.T) {
		low := closedSpec("low-health", 1_000_000, 2_000_000)
		low.successBPS = 9_000
		low.priority = 1
		high := closedSpec("high-health", 1_000_000, 2_000_000)
		high.successBPS = 10_000
		high.priority = 20
		snap := buildSnapshot(testNow, 5*time.Minute, low, high)
		if got := mustDecide(t, NewDecider(), snap, testRequest()).UpstreamID; got != "high-health" {
			t.Fatalf("upstream = %q, want high-health", got)
		}
	})

	t.Run("lower priority next", func(t *testing.T) {
		higher := closedSpec("priority-20", 1_000_000, 2_000_000)
		higher.priority = 20
		lower := closedSpec("priority-10", 1_000_000, 2_000_000)
		lower.priority = 10
		snap := buildSnapshot(testNow, 5*time.Minute, higher, lower)
		if got := mustDecide(t, NewDecider(), snap, testRequest()).UpstreamID; got != "priority-10" {
			t.Fatalf("upstream = %q, want priority-10", got)
		}
	})

	t.Run("lexicographic id last", func(t *testing.T) {
		zeta := closedSpec("zeta", 1_000_000, 2_000_000)
		alpha := closedSpec("alpha", 1_000_000, 2_000_000)
		snap := buildSnapshot(testNow, 5*time.Minute, zeta, alpha)
		if got := mustDecide(t, NewDecider(), snap, testRequest()).UpstreamID; got != "alpha" {
			t.Fatalf("upstream = %q, want alpha", got)
		}
	})

	t.Run("weights do not participate", func(t *testing.T) {
		light := closedSpec("aaa-light", 1_000_000, 2_000_000)
		light.weight = 1
		heavy := closedSpec("zzz-heavy", 1_000_000, 2_000_000)
		heavy.weight = 1_000_000
		snap := buildSnapshot(testNow, 5*time.Minute, light, heavy)
		if got := mustDecide(t, NewDecider(), snap, testRequest()).UpstreamID; got != "aaa-light" {
			t.Fatalf("upstream = %q, want the lexicographic id regardless of weight", got)
		}
	})
}

type sequenceRNG struct {
	values []int64
	next   int
}

func (r *sequenceRNG) Int63n(n int64) int64 {
	if r.next >= len(r.values) {
		panic("sequenceRNG exhausted")
	}
	v := r.values[r.next]
	r.next++
	if v < 0 || v >= n {
		panic("sequenceRNG value out of range")
	}
	return v
}

func TestPrioritySelectsWithinLowestPriorityGroupByWeight(t *testing.T) {
	light := closedSpec("light", 1_000_000, 2_000_000)
	light.priority = 1
	light.weight = 1
	heavy := closedSpec("heavy", 1_000_000, 2_000_000)
	heavy.priority = 1
	heavy.weight = 3
	other := closedSpec("other-group", 100_000, 100_000) // cheaper but priority 2
	other.priority = 2
	other.weight = 100
	snap := buildSnapshot(testNow, 5*time.Minute, light, heavy, other)
	req := testRequest()
	req.Strategy = config.StrategyPriority

	// Total weight is 4; draws 0 -> light, 1..3 -> heavy.
	cases := []struct {
		draw int64
		want string
	}{
		{0, "light"},
		{1, "heavy"},
		{2, "heavy"},
		{3, "heavy"},
	}
	for _, tc := range cases {
		d := NewDecider(WithRNG(&sequenceRNG{values: []int64{tc.draw}}))
		decision := mustDecide(t, d, snap, req)
		if decision.UpstreamID != tc.want {
			t.Fatalf("draw %d selected %q, want %q", tc.draw, decision.UpstreamID, tc.want)
		}
		if decision.CandidateCount != 3 {
			t.Fatalf("candidate count = %d, want 3", decision.CandidateCount)
		}
	}
}

func TestPriorityZeroWeightsAreUniform(t *testing.T) {
	a := closedSpec("alpha", 1_000_000, 2_000_000)
	a.priority = 1
	a.weight = 0
	b := closedSpec("beta", 1_000_000, 2_000_000)
	b.priority = 1
	b.weight = 0
	snap := buildSnapshot(testNow, 5*time.Minute, a, b)
	req := testRequest()
	req.Strategy = config.StrategyPriority

	d0 := NewDecider(WithRNG(&sequenceRNG{values: []int64{0}}))
	if got := mustDecide(t, d0, snap, req).UpstreamID; got != "alpha" {
		t.Fatalf("draw 0 selected %q, want alpha", got)
	}
	d1 := NewDecider(WithRNG(&sequenceRNG{values: []int64{1}}))
	if got := mustDecide(t, d1, snap, req).UpstreamID; got != "beta" {
		t.Fatalf("draw 1 selected %q, want beta", got)
	}
}

func TestLatencyAwareScore(t *testing.T) {
	slowCheap := closedSpec("slow-cheap", 1_000_000, 2_000_000)
	slowCheap.ewma = 100 * time.Millisecond
	fastExpensive := closedSpec("fast-expensive", 10_000_000, 20_000_000)
	fastExpensive.ewma = 10 * time.Millisecond
	snap := buildSnapshot(testNow, 5*time.Minute, slowCheap, fastExpensive)
	req := testRequest()
	req.Strategy = config.StrategyLatencyAware

	t.Run("latency weighted higher picks the fast upstream", func(t *testing.T) {
		snap.LatencyWeights = config.LatencyWeightsConfig{LatencyBPS: 9_000, PriceBPS: 1_000, DefaultLatency: 50 * time.Millisecond}
		decision := mustDecide(t, NewDecider(), snap, req)
		if decision.UpstreamID != "fast-expensive" {
			t.Fatalf("upstream = %q, want fast-expensive", decision.UpstreamID)
		}
	})

	t.Run("price weighted higher picks the cheap upstream", func(t *testing.T) {
		snap.LatencyWeights = config.LatencyWeightsConfig{LatencyBPS: 1_000, PriceBPS: 9_000, DefaultLatency: 50 * time.Millisecond}
		decision := mustDecide(t, NewDecider(), snap, req)
		if decision.UpstreamID != "slow-cheap" {
			t.Fatalf("upstream = %q, want slow-cheap", decision.UpstreamID)
		}
	})
}

func TestLatencyAwareUsesDefaultLatencyWhenEWMAMissing(t *testing.T) {
	noSample := closedSpec("no-sample", 1_000_000, 2_000_000)
	noSample.ewma = 0
	slow := closedSpec("slow", 1_000_000, 2_000_000)
	slow.ewma = 500 * time.Millisecond
	snap := buildSnapshot(testNow, 5*time.Minute, noSample, slow)
	snap.LatencyWeights = config.LatencyWeightsConfig{LatencyBPS: 9_000, PriceBPS: 1_000, DefaultLatency: 20 * time.Millisecond}
	req := testRequest()
	req.Strategy = config.StrategyLatencyAware
	decision := mustDecide(t, NewDecider(), snap, req)
	if decision.UpstreamID != "no-sample" {
		t.Fatalf("upstream = %q, want the candidate using default_latency", decision.UpstreamID)
	}
}

func TestLatencyAwareRejectsMissingCoefficients(t *testing.T) {
	snap := buildSnapshot(testNow, 5*time.Minute, closedSpec("up-a", 1_000_000, 2_000_000))
	req := testRequest()
	req.Strategy = config.StrategyLatencyAware

	snap.LatencyWeights = config.LatencyWeightsConfig{LatencyBPS: 0, PriceBPS: 9_000, DefaultLatency: time.Millisecond}
	if _, err := NewDecider().Decide(context.Background(), snap, req); !errors.Is(err, ErrLatencyWeightsInvalid) {
		t.Fatalf("latency_bps=0 error = %v, want ErrLatencyWeightsInvalid", err)
	}
	snap.LatencyWeights = config.LatencyWeightsConfig{LatencyBPS: 9_000, PriceBPS: 0, DefaultLatency: time.Millisecond}
	if _, err := NewDecider().Decide(context.Background(), snap, req); !errors.Is(err, ErrLatencyWeightsInvalid) {
		t.Fatalf("price_bps=0 error = %v, want ErrLatencyWeightsInvalid", err)
	}
}

func TestLatencyAwareRejectsMissingLatencyAndDefault(t *testing.T) {
	spec := closedSpec("up-a", 1_000_000, 2_000_000)
	spec.ewma = 0
	snap := buildSnapshot(testNow, 5*time.Minute, spec)
	snap.LatencyWeights = config.LatencyWeightsConfig{LatencyBPS: 5_000, PriceBPS: 5_000}
	req := testRequest()
	req.Strategy = config.StrategyLatencyAware
	if _, err := NewDecider().Decide(context.Background(), snap, req); !errors.Is(err, ErrLatencyWeightsInvalid) {
		t.Fatalf("error = %v, want ErrLatencyWeightsInvalid", err)
	}
}

func TestPriceSnapshotExpired(t *testing.T) {
	spec := closedSpec("up-a", 1_000_000, 2_000_000)
	req := testRequest()

	expired := buildSnapshot(testNow, 5*time.Minute, spec)
	expired.Now = testNow.Add(5*time.Minute + time.Nanosecond)
	if _, err := NewDecider().Decide(context.Background(), expired, req); !errors.Is(err, ErrPriceUnavailable) {
		t.Fatalf("expired snapshot error = %v, want ErrPriceUnavailable", err)
	}

	fresh := buildSnapshot(testNow, 5*time.Minute, spec)
	fresh.Now = testNow.Add(5 * time.Minute)
	if _, err := NewDecider().Decide(context.Background(), fresh, req); err != nil {
		t.Fatalf("snapshot exactly at TTL error = %v, want success", err)
	}

	zeroTTL := buildSnapshot(testNow, 0, spec)
	if _, err := NewDecider().Decide(context.Background(), zeroTTL, req); !errors.Is(err, ErrPriceUnavailable) {
		t.Fatalf("zero TTL error = %v, want ErrPriceUnavailable", err)
	}
}

func TestNoPriceForModel(t *testing.T) {
	snap := buildSnapshot(testNow, 5*time.Minute, closedSpec("up-a", 1_000_000, 2_000_000))
	req := testRequest()
	req.Model = "unknown-model"
	if _, err := NewDecider().Decide(context.Background(), snap, req); !errors.Is(err, ErrPriceUnavailable) {
		t.Fatalf("error = %v, want ErrPriceUnavailable", err)
	}
}

func TestCurrencyMismatchIsPriceUnavailable(t *testing.T) {
	snap := buildSnapshot(testNow, 5*time.Minute, closedSpec("up-a", 1_000_000, 2_000_000))
	req := testRequest()
	req.Currency = "USD"
	if _, err := NewDecider().Decide(context.Background(), snap, req); !errors.Is(err, ErrPriceUnavailable) {
		t.Fatalf("error = %v, want ErrPriceUnavailable", err)
	}
}

func TestCurrencyMismatchExcludesOnlyThatUpstream(t *testing.T) {
	credit := closedSpec("credit", 9_000_000, 9_000_000)
	usd := closedSpec("usd", 1_000_000, 2_000_000)
	usd.models["test-model"] = upstream.ModelPrice{
		PublicName: "test-model",
		Currency:   "USD",
		Input:      1_000_000,
		Output:     2_000_000,
	}
	snap := buildSnapshot(testNow, 5*time.Minute, credit, usd)
	decision := mustDecide(t, NewDecider(), snap, testRequest())
	if decision.UpstreamID != "credit" {
		t.Fatalf("upstream = %q, want credit (the only comparable currency)", decision.UpstreamID)
	}
}

func TestOpenAndHalfOpenAreNotEligible(t *testing.T) {
	open := closedSpec("open", 1_000_000, 2_000_000)
	open.state = upstream.CircuitOpen
	halfOpen := closedSpec("half-open", 1_000_000, 2_000_000)
	halfOpen.state = upstream.CircuitHalfOpen
	snap := buildSnapshot(testNow, 5*time.Minute, open, halfOpen)
	if _, err := NewDecider().Decide(context.Background(), snap, testRequest()); !errors.Is(err, ErrNoEligibleUpstream) {
		t.Fatalf("error = %v, want ErrNoEligibleUpstream", err)
	}
}

func TestClosedUpstreamIsEligibleWhenOthersOpen(t *testing.T) {
	open := closedSpec("open", 1_000_000, 2_000_000)
	open.state = upstream.CircuitOpen
	closed := closedSpec("closed", 5_000_000, 5_000_000)
	snap := buildSnapshot(testNow, 5*time.Minute, open, closed)
	decision := mustDecide(t, NewDecider(), snap, testRequest())
	if decision.UpstreamID != "closed" {
		t.Fatalf("upstream = %q, want closed", decision.UpstreamID)
	}
	if decision.CandidateCount != 1 {
		t.Fatalf("candidate count = %d, want 1", decision.CandidateCount)
	}
}

func TestMissingHealthEntryIsNotEligible(t *testing.T) {
	spec := closedSpec("up-a", 1_000_000, 2_000_000)
	snap := buildSnapshot(testNow, 5*time.Minute, spec)
	delete(snap.Health.ByID, "up-a")
	if _, err := NewDecider().Decide(context.Background(), snap, testRequest()); !errors.Is(err, ErrNoEligibleUpstream) {
		t.Fatalf("error = %v, want ErrNoEligibleUpstream", err)
	}
}

func TestExcludeUpstreams(t *testing.T) {
	cheap := closedSpec("cheap", 1_000_000, 2_000_000)
	middle := closedSpec("middle", 2_000_000, 4_000_000)
	snap := buildSnapshot(testNow, 5*time.Minute, cheap, middle)
	req := testRequest()
	req.ExcludeUpstreams = []string{"cheap"}
	decision := mustDecide(t, NewDecider(), snap, req)
	if decision.UpstreamID != "middle" {
		t.Fatalf("upstream = %q, want middle", decision.UpstreamID)
	}
	if decision.CandidateCount != 1 {
		t.Fatalf("candidate count = %d, want 1", decision.CandidateCount)
	}

	req.ExcludeUpstreams = []string{"cheap", "middle"}
	if _, err := NewDecider().Decide(context.Background(), snap, req); !errors.Is(err, ErrNoEligibleUpstream) {
		t.Fatalf("error = %v, want ErrNoEligibleUpstream", err)
	}
}

func TestUnknownStrategy(t *testing.T) {
	snap := buildSnapshot(testNow, 5*time.Minute, closedSpec("up-a", 1_000_000, 2_000_000))
	req := testRequest()
	req.Strategy = "magic"
	_, err := NewDecider().Decide(context.Background(), snap, req)
	if !errors.Is(err, ErrUnknownStrategy) {
		t.Fatalf("error = %v, want ErrUnknownStrategy", err)
	}
}

func TestEmptyStrategyDefaultsToCheapest(t *testing.T) {
	cheap := closedSpec("cheap", 1_000_000, 2_000_000)
	expensive := closedSpec("expensive", 9_000_000, 9_000_000)
	snap := buildSnapshot(testNow, 5*time.Minute, cheap, expensive)
	req := testRequest()
	req.Strategy = ""
	decision := mustDecide(t, NewDecider(), snap, req)
	if decision.UpstreamID != "cheap" {
		t.Fatalf("upstream = %q, want cheap", decision.UpstreamID)
	}
	if decision.Strategy != config.StrategyCheapest {
		t.Fatalf("strategy = %q, want cheapest", decision.Strategy)
	}
}

func TestCompareCostOverflowReturnsError(t *testing.T) {
	spec := closedSpec("up-a", math.MaxInt64, math.MaxInt64)
	snap := buildSnapshot(testNow, 5*time.Minute, spec)
	req := testRequest()
	req.InputEstimateTokens = math.MaxInt64
	req.MaxOutputTokens = math.MaxInt64
	_, err := NewDecider().Decide(context.Background(), snap, req)
	if !errors.Is(err, pricing.ErrOverflow) {
		t.Fatalf("error = %v, want pricing.ErrOverflow", err)
	}
}

func TestCanceledContext(t *testing.T) {
	snap := buildSnapshot(testNow, 5*time.Minute, closedSpec("up-a", 1_000_000, 2_000_000))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewDecider().Decide(ctx, snap, testRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}
