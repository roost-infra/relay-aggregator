package core

import "math"

// Trigger/economics constants ported from billion-context.
const (
	// DefaultMinGrowthFloorTokens is nudge.minGrowthFloor (kernel/src/config.ts,
	// default 20000): the adaptive growth floor never falls below it.
	DefaultMinGrowthFloorTokens int64 = 20000
	// DefaultGrowthCapTokens is nudge.growthCap (default 50000), the upper
	// bound of the adaptive growth step.
	DefaultGrowthCapTokens int64 = 50000
	// DefaultGrowthRatio is nudge.growthRatio (default 0.05): the growth step
	// scales with the context window (5%, floored and capped).
	DefaultGrowthRatio = 0.05
	// DefaultMaxContextLimitPct is nudge.maxContextLimitPct (default 0.75):
	// the pressure/preflight target band.
	DefaultMaxContextLimitPct = 0.75
	// DefaultEmergencyThresholdPct is nudge.emergencyThresholdPct (default
	// 0.95): the hard wall.
	DefaultEmergencyThresholdPct = 0.95
	// DefaultMinContextLimitPct is nudge.minContextLimitPct (default 0.45):
	// the first-sight usage band.
	DefaultMinContextLimitPct = 0.45
	// DefaultMinPressureBenefitFloor is the lower bound of the derived
	// minPressureBenefitTokens (max(5000, round(window×0.01))).
	DefaultMinPressureBenefitFloor int64 = 5000
	// DefaultMinCompressRangeChars is compress.minCompressRange (default 5000
	// CHARACTERS): ranges smaller than it are not counted as compressible and
	// are never nominated by preflight.
	DefaultMinCompressRangeChars int64 = 5000
	// DefaultIdleSuppressRounds is SELF_HEAL_WINDOW (src/session-self-heal.ts,
	// default 5): consecutive nudged rounds without a reduction before the
	// nudge channel is suppressed.
	DefaultIdleSuppressRounds = 5
	// DefaultIdleSuppressCapSeconds is SELF_HEAL_SUPPRESS_CAP_MS expressed in
	// seconds (src/session-self-heal.ts, #3004: 10 minutes). After the cap the
	// suppression clears unconditionally so the latch cannot dead-lock a
	// session that never produces compression evidence.
	DefaultIdleSuppressCapSeconds int64 = 600
	// DecisionFallbackThreshold is DECIDE_FALLBACK_THRESHOLD
	// (src/nudge-decide.ts, default 3): consecutive hard decision failures
	// before the next arm skips the decision and injects the advisory nudge
	// once, then resets.
	DecisionFallbackThreshold = 3
)

// Decision-ladder modes (nudge-decide.ts ladderMode).
const (
	DecisionLadderTry      = "try"
	DecisionLadderFallback = "fallback"
)

// DecisionLadder returns the mode for the persisted consecutive-failure count.
func DecisionLadder(failures int) string {
	if failures >= DecisionFallbackThreshold {
		return DecisionLadderFallback
	}
	return DecisionLadderTry
}

// RecordDecisionOutcome records one decision round (nudge-decide.ts
// recordDecision): any parsed answer, including a "no", resets the counter; a
// hard failure increments it.
func RecordDecisionOutcome(n *NudgeState, ok bool) {
	if n == nil {
		return
	}
	if ok {
		n.ConsecutiveDecisionFailures = 0
		return
	}
	n.ConsecutiveDecisionFailures++
}

// ConsumeDecisionFallback resets the counter after the fallback actually fired
// (nudge-decide.ts consumeFallback), so the next failures start a fresh streak.
func ConsumeDecisionFallback(n *NudgeState) {
	if n != nil {
		n.ConsecutiveDecisionFailures = 0
	}
}

// AdaptiveGrowthStepTokens is decideNudge's adaptive growth step:
//
//	step = min(growthCap, max(growthFloor, round(window × growthRatio)))
//
// with billion-context defaults growthFloor=50000, growthCap=50000,
// growthRatio=0.05 → 50000 for every window up to 1M (the floor and cap pin
// it). A zero GrowthCapTokens disables the cap and a zero GrowthRatio disables
// the window term, which preserves the legacy flat step.
func AdaptiveGrowthStepTokens(cfg Config) int64 {
	step := cfg.GrowthFloorTokens
	if step < 0 {
		step = 0
	}
	if cfg.GrowthRatio > 0 && cfg.ContextWindow > 0 {
		scaled := int64(math.Round(float64(cfg.ContextWindow) * cfg.GrowthRatio))
		if scaled > step {
			step = scaled
		}
	}
	if cfg.GrowthCapTokens > 0 && step > cfg.GrowthCapTokens {
		step = cfg.GrowthCapTokens
	}
	if step < 0 {
		step = 0
	}
	return step
}

// EffectiveGrowthFloorTokens is the adaptive growth floor of decideNudge:
//
//	floor = max(minGrowthFloor, minGrowthRatio × growthStep)
//
// with billion-context defaults minGrowthFloor=20000, minGrowthRatio=0.45 and
// growthStep=50000 → 22500. A zero GrowthEffectiveFloor keeps the legacy
// "effective floor equals the step" behavior; a zero MinGrowthFloorTokens
// disables the clamp.
func EffectiveGrowthFloorTokens(cfg Config) int64 {
	step := AdaptiveGrowthStepTokens(cfg)
	floor := step
	if cfg.GrowthEffectiveFloor > 0 {
		floor = int64(math.Round(float64(step) * cfg.GrowthEffectiveFloor))
	}
	if cfg.MinGrowthFloorTokens > floor {
		floor = cfg.MinGrowthFloorTokens
	}
	if floor < 0 {
		floor = 0
	}
	return floor
}

// ResolveMaxContextLimitPct returns the pressure band, defaulting to 0.75 when
// unset.
func ResolveMaxContextLimitPct(cfg Config) float64 {
	if cfg.MaxContextLimitPct > 0 {
		return cfg.MaxContextLimitPct
	}
	return DefaultMaxContextLimitPct
}

// ResolveEmergencyThresholdPct returns the hard wall, defaulting to 0.95 and
// never below the pressure band.
func ResolveEmergencyThresholdPct(cfg Config) float64 {
	wall := cfg.EmergencyThresholdPct
	if wall <= 0 {
		wall = DefaultEmergencyThresholdPct
	}
	if pressure := ResolveMaxContextLimitPct(cfg); wall < pressure {
		wall = pressure
	}
	return wall
}

// ResolveMinContextLimitPct returns the first-sight usage band. It prefers the
// new knob and falls back to the deprecated FillFloorPct alias; zero means
// "no band" (the first-sight drain is allowed at any usage).
func ResolveMinContextLimitPct(cfg Config) float64 {
	if cfg.MinContextLimitPct > 0 {
		return cfg.MinContextLimitPct
	}
	if cfg.FillFloorPct > 0 {
		return cfg.FillFloorPct
	}
	return 0
}

// ResolveMinPressureBenefitTokens returns the smallest effective pending mass
// worth a pressure-band nudge: the configured value when positive, otherwise
// max(5000, round(window × 0.01)).
func ResolveMinPressureBenefitTokens(cfg Config) int64 {
	if cfg.MinPressureBenefitTokens > 0 {
		return cfg.MinPressureBenefitTokens
	}
	derived := DefaultMinPressureBenefitFloor
	if cfg.ContextWindow > 0 {
		scaled := int64(math.Round(float64(cfg.ContextWindow) * 0.01))
		if scaled > derived {
			derived = scaled
		}
	}
	return derived
}

// EffectivePendingTokens splits a range list into the raw compressible mass and
// the EFFECTIVE mass: ranges whose real character count is below minChars are
// not foldable (the apply side would reject them), so they do not count toward
// a growth or pressure trigger. A range with an unknown (zero) Chars is
// counted, so legacy persisted ranges keep working.
func EffectivePendingTokens(ranges []RangeStat, minChars int64) (total, effective int64) {
	for _, r := range ranges {
		if r.Tokens <= 0 {
			continue
		}
		total += r.Tokens
		if minChars > 0 && r.Chars > 0 && r.Chars < minChars {
			continue
		}
		effective += r.Tokens
	}
	return total, effective
}

// advanceTriggerTurn maintains the idle/cooldown counters once per prepared
// turn, before the trigger is decided. It is the port of
// evaluateSelfHealRound's streak bookkeeping restricted to the proxy relay's
// observable evidence:
//
//   - a nudge was shown on an earlier turn and no fold has landed since →
//     the idle streak advances;
//   - any fold (resetNudgeBaseline) clears the streak and lifts suppression;
//   - at the configured window the suppression latch arms;
//   - after IdleSuppressCapSeconds the latch expires unconditionally (#3004).
func advanceTriggerTurn(state *State, cfg Config) {
	n := &state.Nudge
	n.TurnIndex++

	if n.SelfHealSuppressed {
		capSeconds := cfg.IdleSuppressCapSeconds
		if capSeconds > 0 && n.SelfHealSince > 0 && nowUnix()-n.SelfHealSince >= capSeconds {
			n.SelfHealSuppressed = false
			n.SelfHealSince = 0
			n.SelfHealReason = ""
			n.IdleRounds = 0
		}
		return
	}

	// A nudge shown on a previous turn with no fold since is an idle round.
	// `TurnIndex > LastCompressionTurn` is implied by LastNudgeShownTokens being
	// stamped after the last fold (resetNudgeBaseline zeroes it).
	if n.LastNudgeShownTokens > 0 && n.TurnIndex > n.LastCompressionTurn {
		n.IdleRounds++
	} else {
		n.IdleRounds = 0
	}

	window := cfg.IdleSuppressRounds
	if window <= 0 {
		return
	}
	if n.IdleRounds >= window {
		n.SelfHealSuppressed = true
		n.SelfHealSince = nowUnix()
		n.SelfHealReason = "nudge-idle"
		n.IdleRounds = 0
	}
}

// triggerCooldownTurns returns the remaining post-fold cooldown, if any.
func triggerCooldownTurns(state State, cfg Config) int64 {
	if cfg.CooldownTurns <= 0 || state.Nudge.LastCompressionTurn <= 0 {
		return 0
	}
	remaining := cfg.CooldownTurns - (state.Nudge.TurnIndex - state.Nudge.LastCompressionTurn)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// ladderBypassesSuppression reports whether the decision ladder's advisory
// fallback punctures the self-heal latch (src/server/lane-decisions.ts
// nudgeOn's suppressionBypassed: `!nudgeSuppressed(session) ||
// decideFallbackOverride`). The fallback is the one exception that must reach
// a latched session, otherwise a decision outage would silence compression
// forever.
func ladderBypassesSuppression(state State) bool {
	return DecisionLadder(state.Nudge.ConsecutiveDecisionFailures) == DecisionLadderFallback
}
