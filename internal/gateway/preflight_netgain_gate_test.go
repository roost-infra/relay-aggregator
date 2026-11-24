package gateway

import (
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// TestPreflightNetGainGate pins the counterfactual gate:
// saved×cost − share×retail − summary − cache_loss, using the routed model's
// retail and CNY cost prices and the configured user share.
func TestPreflightNetGainGate(t *testing.T) {
	t.Parallel()
	h := &Handler{deps: Deps{
		Config: &config.Config{
			ContextCompression: config.ContextCompressionConfig{SavingsShareBPS: 2500, MinNetGainMinor: 1_000},
		},
		Clock: clock.Real{},
	}}
	up := upstream.Upstream{Models: map[string]upstream.ModelPrice{
		"sonnet-5.5": {
			PublicName: "sonnet-5.5", Currency: "CREDIT",
			Input: 1_122_500, Output: 5_610_000, CacheRead: 57_500,
			CostConfigured: true, CostInput: 544_000, CostOutput: 4_080_000, CostCacheRead: 54_400,
		},
	}}
	plan := &engine.PreflightPlan{PayloadTokens: 150_000, ExpectedSavingTokens: 63_000, SummaryMaxTokens: 2_000}

	gain, ok := h.preflightNetGain(up, "sonnet-5.5", plan)
	if !ok {
		t.Fatal("preflightNetGain returned no estimate for a priced upstream")
	}
	// 63000×0.544 = 34272; share 15750×1.1225 = 17679; summary 2000×4.08 = 8160.
	want := int64(34_272 - 17_679 - 8_160)
	if gain != want {
		t.Fatalf("net gain = %d, want %d", gain, want)
	}
	if gain < h.deps.Config.ContextCompression.MinNetGainMinor {
		t.Fatalf("profitable fold %d was below the floor", gain)
	}

	// The same fold becomes a loss once it invalidates a cached prefix: the
	// (input − cache_read) premium on 50k tokens outweighs the saving.
	plan.InvalidatedTokens = 50_000
	gain, ok = h.preflightNetGain(up, "sonnet-5.5", plan)
	if !ok {
		t.Fatal("preflightNetGain returned no estimate")
	}
	if gain >= h.deps.Config.ContextCompression.MinNetGainMinor {
		t.Fatalf("cache-loss fold net gain = %d, want below min %d", gain, h.deps.Config.ContextCompression.MinNetGainMinor)
	}
}
