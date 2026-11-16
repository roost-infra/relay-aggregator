package router

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// benchmarkSnapshot builds the documented measurement fixture: 20 upstreams,
// each offering 5 public models. All circuits are closed and carry EWMA
// samples, so every upstream is a candidate.
func benchmarkSnapshot() Snapshot {
	const upstreamCount = 20
	const modelCount = 5
	specs := make([]upstreamSpec, 0, upstreamCount)
	for i := 0; i < upstreamCount; i++ {
		models := make(map[string]upstream.ModelPrice, modelCount)
		for m := 0; m < modelCount; m++ {
			name := fmt.Sprintf("model-%d", m)
			input := int64(500_000 + i*50_000 + m*10_000)
			models[name] = upstream.ModelPrice{
				PublicName: name,
				Currency:   "CREDIT",
				Input:      input,
				Output:     input * 2,
				CacheRead:  input / 2,
				CacheWrite: input / 4,
			}
		}
		specs = append(specs, upstreamSpec{
			id:         fmt.Sprintf("upstream-%02d", i),
			priority:   i % 4,
			weight:     100,
			state:      upstream.CircuitClosed,
			successBPS: 9_900 - int64(i),
			ewma:       time.Duration(20+i*7) * time.Millisecond,
			models:     models,
		})
	}
	snap := buildSnapshot(testNow, 5*time.Minute, specs...)
	snap.LatencyWeights = config.LatencyWeightsConfig{
		LatencyBPS:     5_000,
		PriceBPS:       5_000,
		DefaultLatency: 100 * time.Millisecond,
	}
	return snap
}

func benchmarkRequest(strategy string) Request {
	return Request{
		Model:               "model-2",
		Currency:            "CREDIT",
		Strategy:            strategy,
		InputEstimateTokens: 4_000,
		MaxOutputTokens:     2_048,
	}
}

// benchRNG is a deterministic, allocation-free random source for benchmarks.
type benchRNG struct{ state uint64 }

func (r *benchRNG) Int63n(n int64) int64 {
	r.state = r.state*6364136223846793005 + 1442695040888963407
	return int64(r.state>>33) % n
}

func BenchmarkRouteDecision(b *testing.B) {
	snap := benchmarkSnapshot()
	strategies := []string{
		config.StrategyCheapest,
		config.StrategyPriority,
		config.StrategyLatencyAware,
	}
	for _, strategy := range strategies {
		strategy := strategy
		b.Run(strategy, func(b *testing.B) {
			var decider Decider
			if strategy == config.StrategyPriority {
				decider = NewDecider(WithRNG(&benchRNG{}))
			} else {
				decider = NewDecider()
			}
			req := benchmarkRequest(strategy)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := decider.Decide(ctx, snap, req); err != nil {
					b.Fatalf("Decide: %v", err)
				}
			}
		})
	}
}

// TestRouteDecisionP99Under10ms samples 10000 pure in-memory decisions per
// strategy and asserts the p99 stays under the documented 10ms budget.
func TestRouteDecisionP99Under10ms(t *testing.T) {
	const (
		samples    = 10_000
		warmupRuns = 1_000
		budget     = 10 * time.Millisecond
	)
	snap := benchmarkSnapshot()
	strategies := []string{
		config.StrategyCheapest,
		config.StrategyPriority,
		config.StrategyLatencyAware,
	}
	for _, strategy := range strategies {
		strategy := strategy
		t.Run(strategy, func(t *testing.T) {
			var decider Decider
			if strategy == config.StrategyPriority {
				decider = NewDecider(WithRNG(&benchRNG{}))
			} else {
				decider = NewDecider()
			}
			req := benchmarkRequest(strategy)
			ctx := context.Background()
			for i := 0; i < warmupRuns; i++ {
				if _, err := decider.Decide(ctx, snap, req); err != nil {
					t.Fatalf("warmup Decide: %v", err)
				}
			}
			durations := make([]time.Duration, samples)
			for i := 0; i < samples; i++ {
				start := time.Now()
				if _, err := decider.Decide(ctx, snap, req); err != nil {
					t.Fatalf("Decide: %v", err)
				}
				durations[i] = time.Since(start)
			}
			sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
			p50 := durations[samples/2]
			p99 := durations[samples*99/100]
			t.Logf("strategy=%s p50=%v p99=%v (budget %v)", strategy, p50, p99, budget)
			if p99 >= budget {
				t.Fatalf("strategy=%s p99 = %v, want < %v (p50 = %v)", strategy, p99, budget, p50)
			}
		})
	}
}
