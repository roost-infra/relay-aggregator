package acp

import (
	"fmt"
	"time"
)

// This file ports src/session-self-heal.ts (#2155): the two session
// degradation shapes (zombie plugin lane D2, nudge-idle loop D1), their
// evidence-based recovery, the #3004 suppression cap, and the wire probes that
// decide whether a live bili tool lane exists.
//
// The upstream counters live in a WeakMap keyed by the session object; Go
// attaches the same counters to the (pointer-identified) Session, which gives
// identical lifetime semantics.

// SelfHealWindow is SELF_HEAL_WINDOW: consecutive idle/zombie rounds before a
// remedy arms (constant by design, #2155).
const SelfHealWindow = 5

// SelfHealSuppressCapMs is SELF_HEAL_SUPPRESS_CAP_MS (#3004): after this cap
// the suppress-nudge remedy clears and re-evaluates from scratch.
const SelfHealSuppressCapMs int64 = 10 * 60 * 1000

// SelfHealAction is the applied remedy.
type SelfHealAction string

const (
	SelfHealDegradeToProxy SelfHealAction = "degrade-to-proxy"
	SelfHealSuppressNudge  SelfHealAction = "suppress-nudge"
)

// SelfHealDetected is the detected shape.
type SelfHealDetected string

const (
	SelfHealDetectedPluginLaneGone SelfHealDetected = "plugin-lane-gone"
	SelfHealDetectedNudgeIdle      SelfHealDetected = "nudge-idle"
)

// SelfHealStateView is the validated metadata.selfHeal record.
type SelfHealStateView struct {
	Detected string
	Action   string
	Since    int64
}

type selfHealCounters struct {
	lastReductionKey *string
	zombieStreak     int
	idleStreak       int
}

// SelfHealNowMillis is the clock seam (upstream Date.now()).
var SelfHealNowMillis = func() int64 { return time.Now().UnixMilli() }

func selfHealCountersOf(session *Session) *selfHealCounters {
	if session.selfHealCounters == nil {
		session.selfHealCounters = &selfHealCounters{}
	}
	return session.selfHealCounters
}

func selfHealOf(session *Session) *SelfHealStateView {
	if session == nil || session.Metadata == nil {
		return nil
	}
	raw, ok := session.Metadata["selfHeal"].(map[string]any)
	if !ok {
		return nil
	}
	detected, detectedOK := raw["detected"].(string)
	action, actionOK := raw["action"].(string)
	since, sinceOK := jsNumber(raw["since"])
	if !detectedOK || !actionOK || !sinceOK {
		return nil
	}
	return &SelfHealStateView{Detected: detected, Action: action, Since: int64(since)}
}

// NudgeSuppressed mirrors nudgeSuppressed: the D1 remedy (or the D2 fallback).
func NudgeSuppressed(session *Session) bool {
	state := selfHealOf(session)
	return state != nil && state.Action == string(SelfHealSuppressNudge)
}

// PluginLaneDegraded mirrors pluginLaneDegraded: tools re-injected wire-side,
// the proxy owns compression again.
func PluginLaneDegraded(session *Session) bool {
	state := selfHealOf(session)
	return state != nil && state.Action == string(SelfHealDegradeToProxy)
}

// PluginLaneRestore mirrors pluginLaneRestore: restore a degraded session the
// moment the plugin header reappears. Called BEFORE the pluginMode flip.
func PluginLaneRestore(session *Session, headerPresent bool, log LogFunc) bool {
	state := selfHealOf(session)
	if !headerPresent || state == nil || state.Action != string(SelfHealDegradeToProxy) {
		return false
	}
	clearSelfHeal(session)
	counters := selfHealCountersOf(session)
	counters.zombieStreak = 0
	counters.idleStreak = 0
	logf(log, "info", fmt.Sprintf("[%s] [self-heal] plugin lane is back (plugin header) — session restored to plugin mode", session.ID))
	return true
}

func clearSelfHeal(session *Session) {
	if session.Metadata != nil {
		delete(session.Metadata, "selfHeal")
	}
}

func armSelfHeal(session *Session, detected SelfHealDetected, action SelfHealAction) {
	ensureMetadata(session)["selfHeal"] = map[string]any{
		"detected": string(detected),
		"action":   string(action),
		"since":    SelfHealNowMillis(),
	}
}

// ReductionKeyOf mirrors reductionKeyOf: the "a reduction landed" fingerprint
// shared with the #3461 emergency backoff.
func ReductionKeyOf(session *Session) string {
	nextBlockID := 0
	if session.State != nil {
		nextBlockID = session.State.NextBlockID
	}
	at := int64(0)
	if session.LastCompress != nil {
		at = session.LastCompress.At
	}
	return fmt.Sprintf("%d:%d", nextBlockID, at)
}

// IsBiliToolName mirrors isBiliToolName: a bare ACP name (proxy-injected or
// extension) or the MCP-prefixed form.
func IsBiliToolName(name string) bool {
	if len(name) >= len("mcp__bili__") && name[:len("mcp__bili__")] == "mcp__bili__" {
		return true
	}
	_, ok := ACPToolNames[name]
	return ok
}

const (
	toolWalkMaxDepth     = 8
	mcpBiliNamespaceName = "mcp__bili"
	mcpBiliToolPrefix    = "mcp__bili__"
)

func declaresMcpBiliInList(entries any, depth int) bool {
	if depth > toolWalkMaxDepth {
		return false
	}
	list, ok := entries.([]any)
	if !ok {
		if typed, ok := entries.([]map[string]any); ok {
			for _, rec := range typed {
				name, _ := rec["name"].(string)
				if name != "" && (len(name) >= len(mcpBiliToolPrefix) && name[:len(mcpBiliToolPrefix)] == mcpBiliToolPrefix || name == mcpBiliNamespaceName) {
					return true
				}
			}
		}
		return false
	}
	for _, entry := range list {
		rec, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if name, ok := rec["name"].(string); ok {
			if (len(name) >= len(mcpBiliToolPrefix) && name[:len(mcpBiliToolPrefix)] == mcpBiliToolPrefix) || name == mcpBiliNamespaceName {
				return true
			}
		}
		if fn, ok := rec["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok && len(name) >= len(mcpBiliToolPrefix) && name[:len(mcpBiliToolPrefix)] == mcpBiliToolPrefix {
				return true
			}
		}
		if declaresMcpBiliInList(rec["functionDeclarations"], depth+1) {
			return true
		}
		if declaresMcpBiliInList(rec["tools"], depth+1) {
			return true
		}
	}
	return false
}

// DeclaresMcpBiliToolsOnWire mirrors declaresMcpBiliToolsOnWire (#3522): strict
// MCP-lane evidence — flat mcp__bili__* names or a Codex-style namespace entry
// named exactly `mcp__bili`. Bare ACP names never authorize the MCP lane.
func DeclaresMcpBiliToolsOnWire(parsed any) bool {
	body, ok := parsed.(map[string]any)
	if !ok {
		return false
	}
	return declaresMcpBiliInList(body["tools"], 0)
}

// CountBiliToolUses mirrors countBiliToolUses.
func CountBiliToolUses(messages []CoreMessage) int {
	count := 0
	for index := range messages {
		name := messages[index].ToolName
		if name != nil && IsBiliToolName(*name) {
			count++
		}
	}
	return count
}

// SelfHealRoundInputs mirrors SelfHealRoundInputs.
type SelfHealRoundInputs struct {
	// PluginHeaderPresent is the x-bili-plugin header on this request.
	PluginHeaderPresent bool
	// BiliToolsDeclared is the request's own tools array declaring bili tools.
	BiliToolsDeclared bool
	// NudgeActive is a nudge injected this round (or admitted over-limit
	// pressure held only by the #3461 backoff).
	NudgeActive bool
	// BiliToolUses counts bili tool_use entries in the re-sent history.
	BiliToolUses int
	// DegradeAvailable is wire tool injection availability for the D2 remedy.
	DegradeAvailable bool
}

// EvaluateSelfHealRound mirrors evaluateSelfHealRound: evaluate one prepared
// round. Mutates only the counters and (on transitions)
// session.metadata.selfHeal.
func EvaluateSelfHealRound(session *Session, inputs SelfHealRoundInputs, log LogFunc) {
	counters := selfHealCountersOf(session)
	key := ReductionKeyOf(session)
	reduction := counters.lastReductionKey != nil && key != *counters.lastReductionKey
	counters.lastReductionKey = &key

	now := SelfHealNowMillis()
	active := selfHealOf(session)
	// #3004: time cap BEFORE evidence recovery — the nudge channel gets a fresh
	// chance even when no compression evidence ever arrives.
	if active != nil && active.Action == string(SelfHealSuppressNudge) && now-active.Since >= SelfHealSuppressCapMs {
		clearSelfHeal(session)
		counters.zombieStreak = 0
		counters.idleStreak = 0
		logf(log, "info", fmt.Sprintf("[%s] [self-heal] nudge suppression expired after %d min without compression evidence — re-enabling the nudge channel (re-arms after %d more idle rounds if still ignored) (#3004)",
			session.ID, jsRoundInt64(now-active.Since, 60_000), SelfHealWindow))
	}
	// Recovery: evidence first, detection second.
	if active != nil && selfHealOf(session) != nil {
		if active.Action == string(SelfHealDegradeToProxy) && inputs.PluginHeaderPresent {
			// biliToolsDeclared is deliberately NOT a recovery signal: after
			// degrading, our own wire injection puts the ACP tools on every
			// request, so "tools on the wire" would oscillate.
			clearSelfHeal(session)
			counters.zombieStreak = 0
			counters.idleStreak = 0
			logf(log, "info", fmt.Sprintf("[%s] [self-heal] plugin lane is back (live marker on request) — session restored to plugin mode", session.ID))
		} else if active.Action == string(SelfHealSuppressNudge) && (reduction || inputs.BiliToolUses > 0) {
			clearSelfHeal(session)
			counters.zombieStreak = 0
			counters.idleStreak = 0
			logf(log, "info", fmt.Sprintf("[%s] [self-heal] compression resumed — nudge suppression lifted", session.ID))
		}
	}

	pluginBound := session.Metadata != nil && isStringValue(session.Metadata["pluginAgent"])
	if inputs.NudgeActive {
		zombieSignal := pluginBound && !inputs.PluginHeaderPresent && !inputs.BiliToolsDeclared
		if reduction || inputs.BiliToolUses > 0 {
			counters.zombieStreak = 0
			counters.idleStreak = 0
		} else {
			counters.idleStreak++
			if zombieSignal {
				counters.zombieStreak++
			} else {
				counters.zombieStreak = 0
			}
		}
	}

	if selfHealOf(session) != nil {
		return
	}
	if pluginBound && counters.zombieStreak >= SelfHealWindow {
		if inputs.DegradeAvailable {
			armSelfHeal(session, SelfHealDetectedPluginLaneGone, SelfHealDegradeToProxy)
			logf(log, "warn", fmt.Sprintf("[%s] [self-heal] plugin lane gone for %d nudged rounds (no x-bili-plugin header, no bili tools declared) — session degraded to proxy mode: ACP tools re-injected wire-side, nudge kept",
				session.ID, counters.zombieStreak))
		} else {
			armSelfHeal(session, SelfHealDetectedPluginLaneGone, SelfHealSuppressNudge)
			logf(log, "warn", fmt.Sprintf("[%s] [self-heal] plugin lane gone for %d nudged rounds — wire injection unavailable (compress.injectTool=false), nudge suppressed for this session",
				session.ID, counters.zombieStreak))
		}
		counters.zombieStreak = 0
		counters.idleStreak = 0
		return
	}
	if counters.idleStreak >= SelfHealWindow {
		armSelfHeal(session, SelfHealDetectedNudgeIdle, SelfHealSuppressNudge)
		logf(log, "warn", fmt.Sprintf("[%s] [self-heal] nudge idle for %d rounds (injected but nothing ever compressed) — nudge suppressed for this session until compression resumes",
			session.ID, counters.idleStreak))
		counters.idleStreak = 0
		counters.zombieStreak = 0
	}
}

func isStringValue(value any) bool {
	_, ok := value.(string)
	return ok
}

func jsRoundInt64(value int64, divisor int64) int64 {
	if divisor == 0 {
		return value
	}
	// Math.round(value / divisor) for non-negative values.
	return (value + divisor/2) / divisor
}

// DeclaredToolEntries mirrors declaredToolEntries (#5527): every wire location
// where a host may declare tools — the top-level `tools` array and, on the
// Responses wire, the nested tools of `input[].type === "additional_tools"`.
func DeclaredToolEntries(parsed any, protocol string) []map[string]any {
	body, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	out := []map[string]any{}
	pushList := func(tools any) {
		list, ok := tools.([]any)
		if !ok {
			return
		}
		for _, entry := range list {
			if rec, ok := entry.(map[string]any); ok {
				out = append(out, rec)
			}
		}
	}
	pushList(body["tools"])
	if protocol == "responses" {
		if input, ok := body["input"].([]any); ok {
			for _, item := range input {
				rec, ok := item.(map[string]any)
				if ok && rec["type"] == "additional_tools" {
					pushList(rec["tools"])
				}
			}
		}
	}
	return out
}

// BiliToolsDeclaredOnWire mirrors biliToolsDeclaredOnWire (#3417): live-lane
// evidence on the request's own tool declarations. With `named`, reachability
// is judged for that specific tool name.
func BiliToolsDeclaredOnWire(parsed any, protocol string, named *string) bool {
	wanted := func(name string) bool {
		if named == nil {
			return IsBiliToolName(name)
		}
		return name == *named
	}
	for _, rec := range DeclaredToolEntries(parsed, protocol) {
		if flat, ok := rec["name"].(string); ok && wanted(flat) {
			return true
		}
		if fn, ok := rec["function"].(map[string]any); ok {
			if inner, ok := fn["name"].(string); ok && wanted(inner) {
				return true
			}
		}
		if decls, ok := rec["functionDeclarations"].([]any); ok {
			for _, declaration := range decls {
				if entry, ok := declaration.(map[string]any); ok {
					if name, ok := entry["name"].(string); ok && wanted(name) {
						return true
					}
				}
			}
		}
	}
	return false
}
