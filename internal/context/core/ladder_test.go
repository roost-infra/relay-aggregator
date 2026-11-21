package core

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// ladderRanges builds one candidate range with explicit token and character
// mass so the trigger ladder's two floors (min_compress_range_chars and the
// adaptive growth step) can be exercised independently.
func ladderRanges(tokens, chars int64) []RangeStat {
	return []RangeStat{{
		StartRef:  "m00001",
		EndRef:    "m00002",
		Tokens:    tokens,
		Chars:     chars,
		Messages:  4,
		ToolRatio: 0.5,
	}}
}

// ladderTokenCount converts a usage fraction into a meter reading.
func ladderTokenCount(usage float64, window int64) int64 {
	return int64(math.Round(usage * float64(window)))
}

// TestTriggerLadderUsageBands pins the four bands with the default ladder:
// below 45% a fresh session waits, at 45% the first-sight drain arms, at 75%
// the pressure band arms (bypassing growth) and at 95% it reports EMERGENCY.
func TestTriggerLadderUsageBands(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindow = 200_000
	cfg.MinCompressRangeChars = 5_000
	ranges := ladderRanges(50_000, 50_000)

	cases := []struct {
		usage      float64
		wantInject bool
		wantReason string
		wantFlags  func(TriggerDecision) bool
	}{
		{0.44, false, TriggerReasonNoGrowth, func(d TriggerDecision) bool {
			return !d.Pressure && !d.FirstSight
		}},
		{0.45, true, TriggerReasonFirstSight, func(d TriggerDecision) bool {
			return d.FirstSight && !d.Pressure
		}},
		{0.75, true, TriggerReasonPressure, func(d TriggerDecision) bool {
			return d.Pressure && !d.Emergency
		}},
		{0.95, true, TriggerReasonEmergency, func(d TriggerDecision) bool {
			return d.Pressure && d.Emergency
		}},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("usage_%.2f", tc.usage), func(t *testing.T) {
			tokenCount := ladderTokenCount(tc.usage, cfg.ContextWindow)
			n := New().DecideNudge(State{}, tokenCount, cfg, ranges)
			if n.ShouldInject != tc.wantInject {
				t.Fatalf("usage %.2f inject=%v reason=%q, want inject=%v", tc.usage, n.ShouldInject, n.Trigger.Reason, tc.wantInject)
			}
			if n.Trigger.Reason != tc.wantReason {
				t.Fatalf("usage %.2f reason=%q, want %q", tc.usage, n.Trigger.Reason, tc.wantReason)
			}
			if tc.wantFlags != nil && !tc.wantFlags(n.Trigger) {
				t.Fatalf("usage %.2f flags=%+v", tc.usage, n.Trigger)
			}
			if n.Trigger.EffectivePendingTokens != 50_000 || n.Trigger.PendingTokens != 50_000 {
				t.Fatalf("usage %.2f pending=%+v", tc.usage, n.Trigger)
			}
			if n.Trigger.GrowthStepTokens != 50_000 {
				t.Fatalf("usage %.2f growth step=%d, want 50000", tc.usage, n.Trigger.GrowthStepTokens)
			}
		})
	}
}

// TestPressureNudgeRequiresMinimumBenefit pins the #198 gate: pressure bypasses
// growth/cadence but never injects a sub-threshold pending mass.
func TestPressureNudgeRequiresMinimumBenefit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindow = 200_000 // derived benefit = max(5000, 2000) = 5000
	cfg.MinCompressRangeChars = 5_000
	// A baseline close to the meter keeps growth below the effective floor, so
	// only the pressure bypass can arm this turn.
	state := State{Nudge: NudgeState{BaselineTokens: 160_000, LastPerMessageNudgeTokens: 160_000}}
	tokenCount := int64(160_000) // exactly 80% usage, growth 0

	below := New().DecideNudge(state, tokenCount, cfg, ladderRanges(4_999, 50_000))
	if below.ShouldInject || below.Trigger.Reason != TriggerReasonBelowPressureBenefit {
		t.Fatalf("pending 4999 armed pressure: %+v", below.Trigger)
	}
	at := New().DecideNudge(state, tokenCount, cfg, ladderRanges(5_000, 50_000))
	if !at.ShouldInject || at.Trigger.Reason != TriggerReasonPressure {
		t.Fatalf("pending 5000 did not arm pressure: %+v", at.Trigger)
	}
	if at.Trigger.MinPressureBenefitTokens != 5_000 {
		t.Fatalf("derived benefit=%d, want 5000", at.Trigger.MinPressureBenefitTokens)
	}

	// A 1M window derives 1% = 10000.
	cfg.ContextWindow = 1_000_000
	state = State{Nudge: NudgeState{BaselineTokens: 800_000, LastPerMessageNudgeTokens: 800_000}}
	below = New().DecideNudge(state, 800_000, cfg, ladderRanges(9_999, 50_000))
	if below.ShouldInject || below.Trigger.Reason != TriggerReasonBelowPressureBenefit {
		t.Fatalf("1M window: pending 9999 armed pressure: %+v", below.Trigger)
	}
	if below.Trigger.MinPressureBenefitTokens != 10_000 {
		t.Fatalf("1M window benefit=%d, want 10000", below.Trigger.MinPressureBenefitTokens)
	}
	at = New().DecideNudge(state, 800_000, cfg, ladderRanges(10_000, 50_000))
	if !at.ShouldInject {
		t.Fatalf("1M window: pending 10000 did not arm pressure: %+v", at.Trigger)
	}
}

// TestAdaptiveGrowthStepAndEffectiveFloor pins the billion-context arithmetic:
// step = min(50000, max(50000, round(window*0.05))) = 50000 for windows up to
// 1M, and the effective floor = max(20000, 0.45*step) = 22500.
func TestAdaptiveGrowthStepAndEffectiveFloor(t *testing.T) {
	cases := []struct {
		name   string
		window int64
		floor  int64
		cap    int64
		ratio  float64
		step   int64
		want   int64 // effective floor
	}{
		{"default_200k", 200_000, 50_000, 50_000, 0.05, 50_000, 22_500},
		{"default_1m", 1_000_000, 50_000, 50_000, 0.05, 50_000, 22_500},
		{"cap_2m", 2_000_000, 50_000, 50_000, 0.05, 50_000, 22_500},
		{"scaled_2m_no_cap", 2_000_000, 10_000, 0, 0.05, 100_000, 45_000},
		{"cap_60k", 2_000_000, 10_000, 60_000, 0.05, 60_000, 27_000},
		{"legacy_flat", 200_000, 10_000, 0, 0, 10_000, 20_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				ContextWindow:        tc.window,
				GrowthFloorTokens:    tc.floor,
				GrowthCapTokens:      tc.cap,
				GrowthRatio:          tc.ratio,
				GrowthEffectiveFloor: 0.45,
				MinGrowthFloorTokens: DefaultMinGrowthFloorTokens,
			}
			if got := AdaptiveGrowthStepTokens(cfg); got != tc.step {
				t.Fatalf("step=%d, want %d", got, tc.step)
			}
			if got := EffectiveGrowthFloorTokens(cfg); got != tc.want {
				t.Fatalf("effective floor=%d, want %d", got, tc.want)
			}
		})
	}
}

// TestGrowthBandNeedsFloorAndStep pins the two growth legs: 22499 tokens of
// growth does not arm, 22500 does, and only when the ready mass also clears the
// 50000-token step.
func TestGrowthBandNeedsFloorAndStep(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindow = 200_000 // usage 50% at 100000: no pressure
	cfg.MinCompressRangeChars = 5_000
	tokenCount := int64(100_000)
	ranges := ladderRanges(50_000, 50_000)

	below := State{Nudge: NudgeState{BaselineTokens: tokenCount - 22_499, LastPerMessageNudgeTokens: tokenCount - 22_499}}
	n := New().DecideNudge(below, tokenCount, cfg, ranges)
	if n.ShouldInject || n.Trigger.Reason != TriggerReasonNoGrowth {
		t.Fatalf("growth 22499 armed: %+v", n.Trigger)
	}
	if n.Trigger.GrowthTokens != 22_499 || n.Trigger.GrowthFloorTokens != 22_500 {
		t.Fatalf("growth diagnostics = %+v", n.Trigger)
	}

	at := State{Nudge: NudgeState{BaselineTokens: tokenCount - 22_500, LastPerMessageNudgeTokens: tokenCount - 22_500}}
	n = New().DecideNudge(at, tokenCount, cfg, ranges)
	if !n.ShouldInject || n.Trigger.Reason != TriggerReasonArmed {
		t.Fatalf("growth 22500 did not arm: %+v", n.Trigger)
	}

	thin := State{Nudge: NudgeState{BaselineTokens: tokenCount - 22_500, LastPerMessageNudgeTokens: tokenCount - 22_500}}
	n = New().DecideNudge(thin, tokenCount, cfg, ladderRanges(49_999, 50_000))
	if n.ShouldInject || n.Trigger.Reason != TriggerReasonBelowGrowthPending {
		t.Fatalf("thin ready mass armed: %+v", n.Trigger)
	}
}

// TestFirstSightMassFiresOnceAndRearms pins the #194 rule: a fresh session
// drains its backlog once, an ignored nudge does not re-fire, and a successful
// fold re-arms it.
func TestFirstSightMassFiresOnceAndRearms(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindow = 100_000
	cfg.MinCompressRangeChars = 5_000
	ranges := ladderRanges(50_000, 50_000)
	tokenCount := int64(60_000) // 60%: inside the first-sight band, below pressure

	state := State{}
	first := New().DecideNudge(state, tokenCount, cfg, ranges)
	if !first.ShouldInject || first.Trigger.Reason != TriggerReasonFirstSight {
		t.Fatalf("fresh session did not first-sight: %+v", first.Trigger)
	}

	// The nudge was shown but the model ignored it: the shown stamp keeps it
	// from re-firing on the next prepared turn.
	stampNudgeState(&state, first, tokenCount)
	advanceTriggerTurn(&state, cfg)
	ignored := New().DecideNudge(state, tokenCount, cfg, ranges)
	if ignored.ShouldInject {
		t.Fatalf("ignored nudge re-fired: %+v", ignored.Trigger)
	}

	// A successful fold clears the baseline and re-arms the first-sight rule.
	resetNudgeBaseline(&state, 20_000, tokenCount, 2_000)
	advanceTriggerTurn(&state, cfg)
	rearmed := New().DecideNudge(state, tokenCount, cfg, ranges)
	if !rearmed.ShouldInject || rearmed.Trigger.Reason != TriggerReasonFirstSight {
		t.Fatalf("fold did not re-arm first-sight: %+v", rearmed.Trigger)
	}

	// Once the backlog drops below the growth step the re-arm stops.
	small := New().DecideNudge(state, tokenCount, cfg, ladderRanges(49_999, 50_000))
	if small.ShouldInject {
		t.Fatalf("sub-step backlog re-armed: %+v", small.Trigger)
	}
}

// TestMinCompressRangeCharsFiltersPending pins the character floor: a range
// below 5000 characters cannot make a nudge actionable, while an unknown (zero)
// character count from legacy persisted state is not filtered.
func TestMinCompressRangeCharsFiltersPending(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextWindow = 200_000
	cfg.MinCompressRangeChars = 5_000
	tokenCount := int64(120_000) // 60%: first-sight band

	mixed := []RangeStat{
		{StartRef: "m00001", EndRef: "m00002", Tokens: 50_000, Chars: 4_999},
		{StartRef: "m00003", EndRef: "m00004", Tokens: 50_000, Chars: 5_000},
	}
	n := New().DecideNudge(State{}, tokenCount, cfg, mixed)
	if !n.ShouldInject {
		t.Fatalf("range at the character floor did not contribute: %+v", n.Trigger)
	}
	if n.Trigger.PendingTokens != 100_000 || n.Trigger.EffectivePendingTokens != 50_000 {
		t.Fatalf("pending split = %+v", n.Trigger)
	}

	tinyOnly := New().DecideNudge(State{}, tokenCount, cfg, []RangeStat{
		{StartRef: "m00001", EndRef: "m00002", Tokens: 100_000, Chars: 100},
	})
	if tinyOnly.ShouldInject || tinyOnly.Trigger.Reason != TriggerReasonBelowMinRange {
		t.Fatalf("tiny-only ranges armed: %+v", tinyOnly.Trigger)
	}

	legacy := New().DecideNudge(State{}, tokenCount, cfg, []RangeStat{
		{StartRef: "m00001", EndRef: "m00002", Tokens: 50_000},
	})
	if !legacy.ShouldInject || legacy.Trigger.EffectivePendingTokens != 50_000 {
		t.Fatalf("legacy zero-chars range was filtered: %+v", legacy.Trigger)
	}
}

// TestResolveMinContextLimitPctAlias pins the backwards-compatible alias: the
// new knob wins, the deprecated fill_floor_pct is the fallback, and zero on
// both means "no band".
func TestResolveMinContextLimitPctAlias(t *testing.T) {
	if got := ResolveMinContextLimitPct(Config{MinContextLimitPct: 0.45, FillFloorPct: 0.3}); got != 0.45 {
		t.Fatalf("new knob did not win: %v", got)
	}
	if got := ResolveMinContextLimitPct(Config{FillFloorPct: 0.3}); got != 0.3 {
		t.Fatalf("alias not used: %v", got)
	}
	if got := ResolveMinContextLimitPct(Config{}); got != 0 {
		t.Fatalf("zero band = %v, want 0", got)
	}
}

// TestCoreDefaultConfigMatchesBillionContext pins the documented defaults.
func TestCoreDefaultConfigMatchesBillionContext(t *testing.T) {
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
	if cfg.GrowthEffectiveFloor != 0.45 || cfg.MinGrowthFloorTokens != 20_000 {
		t.Fatalf("effective floor knobs = %v/%d", cfg.GrowthEffectiveFloor, cfg.MinGrowthFloorTokens)
	}
	if cfg.MinCompressRangeChars != 5_000 || cfg.MinPressureBenefitTokens != 0 {
		t.Fatalf("chars/benefit = %d/%d", cfg.MinCompressRangeChars, cfg.MinPressureBenefitTokens)
	}
	if got := AdaptiveGrowthStepTokens(cfg); got != 50_000 {
		t.Fatalf("step=%d", got)
	}
	if got := EffectiveGrowthFloorTokens(cfg); got != 22_500 {
		t.Fatalf("effective floor=%d", got)
	}
	if got := ResolveMinPressureBenefitTokens(cfg); got != 5_000 {
		t.Fatalf("derived benefit=%d", got)
	}
	if errs := ValidateConfig(cfg); len(errs) != 0 {
		t.Fatalf("default config invalid: %v", errs)
	}
}

// TestValidateConfigLadderBounds pins the new validation rules.
func TestValidateConfigLadderBounds(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"min band too high", func(c *Config) { c.MinContextLimitPct = 1.2 }, "min_context_limit_pct"},
		{"min above max", func(c *Config) { c.MinContextLimitPct = 0.9; c.MaxContextLimitPct = 0.8 }, "must not exceed max_context_limit_pct"},
		{"max above emergency", func(c *Config) { c.MaxContextLimitPct = 0.99; c.EmergencyThresholdPct = 0.95 }, "must not exceed emergency_threshold_pct"},
		{"negative benefit", func(c *Config) { c.MinPressureBenefitTokens = -1 }, "min_pressure_benefit_tokens"},
		{"negative chars", func(c *Config) { c.MinCompressRangeChars = -1 }, "min_compress_range_chars"},
		{"growth ratio too high", func(c *Config) { c.GrowthRatio = 1.5 }, "growth_ratio"},
		{"negative cap", func(c *Config) { c.GrowthCapTokens = -1 }, "growth_cap_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			errs := ValidateConfig(cfg)
			found := false
			for _, err := range errs {
				if strings.Contains(err, tc.want) {
					found = true
				}
			}
			if !found {
				t.Fatalf("errors = %v, want one containing %q", errs, tc.want)
			}
		})
	}
}
