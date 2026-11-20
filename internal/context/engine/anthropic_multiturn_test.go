package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// TestAnthropicThreeTurnCompressedPrefixReuse is the multi-turn acceptance
// test for the migrated cache + compression behavior. The client is stateless:
// on every turn it resends the full history it knows about plus new content.
//
//	turn 1: no previous usage → no nudge, tools/marks only
//	turn 2: growth armed by the turn-1 upstream input_tokens; the model
//	        compresses turn-03..turn-06
//	turn 3: the same full-history resend + fresh tail; the engine must render
//	        the persisted compressed prefix (summary anchor), not re-expand the
//	        original span, and keep the stable head/marks byte-aligned
func TestAnthropicThreeTurnCompressedPrefixReuse(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.GrowthEffectiveFloor = 0.5
	cfg.FillFloorPct = 0.45
	// This test exercises the legacy advisory nudge path; the two-phase
	// model-decided flow is covered separately.
	cfg.NudgeDecision.Enabled = false
	eng, store := testEngine(t, cfg)
	ctx := context.Background()

	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "anthropic-three-turn")
	headers.Set("X-Test", "three-turn")

	// ---- Turn 1: stateless full history, no usage yet. ----
	client1 := anthropicTestMessages(12)
	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, client1), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 Prepare = %+v, %v", turn1, err)
	}
	doc1 := decodeAnthropicDoc(t, turn1.Body)
	messages1 := docMessages(t, doc1)
	if turn1.DecisionTokens != 0 || turn1.DecisionTokenSource != core.UsageSourceEstimate {
		t.Fatalf("turn-1 meter = %d/%s, want 0/estimate", turn1.DecisionTokens, turn1.DecisionTokenSource)
	}
	if strings.Contains(string(turn1.Body), "Context upkeep suggestion") {
		t.Fatal("turn 1 injected a nudge without a previous measurement")
	}

	// The first upstream report arms the growth gate and records a cache read
	// small enough that compressing the old span is clearly positive.
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 120, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle turn 1: %v", err)
	}

	// ---- Turn 2: full resend + two new turns; the model folds the old span. ----
	client2 := anthropicTestMessages(14)
	turn2, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, client2), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 Prepare = %+v, %v", turn2, err)
	}
	if turn2.DecisionTokens != 60_000 || turn2.DecisionTokenSource != core.UsageSourceUpstream {
		t.Fatalf("turn-2 meter = %d/%s, want 60000/usage", turn2.DecisionTokens, turn2.DecisionTokenSource)
	}
	if !strings.Contains(string(turn2.Body), "Context upkeep suggestion") {
		t.Fatal("turn 2 did not arm the nudge from the measured input_tokens")
	}
	var startRef, endRef string
	for _, message := range turn2.WorkingMessages {
		switch {
		case strings.Contains(message.Text, "turn-03"):
			startRef = message.Ref
		case strings.Contains(message.Text, "turn-06"):
			endRef = message.Ref
		}
	}
	if startRef == "" || endRef == "" {
		t.Fatalf("refs not found: %q..%q", startRef, endRef)
	}
	toolTurn, err := eng.HandleUpstreamResponse(ctx, turn2, anthropicToolResponse(t, startRef, endRef, "Summary of the early setup decisions.", 60_000))
	if err != nil {
		t.Fatalf("HandleUpstreamResponse: %v", err)
	}
	if toolTurn.Done || len(toolTurn.FollowupBody) == 0 || !turn2.Applied {
		t.Fatalf("compression round = %+v, applied=%v", toolTurn, turn2.Applied)
	}
	if !strings.Contains(string(toolTurn.FollowupBody), core.SummaryHeader) {
		t.Fatalf("follow-up lacks the summary anchor: %s", toolTurn.FollowupBody)
	}
	// The compressed span must already be gone from the follow-up.
	for _, banned := range []string{"turn-03", "turn-04", "turn-05", "turn-06"} {
		if strings.Contains(string(toolTurn.FollowupBody), banned) {
			t.Fatalf("compressed span %q leaked into the follow-up", banned)
		}
	}
	if _, err := eng.Settle(ctx, turn2, Usage{Input: 40_000, Output: 150, CacheRead: 500}); err != nil {
		t.Fatalf("settle turn 2: %v", err)
	}

	// ---- Turn 3: the client again resends the FULL original history + new tail. ----
	client3 := anthropicTestMessages(16)
	turn3, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, client3), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 Prepare = %+v, %v", turn3, err)
	}
	doc3 := decodeAnthropicDoc(t, turn3.Body)
	messages3 := docMessages(t, doc3)

	// The persisted compressed prefix wins over the client's raw resend.
	if !strings.Contains(string(turn3.Body), core.SummaryHeader) {
		t.Fatalf("turn 3 did not reuse the compressed prefix:\n%s", turn3.Body)
	}
	if !strings.Contains(string(turn3.Body), "Summary of the early setup decisions.") {
		t.Fatal("turn 3 lost the summary text")
	}
	for _, banned := range []string{"turn-03", "turn-04", "turn-05", "turn-06"} {
		if strings.Contains(string(turn3.Body), banned) {
			t.Fatalf("turn 3 re-expanded compressed message %q", banned)
		}
	}
	if len(messages3) >= len(client3) {
		t.Fatalf("turn 3 rendered %d messages for a %d-message resend; the compressed prefix did not replace the folded span", len(messages3), len(client3))
	}
	// The fresh tail rides the client's bytes after the persisted prefix.
	if !strings.Contains(string(turn3.Body), "turn-16") {
		t.Fatalf("turn 3 dropped the new tail:\n%s", turn3.Body)
	}

	// Stable head: system bytes and every message before the first folded span
	// are byte-identical to turn 1.
	if !equalJSON(t, doc3["system"], doc1["system"]) {
		t.Fatalf("stable system head drifted:\nturn1=%v\nturn3=%v", doc1["system"], doc3["system"])
	}
	summaryAt := -1
	for i, entry := range messages3 {
		if strings.Contains(messageTextOf(messageOf(t, entry)), core.SummaryHeader) {
			summaryAt = i
			break
		}
	}
	if summaryAt <= 0 {
		t.Fatalf("summary anchor not found in turn 3: %v", messageTexts(messages3))
	}
	if summaryAt > len(messages1)-1 {
		t.Fatalf("summary position %d beyond the turn-1 stable prefix", summaryAt)
	}
	for i := 0; i < summaryAt; i++ {
		if !equalJSON(t, messages3[i], messages1[i]) {
			t.Fatalf("stable prefix differs at message %d:\nturn1=%v\nturn3=%v", i, messages1[i], messages3[i])
		}
	}

	// Cache marks: cumulative, capped, aligned with live stable messages, and
	// never on an ephemeral nudge/doctrine tail.
	marked3 := markedMessageIndexes(messages3)
	if len(marked3) == 0 || len(marked3) > wire.AnthropicMessageMarkCap {
		t.Fatalf("turn-3 marks = %v, want 1..%d", marked3, wire.AnthropicMessageMarkCap)
	}
	for _, idx := range marked3 {
		if idx < 0 || idx >= len(messages3) {
			t.Fatalf("mark index %d out of range", idx)
		}
		text := messageTextOf(messageOf(t, messages3[idx]))
		if strings.Contains(text, "Context compression") || strings.Contains(text, "Context upkeep suggestion") {
			t.Fatalf("ephemeral tail %d carries a mark: %q", idx, text)
		}
	}
	// The round that materializes the fold fills the cumulative breakpoint
	// budget on the POST-fold stable view (the fold round is where the whole
	// prefix was rewritten, so it is the round that must re-seed the cache).
	// The reuse turn keeps exactly those marks: the ledger is full, so the new
	// tail waits for a fold to retire one instead of churning the plan.
	if len(marked3) != wire.AnthropicMessageMarkCap {
		t.Fatalf("turn-3 marks = %v, want the full %d-breakpoint budget", marked3, wire.AnthropicMessageMarkCap)
	}
	for _, want := range []string{"turn-12", "turn-13", "turn-14"} {
		if !markedText(messages3, want) {
			t.Fatalf("message %q is not marked: marks=%v", want, marked3)
		}
	}
	// The ledger persisted for the next turn names exactly the live marked
	// messages; a mark must never point at a folded or ephemeral message.
	state, found, err := store.Load(ctx, turn3.SessionKey)
	if err != nil || !found {
		t.Fatalf("load turn-3 state: found=%v err=%v", found, err)
	}
	live := make(map[string]bool, len(turn3.WorkingMessages))
	for _, message := range turn3.WorkingMessages {
		live[core.MessageKey(message)] = true
	}
	if len(state.CacheMarks) != len(marked3) {
		t.Fatalf("ledger %v does not match body marks %v", state.CacheMarks, marked3)
	}
	for _, key := range state.CacheMarks {
		if !live[key] {
			t.Fatalf("cache ledger names a folded/absent message: %q (body marks=%v)", key, marked3)
		}
	}
}

// markedText reports whether any message whose text contains want carries a
// cache_control breakpoint.
func markedText(messages []any, want string) bool {
	for _, entry := range messages {
		msg := entry.(map[string]any)
		if strings.Contains(messageTextOf(msg), want) && messageHasCacheControl(msg) {
			return true
		}
	}
	return false
}

func messageTexts(messages []any) []string {
	out := make([]string, 0, len(messages))
	for _, entry := range messages {
		out = append(out, messageTextOf(entry.(map[string]any)))
	}
	return out
}
