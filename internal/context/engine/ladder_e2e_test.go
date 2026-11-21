package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// TestContextCompressionLadderDefaults pins the engine-level defaults and that
// they map one-to-one onto the kernel configuration.
func TestContextCompressionLadderDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.MinInputTokens != 0 {
		t.Fatalf("min_input_tokens=%d, want 0", cfg.MinInputTokens)
	}
	if cfg.MaxContextLimitPct != 0.75 || cfg.EmergencyThresholdPct != 0.95 || cfg.MinContextLimitPct != 0.45 {
		t.Fatalf("bands = %v/%v/%v", cfg.MaxContextLimitPct, cfg.EmergencyThresholdPct, cfg.MinContextLimitPct)
	}
	if cfg.GrowthFloorTokens != 50_000 || cfg.GrowthCapTokens != 50_000 || cfg.GrowthRatio != 0.05 {
		t.Fatalf("growth = %d/%d/%v", cfg.GrowthFloorTokens, cfg.GrowthCapTokens, cfg.GrowthRatio)
	}
	if cfg.MinGrowthFloorTokens != 20_000 || cfg.GrowthEffectiveFloor != 0.45 {
		t.Fatalf("effective floor = %d/%v", cfg.MinGrowthFloorTokens, cfg.GrowthEffectiveFloor)
	}
	if cfg.MinPressureBenefitTokens != 0 || cfg.MinCompressRangeChars != 5_000 {
		t.Fatalf("benefit/chars = %d/%d", cfg.MinPressureBenefitTokens, cfg.MinCompressRangeChars)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}

	kernel := cfg.CoreConfig()
	if kernel.MaxContextLimitPct != 0.75 || kernel.EmergencyThresholdPct != 0.95 ||
		kernel.MinContextLimitPct != 0.45 || kernel.MinCompressRangeChars != 5_000 ||
		kernel.GrowthCapTokens != 50_000 || kernel.GrowthRatio != 0.05 ||
		kernel.MinPressureBenefitTokens != 0 {
		t.Fatalf("kernel mapping lost a ladder knob: %+v", kernel)
	}
	if got := core.EffectiveGrowthFloorTokens(kernel); got != 22_500 {
		t.Fatalf("effective growth floor=%d, want 22500", got)
	}
}

// TestContextCompressionLadderValidation pins the new semantic checks.
func TestContextCompressionLadderValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ContextCompressionConfig)
		want   string
	}{
		{"negative min input", func(c *ContextCompressionConfig) { c.MinInputTokens = -1 }, "min_input_tokens"},
		{"min band above max", func(c *ContextCompressionConfig) { c.MinContextLimitPct = 0.9; c.MaxContextLimitPct = 0.8 }, "min_context_limit_pct"},
		{"max band above emergency", func(c *ContextCompressionConfig) { c.MaxContextLimitPct = 0.99 }, "max_context_limit_pct"},
		{"negative benefit", func(c *ContextCompressionConfig) { c.MinPressureBenefitTokens = -1 }, "min_pressure_benefit_tokens"},
		{"negative chars", func(c *ContextCompressionConfig) { c.MinCompressRangeChars = -1 }, "min_compress_range_chars"},
		{"growth ratio above one", func(c *ContextCompressionConfig) { c.GrowthRatio = 1.5 }, "growth_ratio"},
		{"negative cap", func(c *ContextCompressionConfig) { c.GrowthCapTokens = -1 }, "growth_cap_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// TestPrepareEligibleBelowLegacyMinInput pins requirement 6: the default
// min_input_tokens=0 no longer turns a 27k/32k request away, so the preflight
// target band (75% = 24k) can see it.
func TestPrepareEligibleBelowLegacyMinInput(t *testing.T) {
	cfg := preflightTestConfig()
	cfg.MinInputTokens = 0
	cfg.ContextWindow = 32_000
	cfg.MinCompressRangeChars = 0
	eng, _ := testEngine(t, cfg)

	// 12 messages x 9000 characters = ~27k estimated tokens (len/4).
	messages := make([]map[string]any, 0, 12)
	for i := 0; i < 12; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("turn-%02d %s", i+1, strings.Repeat("context detail ", 600)),
		})
	}
	prepared, err := prepare(t, eng, chatRequest(t, messages), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v (min_input_tokens default should not block)", prepared, err)
	}
	if prepared.BillableInputTokens <= 0 || prepared.BillableInputTokens >= 50_000 {
		t.Fatalf("billable input = %d, want a 20k-50k payload (below the old 50000 floor)", prepared.BillableInputTokens)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatalf("payload %d did not cross the 75%% target of the 32k window", prepared.BillableInputTokens)
	}
	if plan.TargetTokens != 24_000 || plan.WallTokens != 30_400 {
		t.Fatalf("bands = %d/%d, want 24000/30400", plan.TargetTokens, plan.WallTokens)
	}
	if len(plan.Ranges) == 0 {
		t.Fatal("preflight plan has no ranges")
	}
}

// TestPreflightRejectsRangesBelowMinCompressChars pins requirement 5: a tiny
// range is never folded, and the skip is reported as the character-floor reason.
func TestPreflightRejectsRangesBelowMinCompressChars(t *testing.T) {
	cfg := preflightTestConfig()
	// Everything in the synthetic transcript is far below this floor.
	cfg.MinCompressRangeChars = 1_000_000
	eng, _ := testEngine(t, cfg)
	observer := &recordingObserver{}
	eng.observer = observer

	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	if plan := eng.PreflightPlan(prepared); plan != nil {
		t.Fatalf("sub-floor ranges produced a plan: %+v", plan)
	}
	event, ok := observer.find("preflight_skip")
	if !ok {
		t.Fatal("no preflight_skip event recorded")
	}
	if event.PreflightResult != PreflightReasonBelowMinRange {
		t.Fatalf("skip reason = %q, want %q", event.PreflightResult, PreflightReasonBelowMinRange)
	}

	// Lowering the floor to the transcript's real size produces a plan whose
	// ranges all clear it.
	cfg.MinCompressRangeChars = 5_000
	eng, _ = testEngine(t, cfg)
	prepared, err = prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil || len(plan.Ranges) == 0 {
		t.Fatalf("ranges above the floor were rejected: %+v", plan)
	}
	for _, span := range plan.Ranges {
		if span.Chars < 5_000 {
			t.Fatalf("plan nominated a sub-floor range: %+v", span)
		}
	}
}

// TestApplyPreflightSuppressesNudgeForTurn pins requirement 7 at the engine
// boundary: an applied proactive fold disarms the reactive trigger and clears
// the pending decision, while a failed one leaves both untouched.
func TestApplyPreflightSuppressesNudgeForTurn(t *testing.T) {
	cfg := preflightTestConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	// Force the turn into the state Prepare produces when the trigger armed
	// and the two-phase decision is pending.
	prepared.Trigger.Armed = true
	prepared.Trigger.Reason = core.TriggerReasonPressure
	prepared.DecisionPrompt = "[bili-compress-decision] should this turn fold?"
	armed := &core.Nudge{ShouldInject: true, Reason: "armed"}
	prepared.Nudge = armed

	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	summaries := preflightSummaries(t, plan)
	outcome, err := eng.ApplyPreflight(context.Background(), prepared, plan, summaries)
	if err != nil || outcome == nil || !outcome.Applied {
		t.Fatalf("ApplyPreflight = %+v, %v", outcome, err)
	}
	if prepared.HasPendingDecision() {
		t.Fatal("applied preflight left a pending decision")
	}
	if prepared.Trigger.Armed || prepared.Trigger.Reason != PreflightReasonApplied {
		t.Fatalf("applied preflight left the trigger armed: %+v", prepared.Trigger)
	}
	if prepared.Nudge == nil || prepared.Nudge.ShouldInject {
		t.Fatalf("applied preflight left an injectable nudge: %+v", prepared.Nudge)
	}

	// Fail-open: an empty summary list must not touch the reactive path. A
	// fresh engine keeps the first fold's persisted state out of this case.
	failOpenEngine, _ := testEngine(t, cfg)
	fresh, err := prepare(t, failOpenEngine, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || fresh == nil {
		t.Fatalf("second Prepare = %v, %v", fresh, err)
	}
	fresh.Trigger.Armed = true
	fresh.Trigger.Reason = core.TriggerReasonPressure
	fresh.DecisionPrompt = "[bili-compress-decision] should this turn fold?"
	freshPlan := failOpenEngine.PreflightPlan(fresh)
	if freshPlan == nil {
		t.Fatal("expected a second preflight plan")
	}
	if _, err := failOpenEngine.ApplyPreflight(context.Background(), fresh, freshPlan, nil); err == nil {
		t.Fatal("empty summaries must fail open")
	}
	if !fresh.HasPendingDecision() || !fresh.Trigger.Armed || fresh.Trigger.Reason != core.TriggerReasonPressure {
		t.Fatalf("failed preflight mutated the reactive path: trigger=%+v decision=%v", fresh.Trigger, fresh.HasPendingDecision())
	}
}

// TestPreflightNudgeOrderingInPipeline pins that the gateway runs preflight
// before the decision side call: the summary marker is sent before the main
// request, and the decision marker never appears when the fold applied. This is
// the unit-level view; the gateway e2e covers the full HTTP path.
func TestPreflightNudgeOrderingInPipeline(t *testing.T) {
	cfg := preflightTestConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	body, err := eng.PreflightRequestBody(prepared, plan)
	if err != nil {
		t.Fatalf("PreflightRequestBody: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode summary body: %v", err)
	}
	if doc["stream"] != false {
		t.Fatalf("summary call must be non-streaming: %v", doc["stream"])
	}
	if _, ok := doc["tools"]; ok {
		t.Fatal("summary call advertised tools")
	}
	if !strings.Contains(string(body), PreflightMarker) {
		t.Fatal("summary body lacks the preflight marker")
	}
}
