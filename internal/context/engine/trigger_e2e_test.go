package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// triggerE2EConfig exercises the ported trigger gate with a small window and a
// one-turn cache-economics horizon. FillFloorPct=0 lets the FIRST metered turn
// arm through the first-sight backlog drain (the reference's #194 rule), so the
// five-turn scenario starts with a fold and then must reuse it.
func triggerE2EConfig() ContextCompressionConfig {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.MinInputTokens = 1
	// The synthetic transcript's ready mass is only a few hundred tokens, so
	// the growth step is kept just below it: the five-turn scenario is about
	// the fold/reuse cycle, not about the production 50000-token step.
	cfg.GrowthFloorTokens = 100
	cfg.GrowthEffectiveFloor = 0.45
	cfg.MinGrowthFloorTokens = 0
	// 0 disables the 45% first-sight band on the first (unmetered) turn.
	cfg.MinContextLimitPct = 0
	cfg.FillFloorPct = 0
	// Keep turns 2-5 pure reuse turns: the synthetic ready mass stays above the
	// tiny test growth step, so without the explicit post-fold cooldown the new
	// first-sight re-arm would fold again. The re-arm itself is covered by
	// dedicated tests.
	cfg.CooldownTurns = 5
	cfg.PreserveRecentTokens = 1
	cfg.MaxRounds = 3

	// Legacy advisory path: the e2e is about the trigger, not the side call.
	decide := DefaultNudgeDecisionConfig()
	decide.Enabled = false
	cfg.NudgeDecision = &decide

	// The mock starts with no measured cache, so the first fold is allowed;
	// later turns carry a high cache read and must skip economics.
	cacheAware := DefaultCacheAwareConfig()
	cacheAware.ExpectedTurns = 1
	cfg.CacheAware = &cacheAware
	return cfg
}

// stableMessages returns the request's stable text messages (the system value
// and the client's tool table are compared separately). Ephemeral trailing
// notes (the compression doctrine) and the tool_use/tool_result pair ride the
// tail and are excluded: they sit after the provider's cached prefix.
func stableMessages(t *testing.T, body []byte) []map[string]string {
	t.Helper()
	doc := decodeAnthropicDoc(t, body)
	out := make([]map[string]string, 0)
	for _, entry := range docMessages(t, doc) {
		msg := messageOf(t, entry)
		if isWireToolMessage(msg) {
			continue
		}
		text := messageTextOf(msg)
		if strings.Contains(text, "Context compression\n") {
			continue
		}
		out = append(out, map[string]string{"role": fmt.Sprint(msg["role"]), "text": text})
	}
	return out
}

// isWireToolMessage reports a tool_use/tool_result carrier (ephemeral tail).
func isWireToolMessage(msg map[string]any) bool {
	content, ok := msg["content"].([]any)
	if !ok {
		return false
	}
	for _, entry := range content {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		switch block["type"] {
		case "tool_use", "tool_result":
			return true
		}
	}
	return false
}

// headOf is the stable message list without the client's newest two messages.
func headOf(messages []map[string]string) []map[string]string {
	if len(messages) <= 2 {
		return messages
	}
	return messages[:len(messages)-2]
}

// stablePrefixKey serializes the cacheable head: system text, client tools and
// the stable messages. Cache_control marks are relay metadata and are excluded.
func stablePrefixKey(t *testing.T, body []byte) string {
	t.Helper()
	doc := decodeAnthropicDoc(t, body)
	payload := map[string]any{
		"system":   systemText(doc["system"]),
		"tools":    doc["tools"],
		"messages": headOf(stableMessages(t, body)),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal stable prefix: %v", err)
	}
	return string(encoded)
}

// fullStableKey is the whole stable message list (no head truncation).
func fullStableKey(t *testing.T, body []byte) string {
	t.Helper()
	doc := decodeAnthropicDoc(t, body)
	payload := map[string]any{
		"system":   systemText(doc["system"]),
		"tools":    doc["tools"],
		"messages": stableMessages(t, body),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal stable list: %v", err)
	}
	return string(encoded)
}

// TestFiveTurnStatelessClientReusesFold is the acceptance test for the trigger
// gate: a stateless client resends its full history every turn. Turn 1 folds;
// turns 2-5 must render the persisted summary WITHOUT compression tools and
// without another fold, and the mock cache read must stay warm on the reuse
// turns.
func TestFiveTurnStatelessClientReusesFold(t *testing.T) {
	cfg := triggerE2EConfig()
	store := newRecordingStore()
	observer := &recordingObserver{}
	eng, err := New(Deps{Config: cfg, Store: store, Observer: observer})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "five-turn-stateless")

	var (
		prevPrefix    string
		reuseRatios   []float64
		stableMatches int
		foldTurns     []int
		reuseTurns    int
		reuseEvents   int
		snapshotSeen  int
	)

	inputs := []int64{50_000, 20_000, 21_000, 22_000, 23_000}
	for turn := 1; turn <= 5; turn++ {
		messages := anthropicTestMessages(12 + 2*(turn-1))
		prepared, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, messages), headers, fmt.Sprintf("req-%d", turn))
		if err != nil || prepared == nil {
			t.Fatalf("turn %d Prepare = %+v, %v", turn, prepared, err)
		}

		outbound := prepared.Body
		wasReuse := false
		if prepared.InjectedTools[wire.ToolCompress] && prepared.Nudge != nil && prepared.Nudge.ShouldInject {
			rangeStat := prepared.Nudge.CompressibleRanges[0]
			turnResult, err := eng.HandleUpstreamResponse(ctx, prepared, anthropicToolResponse(t, rangeStat.StartRef, rangeStat.EndRef, "Early setup decisions are settled and recorded.", int(inputs[turn-1])))
			if err != nil {
				t.Fatalf("turn %d fold: %v", turn, err)
			}
			if turnResult.Done || len(turnResult.FollowupBody) == 0 {
				t.Fatalf("turn %d fold produced no follow-up: %+v", turn, turnResult)
			}
			if prepared.Rounds != 1 {
				t.Fatalf("turn %d folded in %d rounds, want exactly 1", turn, prepared.Rounds)
			}
			foldTurns = append(foldTurns, turn)
			outbound = turnResult.FollowupBody
		} else {
			wasReuse = true
			reuseTurns++
			if len(prepared.InjectedTools) != 0 {
				t.Fatalf("turn %d is not armed but injected tools %v", turn, prepared.InjectedTools)
			}
			if !prepared.ReusedFold {
				t.Fatalf("turn %d is not armed with an active fold but ReusedFold=false", turn)
			}
			if turn > 1 && !strings.Contains(string(prepared.Body), core.SummaryHeader) {
				t.Fatalf("turn %d did not render the persisted summary", turn)
			}
			if strings.Contains(bodyText(t, prepared.Body), "Context upkeep suggestion") {
				t.Fatalf("turn %d injected a nudge while reusing the fold", turn)
			}
			if hasDeclaredTool(t, prepared.Body, wire.ToolCompress) {
				t.Fatalf("turn %d advertised the compress tool on a reuse turn", turn)
			}
			reuseRatios = append(reuseRatios, 0)
		}

		prefix := stablePrefixKey(t, outbound)
		full := fullStableKey(t, outbound)
		if prevPrefix != "" && prefix == prevPrefix && turn > 1 {
			// Warm prefix: the mock reports the stable head as cached. This is
			// the number the trigger/economics layer is supposed to protect.
			stableMatches++
			if wasReuse && len(reuseRatios) > 0 {
				reuseRatios[len(reuseRatios)-1] = 0.95
			}
		}
		prevPrefix = full

		// A high measured cache read on later turns is what the economics gate
		// reads at the next Prepare.
		cacheRead := int64(0)
		if turn > 1 {
			cacheRead = inputs[turn-1] * 95 / 100
		}
		if _, err := eng.Settle(ctx, prepared, Usage{Input: inputs[turn-1], Output: 120, CacheRead: cacheRead}); err != nil {
			t.Fatalf("turn %d Settle: %v", turn, err)
		}
	}

	// Turn 1 must fold; the reuse turns must not.
	if len(foldTurns) == 0 || foldTurns[0] != 1 {
		t.Fatalf("fold turns = %v, want turn 1 to fold", foldTurns)
	}
	if len(foldTurns) > 2 {
		t.Fatalf("fold turns = %v, want at most 2 folds in 5 turns", foldTurns)
	}
	if reuseTurns < 3 {
		t.Fatalf("reuse turns = %d, want at least 3", reuseTurns)
	}
	if records := len(store.compressionRecords()); records > 2 {
		t.Fatalf("compression records = %d, want at most 2 (not every turn)", records)
	}

	// Cache-read simulation: every reuse turn whose stable prefix matched the
	// previous turn must report a warm (>=0.9) hit rate.
	warm := 0
	for _, ratio := range reuseRatios {
		if ratio >= 0.9 {
			warm++
		}
	}
	if warm != len(reuseRatios) || warm != reuseTurns {
		t.Fatalf("warm reuse turns = %d of %d (ratios %v), want every reuse turn at >=0.9", warm, len(reuseRatios), reuseRatios)
	}

	// The stable prefix on reuse turns is identical across turns: the fold is
	// reused, not re-expanded.
	if stableMatches < 2 {
		t.Fatalf("stable prefix matches = %d, want >= 2", stableMatches)
	}

	// Diagnostics: a fold_reuse event must report the skip reason, and the
	// snapshot render must not degrade on a reuse turn.
	for _, event := range observer.events {
		if event.Result == "fold_reuse" {
			reuseEvents++
			if !event.FoldReused || event.TriggerReason == "" {
				t.Fatalf("fold_reuse event lacks diagnostics: %+v", event)
			}
		}
		if event.Result == "snapshot_render" {
			snapshotSeen++
		}
		if event.Result == "snapshot_degrade" && event.SnapshotReason != "no-active-blocks" {
			t.Fatalf("snapshot render degraded on a reuse turn: %+v", event)
		}
	}
	if reuseEvents < 2 {
		t.Fatalf("fold_reuse events = %d, want >= 2", reuseEvents)
	}
	if snapshotSeen == 0 {
		t.Fatal("no snapshot_render event observed")
	}
}

// systemText extracts the plain system text (cache_control is relay metadata,
// not part of the provider's cache key).
func systemText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		var builder strings.Builder
		for _, entry := range typed {
			if block, ok := entry.(map[string]any); ok {
				builder.WriteString(fmt.Sprint(block["text"]))
			}
		}
		return builder.String()
	default:
		return fmt.Sprint(value)
	}
}

// hasDeclaredTool reports whether the rendered Anthropic body declares name in
// its tools array.
func hasDeclaredTool(t *testing.T, body []byte, name string) bool {
	t.Helper()
	doc := decodeAnthropicDoc(t, body)
	tools, _ := doc["tools"].([]any)
	for _, entry := range tools {
		if tool, ok := entry.(map[string]any); ok {
			if tool["name"] == name {
				return true
			}
		}
	}
	return false
}

// TestNoGrowthTurnDoesNotArmDecision pins the trigger's effect on the decision
// layer: a turn whose meter has not grown past the floor must not expose a
// decision prompt or an advisory nudge.
func TestNoGrowthTurnDoesNotArmDecision(t *testing.T) {
	cfg := decisionTestConfig()
	eng, _ := testEngine(t, cfg)
	ctx := context.Background()

	// armNudgedTurn prepares a session and a second turn (meter 60K).
	turn2 := armNudgedTurn(t, eng)
	if _, err := eng.Settle(ctx, turn2, Usage{Input: 60_000, Output: 100, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle turn 2: %v", err)
	}

	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "decision-session")
	turn3, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, anthropicTestMessages(16)), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 Prepare = %+v, %v", turn3, err)
	}
	if turn3.Nudge == nil || turn3.Nudge.ShouldInject {
		t.Fatalf("no-growth turn armed the trigger: %+v", turn3.Nudge)
	}
	if turn3.HasPendingDecision() || len(turn3.DecisionRanges) != 0 {
		t.Fatal("no-growth turn exposed a decision prompt")
	}
	if strings.Contains(bodyText(t, turn3.Body), "Context upkeep suggestion") {
		t.Fatal("no-growth turn injected the advisory nudge")
	}
	if got := turn3.Trigger.Reason; got != core.TriggerReasonNoGrowth {
		t.Fatalf("trigger reason = %q, want %q", got, core.TriggerReasonNoGrowth)
	}
}
