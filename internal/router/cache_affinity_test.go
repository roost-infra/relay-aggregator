package router

import (
	"context"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestCacheAffinityIsStableAndDeterministic(t *testing.T) {
	snapshot := buildSnapshot(testNow, time.Minute,
		closedSpec("a", 1000, 1000),
		closedSpec("b", 1000, 1000),
		closedSpec("c", 1000, 1000),
	)
	decider := NewDecider()
	request := testRequest()
	request.CacheAffinity = true
	request.CacheKey = "cache-prefix-key-1"

	first := mustDecide(t, decider, snapshot, request)
	for i := 0; i < 8; i++ {
		again := mustDecide(t, decider, snapshot, request)
		if again.UpstreamID != first.UpstreamID {
			t.Fatalf("same cache key moved from %q to %q", first.UpstreamID, again.UpstreamID)
		}
	}
	if first.Reason != ReasonCacheAffinity {
		t.Fatalf("reason = %q, want %q", first.Reason, ReasonCacheAffinity)
	}
	if first.Strategy != config.StrategyCheapest {
		t.Fatalf("strategy = %q, want %q", first.Strategy, config.StrategyCheapest)
	}

	// Reordering the catalog must not change ownership: rendezvous hashing is
	// order independent.
	reversed := buildSnapshot(testNow, time.Minute,
		closedSpec("c", 1000, 1000),
		closedSpec("b", 1000, 1000),
		closedSpec("a", 1000, 1000),
	)
	if got := mustDecide(t, decider, reversed, request); got.UpstreamID != first.UpstreamID {
		t.Fatalf("catalog reorder moved the key: %q vs %q", got.UpstreamID, first.UpstreamID)
	}
}

func TestCacheAffinityDistributesDistinctKeys(t *testing.T) {
	snapshot := buildSnapshot(testNow, time.Minute,
		closedSpec("a", 1000, 1000),
		closedSpec("b", 1000, 1000),
		closedSpec("c", 1000, 1000),
	)
	decider := NewDecider()
	owners := map[string]bool{}
	for _, key := range []string{"one", "two", "three", "four", "five", "six"} {
		request := testRequest()
		request.CacheAffinity = true
		request.CacheKey = key
		decision := mustDecide(t, decider, snapshot, request)
		owners[decision.UpstreamID] = true
	}
	if len(owners) < 2 {
		t.Fatalf("distinct cache keys all landed on one upstream: %v", owners)
	}
}

func TestCacheAffinityRespectsExclusionsAndFallsBack(t *testing.T) {
	snapshot := buildSnapshot(testNow, time.Minute,
		closedSpec("a", 1000, 1000),
		closedSpec("b", 1000, 1000),
	)
	decider := NewDecider()
	request := testRequest()
	request.CacheKey = "some-key"

	// Without the opt-in bit the strategy's normal ranking wins and the reason
	// is not the affinity reason.
	plain := mustDecide(t, decider, snapshot, request)
	if plain.Reason == ReasonCacheAffinity {
		t.Fatalf("affinity ran without CacheAffinity: %+v", plain)
	}

	request.CacheAffinity = true
	preferred := mustDecide(t, decider, snapshot, request)
	other := "a"
	if preferred.UpstreamID == "a" {
		other = "b"
	}
	request.ExcludeUpstreams = []string{preferred.UpstreamID}
	fallback := mustDecide(t, decider, snapshot, request)
	if fallback.UpstreamID == preferred.UpstreamID {
		t.Fatalf("excluded upstream was selected: %+v", fallback)
	}
	if fallback.UpstreamID != other {
		t.Fatalf("fallback = %q, want the only remaining upstream %q", fallback.UpstreamID, other)
	}
}

func TestChooseCacheAffinityHashScores(t *testing.T) {
	// The score helper is the contract the gateway relies on; it must be
	// stable across calls and differ by upstream id.
	first := affinityScore("key", "upstream-a")
	if first != affinityScore("key", "upstream-a") {
		t.Fatal("affinity score is not deterministic")
	}
	if first == affinityScore("key", "upstream-b") {
		t.Fatal("affinity score ignores the upstream id")
	}
	if first == affinityScore("other-key", "upstream-a") {
		t.Fatal("affinity score ignores the cache key")
	}
	decision, err := NewDecider().Decide(context.Background(), buildSnapshot(testNow, time.Minute,
		closedSpec("upstream-a", 1000, 1000),
		closedSpec("upstream-b", 1000, 1000),
	), Request{
		Model:               "test-model",
		Currency:            "CREDIT",
		Strategy:            config.StrategyCheapest,
		InputEstimateTokens: 1000,
		MaxOutputTokens:     1000,
		CacheKey:            "key",
		CacheAffinity:       true,
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if decision.UpstreamID != "upstream-a" && decision.UpstreamID != "upstream-b" {
		t.Fatalf("unexpected upstream %q", decision.UpstreamID)
	}
}
