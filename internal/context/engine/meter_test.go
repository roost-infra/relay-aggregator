package engine

import (
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func TestEffectiveTokenCountPrefersUpstreamUsage(t *testing.T) {
	t.Parallel()
	state := core.State{Usage: &core.UsageMeter{
		InputTokens:   60_000,
		InputSource:   core.UsageSourceUpstream,
		LocalEstimate: 12_000,
	}}
	tokens, source := effectiveTokenCount(state, 9_000)
	if tokens != 60_000 || source != core.UsageSourceUpstream {
		t.Fatalf("effectiveTokenCount = %d/%s, want 60000/usage", tokens, source)
	}
}

func TestEffectiveTokenCountFallsBackToPreviousEstimate(t *testing.T) {
	t.Parallel()
	state := core.State{Usage: &core.UsageMeter{LocalEstimate: 12_000}}
	tokens, source := effectiveTokenCount(state, 9_000)
	if tokens != 9_000 || source != core.UsageSourceEstimate {
		t.Fatalf("effectiveTokenCount = %d/%s, want the min(prev, inbound) estimate", tokens, source)
	}

	tokens, _ = effectiveTokenCount(state, 20_000)
	if tokens != 12_000 {
		t.Fatalf("effectiveTokenCount = %d, want the previous local estimate", tokens)
	}
}

func TestEffectiveTokenCountFirstTurnIsZero(t *testing.T) {
	t.Parallel()
	for _, state := range []core.State{{}, {Usage: &core.UsageMeter{}}, {Usage: &core.UsageMeter{InputTokens: 0, InputSource: core.UsageSourceUpstream}}} {
		tokens, source := effectiveTokenCount(state, 80_000)
		if tokens != 0 || source != core.UsageSourceEstimate {
			t.Fatalf("first-turn meter = %d/%s, want 0/estimate", tokens, source)
		}
	}
}
