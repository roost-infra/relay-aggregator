package core

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// buildCompressibleRanges groups adjacent, unprotected, uncovered messages
// into candidate ranges. A gap (covered, protected, or synthetic message)
// always ends the current group; a user message also ends a group once it has
// accumulated at least three messages, keeping recommendations turn-shaped.
func buildCompressibleRanges(messages []Message, state State, cfg Config, protection ProtectionMap) []RangeStat {
	covered := coveredMessageKeys(state)
	var out []RangeStat
	var cur []int
	flush := func() {
		if len(cur) == 0 {
			return
		}
		startRef := refOfKey(messageKey(messages[cur[0]]), state)
		endRef := refOfKey(messageKey(messages[cur[len(cur)-1]]), state)
		if startRef == "" || endRef == "" {
			cur = nil
			return
		}
		var tokens, chars int64
		toolCount := 0
		for _, idx := range cur {
			tokens += CountMessageTokens(messages[idx])
			chars += int64(utf8.RuneCountInString(messages[idx].Text))
			if strings.EqualFold(messages[idx].ContentType, "tool-call") ||
				strings.EqualFold(messages[idx].ContentType, "tool-result") {
				toolCount++
			}
		}
		if tokens > 0 {
			out = append(out, RangeStat{
				StartRef:  startRef,
				EndRef:    endRef,
				Tokens:    tokens,
				Chars:     chars,
				Messages:  len(cur),
				ToolRatio: float64(toolCount) / float64(len(cur)),
			})
		}
		cur = nil
	}
	for i := range messages {
		m := messages[i]
		if isRenderedSummary(m) {
			flush()
			continue
		}
		if _, isCovered := covered[messageKey(m)]; isCovered {
			flush()
			continue
		}
		if _, hard := protection.hardProtectionReason(i); hard {
			flush()
			continue
		}
		if info, ok := protection[i]; ok && info.Kind == ProtectionPinned {
			flush()
			continue
		}
		cur = append(cur, i)
		if strings.EqualFold(m.Role, "user") && len(cur) >= 3 {
			flush()
		}
	}
	flush()
	return out
}

// DecideNudge applies the ported billion-context trigger ladder
// (kernel/src/compress.ts decideNudge):
//
//   - pressure band: usage >= maxContextLimitPct (75%) bypasses the growth
//     floor and cadence, but only when the effective pending mass clears
//     minPressureBenefitTokens (max(5000, 1% of the window));
//   - growth band: a tier-1 mass at or above the adaptive growth step
//     (min(cap, max(floor, 5% of the window)) = 50000 by default) AND growth
//     since the baseline at or above the effective floor
//     (max(minGrowthFloor, 0.45×step) = 22500 by default);
//   - first-sight mass: a fresh session (baseline 0, no nudge shown) may arm
//     once at >= minContextLimitPct (45%) usage with ready mass over the
//     step; a successful fold clears the baseline and re-arms it, so a large
//     backlog drains one compress per re-fire.
//
// The self-heal idle latch, the optional post-fold cooldown and the
// decision-fallback puncture still gate every arm. It never mentions the
// context fill ratio in human-readable text; ContextUsage and Trigger are
// available to the adapter for telemetry only.
func (k *Kernel) DecideNudge(state State, tokenCount int64, cfg Config, ranges []RangeStat) Nudge {
	n := Nudge{
		CompressibleRanges: append([]RangeStat(nil), ranges...),
	}
	trigger := TriggerDecision{
		Reason:         TriggerReasonDisabled,
		IdleRounds:     state.Nudge.IdleRounds,
		IdleThreshold:  cfg.IdleSuppressRounds,
		DecisionLadder: DecisionLadder(state.Nudge.ConsecutiveDecisionFailures),
	}
	n.Trigger = trigger
	skip := func(reason string) Nudge {
		n.Reason = reason
		trigger.Reason = reason
		trigger.Armed = false
		n.Trigger = trigger
		return n
	}
	if !cfg.Enabled {
		return skip(TriggerReasonDisabled)
	}
	if cfg.ContextWindow <= 0 {
		return skip(TriggerReasonNoWindow)
	}
	if tokenCount < 0 {
		tokenCount = 0
	}
	fill := float64(tokenCount) / float64(cfg.ContextWindow)
	if fill > 1 {
		fill = 1
	}
	n.ContextUsage = fill
	if len(ranges) == 0 {
		return skip(TriggerReasonNoRanges)
	}
	// Effective pending mass: ranges below MinCompressRangeChars cannot be
	// folded, so they must not make a nudge look actionable (matches the
	// apply-side character gate and the preflight filter).
	minChars := cfg.MinCompressRangeChars
	totalPending, pending := EffectivePendingTokens(ranges, minChars)
	if totalPending <= 0 {
		return skip(TriggerReasonNoPending)
	}
	if pending <= 0 {
		return skip(TriggerReasonBelowMinRange)
	}

	// Self-heal idle latch (billion-context nudgeSuppressed). The decision
	// ladder's advisory fallback is the one exception that punctures it
	// (lane-decisions.ts suppressionBypassed), otherwise a decision outage
	// would suppress compression forever.
	suppressed := state.Nudge.SelfHealSuppressed
	trigger.SelfHealSuppressed = suppressed
	if suppressed && !ladderBypassesSuppression(state) {
		return skip(TriggerReasonIdleSuppressed)
	}

	// Post-fold cooldown (optional turns window). The growth baseline is always
	// the primary cooldown; this is the explicit form.
	cooldown := triggerCooldownTurns(state, cfg)
	trigger.CooldownTurns = cooldown
	if cooldown > 0 {
		return skip(TriggerReasonCooldown)
	}

	// Growth reference (kernel/src/compress.ts decideNudge):
	//   lastNudgeShownTokens > 0 ? shown : baseline > 0 ? baseline : tokenCount
	// so the first turn after a fold measures zero growth and re-baselines at
	// the new (lower) size instead of treating the whole context as growth.
	baseline := state.Nudge.LastNudgeShownTokens
	if baseline <= 0 {
		baseline = state.Nudge.LastPerMessageNudgeTokens
	}
	if baseline <= 0 {
		baseline = state.Nudge.BaselineTokens
	}
	if baseline <= 0 {
		baseline = tokenCount
	}
	growth := tokenCount - baseline
	step := AdaptiveGrowthStepTokens(cfg)
	floor := EffectiveGrowthFloorTokens(cfg)
	minBenefit := ResolveMinPressureBenefitTokens(cfg)
	maxPct := ResolveMaxContextLimitPct(cfg)
	emergencyPct := ResolveEmergencyThresholdPct(cfg)
	minPct := ResolveMinContextLimitPct(cfg)

	trigger.BaselineTokens = baseline
	trigger.GrowthTokens = growth
	trigger.GrowthFloorTokens = floor
	trigger.GrowthStepTokens = step
	trigger.PendingTokens = totalPending
	trigger.EffectivePendingTokens = pending
	trigger.MinPressureBenefitTokens = minBenefit

	// First-sight backlog drain (#194): a session that ARRIVES with ready mass
	// may arm from the current meter instead of waiting a full floor of new
	// growth. Guardrails: it needs the higher minContextLimitPct usage band (a
	// fresh session below it still waits) and ready mass over the growth step;
	// a nudge that is shown but ignored keeps lastNudgeShownTokens set, so it
	// never re-fires on an unresponsive session. A successful fold clears the
	// baseline, which re-arms the rule so a large backlog drains one compress
	// per re-fire.
	firstSight := state.Nudge.LastNudgeShownTokens == 0 &&
		state.Nudge.LastPerMessageNudgeTokens == 0 &&
		state.Nudge.BaselineTokens == 0 &&
		fill >= minPct &&
		pending >= step
	trigger.FirstSight = firstSight

	// Pressure band (billion-context maxContextLimitPct / emergencyThresholdPct):
	// high usage bypasses the growth floor + cadence entirely, but a
	// sub-threshold pending must never look actionable — otherwise every
	// "success" resets the baselines and the same pressure nudge re-injects
	// each turn while usage stays hot (#198).
	pressure := fill >= maxPct
	emergency := fill >= emergencyPct
	trigger.Pressure = pressure
	trigger.Emergency = emergency
	if pressure {
		if pending < minBenefit {
			trigger.Reason = TriggerReasonBelowPressureBenefit
			trigger.Armed = false
			n.Reason = "the context is over the pressure band but the foldable mass is below the minimum benefit"
			n.Trigger = trigger
			return n
		}
		n.ShouldInject = true
		trigger.Armed = true
		if suppressed {
			trigger.Reason = TriggerReasonDecisionFallback
			n.Reason = "the decision fallback is injecting the advisory nudge once"
		} else if emergency {
			trigger.Reason = TriggerReasonEmergency
			n.Reason = "the context is at the emergency threshold and the foldable mass is worth compressing"
		} else {
			trigger.Reason = TriggerReasonPressure
			n.Reason = "the context is over the pressure band and the foldable mass is worth compressing"
		}
		n.Trigger = trigger
		return n
	}

	if !firstSight && growth < floor {
		n.Reason = "not enough new context since the last compression"
		trigger.Reason = TriggerReasonNoGrowth
		n.Trigger = trigger
		return n
	}
	if pending < step {
		// Growth is met but the foldable mass is below the growth step: the
		// apply side could only reclaim a fraction of what paces a fold.
		n.Reason = "not enough foldable context for the growth step"
		trigger.Reason = TriggerReasonBelowGrowthPending
		n.Trigger = trigger
		return n
	}

	n.ShouldInject = true
	trigger.Armed = true
	if suppressed {
		trigger.Reason = TriggerReasonDecisionFallback
		n.Reason = "the decision fallback is injecting the advisory nudge once"
	} else if firstSight {
		trigger.Reason = TriggerReasonFirstSight
		n.Reason = "the session arrived with compressible history and can be folded once"
	} else {
		trigger.Reason = TriggerReasonArmed
		n.Reason = "the context has grown and useful history can be compressed"
	}
	n.Trigger = trigger
	return n
}

// NudgeText renders a nudge decision for the adapter. It deliberately omits
// the context fill ratio and uses only relative guidance.
func NudgeText(n Nudge) string {
	if !n.ShouldInject {
		return ""
	}
	var b strings.Builder
	b.WriteString("Context upkeep suggestion\n")
	b.WriteString(CompressPhilosophy)
	b.WriteString("\n\n")
	if len(n.CompressibleRanges) > 0 {
		b.WriteString("Candidate spans (oldest first; references are stable for this session):\n")
		for _, r := range n.CompressibleRanges {
			shape := "mixed content"
			switch {
			case r.ToolRatio >= 0.66:
				shape = "mostly tool output"
			case r.ToolRatio <= 0.33:
				shape = "mostly conversation text"
			}
			fmt.Fprintf(&b, "- %s..%s — %d messages, about %d tokens, %s\n", r.StartRef, r.EndRef, r.Messages, r.Tokens, shape)
		}
	}
	b.WriteString("\n")
	b.WriteString(RefusalPolicy)
	return b.String()
}

// RenderNudgeText is an alias used by adapters that prefer the Render prefix.
func RenderNudgeText(n Nudge) string { return NudgeText(n) }

// stampNudgeState records the low-water marks and the injection baseline.
func stampNudgeState(state *State, nudge Nudge, tokenCount int64) {
	if tokenCount < 0 {
		tokenCount = 0
	}
	n := &state.Nudge
	if n.BaselineTokens == 0 || tokenCount < n.BaselineTokens {
		n.BaselineTokens = tokenCount
	}
	if n.LastPerMessageNudgeTokens == 0 || tokenCount < n.LastPerMessageNudgeTokens {
		n.LastPerMessageNudgeTokens = tokenCount
	}
	if n.LastNudgeShownTokens > 0 && tokenCount < n.LastNudgeShownTokens {
		n.LastNudgeShownTokens = tokenCount
	}
	if nudge.ShouldInject {
		n.LastNudgeShownTokens = tokenCount
		n.LastPerMessageNudgeTokens = tokenCount
	}
}

// resetNudgeBaseline is called after a successful fold. The next turn
// re-establishes the growth baseline at the new, lower token count; without
// this reset the nudge would re-fire immediately in a feedback loop
// (billion-context kernel/src/compress.ts #5.7 baseline-reset bug).
//
// baselineTokens is the pre-fold meter reading. It is remembered on the state
// for the tool-loop re-fold guard and for the cache-economics report, while the
// growth marks themselves are cleared so the NEXT turn re-baselines.
func resetNudgeBaseline(state *State, compressedTokens, baselineTokens, summaryTokens int64) {
	n := &state.Nudge
	n.LastPerMessageNudgeTokens = 0
	n.LastNudgeShownTokens = 0
	n.BaselineTokens = 0
	n.LastCompressionAt = nowUnix()
	n.LastCompressionTokens = compressedTokens
	n.LastCompressionBaselineTokens = baselineTokens
	n.LastCompressionSummaryTokens = summaryTokens
	n.LastCompressionTurn = n.TurnIndex
	// A fold is the evidence the self-heal latch waits for
	// (session-self-heal.ts: "compression resumed — nudge suppression lifted"),
	// and it clears the idle streak.
	n.IdleRounds = 0
	n.SelfHealSuppressed = false
	n.SelfHealSince = 0
	n.SelfHealReason = ""
}
