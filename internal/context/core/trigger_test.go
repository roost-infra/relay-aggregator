package core

import (
	"testing"
)

// TestDecideNudgeGrowthBelowFloorSkips pins the central trigger rule: without
// growth since the compressed baseline the nudge must NOT arm, even when a
// large compressible mass exists.
func TestDecideNudgeGrowthBelowFloorSkips(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 5_000
	cfg.GrowthEffectiveFloor = 1.0
	cfg.MinGrowthFloorTokens = 5_000
	state := State{Nudge: NudgeState{
		LastCompressionAt:             1,
		LastCompressionBaselineTokens: 50_000,
		BaselineTokens:                50_000,
	}}

	n := New().DecideNudge(state, 54_000, cfg, nudgeRanges(40_000, 1)) // growth 4000 < 5000
	if n.ShouldInject {
		t.Fatalf("nudge armed below the growth floor: %+v", n.Trigger)
	}
	if n.Trigger.Reason != TriggerReasonNoGrowth {
		t.Fatalf("reason = %q, want %q", n.Trigger.Reason, TriggerReasonNoGrowth)
	}
	if n.Trigger.GrowthTokens != 4_000 || n.Trigger.GrowthFloorTokens != 5_000 {
		t.Fatalf("growth diagnostics = %+v", n.Trigger)
	}

	n = New().DecideNudge(state, 55_000, cfg, nudgeRanges(40_000, 1)) // growth 5000 == floor
	if !n.ShouldInject || !n.Trigger.Armed {
		t.Fatalf("nudge did not arm at the floor: %+v", n.Trigger)
	}
}

// TestTriggerCooldownSuppressesArm pins the optional post-fold turn cooldown.
func TestTriggerCooldownSuppressesArm(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 1_000
	cfg.GrowthEffectiveFloor = 1.0
	cfg.MinGrowthFloorTokens = 1_000
	cfg.CooldownTurns = 3
	state := State{Nudge: NudgeState{
		LastCompressionAt:     1,
		LastCompressionTurn:   3,
		TurnIndex:             3,
		BaselineTokens:        20_000,
		LastCompressionTokens: 10_000,
	}}

	// Two turns after the fold the cooldown still holds.
	for turn := int64(4); turn <= 5; turn++ {
		state.Nudge.TurnIndex = turn
		n := New().DecideNudge(state, 60_000, cfg, nudgeRanges(10_000, 1))
		if n.ShouldInject {
			t.Fatalf("turn %d armed during cooldown: %+v", turn, n.Trigger)
		}
		if n.Trigger.Reason != TriggerReasonCooldown {
			t.Fatalf("turn %d reason = %q, want cooldown", turn, n.Trigger.Reason)
		}
	}
	state.Nudge.TurnIndex = 6
	if n := New().DecideNudge(state, 60_000, cfg, nudgeRanges(10_000, 1)); !n.ShouldInject {
		t.Fatalf("nudge did not arm after the cooldown: %+v", n.Trigger)
	}
}

// TestSelfHealIdleSuppressionLatchesAndLifts pins the ported
// SELF_HEAL_WINDOW idle latch: five nudged rounds without a fold suppress the
// channel, and the fold reset lifts it.
func TestSelfHealIdleSuppressionLatchesAndLifts(t *testing.T) {
	cfg := testConfig()
	cfg.IdleSuppressRounds = 5
	cfg.IdleSuppressCapSeconds = 600

	state := State{}
	for round := 1; round <= 5; round++ {
		// The previous round armed a nudge and nothing folded.
		state.Nudge.LastNudgeShownTokens = 1_000
		state.Nudge.LastCompressionTurn = 0
		advanceTriggerTurn(&state, cfg)
		if round < 5 && state.Nudge.SelfHealSuppressed {
			t.Fatalf("suppressed after only %d idle rounds", round)
		}
	}
	if !state.Nudge.SelfHealSuppressed {
		t.Fatalf("idle latch did not arm: %+v", state.Nudge)
	}
	if state.Nudge.SelfHealReason != "nudge-idle" {
		t.Fatalf("self-heal reason = %q", state.Nudge.SelfHealReason)
	}

	cfg.ContextWindow = 100_000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 5_000
	cfg.GrowthEffectiveFloor = 1.0
	cfg.MinGrowthFloorTokens = 5_000
	state.Nudge.BaselineTokens = 50_000
	n := New().DecideNudge(state, 60_000, cfg, nudgeRanges(20_000, 1))
	if n.ShouldInject || n.Trigger.Reason != TriggerReasonIdleSuppressed {
		t.Fatalf("suppressed session armed: %+v", n.Trigger)
	}

	// A successful fold is the evidence that lifts the latch.
	resetNudgeBaseline(&state, 20_000, 60_000, 2_000)
	if state.Nudge.SelfHealSuppressed || state.Nudge.IdleRounds != 0 {
		t.Fatalf("fold did not lift suppression: %+v", state.Nudge)
	}
}

// TestSelfHealSuppressionCapExpires pins the #3004 wall-clock cap: a latch older
// than the cap clears even without compression evidence.
func TestSelfHealSuppressionCapExpires(t *testing.T) {
	cfg := testConfig()
	cfg.IdleSuppressRounds = 5
	cfg.IdleSuppressCapSeconds = 60
	state := State{Nudge: NudgeState{
		SelfHealSuppressed: true,
		SelfHealSince:      nowUnix() - 120,
		SelfHealReason:     "nudge-idle",
	}}
	advanceTriggerTurn(&state, cfg)
	if state.Nudge.SelfHealSuppressed {
		t.Fatalf("expired suppression survived: %+v", state.Nudge)
	}
}

// TestDecisionLadderThreeFailuresThenAdvisoryReset pins the reference ladder:
// three consecutive hard failures make the next arm skip the decision and
// inject the advisory once (even through the self-heal latch), then reset.
func TestDecisionLadderThreeFailuresThenAdvisoryReset(t *testing.T) {
	state := State{}
	for i := 0; i < DecisionFallbackThreshold; i++ {
		if DecisionLadder(state.Nudge.ConsecutiveDecisionFailures) != DecisionLadderTry {
			t.Fatalf("fallback armed after %d failures", i)
		}
		RecordDecisionOutcome(&state.Nudge, false)
	}
	if got := DecisionLadder(state.Nudge.ConsecutiveDecisionFailures); got != DecisionLadderFallback {
		t.Fatalf("ladder = %q after %d failures", got, DecisionFallbackThreshold)
	}

	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.FillFloorPct = 0.4
	cfg.GrowthFloorTokens = 5_000
	cfg.GrowthEffectiveFloor = 1.0
	cfg.MinGrowthFloorTokens = 5_000
	state.Nudge.SelfHealSuppressed = true
	state.Nudge.SelfHealSince = nowUnix()
	state.Nudge.LastCompressionAt = 1
	state.Nudge.BaselineTokens = 50_000
	state.Nudge.TurnIndex = 2

	n := New().DecideNudge(state, 60_000, cfg, nudgeRanges(20_000, 1))
	if !n.ShouldInject || n.Trigger.Reason != TriggerReasonDecisionFallback {
		t.Fatalf("fallback did not puncture suppression: %+v", n.Trigger)
	}

	ConsumeDecisionFallback(&state.Nudge)
	if state.Nudge.ConsecutiveDecisionFailures != 0 {
		t.Fatalf("fallback was not consumed: %+v", state.Nudge)
	}
	if got := DecisionLadder(state.Nudge.ConsecutiveDecisionFailures); got != DecisionLadderTry {
		t.Fatalf("ladder after reset = %q", got)
	}

	// A parsed answer of either kind resets the counter.
	RecordDecisionOutcome(&state.Nudge, false)
	RecordDecisionOutcome(&state.Nudge, true)
	if state.Nudge.ConsecutiveDecisionFailures != 0 {
		t.Fatalf("parsed answer did not reset the ladder: %+v", state.Nudge)
	}
}
