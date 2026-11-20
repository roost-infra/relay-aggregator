package engine

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// TestComputeFoldEconomicsMatchesReference pins the ported #359 formulas with
// the reference's own example: S=50000, sigma=2000, T=17000 under the default
// (w=1, r=0.1, q=4) profile.
func TestComputeFoldEconomicsMatchesReference(t *testing.T) {
	econ := computeFoldEconomics(FoldEconomicsInput{
		S:             50_000,
		Sigma:         2_000,
		T:             17_000,
		ExpectedTurns: 4,
	}, DefaultPriceProfile())

	if econ.NetTokenDelta != 17_000+2_000-50_000 {
		t.Fatalf("net token delta = %d", econ.NetTokenDelta)
	}
	if got := econ.OneTimeCostUnits; math.Abs(got-18_300) > 1e-9 {
		t.Fatalf("one-time cost = %v, want 18300", got)
	}
	if got := econ.PerTurnSavingUnits; math.Abs(got-4_800) > 1e-9 {
		t.Fatalf("per-turn saving = %v, want 4800", got)
	}
	if got := econ.BreakevenTurns; math.Abs(got-18_300.0/4_800.0) > 1e-9 {
		t.Fatalf("breakeven = %v, want %v", got, 18_300.0/4_800.0)
	}
	if !econ.PaidBack {
		t.Fatal("four-turn horizon did not pay back")
	}
	if econ.ExpectedSavingUnits != 4_800*4 {
		t.Fatalf("expected saving = %v", econ.ExpectedSavingUnits)
	}

	// A one-turn horizon does NOT pay this fold back.
	short := computeFoldEconomics(FoldEconomicsInput{S: 50_000, Sigma: 2_000, T: 17_000, ExpectedTurns: 1}, DefaultPriceProfile())
	if short.PaidBack {
		t.Fatal("one-turn horizon claimed payback")
	}
}

// TestCacheAwareHighCacheReadSmallSavingSkips is the economics gate's negative
// case: a nearly fully cached prompt plus a small fold means the invalidation
// premium is larger than the saving, so the decision must be skipped.
func TestCacheAwareHighCacheReadSmallSavingSkips(t *testing.T) {
	cfg := testConfig()
	cfg.CacheAware.ExpectedTurns = 1
	eng, _ := testEngine(t, cfg)
	usage := &core.UsageMeter{InputTokens: 100_000, InputSource: core.UsageSourceUpstream, CacheReadTokens: 95_000}
	result := cacheAwareResult(2_000, usage)
	eval := eng.evaluateCacheAware(&wire.Request{System: "system"}, result)
	if !eval.Skip || eval.Reason != CacheAwareReasonCacheCost {
		t.Fatalf("gate = %+v, want skip reason %q", eval, CacheAwareReasonCacheCost)
	}
	if eval.CacheLossRatio < 1 {
		t.Fatalf("loss ratio = %v, want >= 1", eval.CacheLossRatio)
	}
	// Corrected valuation: the invalidation premium is (w-r)·T, not T·r.
	wantPremium := int64(math.Ceil(0.9 * float64(eval.InvalidatedPrefixTokens)))
	if eval.CacheLossTokens != wantPremium {
		t.Fatalf("cache loss = %d, want (w-r)*T = %d (not r*T = %d)", eval.CacheLossTokens, wantPremium, eval.InvalidatedPrefixTokens/10)
	}
	if eval.SummaryCostTokens == 0 || eval.OneTimeCostUnits == 0 {
		t.Fatalf("economics metrics not populated: %+v", eval)
	}
}

// TestCacheAwareWarmCacheLargeFoldAllows is the positive case: a big fold whose
// per-turn saving clears the invalidated prefix premium.
func TestCacheAwareWarmCacheLargeFoldAllows(t *testing.T) {
	cfg := testConfig()
	cfg.CacheAware.ExpectedTurns = 2
	eng, _ := testEngine(t, cfg)
	usage := &core.UsageMeter{InputTokens: 100_000, InputSource: core.UsageSourceUpstream, CacheReadTokens: 10_000}
	result := cacheAwareResult(80_000, usage)
	eval := eng.evaluateCacheAware(&wire.Request{System: "system"}, result)
	if eval.Skip {
		t.Fatalf("gate skipped a clearly positive fold: %+v", eval)
	}
	if eval.BreakevenTurns < 0 || eval.BreakevenTurns > 2 {
		t.Fatalf("breakeven = %v, want within the horizon", eval.BreakevenTurns)
	}
}

// TestDecisionLadderPersistsAndPuncturesSuppression drives the ladder through
// the session store: three hard failures persist, the next armed turn skips the
// decision and injects the advisory nudge once, and the counter resets.
func TestDecisionLadderPersistsAndPuncturesSuppression(t *testing.T) {
	cfg := decisionTestConfig()
	// The fallback turn arrives at 90% usage, i.e. in the pressure band: the
	// derived minimum benefit would be max(5000, 1% of 100k) = 5000 tokens and
	// the synthetic ready mass is only a few hundred. Lower it so this test
	// observes the ladder, not the pressure benefit gate.
	cfg.MinPressureBenefitTokens = 100
	eng, store := testEngine(t, cfg)
	ctx := context.Background()
	prepared := armDecisionTurnOn(t, eng)

	for i := 0; i < core.DecisionFallbackThreshold; i++ {
		if err := eng.RecordDecisionOutcome(ctx, prepared, DecisionFailed); err != nil {
			t.Fatalf("record failure %d: %v", i, err)
		}
	}
	state, found, err := store.Load(ctx, prepared.SessionKey)
	if err != nil || !found {
		t.Fatalf("load ladder state: found=%v err=%v", found, err)
	}
	if state.Nudge.ConsecutiveDecisionFailures != core.DecisionFallbackThreshold {
		t.Fatalf("persisted failures = %d, want %d", state.Nudge.ConsecutiveDecisionFailures, core.DecisionFallbackThreshold)
	}

	// Enough meter growth for the next arm (the configured floor is 20K).
	if _, err := eng.Settle(ctx, prepared, Usage{Input: 90_000, Output: 100, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle turn 2: %v", err)
	}
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "decision-session")
	turn3, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, anthropicTestMessages(16)), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 Prepare = %+v, %v", turn3, err)
	}
	if !turn3.DecisionFallbackUsed {
		t.Fatalf("ladder fallback did not fire: %+v", turn3.Trigger)
	}
	if turn3.HasPendingDecision() {
		t.Fatal("decision flow ran despite the fallback ladder")
	}
	if !strings.Contains(bodyText(t, turn3.Body), "Context upkeep suggestion") {
		t.Fatalf("fallback did not inject the advisory nudge: %s", turn3.Body)
	}
	state, found, err = store.Load(ctx, turn3.SessionKey)
	if err != nil || !found {
		t.Fatalf("reload ladder state: found=%v err=%v", found, err)
	}
	if state.Nudge.ConsecutiveDecisionFailures != 0 {
		t.Fatalf("fallback was not consumed: %d", state.Nudge.ConsecutiveDecisionFailures)
	}

	// A parsed answer also resets the counter (recordDecision ok=true).
	if err := eng.RecordDecisionOutcome(ctx, turn3, DecisionNo); err != nil {
		t.Fatalf("record parsed no: %v", err)
	}
	state, _, _ = store.Load(ctx, turn3.SessionKey)
	if state.Nudge.ConsecutiveDecisionFailures != 0 {
		t.Fatalf("parsed no did not reset the ladder: %d", state.Nudge.ConsecutiveDecisionFailures)
	}
}
