package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// preflightTestConfig returns a live engine configuration with the preflight
// lane enabled. The payload/window numbers are chosen so the synthetic
// transcripts land inside the requested band.
func preflightTestConfig() ContextCompressionConfig {
	cfg := testConfig()
	cfg.ContextWindow = 13000
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	cfg.MaxSummaryTokens = 512
	preflight := DefaultPreflightConfig()
	preflight.Enabled = true
	preflight.TargetPct = 0.75
	preflight.WallPct = 0.95
	preflight.BatchRanges = 8
	preflight.MinGainTokens = 0
	preflight.MaxRounds = 4
	preflight.Timeout = 60 * time.Second
	cfg.Preflight = &preflight
	return cfg
}

// preflightMessages builds an alternating transcript whose messages are large
// enough to cross the test window.
func preflightMessages(n int) []map[string]any {
	messages := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("msg-%02d %s", i+1, strings.Repeat("context detail ", 200)),
		})
	}
	return messages
}

func preflightSummaries(t *testing.T, plan *PreflightPlan) []core.Range {
	t.Helper()
	out := make([]core.Range, 0, len(plan.Ranges))
	for i, span := range plan.Ranges {
		out = append(out, core.Range{
			StartRef: span.StartRef,
			EndRef:   span.EndRef,
			Summary: fmt.Sprintf("summary %d: decisions, paths and open objectives for span %s-%s are preserved here for a later reader.",
				i+1, span.StartRef, span.EndRef),
			Topic: fmt.Sprintf("topic-%d", i+1),
		})
	}
	return out
}

func TestPreflightDisabledProducesNoPlan(t *testing.T) {
	cfg := preflightTestConfig()
	preflight := *cfg.Preflight
	preflight.Enabled = false
	cfg.Preflight = &preflight
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	if plan := eng.PreflightPlan(prepared); plan != nil {
		t.Fatalf("disabled preflight produced a plan: %+v", plan)
	}
}

func TestPreflightUnderTargetProducesNoPlan(t *testing.T) {
	cfg := preflightTestConfig()
	// A large window keeps the same transcript far under the 75% target.
	cfg.ContextWindow = 1_000_000
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	if plan := eng.PreflightPlan(prepared); plan != nil {
		t.Fatalf("under-target request produced a plan: %+v", plan)
	}
}

func TestPreflightSelectsMultipleRangesLargestFirst(t *testing.T) {
	cfg := preflightTestConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("over-target request produced no preflight plan")
	}
	if len(plan.Ranges) < 2 {
		t.Fatalf("plan folded %d range(s), want at least 2 (batching)", len(plan.Ranges))
	}
	if len(plan.Ranges) > cfg.Preflight.BatchRanges {
		t.Fatalf("plan folded %d ranges, above batch_ranges %d", len(plan.Ranges), cfg.Preflight.BatchRanges)
	}
	if plan.TargetTokens != 9750 || plan.WallTokens != 12350 {
		t.Fatalf("bands = target %d wall %d, want 9750/12350", plan.TargetTokens, plan.WallTokens)
	}
	// Outside the preserveRecent zone: every span ends before the protected
	// tail. The last user message is always protected too.
	limit := len(prepared.WorkingMessages) - cfg.PreserveRecentMessages
	for _, span := range plan.Ranges {
		_, end, err := eng.kernel.ResolveBoundaries(span.StartRef, span.EndRef, prepared.WorkingMessages, prepared.State)
		if err != nil {
			t.Fatalf("resolve %s-%s: %v", span.StartRef, span.EndRef, err)
		}
		if end >= limit {
			t.Fatalf("span %s-%s ends at %d, inside the protected recent zone (limit %d)", span.StartRef, span.EndRef, end, limit)
		}
	}
	// Largest-first among the cache-safe ranges.
	if plan.Ranges[0].Tokens < plan.Ranges[len(plan.Ranges)-1].Tokens {
		t.Fatalf("ranges are not largest-first: %d then %d", plan.Ranges[0].Tokens, plan.Ranges[len(plan.Ranges)-1].Tokens)
	}
	// The summary request is one non-streaming call over the same conversation
	// plus the explicit range list, with no tools.
	var body map[string]any
	if err := json.Unmarshal(plan.RequestBody, &body); err != nil {
		t.Fatalf("summary request body: %v", err)
	}
	if stream, _ := body["stream"].(bool); stream {
		t.Fatal("summary request must be non-streaming")
	}
	if _, ok := body["tools"]; ok {
		t.Fatal("summary request must not advertise tools")
	}
	messages, _ := body["messages"].([]any)
	if len(messages) == 0 {
		t.Fatal("summary request lost the conversation")
	}
	raw := string(plan.RequestBody)
	for _, span := range plan.Ranges {
		if !strings.Contains(raw, span.StartRef) || !strings.Contains(raw, span.EndRef) {
			t.Fatalf("summary request is missing span %s-%s", span.StartRef, span.EndRef)
		}
	}
	if !strings.Contains(raw, PreflightMarker) {
		t.Fatal("summary request is missing the preflight marker")
	}
}

func TestPreflightBatchCap(t *testing.T) {
	cfg := preflightTestConfig()
	preflight := *cfg.Preflight
	preflight.BatchRanges = 2
	cfg.Preflight = &preflight
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a plan")
	}
	if len(plan.Ranges) > 2 {
		t.Fatalf("plan folded %d ranges, above batch_ranges 2", len(plan.Ranges))
	}
}

func TestPreflightCacheCostSkipsSoftBand(t *testing.T) {
	cfg := preflightTestConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	// Pretend the whole payload is a warm cached prefix whose last breakpoint
	// sits on the final message: every fold starts inside it, so every range is
	// cache-breaking with a large invalidation cost.
	if plan := eng.PreflightPlan(prepared); plan == nil {
		t.Fatal("baseline plan must exist before applying cache geometry")
	}
	payload := eng.PreflightPayloadTokens(prepared)
	prepared.State.Nudge.LastCacheReadTokens = payload
	prepared.State.CacheMarks = []string{core.MessageKey(prepared.WorkingMessages[len(prepared.WorkingMessages)-1])}

	// Soft band (payload < wall): the invalidation premium exceeds the saving,
	// so preflight must refuse to fold.
	if plan := eng.PreflightPlan(prepared); plan != nil {
		t.Fatalf("cache-costly soft-band plan should be skipped, got %d range(s)", len(plan.Ranges))
	}

	// Hard band (payload >= wall): availability wins and the fold proceeds.
	prepared.ContextWindow = int64(float64(payload) / 0.95)
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("hard-band over-window request must still fold through the cache")
	}
	if plan.CacheBreaking == 0 {
		t.Fatalf("expected cache-breaking ranges in the hard band, got %+v", plan.Ranges)
	}
}

func TestPreflightCacheSafeRangesPreferFullPrefix(t *testing.T) {
	cfg := preflightTestConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	// A breakpoint on the first message caches only a small prefix; folds later
	// in the conversation invalidate nothing beyond the mark, so the round is
	// admitted even with a measured cache.
	prepared.State.Nudge.LastCacheReadTokens = 200
	prepared.State.CacheMarks = []string{core.MessageKey(prepared.WorkingMessages[0])}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("cache-safe ranges should keep preflight enabled")
	}
	if plan.CacheSafe == 0 {
		t.Fatalf("expected cache-safe ranges, got %+v", plan.Ranges)
	}
}

func TestApplyPreflightFoldsBatchAndPreservesStablePrefix(t *testing.T) {
	cfg := preflightTestConfig()
	eng, store := testEngine(t, cfg)
	body := chatRequest(t, preflightMessages(14))
	prepared, err := prepare(t, eng, body, nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a plan")
	}
	// The earliest folded position bounds the byte-stable prefix.
	firstFold := len(prepared.WorkingMessages)
	for _, span := range plan.Ranges {
		start, _, resolveErr := eng.kernel.ResolveBoundaries(span.StartRef, span.EndRef, prepared.WorkingMessages, prepared.State)
		if resolveErr == nil && start < firstFold {
			firstFold = start
		}
	}
	before, err := wire.PrefixDiagOf(prepared.Protocol, prepared.Body)
	if err != nil {
		t.Fatalf("prefix diag before: %v", err)
	}

	summaries := preflightSummaries(t, plan)
	outcome, err := eng.ApplyPreflight(context.Background(), prepared, plan, summaries)
	if err != nil {
		t.Fatalf("ApplyPreflight: %v", err)
	}
	if !outcome.Applied || outcome.Ranges != len(summaries) {
		t.Fatalf("outcome = %+v, want %d applied ranges", outcome, len(summaries))
	}
	if outcome.PayloadAfter >= outcome.PayloadBefore {
		t.Fatalf("payload did not shrink: %d -> %d", outcome.PayloadBefore, outcome.PayloadAfter)
	}
	if prepared.PreflightRounds != 1 || prepared.PreflightRanges != len(summaries) {
		t.Fatalf("preflight audit = rounds %d ranges %d", prepared.PreflightRounds, prepared.PreflightRanges)
	}
	if prepared.DecisionPrompt != "" {
		t.Fatal("preflight fold must clear the pending nudge decision")
	}
	if !strings.Contains(string(prepared.Body), core.SummaryHeader) {
		t.Fatal("re-rendered body does not carry the fold summary")
	}
	after, err := wire.PrefixDiagOf(prepared.Protocol, prepared.Body)
	if err != nil {
		t.Fatalf("prefix diag after: %v", err)
	}
	if before.SystemHash != after.SystemHash || before.ToolsHash != after.ToolsHash {
		t.Fatalf("system/tools head drifted: %q/%q -> %q/%q", before.SystemHash, before.ToolsHash, after.SystemHash, after.ToolsHash)
	}
	if firstFold > len(before.MessageHashes) || firstFold > len(after.MessageHashes) {
		t.Fatalf("first fold %d outside rendered messages (%d/%d)", firstFold, len(before.MessageHashes), len(after.MessageHashes))
	}
	for i := 0; i < firstFold; i++ {
		if before.MessageHashes[i] != after.MessageHashes[i] {
			t.Fatalf("stable message %d changed across the fold", i)
		}
	}
	if records := store.compressionRecords(); len(records) == 0 {
		// The fold record is persisted through SaveCompression at settle time; the
		// in-Prepared audit list is what ApplyPreflight fills, so assert that.
		if len(prepared.Compressions) == 0 {
			t.Fatal("preflight fold left no compression audit record")
		}
	}
}

func TestApplyPreflightRoundContinuation(t *testing.T) {
	cfg := preflightTestConfig()
	// A low target keeps the payload over target after one round, so the loop
	// must ask for another round.
	cfg.ContextWindow = 14000
	preflight := *cfg.Preflight
	preflight.TargetPct = 0.1
	preflight.WallPct = 0.95
	preflight.BatchRanges = 1
	preflight.MinGainTokens = 1
	cfg.Preflight = &preflight
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a plan")
	}
	outcome, err := eng.ApplyPreflight(context.Background(), prepared, plan, preflightSummaries(t, plan))
	if err != nil {
		t.Fatalf("ApplyPreflight: %v", err)
	}
	if !outcome.NeedsAnotherRound {
		t.Fatalf("outcome %+v should request another round", outcome)
	}
	// Round 2 is planned against the folded view.
	next := eng.PreflightPlan(prepared)
	if next == nil {
		t.Fatal("expected a second-round plan")
	}
	if next.Round != 2 {
		t.Fatalf("second round number = %d, want 2", next.Round)
	}
	if len(next.Ranges) > 0 {
		if _, err := eng.ApplyPreflight(context.Background(), prepared, next, preflightSummaries(t, next)); err != nil {
			t.Fatalf("second ApplyPreflight: %v", err)
		}
	}
}

func TestApplyPreflightRejectsUnplannedSummaries(t *testing.T) {
	cfg := preflightTestConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a plan")
	}
	foreign := []core.Range{{StartRef: "m99999", EndRef: "m999999", Summary: strings.Repeat("not mine ", 20)}}
	if _, err := eng.ApplyPreflight(context.Background(), prepared, plan, foreign); err == nil {
		t.Fatal("unplanned summaries must not fold")
	}
	if prepared.Applied {
		t.Fatal("failed preflight must not mark the request applied")
	}
}

func TestParsePreflightSummaries(t *testing.T) {
	requested := []PreflightRange{
		{StartRef: "m00001", EndRef: "m00003"},
		{StartRef: "m00004", EndRef: "m00006"},
	}
	summary := strings.Repeat("preserved detail ", 8)

	t.Run("object", func(t *testing.T) {
		raw := fmt.Sprintf(`{"summaries":[{"start_ref":"m00001","end_ref":"m00003","summary":%q,"topic":"a"},{"start_ref":"m00004","end_ref":"m00006","summary":%q}]}`, summary, summary)
		got := ParsePreflightSummaries(raw, requested)
		if len(got) != 2 {
			t.Fatalf("parsed %d summaries, want 2: %+v", len(got), got)
		}
		if got[0].StartRef != "m00001" || got[1].StartRef != "m00004" {
			t.Fatalf("order not preserved: %+v", got)
		}
	})

	t.Run("fenced and prose", func(t *testing.T) {
		raw := "Here you go:\n```json\n" + fmt.Sprintf(`{"summaries":[{"start_ref":"m00004","end_ref":"m00006","summary":%q}]}`, summary) + "\n```\nDone."
		got := ParsePreflightSummaries(raw, requested)
		if len(got) != 1 || got[0].StartRef != "m00004" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("bare array", func(t *testing.T) {
		raw := fmt.Sprintf(`[{"start_ref":"m00001","end_ref":"m00003","summary":%q}]`, summary)
		if got := ParsePreflightSummaries(raw, requested); len(got) != 1 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("unknown and empty entries dropped", func(t *testing.T) {
		raw := fmt.Sprintf(`{"summaries":[{"start_ref":"m00001","end_ref":"m00003","summary":"   "},{"start_ref":"m00004","end_ref":"m00006","summary":%q},{"start_ref":"m00007","end_ref":"m00009","summary":%q}]}`, summary, summary)
		got := ParsePreflightSummaries(raw, requested)
		if len(got) != 1 || got[0].StartRef != "m00004" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("garbage", func(t *testing.T) {
		if got := ParsePreflightSummaries("no json here", requested); len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestPreflightConfigDefaultsAndValidation(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Preflight == nil {
		t.Fatal("DefaultConfig must carry the preflight defaults")
	}
	if cfg.Preflight.Enabled {
		t.Fatal("preflight must default to disabled")
	}
	if cfg.Preflight.TargetPct != 0.75 || cfg.Preflight.WallPct != 0.95 {
		t.Fatalf("bands = %v/%v, want 0.75/0.95", cfg.Preflight.TargetPct, cfg.Preflight.WallPct)
	}
	if cfg.Preflight.BatchRanges != 8 || cfg.Preflight.MinGainTokens != 4096 || cfg.Preflight.MaxRounds != 4 {
		t.Fatalf("defaults = %+v", cfg.Preflight)
	}
	if cfg.Preflight.Timeout <= 0 {
		t.Fatal("default preflight timeout must be positive")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*PreflightConfig)
	}{
		{"zero target", func(p *PreflightConfig) { p.TargetPct = 0 }},
		{"target above 1", func(p *PreflightConfig) { p.TargetPct = 1.5 }},
		{"wall below target", func(p *PreflightConfig) { p.WallPct = 0.5 }},
		{"batch zero", func(p *PreflightConfig) { p.BatchRanges = 0 }},
		{"batch too large", func(p *PreflightConfig) { p.BatchRanges = 33 }},
		{"negative gain", func(p *PreflightConfig) { p.MinGainTokens = -1 }},
		{"zero rounds", func(p *PreflightConfig) { p.MaxRounds = 0 }},
		{"zero timeout", func(p *PreflightConfig) { p.Timeout = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := DefaultConfig()
			pf := *bad.Preflight
			tc.mutate(&pf)
			bad.Preflight = &pf
			if err := bad.Validate(); err == nil {
				t.Fatalf("configuration %s must be rejected", tc.name)
			}
		})
	}
}

func TestPreflightExcludesHardProtectedToolRanges(t *testing.T) {
	cfg := preflightTestConfig()
	cfg.ProtectedTools = []string{"protected_thing"}
	cfg.MinFoldOutputTokens = -1
	eng, _ := testEngine(t, cfg)
	unique := func(label string) string {
		return label + " " + strings.Repeat("context detail ", 500)
	}
	body, err := json.Marshal(map[string]any{
		"model":      "test-model",
		"max_tokens": 64,
		"messages": []any{
			map[string]any{"role": "user", "content": unique("alpha")},
			map[string]any{"role": "assistant", "content": []any{map[string]any{
				"type": "tool_use", "id": "toolu_1", "name": "protected_thing", "input": map[string]any{},
			}}},
			map[string]any{"role": "user", "content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": "toolu_1", "content": unique("beta"),
			}}},
			map[string]any{"role": "assistant", "content": unique("gamma")},
			map[string]any{"role": "user", "content": unique("delta")},
			map[string]any{"role": "assistant", "content": unique("epsilon")},
			map[string]any{"role": "user", "content": unique("zeta")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := eng.Prepare(context.Background(), PrepareInput{
		Protocol:   core.ProtocolAnthropic,
		APIKeyHash: "hash",
		OrgID:      "org-1",
		RequestID:  "req-protected",
		Body:       body,
	})
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	protected := map[int]bool{}
	for i, message := range prepared.WorkingMessages {
		if message.ToolName == "protected_thing" || message.ToolCallID == "toolu_1" {
			protected[i] = true
		}
	}
	if len(protected) == 0 {
		t.Fatalf("protected tool pair was not parsed: %+v", prepared.WorkingMessages)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan over the unprotected ranges")
	}
	for _, span := range plan.Ranges {
		start, end, resolveErr := eng.kernel.ResolveBoundaries(span.StartRef, span.EndRef, prepared.WorkingMessages, prepared.State)
		if resolveErr != nil {
			t.Fatalf("resolve %s-%s: %v", span.StartRef, span.EndRef, resolveErr)
		}
		for idx := start; idx <= end; idx++ {
			if protected[idx] {
				t.Fatalf("span %s-%s covers hard-protected message %d (%s)", span.StartRef, span.EndRef, idx, prepared.WorkingMessages[idx].ToolName)
			}
		}
	}
}

func TestPreflightRelaxesRecentZoneAtWall(t *testing.T) {
	cfg := preflightTestConfig()
	// A window narrow enough that the synthetic payload crosses the hard wall.
	cfg.ContextWindow = 11500
	// Every message is inside the soft recent zone, so nothing foldable exists
	// outside it; only the wall-band relax path can fold.
	cfg.PreserveRecentMessages = 100
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	payload := eng.PreflightPayloadTokens(prepared)
	if payload < int64(float64(cfg.ContextWindow)*cfg.Preflight.WallPct) {
		t.Fatalf("payload %d is under the test wall", payload)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("wall-band request must fold through the relaxed recent zone")
	}
	if !plan.Relaxed {
		t.Fatal("plan did not report the recent-zone relax")
	}
	if !plan.Hard {
		t.Fatal("plan did not report the hard band")
	}
	if len(plan.Ranges) == 0 {
		t.Fatal("relaxed plan selected no ranges")
	}
}

func TestPreflightRunsWhenReactiveFoldIsOutputBudgetBlocked(t *testing.T) {
	cfg := preflightTestConfig()
	// MaxSummaryTokens 512 -> the reactive fold needs >= 1536 client output
	// tokens. A 64-token request is gated out of the reactive lane, but the
	// proactive lane (out-of-band summary budget) must still prepare and plan.
	body, err := json.Marshal(map[string]any{
		"model":      "test-model",
		"max_tokens": 64,
		"messages":   preflightMessages(14),
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, body, nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v (preflight must not be disabled by the reactive output-budget gate)", prepared, err)
	}
	if prepared.Trigger.Reason != triggerReasonOutputBudget {
		t.Fatalf("trigger reason = %q, want %q", prepared.Trigger.Reason, triggerReasonOutputBudget)
	}
	if plan := eng.PreflightPlan(prepared); plan == nil {
		t.Fatal("preflight plan missing under the output-budget gate")
	}
}
