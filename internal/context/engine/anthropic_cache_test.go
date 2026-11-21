package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

const anthropicSystemHead = "You are a careful coding agent.\n\nAGENTS.md:\n- preserve exact paths\n- never skip tests\n- keep replies short"

type recordingObserver struct {
	events []Event
}

func (o *recordingObserver) ObserveContextCompression(event Event) {
	o.events = append(o.events, event)
}

func (o *recordingObserver) find(result string) (Event, bool) {
	for _, event := range o.events {
		if event.Result == result {
			return event, true
		}
	}
	return Event{}, false
}

func anthropicTestMessages(n int) []any {
	out := make([]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out = append(out, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("turn-%02d %s", i+1, strings.Repeat("detail ", 20)),
		})
	}
	return out
}

func anthropicTestBody(t *testing.T, system any, messages []any) []byte {
	t.Helper()
	payload := map[string]any{
		"model": "claude-test",
		// Large enough for the default 2000-token summary budget plus the
		// compress tool-call framing (FoldOutputOverheadTokens).
		"max_tokens": 4096,
		"messages":   messages,
	}
	if system != nil {
		payload["system"] = system
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal anthropic body: %v", err)
	}
	return raw
}

func prepareAnthropic(t *testing.T, eng *Engine, body []byte, headers http.Header, requestID string) (*Prepared, error) {
	t.Helper()
	if headers == nil {
		headers = http.Header{}
	}
	return eng.Prepare(context.Background(), PrepareInput{
		Protocol:   core.ProtocolAnthropic,
		APIKeyHash: session.HashAPIKey("sk-test"),
		OrgID:      "org-1",
		RequestID:  requestID,
		Body:       body,
		Headers:    headers,
	})
}

func decodeAnthropicDoc(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode body: %v\n%s", err, raw)
	}
	return doc
}

func docMessages(t *testing.T, doc map[string]any) []any {
	t.Helper()
	messages, ok := doc["messages"].([]any)
	if !ok {
		t.Fatalf("messages = %#v", doc["messages"])
	}
	return messages
}

func messageOf(t *testing.T, entry any) map[string]any {
	t.Helper()
	msg, ok := entry.(map[string]any)
	if !ok {
		t.Fatalf("message = %#v", entry)
	}
	return msg
}

func messageTextOf(msg map[string]any) string {
	switch content := msg["content"].(type) {
	case string:
		return content
	case []any:
		parts := make([]string, 0, len(content))
		for _, entry := range content {
			block, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := block["text"].(string); ok {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func messageHasCacheControl(msg map[string]any) bool {
	if msg["cache_control"] != nil {
		return true
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return false
	}
	for _, entry := range content {
		if block, ok := entry.(map[string]any); ok && block["cache_control"] != nil {
			return true
		}
	}
	return false
}

func markedMessageIndexes(messages []any) []int {
	var out []int
	for i, entry := range messages {
		if msg, ok := entry.(map[string]any); ok && messageHasCacheControl(msg) {
			out = append(out, i)
		}
	}
	return out
}

func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	left, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal left: %v", err)
	}
	right, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal right: %v", err)
	}
	return string(left) == string(right)
}

func anthropicToolResponse(t *testing.T, startRef, endRef, summary string, inputTokens int) []byte {
	t.Helper()
	payload := map[string]any{
		"id":    "msg_tool",
		"type":  "message",
		"role":  "assistant",
		"model": "claude-test",
		"content": []any{map[string]any{
			"type": "tool_use",
			"id":   "toolu_1",
			"name": "compress",
			"input": map[string]any{
				"ranges": []any{map[string]any{
					"startRef": startRef,
					"endRef":   endRef,
					"summary":  summary,
					"topic":    "setup",
				}},
			},
		}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": inputTokens, "output_tokens": 64},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal tool response: %v", err)
	}
	return raw
}

// TestAnthropicTwoTurnCachePreservingCompression is the acceptance test for the
// migration:
//
//   - the client's system bytes are forwarded unchanged across turns (no
//     doctrine appended to system),
//   - the stable prefix up to the newly appended tail is byte-identical,
//   - the turn-2 nudge decision uses the turn-1 upstream input_tokens,
//   - compression applies on turn 2 once growth warrants it,
//   - ephemeral tails (doctrine note / nudge) never carry a cache_control.
func TestAnthropicTwoTurnCachePreservingCompression(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.GrowthEffectiveFloor = 0.5
	cfg.FillFloorPct = 0.45
	// This test pins the legacy advisory nudge placement; the two-phase
	// model-decided flow is covered separately.
	cfg.NudgeDecision.Enabled = false
	eng, store := testEngine(t, cfg)

	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "anthropic-cache-session")
	ctx := context.Background()

	// ---- Turn 1: no usage yet, so no nudge and no compression pressure. ----
	clientMessages := anthropicTestMessages(12)
	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, clientMessages), headers, "req-1")
	if err != nil {
		t.Fatalf("turn 1 Prepare: %v", err)
	}
	if turn1 == nil {
		t.Fatal("turn 1 not prepared")
	}
	doc1 := decodeAnthropicDoc(t, turn1.Body)
	if got := wire.SystemTextValue(doc1["system"]); got != anthropicSystemHead {
		t.Fatalf("client system text mutated: %q", got)
	}
	if strings.Contains(wire.SystemTextValue(doc1["system"]), "Context compression") {
		t.Fatal("doctrine was appended to the client system prompt")
	}
	systemBlocks, ok := doc1["system"].([]any)
	if !ok || len(systemBlocks) != 1 {
		t.Fatalf("system = %#v, want one stamped block", doc1["system"])
	}
	if block, _ := systemBlocks[0].(map[string]any); block["cache_control"] == nil {
		t.Fatalf("system head has no cache_control breakpoint: %#v", systemBlocks[0])
	}

	messages1 := docMessages(t, doc1)
	// Doctrine rides as a trailing user note, after every stable message.
	tail1 := messageOf(t, messages1[len(messages1)-1])
	if tail1["role"] != "user" || !strings.Contains(messageTextOf(tail1), "Context compression") {
		t.Fatalf("doctrine note missing from turn-1 tail: %#v", tail1)
	}
	if messageHasCacheControl(tail1) {
		t.Fatal("ephemeral doctrine tail carries cache_control")
	}
	if strings.Contains(string(turn1.Body), "Context upkeep suggestion") {
		t.Fatal("nudge injected on the first turn (no usage measurement yet)")
	}
	if turn1.DecisionTokens != 0 || turn1.DecisionTokenSource != core.UsageSourceEstimate {
		t.Fatalf("turn-1 meter = %d/%s, want 0/estimate", turn1.DecisionTokens, turn1.DecisionTokenSource)
	}
	// Exactly one message breakpoint, on the last STABLE message.
	marked1 := markedMessageIndexes(messages1)
	if !reflect.DeepEqual(marked1, []int{len(messages1) - 2}) {
		t.Fatalf("turn-1 marks = %v, want only %d (before the doctrine tail)", marked1, len(messages1)-2)
	}

	// ---- Settlement records the upstream's own input_tokens. ----
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 120, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle turn 1: %v", err)
	}
	state, found, err := store.Load(ctx, turn1.SessionKey)
	if err != nil || !found {
		t.Fatalf("load state: found=%v err=%v", found, err)
	}
	if state.Usage == nil || state.Usage.InputTokens != 60_000 || state.Usage.InputSource != core.UsageSourceUpstream {
		t.Fatalf("persisted usage meter = %#v", state.Usage)
	}

	// ---- Turn 2: the client resends its history plus two new turns. ----
	clientMessages2 := append(append([]any{}, clientMessages...), anthropicTestMessages(14)[12:]...)
	turn2, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, clientMessages2), headers, "req-2")
	if err != nil {
		t.Fatalf("turn 2 Prepare: %v", err)
	}
	if turn2.DecisionTokens != 60_000 || turn2.DecisionTokenSource != core.UsageSourceUpstream {
		t.Fatalf("turn-2 meter = %d/%s, want 60000/usage", turn2.DecisionTokens, turn2.DecisionTokenSource)
	}
	doc2 := decodeAnthropicDoc(t, turn2.Body)
	if !equalJSON(t, doc2["system"], doc1["system"]) {
		t.Fatalf("stable system head drifted between turns:\nturn1=%v\nturn2=%v", doc1["system"], doc2["system"])
	}
	messages2 := docMessages(t, doc2)

	// Stable prefix: every message from turn 1 (minus its ephemeral doctrine
	// tail) is byte-identical in turn 2, including the retained breakpoint.
	stable1 := len(messages1) - 1
	if len(messages2) <= stable1 {
		t.Fatalf("turn-2 messages = %d, want more than the turn-1 stable prefix %d", len(messages2), stable1)
	}
	for i := 0; i < stable1; i++ {
		if !equalJSON(t, messages2[i], messages1[i]) {
			t.Fatalf("stable prefix differs at message %d:\nturn1=%v\nturn2=%v", i, messages1[i], messages2[i])
		}
	}
	// The mark from turn 1 survived, and a new mark rode the new last stable
	// message (cap 3, so at most three).
	marked2 := markedMessageIndexes(messages2)
	if len(marked2) != 2 {
		t.Fatalf("turn-2 marks = %v, want the cumulative pair", marked2)
	}
	if !containsInt(marked2, stable1-1) {
		t.Fatalf("turn-1 breakpoint lost: %v", marked2)
	}

	// The nudge is now armed from the previous turn's real input_tokens and
	// rides as the final ephemeral tail, without a breakpoint.
	tail2 := messageOf(t, messages2[len(messages2)-1])
	if !strings.Contains(messageTextOf(tail2), "Context upkeep suggestion") {
		t.Fatalf("turn-2 nudge missing: %#v", tail2)
	}
	if messageHasCacheControl(tail2) {
		t.Fatal("nudge tail carries cache_control")
	}
	// Doctrine sits directly before the nudge and is likewise unmarked.
	doctrine2 := messageOf(t, messages2[len(messages2)-2])
	if !strings.Contains(messageTextOf(doctrine2), "Context compression") || messageHasCacheControl(doctrine2) {
		t.Fatalf("doctrine tail = %#v", doctrine2)
	}

	// ---- Turn 2 compression round: the model answers by calling compress. ----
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
	if toolTurn.Done || len(toolTurn.FollowupBody) == 0 {
		t.Fatalf("tool turn = %+v, want a follow-up request", toolTurn)
	}
	if !turn2.Applied || turn2.Rounds != 1 {
		t.Fatalf("compression not applied: applied=%v rounds=%d", turn2.Applied, turn2.Rounds)
	}
	followupDoc := decodeAnthropicDoc(t, toolTurn.FollowupBody)
	if !strings.Contains(string(toolTurn.FollowupBody), core.SummaryHeader) {
		t.Fatalf("follow-up lacks the compressed section: %s", toolTurn.FollowupBody)
	}
	if strings.Contains(string(toolTurn.FollowupBody), "turn-03") {
		t.Fatalf("compressed span leaked into the follow-up: %s", toolTurn.FollowupBody)
	}
	if !equalJSON(t, followupDoc["system"], doc1["system"]) {
		t.Fatalf("round-2 system drifted:\nturn1=%v\nround2=%v", doc1["system"], followupDoc["system"])
	}
	if got := strings.Count(string(toolTurn.FollowupBody), "Context compression"); got != 1 {
		t.Fatalf("doctrine occurrences in follow-up = %d, want 1", got)
	}
	followupMessages := docMessages(t, followupDoc)
	for i, entry := range followupMessages {
		msg := messageOf(t, entry)
		if i >= len(followupMessages)-1 && messageHasCacheControl(msg) {
			t.Fatalf("trailing ephemeral message %d carries cache_control: %#v", i, msg)
		}
	}
}

// TestAnthropicSystemDriftRidesAsTrailingNote covers #1085's change path: a
// localized client system edit keeps the anchored head and appends one trailing
// diff note, and the note is re-injected (not duplicated) on the next turn.
func TestAnthropicSystemDriftRidesAsTrailingNote(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 1_000_000
	eng, _ := testEngine(t, cfg)
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "anthropic-drift-session")

	messages := anthropicTestMessages(6)
	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, messages), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 = %v, %v", turn1, err)
	}
	doc1 := decodeAnthropicDoc(t, turn1.Body)
	anchorSystem := doc1["system"]

	changedHead := strings.Replace(anthropicSystemHead, "- never skip tests", "- never skip tests\n- run the race detector", 1)
	turn2, err := prepareAnthropic(t, eng, anthropicTestBody(t, changedHead, messages), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 = %v, %v", turn2, err)
	}
	doc2 := decodeAnthropicDoc(t, turn2.Body)
	if !equalJSON(t, doc2["system"], anchorSystem) {
		t.Fatalf("drift broke the anchored head:\nturn1=%v\nturn2=%v", anchorSystem, doc2["system"])
	}
	if wire.SystemTextValue(doc2["system"]) != anthropicSystemHead {
		t.Fatalf("client's new head leaked into system: %q", wire.SystemTextValue(doc2["system"]))
	}
	if count := strings.Count(string(turn2.Body), anchorUpdateMarker); count != 1 {
		t.Fatalf("system-drift note occurrences = %d, want 1: %s", count, turn2.Body)
	}
	if !strings.Contains(string(turn2.Body), "+- run the race detector") {
		t.Fatalf("drift note lacks the added line: %s", turn2.Body)
	}
	if anchor, ok := turn2.State.AnchorFor(anchorSurfaceAnthropic); !ok || anchor.Anchor != anthropicSystemHead || len(anchor.Notes) != 1 {
		t.Fatalf("persisted anchor = %+v (ok=%v)", anchor, ok)
	}

	// The same changed head on the next turn must not append a second note.
	turn3, err := prepareAnthropic(t, eng, anthropicTestBody(t, changedHead, messages), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 = %v, %v", turn3, err)
	}
	if count := strings.Count(string(turn3.Body), anchorUpdateMarker); count != 1 {
		t.Fatalf("drift note duplicated on repeat: %d\n%s", count, turn3.Body)
	}
}

// TestAnthropicGlobalScopeSystemPassesThrough covers #2648: a global-scope
// system block makes the engine stand down instead of injecting narrower-scope
// compression tools ahead of it.
func TestAnthropicGlobalScopeSystemPassesThrough(t *testing.T) {
	cfg := testConfig()
	observer := &recordingObserver{}
	store := newRecordingStore()
	eng, err := New(Deps{Config: cfg, Store: store, Observer: observer})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	body := anthropicTestBody(t, []any{
		map[string]any{
			"type":          "text",
			"text":          anthropicSystemHead,
			"cache_control": map[string]any{"type": "ephemeral", "scope": "global"},
		},
	}, anthropicTestMessages(8))

	prepared, err := prepareAnthropic(t, eng, body, nil, "req-global")
	if prepared != nil {
		t.Fatalf("prepared = %+v, want passthrough", prepared)
	}
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("err = %v, want ErrNotEligible", err)
	}
	event, ok := observer.find("global_scope_passthrough")
	if !ok || event.Error != "global_scope_system" {
		t.Fatalf("passthrough event = %+v (ok=%v)", event, ok)
	}
	if _, found, loadErr := store.Load(context.Background(), session.Key{OrgID: "org-1", APIKeyHash: session.HashAPIKey("sk-test"), SessionID: "auto"}); loadErr != nil || found {
		// The session key is content-derived; a fresh store must stay empty. The
		// engine must not have anchored or saved anything for a passthrough.
		if found {
			t.Fatalf("passthrough wrote session state")
		}
	}
	if records := store.compressionRecords(); len(records) != 0 {
		t.Fatalf("passthrough persisted %d compression records", len(records))
	}
}

// TestAnthropicClientManagedCacheControlWins verifies that client-supplied
// breakpoints (messages/tools) suppress our own stamps, matching
// billion-context's "client-managed caching wins" rule.
func TestAnthropicClientManagedCacheControlWins(t *testing.T) {
	t.Run("message breakpoint", func(t *testing.T) {
		cfg := testConfig()
		eng, _ := testEngine(t, cfg)
		messages := anthropicTestMessages(6)
		messages[1] = map[string]any{
			"role": "assistant",
			"content": []any{map[string]any{
				"type":          "text",
				"text":          "client-owned cached turn",
				"cache_control": map[string]any{"type": "ephemeral"},
			}},
		}
		prepared, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, messages), nil, "req-client-cache")
		if err != nil || prepared == nil {
			t.Fatalf("Prepare = %v, %v", prepared, err)
		}
		if prepared.StampSystemCacheControl {
			t.Fatal("engine stamped the system head despite a client message breakpoint")
		}
		if len(prepared.CacheMarks) != 0 {
			t.Fatalf("engine added marks to a client-managed session: %v", prepared.CacheMarks)
		}
		doc := decodeAnthropicDoc(t, prepared.Body)
		// Only the client's own breakpoint exists.
		if marked := markedMessageIndexes(docMessages(t, doc)); !reflect.DeepEqual(marked, []int{1}) {
			t.Fatalf("message marks = %v, want only the client's message 1", marked)
		}
		// The client system head is forwarded as-is: no stamp, same shape.
		if got := wire.SystemTextValue(doc["system"]); got != anthropicSystemHead {
			t.Fatalf("system text = %q", got)
		}
		if _, isString := doc["system"].(string); !isString {
			t.Fatalf("system shape changed without a stamp: %#v", doc["system"])
		}
	})

	t.Run("tool breakpoint", func(t *testing.T) {
		cfg := testConfig()
		eng, _ := testEngine(t, cfg)
		payload := map[string]any{
			"model": "claude-test",
			// Large enough for the default 2000-token summary budget plus the
			// compress tool-call framing (FoldOutputOverheadTokens).
			"max_tokens": 4096,
			"system":     anthropicSystemHead,
			"messages":   anthropicTestMessages(6),
			"tools": []any{map[string]any{
				"name":          "client_tool",
				"input_schema":  map[string]any{"type": "object"},
				"cache_control": map[string]any{"type": "ephemeral"},
			}},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := prepareAnthropic(t, eng, raw, nil, "req-client-tools")
		if err != nil || prepared == nil {
			t.Fatalf("Prepare = %v, %v", prepared, err)
		}
		if prepared.StampSystemCacheControl || len(prepared.CacheMarks) != 0 {
			t.Fatalf("engine stamped despite client tools breakpoints (stamp=%v marks=%v)", prepared.StampSystemCacheControl, prepared.CacheMarks)
		}
		doc := decodeAnthropicDoc(t, prepared.Body)
		if marked := markedMessageIndexes(docMessages(t, doc)); len(marked) != 0 {
			t.Fatalf("message marks = %v, want none", marked)
		}
	})
}

func containsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// TestAnthropicTwoTurnClientSystemBreakpointPreserved is the client-managed
// variant of the two-turn cache test: the client's system block already carries
// a cache_control breakpoint, so its bytes (shape, text, cache_control map) must
// survive both turns untouched while our message marks stay additive.
func TestAnthropicTwoTurnClientSystemBreakpointPreserved(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	eng, _ := testEngine(t, cfg)
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "anthropic-client-cache-session")
	ctx := context.Background()

	clientSystem := []any{map[string]any{
		"type":          "text",
		"text":          anthropicSystemHead,
		"cache_control": map[string]any{"type": "ephemeral"},
	}}
	messages := anthropicTestMessages(10)
	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, clientSystem, messages), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 = %v, %v", turn1, err)
	}
	doc1 := decodeAnthropicDoc(t, turn1.Body)
	if !equalJSON(t, doc1["system"], clientSystem) {
		t.Fatalf("client system bytes changed:\nwant=%v\ngot=%v", clientSystem, doc1["system"])
	}
	if strings.Contains(wire.SystemTextValue(doc1["system"]), "Context compression") {
		t.Fatal("doctrine entered the client system")
	}
	messages1 := docMessages(t, doc1)
	marked1 := markedMessageIndexes(messages1)
	if len(marked1) != 1 || marked1[0] != len(messages1)-2 {
		t.Fatalf("turn-1 marks = %v, want only the last stable message", marked1)
	}

	if _, err := eng.Settle(ctx, turn1, Usage{Input: 42_000, Output: 64}); err != nil {
		t.Fatalf("settle: %v", err)
	}

	turn2, err := prepareAnthropic(t, eng, anthropicTestBody(t, clientSystem, append(append([]any{}, messages...), anthropicTestMessages(12)[10:]...)), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 = %v, %v", turn2, err)
	}
	if turn2.DecisionTokens != 42_000 || turn2.DecisionTokenSource != core.UsageSourceUpstream {
		t.Fatalf("turn-2 meter = %d/%s", turn2.DecisionTokens, turn2.DecisionTokenSource)
	}
	doc2 := decodeAnthropicDoc(t, turn2.Body)
	if !equalJSON(t, doc2["system"], clientSystem) {
		t.Fatalf("client system bytes drifted:\nwant=%v\ngot=%v", clientSystem, doc2["system"])
	}
	messages2 := docMessages(t, doc2)
	stable1 := len(messages1) - 1
	for i := 0; i < stable1; i++ {
		if !equalJSON(t, messages2[i], messages1[i]) {
			t.Fatalf("stable prefix differs at message %d", i)
		}
	}
	if marked := markedMessageIndexes(messages2); len(marked) != 2 || !containsInt(marked, stable1-1) {
		t.Fatalf("turn-2 marks = %v, want the cumulative pair", marked)
	}
}
