package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// cacheAwareResult builds the kernel-shaped result the gate consumes: one
// compressible message range at index 1 with the requested token size. The
// message texts are irrelevant to the estimate; only Ref/Tokens matter.
func cacheAwareResult(tokens int64, usage *core.UsageMeter) core.ProcessResult {
	messages := []core.Message{
		{RawID: "raw-1", Ref: "m1", Role: "user", ContentType: "text", Text: "system-adjacent stable head"},
		{RawID: "raw-2", Ref: "m2", Role: "assistant", ContentType: "text", Text: "compressible"},
		{RawID: "raw-3", Ref: "m3", Role: "user", ContentType: "text", Text: "compressible"},
		{RawID: "raw-4", Ref: "m4", Role: "assistant", ContentType: "text", Text: "tail"},
	}
	return core.ProcessResult{
		Messages: messages,
		Nudge: &core.Nudge{ShouldInject: true, CompressibleRanges: []core.RangeStat{
			{StartRef: "m2", EndRef: "m3", Tokens: tokens, Messages: 2},
		}},
		State: core.State{Usage: usage},
	}
}

func TestEstimateSummaryTokensUsesTightestBound(t *testing.T) {
	cfg := core.DefaultConfig() // MaxCompressionRatio 0.5, MaxSummaryTokens 2000
	if got := estimateSummaryTokens(10_000, 1, cfg); got != 2000 {
		t.Fatalf("one-range estimate = %d, want 2000 (summary cap)", got)
	}
	if got := estimateSummaryTokens(10_000, 10, cfg); got != 5000 {
		t.Fatalf("ten-range estimate = %d, want 5000 (ratio cap)", got)
	}
	cfg.MaxCompressionRatio = 0
	if got := estimateSummaryTokens(10_000, 1, cfg); got != 2000 {
		t.Fatalf("ratio-unset estimate = %d, want the summary cap", got)
	}
	cfg.MaxSummaryTokens = 0
	cfg.MaxCompressionRatio = 0
	if got := estimateSummaryTokens(10_000, 1, cfg); got != 10_000 {
		t.Fatalf("unbounded estimate = %d, want the source size (no provable saving)", got)
	}
}

func TestInvalidatedPrefixTokens(t *testing.T) {
	cases := []struct {
		read, prefix, want int64
	}{
		{0, 0, 0},
		{1000, 0, 1000},
		{1000, 400, 600},
		{1000, 1000, 0},
		{1000, 5000, 0},
	}
	for _, tc := range cases {
		if got := invalidatedPrefixTokens(tc.read, tc.prefix); got != tc.want {
			t.Fatalf("invalidatedPrefixTokens(%d,%d) = %d, want %d", tc.read, tc.prefix, got, tc.want)
		}
	}
}

func TestStablePrefixTokensCountsSystemToolsAndLeadingMessages(t *testing.T) {
	result := cacheAwareResult(1000, nil)
	result.Nudge.CompressibleRanges[0].StartRef = "m2"
	req := &wire.Request{
		System: "stable system",
		Tools:  []wire.ToolDef{{Name: "client_tool", Description: "does things"}},
	}
	got := stablePrefixTokens(req, result.Messages, result.Nudge.CompressibleRanges)
	floor := core.CountMessageTokens(result.Messages[0]) + core.EstimateTokens("stable system")
	if got <= floor {
		t.Fatalf("stable prefix = %d, want > %d (tools must count)", got, floor)
	}

	// An unresolvable range start is conservative: the whole prompt is at risk.
	if got := stablePrefixTokens(req, result.Messages, []core.RangeStat{{StartRef: "b999"}}); got != 0 {
		t.Fatalf("unresolvable prefix = %d, want 0", got)
	}
}

func TestEvaluateCacheAwarePositive(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	usage := &core.UsageMeter{InputTokens: 50_000, InputSource: core.UsageSourceUpstream, CacheReadTokens: 1_000}
	result := cacheAwareResult(10_000, usage)
	req := &wire.Request{System: "system"}
	eval := eng.evaluateCacheAware(req, result)
	if eval.Skip {
		t.Fatalf("gate skipped a clearly positive fold: %+v", eval)
	}
	if eval.ExpectedSavedTokens <= 0 || eval.CacheLossTokens <= 0 {
		t.Fatalf("metrics not populated: %+v", eval)
	}
	if eval.ExpectedSavedTokens <= eval.CacheLossTokens {
		t.Fatalf("saving %d does not clear loss %d", eval.ExpectedSavedTokens, eval.CacheLossTokens)
	}
}

func TestEvaluateCacheAwareNegative(t *testing.T) {
	cfg := testConfig()
	// One-turn payback horizon: a small fold cannot recover the invalidation
	// premium of a nearly fully cached prompt.
	cfg.CacheAware.ExpectedTurns = 1
	eng, _ := testEngine(t, cfg)
	// A small fold cannot pay back invalidating a large measured cache.
	usage := &core.UsageMeter{InputTokens: 100_000, InputSource: core.UsageSourceUpstream, CacheReadTokens: 100_000}
	result := cacheAwareResult(2_000, usage)
	eval := eng.evaluateCacheAware(&wire.Request{System: "system"}, result)
	if !eval.Skip || eval.Reason != CacheAwareReasonCacheCost {
		t.Fatalf("gate = %+v, want skip reason %q", eval, CacheAwareReasonCacheCost)
	}
	if eval.CacheLossRatio <= cfg.CacheAware.MaxCacheLossRatio {
		t.Fatalf("loss ratio = %f, want > %f", eval.CacheLossRatio, cfg.CacheAware.MaxCacheLossRatio)
	}
}

func TestEvaluateCacheAwareWithoutMeasurementAllows(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	result := cacheAwareResult(2_000, nil)
	if eval := eng.evaluateCacheAware(&wire.Request{System: "system"}, result); eval.Skip {
		t.Fatalf("gate skipped without a measured cache: %+v", eval)
	}
	// The first turn's local estimate is not a cache measurement either.
	usage := &core.UsageMeter{LocalEstimate: 50_000}
	result = cacheAwareResult(2_000, usage)
	if eval := eng.evaluateCacheAware(&wire.Request{System: "system"}, result); eval.Skip {
		t.Fatalf("gate skipped on a local-only meter: %+v", eval)
	}
}

// TestCacheAwareSkipIsPassthrough drives the gate through Prepare: a measured
// cache whose invalidation dwarfs the fold saving must produce the exact
// passthrough contract (nil Prepared, ErrNotEligible, no state write).
func TestCacheAwareSkipIsPassthrough(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	eng, store := testEngine(t, cfg)
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "cache-aware-negative")
	ctx := context.Background()

	turn1Messages := anthropicTestMessages(12)
	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, turn1Messages), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 = %+v, %v", turn1, err)
	}
	// Nearly the whole prompt was cached last turn; folding a small span would
	// invalidate far more cached value than it removes.
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 100, CacheRead: 60_000}); err != nil {
		t.Fatalf("settle turn 1: %v", err)
	}
	before, found, err := store.Load(ctx, turn1.SessionKey)
	if err != nil || !found {
		t.Fatalf("load seeded state: found=%v err=%v", found, err)
	}

	observer := &recordingObserver{}
	eng.observer = observer
	body := anthropicTestBody(t, anthropicSystemHead, append(turn1Messages, anthropicTestMessages(14)[12:]...))
	prepared, prepErr := prepareAnthropic(t, eng, body, headers, "req-2")
	if prepared != nil {
		t.Fatalf("negative gate prepared a rewrite: %+v", prepared)
	}
	if !errors.Is(prepErr, ErrNotEligible) {
		t.Fatalf("error = %v, want ErrNotEligible", prepErr)
	}
	event, ok := observer.find("cache_aware_skip")
	if !ok || event.Error != CacheAwareReasonCacheCost {
		t.Fatalf("skip event = %+v (found=%v)", event, ok)
	}
	if event.CacheAwareReason != CacheAwareReasonCacheCost {
		t.Fatalf("skip reason = %q", event.CacheAwareReason)
	}
	if event.ExpectedSavedTokens > event.CacheLossTokens {
		t.Fatalf("skip event metrics do not show a negative: saved=%d loss=%d", event.ExpectedSavedTokens, event.CacheLossTokens)
	}
	after, found, err := store.Load(ctx, turn1.SessionKey)
	if err != nil || !found {
		t.Fatalf("load state after skip: found=%v err=%v", found, err)
	}
	beforeJSON, err := json.Marshal(before)
	if err != nil {
		t.Fatalf("encode state before: %v", err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil {
		t.Fatalf("encode state after: %v", err)
	}
	if string(beforeJSON) != string(afterJSON) {
		t.Fatal("cache-aware skip mutated the persisted session state")
	}
}

// TestCacheAwareDisabledKeepsLegacyBehavior pins the opt-out: the gate must
// never skip when Enabled is false, even with a large measured cache.
func TestCacheAwareDisabledKeepsLegacyBehavior(t *testing.T) {
	cfg := testConfig()
	cfg.CacheAware = &CacheAwareConfig{Enabled: false}
	eng, store := testEngine(t, cfg)
	ctx := context.Background()
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "cache-aware-disabled")

	clientMessages := anthropicTestMessages(12)
	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, clientMessages), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 = %+v, %v", turn1, err)
	}
	state, found, err := store.Load(ctx, turn1.SessionKey)
	if err != nil || !found {
		t.Fatalf("seed state: found=%v err=%v", found, err)
	}
	state.Usage = &core.UsageMeter{InputTokens: 60_000, InputSource: core.UsageSourceUpstream, CacheReadTokens: 60_000}
	if err := store.Save(ctx, turn1.SessionKey, state, cfg.StoreTTL); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	prepared, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, append(clientMessages, anthropicTestMessages(14)[12:]...)), headers, "req-2")
	if err != nil || prepared == nil {
		t.Fatalf("disabled gate = %+v, %v; want a prepared request", prepared, err)
	}
}
