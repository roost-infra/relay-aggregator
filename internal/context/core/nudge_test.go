package core

import (
	"fmt"
	"strings"
	"testing"
)

func nudgeRanges(total int64, n int) []RangeStat {
	out := make([]RangeStat, 0, n)
	per := total / int64(n)
	if per <= 0 {
		per = 1
	}
	for i := 0; i < n; i++ {
		out = append(out, RangeStat{
			StartRef:  fmt.Sprintf("m%05d", i*2+1),
			EndRef:    fmt.Sprintf("m%05d", i*2+2),
			Tokens:    per,
			Messages:  2,
			ToolRatio: 0.5,
		})
	}
	return out
}

func TestDecideNudgeDisabled(t *testing.T) {
	cfg := testConfig()
	cfg.Enabled = false
	n := New().DecideNudge(State{}, 90000, cfg, nudgeRanges(30000, 1))
	if n.ShouldInject {
		t.Fatal("nudge injected while disabled")
	}
	if n.Reason == "" {
		t.Fatal("missing reason")
	}
}

func TestDecideNudgeNoWindow(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 0
	n := New().DecideNudge(State{}, 1000, cfg, nudgeRanges(100, 1))
	if n.ShouldInject {
		t.Fatal("nudge injected with no window")
	}
}

func TestDecideNudgeBelowFillFloor(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.FillFloorPct = 0.5
	n := New().DecideNudge(State{}, 40000, cfg, nudgeRanges(30000, 1))
	if n.ShouldInject {
		t.Fatal("nudge injected below fill floor")
	}
	if n.ContextUsage < 0.39 || n.ContextUsage > 0.41 {
		t.Fatalf("usage=%f", n.ContextUsage)
	}
}

func TestDecideNudgeNoRanges(t *testing.T) {
	cfg := testConfig()
	n := New().DecideNudge(State{}, 90000, cfg, nil)
	if n.ShouldInject {
		t.Fatal("nudge injected without ranges")
	}
}

func TestDecideNudgeGrowthGate(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 30000
	cfg.GrowthEffectiveFloor = 1.0
	cfg.MinGrowthFloorTokens = 30000
	state := State{Nudge: NudgeState{BaselineTokens: 50000}}
	ranges := nudgeRanges(40000, 1)

	n := New().DecideNudge(state, 70000, cfg, ranges) // growth 20000 < floor 30000, pending >= floor
	if n.ShouldInject {
		t.Fatal("nudge injected below full growth floor with large pending")
	}

	n = New().DecideNudge(state, 80000, cfg, ranges) // growth 30000 == floor
	if !n.ShouldInject {
		t.Fatalf("nudge did not inject at floor: %+v", n)
	}
}

func TestDecideNudgeEffectiveFloorForSmallPending(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 30000
	cfg.GrowthEffectiveFloor = 0.4 // effective 12000
	cfg.MinGrowthFloorTokens = 0   // no lower clamp: the effective floor is 12000
	state := State{Nudge: NudgeState{BaselineTokens: 50000}}
	ranges := nudgeRanges(30000, 1) // pending clears the full growth step

	n := New().DecideNudge(state, 62000, cfg, ranges) // growth 12000 == effective
	if !n.ShouldInject {
		t.Fatalf("effective floor did not inject: %+v", n)
	}

	n = New().DecideNudge(state, 61000, cfg, ranges) // growth 11000 < effective
	if n.ShouldInject {
		t.Fatal("injected below effective floor")
	}
}

// TestDecideNudgeGrowthStepRequiresReadyMass pins the billion-context rule that
// the growth band needs BOTH legs: growth at/above the effective floor AND a
// tier-1 mass at/above the adaptive growth step. Enough growth with a thin
// ready mass must not arm.
func TestDecideNudgeGrowthStepRequiresReadyMass(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.GrowthFloorTokens = 30000
	cfg.GrowthEffectiveFloor = 0.45
	cfg.MinGrowthFloorTokens = 0
	state := State{Nudge: NudgeState{BaselineTokens: 50000}}

	n := New().DecideNudge(state, 64000, cfg, nudgeRanges(29999, 1)) // growth 14000 >= floor 13500
	if n.ShouldInject || n.Trigger.Reason != TriggerReasonBelowGrowthPending {
		t.Fatalf("thin ready mass armed: %+v", n.Trigger)
	}
	n = New().DecideNudge(state, 64000, cfg, nudgeRanges(30000, 1))
	if !n.ShouldInject {
		t.Fatalf("ready mass at the step did not arm: %+v", n.Trigger)
	}
}

func TestDecideNudgeNoBaselineUsesFullTokenCount(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 30000
	cfg.GrowthEffectiveFloor = 0.4
	n := New().DecideNudge(State{}, 45000, cfg, nudgeRanges(30000, 1))
	if !n.ShouldInject {
		t.Fatalf("fresh state should measure growth from zero: %+v", n)
	}
	if !n.Trigger.FirstSight {
		t.Fatalf("first-sight mass not reported: %+v", n.Trigger)
	}
}

func TestDecideNudgeZeroRangesTokens(t *testing.T) {
	cfg := testConfig()
	n := New().DecideNudge(State{}, 90000, cfg, []RangeStat{{StartRef: "m00001", EndRef: "m00002", Tokens: 0}})
	if n.ShouldInject {
		t.Fatal("injected with zero pending tokens")
	}
}

func TestNudgeTextDoesNotDiscloseRatio(t *testing.T) {
	n := Nudge{
		ShouldInject: true,
		Reason:       "context has grown",
		ContextUsage: 0.73,
		CompressibleRanges: []RangeStat{
			{StartRef: "m00001", EndRef: "m00010", Tokens: 1234, Messages: 10, ToolRatio: 0.8},
			{StartRef: "m00011", EndRef: "m00012", Tokens: 50, Messages: 2, ToolRatio: 0.1},
		},
	}
	text := NudgeText(n)
	if text == "" {
		t.Fatal("empty nudge text")
	}
	if strings.Contains(text, "%") {
		t.Fatalf("nudge text contains a percent sign: %s", text)
	}
	lower := strings.ToLower(text)
	for _, forbidden := range []string{"context ratio", "percent", "context usage", "window"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("nudge text contains %q: %s", forbidden, text)
		}
	}
	if !strings.Contains(text, "m00001..m00010") {
		t.Fatalf("range refs missing: %s", text)
	}
	if !strings.Contains(text, "mostly tool output") {
		t.Fatalf("tool shape hint missing: %s", text)
	}
	if !strings.Contains(lower, "decline") {
		t.Fatalf("refusal policy missing: %s", text)
	}
}

func TestNudgeTextEmptyWhenNoInjection(t *testing.T) {
	if got := NudgeText(Nudge{}); got != "" {
		t.Fatalf("text=%q", got)
	}
}

func TestNudgeReasonHasNoRatio(t *testing.T) {
	cfg := testConfig()
	cases := []Nudge{
		New().DecideNudge(State{}, 0, cfg, nil),
		New().DecideNudge(State{}, 90000, cfg, nil),
		New().DecideNudge(State{}, 90000, cfg, nudgeRanges(1000, 1)),
	}
	for i, n := range cases {
		if strings.Contains(n.Reason, "%") || strings.Contains(strings.ToLower(n.Reason), "ratio") {
			t.Fatalf("case %d reason=%q", i, n.Reason)
		}
	}
}

func TestStampNudgeStateLowWater(t *testing.T) {
	state := State{Nudge: NudgeState{BaselineTokens: 1000, LastPerMessageNudgeTokens: 1000, LastNudgeShownTokens: 1000}}
	stampNudgeState(&state, Nudge{ShouldInject: false}, 500)
	if state.Nudge.BaselineTokens != 500 || state.Nudge.LastPerMessageNudgeTokens != 500 || state.Nudge.LastNudgeShownTokens != 500 {
		t.Fatalf("low-water marks not lowered: %+v", state.Nudge)
	}
}

func TestStampNudgeStateInjection(t *testing.T) {
	state := State{Nudge: NudgeState{BaselineTokens: 1000}}
	stampNudgeState(&state, Nudge{ShouldInject: true}, 2000)
	if state.Nudge.BaselineTokens != 1000 {
		t.Fatalf("baseline rose with observed count: %d", state.Nudge.BaselineTokens)
	}
	if state.Nudge.LastNudgeShownTokens != 2000 || state.Nudge.LastPerMessageNudgeTokens != 2000 {
		t.Fatalf("injection stamp missing: %+v", state.Nudge)
	}
}

func TestResetNudgeBaseline(t *testing.T) {
	state := State{Nudge: NudgeState{
		LastPerMessageNudgeTokens: 10,
		LastNudgeShownTokens:      20,
		BaselineTokens:            30,
		LastCompressionAt:         40,
	}}
	resetNudgeBaseline(&state, 500, 1234, 77)
	if state.Nudge.LastPerMessageNudgeTokens != 0 || state.Nudge.LastNudgeShownTokens != 0 || state.Nudge.BaselineTokens != 0 {
		t.Fatalf("not reset: %+v", state.Nudge)
	}
	if state.Nudge.LastCompressionAt == 0 || state.Nudge.LastCompressionTokens != 500 {
		t.Fatalf("compression metadata missing: %+v", state.Nudge)
	}
	if state.Nudge.LastCompressionBaselineTokens != 1234 || state.Nudge.LastCompressionSummaryTokens != 77 {
		t.Fatalf("compression baseline/summary missing: %+v", state.Nudge)
	}
}

func TestProcessTurnNudgeGrowthResetAfterApply(t *testing.T) {
	msgs := []Message{
		testUser("u1", "first request "+strings.Repeat("old ", 80)),
		testAssistant("a1", "answer "+strings.Repeat("old ", 80)),
		testUser("u2", "second request "+strings.Repeat("old ", 80)),
		testAssistant("a2", "answer "+strings.Repeat("old ", 80)),
		testUser("u3", "live question"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	// A 200k window keeps the meter under the 75% pressure band so the second
	// arm exercises the growth ladder rather than the pressure bypass.
	cfg.ContextWindow = 200000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 100
	cfg.GrowthEffectiveFloor = 0.45
	cfg.MinGrowthFloorTokens = 0
	cfg.MaxCompressionRatio = 2
	summary := "Folded early history. " + strings.Repeat("fact ", 30)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Immediately after applying, at the same observed size, growth is zero.
	res := mustProcess(t, msgs, next, cfg, 80000)
	if res.Nudge != nil && res.Nudge.ShouldInject {
		t.Fatalf("nudge fired immediately after compression: %+v", res.Nudge)
	}
	if res.State.Nudge.BaselineTokens != 80000 {
		t.Fatalf("baseline=%d want 80000", res.State.Nudge.BaselineTokens)
	}
	// Once real growth arrives (and new uncompressed history exists), the
	// nudge may fire again.
	msgs2 := append(append([]Message{}, msgs...),
		testUser("u4", "another request "+strings.Repeat("new ", 80)),
		testAssistant("a4", "another answer "+strings.Repeat("new ", 80)),
		testUser("u5", "final question"),
	)
	res2 := mustProcess(t, msgs2, res.State, cfg, 95000)
	if res2.Nudge == nil || !res2.Nudge.ShouldInject {
		t.Fatalf("nudge did not fire after growth: %+v", res2.Nudge)
	}
}

func TestProcessTurnNudgeInjectsForCompressibleHistory(t *testing.T) {
	msgs := []Message{
		testUser("u1", "first request"),
		testAssistant("a1", "answer"),
		testUser("u2", "follow up"),
		testAssistant("a2", "more"),
		testUser("u3", "live"),
	}
	cfg := protectOff(testConfig())
	cfg.ContextWindow = 10000
	cfg.FillFloorPct = 0.4
	// Ready mass is tiny synthetic text: keep the growth step small so the
	// first-sight rule (mass >= step) is what this test observes.
	cfg.GrowthFloorTokens = 1
	cfg.GrowthEffectiveFloor = 0
	cfg.MinGrowthFloorTokens = 0
	res := mustProcess(t, msgs, State{}, cfg, 6000)
	if res.Nudge == nil {
		t.Fatal("no nudge decision")
	}
	if !res.Nudge.ShouldInject {
		t.Fatalf("nudge did not inject: %+v", res.Nudge)
	}
	if res.Nudge.ContextUsage != 0.6 {
		t.Fatalf("usage=%f", res.Nudge.ContextUsage)
	}
	if len(res.Nudge.CompressibleRanges) == 0 {
		t.Fatalf("no ranges: %+v", res.Nudge)
	}
	if res.State.Nudge.LastNudgeShownTokens != 6000 {
		t.Fatalf("shown baseline=%d", res.State.Nudge.LastNudgeShownTokens)
	}
}

func TestBuildCompressibleRangesStats(t *testing.T) {
	msgs := []Message{
		testUser("u1", strings.Repeat("first ", 10)),
		testToolCall("c1", "call-1", "read", strings.Repeat("arg ", 10)),
		testToolResult("r1", "call-1", "read", strings.Repeat("out ", 10)),
		testAssistant("a1", strings.Repeat("done ", 10)),
		testUser("u2", "live"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	pm := computeProtection(msgs, state, cfg)
	ranges := buildCompressibleRanges(msgs, state, cfg, pm)
	if len(ranges) == 0 {
		t.Fatal("no ranges")
	}
	r := ranges[0]
	if r.Messages != 3 {
		t.Fatalf("range=%+v", r)
	}
	if r.ToolRatio <= 0 || r.ToolRatio >= 1 {
		t.Fatalf("tool ratio=%f", r.ToolRatio)
	}
	if r.Tokens <= 0 || r.StartRef == "" || r.EndRef == "" {
		t.Fatalf("range=%+v", r)
	}
}

func TestBuildCompressibleRangesSplitsAtMultipleTurns(t *testing.T) {
	msgs := []Message{
		testUser("u1", "turn one"),
		testAssistant("a1", "answer one"),
		testAssistant("a2", "more one"),
		testUser("u2", "turn two"),
		testAssistant("a3", "answer two"),
		testAssistant("a4", "more two"),
		testUser("u3", "live"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	pm := computeProtection(msgs, state, cfg)
	ranges := buildCompressibleRanges(msgs, state, cfg, pm)
	if len(ranges) < 2 {
		t.Fatalf("expected turn split, got %+v", ranges)
	}
}

func TestDoctrineConstantsAreNonEmptyAndOriginal(t *testing.T) {
	texts := map[string]string{
		"SystemDoctrine":          SystemDoctrine,
		"CompressPhilosophy":      CompressPhilosophy,
		"CompressToolDescription": CompressToolDescription,
		"RefusalPolicy":           RefusalPolicy,
	}
	for name, text := range texts {
		if strings.TrimSpace(text) == "" {
			t.Fatalf("%s is empty", name)
		}
	}
	for _, rule := range append(append([]string{}, KeepRules...), DropRules...) {
		if strings.TrimSpace(rule) == "" {
			t.Fatal("empty keep/drop rule")
		}
	}
	for _, rule := range append(append([]string{}, Tier2Rules...), Tier3Rules...) {
		if strings.TrimSpace(rule) == "" {
			t.Fatal("empty tier rule")
		}
	}
	if !strings.Contains(SystemDoctrine, "may decline") && !strings.Contains(SystemDoctrine, "refusal") {
		t.Fatal("system doctrine should state the model may refuse")
	}
}

func TestDecideNudgeFallsBackToNudgeBaselines(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 20000
	cfg.GrowthEffectiveFloor = 0.5
	cfg.MinGrowthFloorTokens = 20000
	ranges := nudgeRanges(30000, 1)

	state := State{Nudge: NudgeState{LastPerMessageNudgeTokens: 50000}}
	n := New().DecideNudge(state, 71000, cfg, ranges) // growth 21000 >= 20000
	if !n.ShouldInject {
		t.Fatalf("per-message baseline not used: %+v", n)
	}

	state = State{Nudge: NudgeState{LastNudgeShownTokens: 50000}}
	n = New().DecideNudge(state, 71000, cfg, ranges)
	if !n.ShouldInject {
		t.Fatalf("shown baseline not used: %+v", n)
	}

	state = State{Nudge: NudgeState{LastPerMessageNudgeTokens: 60000}}
	n = New().DecideNudge(state, 71000, cfg, ranges) // growth 11000 < full floor, pending large
	if n.ShouldInject {
		t.Fatalf("fallback baseline bypassed growth gate: %+v", n)
	}
}
