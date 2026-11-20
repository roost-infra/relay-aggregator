package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// bodyText decodes a rendered request body and joins every message's text.
// Assertions on note wording must run on decoded text: the raw JSON escapes
// newlines and quotes, so the JSON-encoded form never contains the literal
// note string.
func bodyText(t *testing.T, raw []byte) string {
	t.Helper()
	doc := decodeAnthropicDoc(t, raw)
	var builder strings.Builder
	for _, entry := range docMessages(t, doc) {
		builder.WriteString(messageTextOf(messageOf(t, entry)))
		builder.WriteString("\n")
	}
	return builder.String()
}

// findToolEvent returns the first tool event for name.
func findToolEvent(observer *recordingObserver, name string) (Event, bool) {
	for _, event := range observer.events {
		if event.Kind == EventTool && event.Tool == name {
			return event, true
		}
	}
	return Event{}, false
}

// decisionEngineWithObserver builds an engine that records observability
// events so a test can assert the content-free directive diagnostics.
func decisionEngineWithObserver(t *testing.T, cfg ContextCompressionConfig, observer Observer) *Engine {
	t.Helper()
	eng, err := New(Deps{Config: cfg, Store: newRecordingStore(), Observer: observer})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// applyDecisionYes arms the decision flow, applies the model's "yes" for the
// first live range and returns the prepared request plus the finalized span.
func applyDecisionYes(t *testing.T, eng *Engine) (*Prepared, string, string) {
	t.Helper()
	return applyDecisionYesOn(t, eng, armDecisionTurnOn(t, eng))
}

// applyDecisionYesOn applies the "yes" for the first live range of an already
// armed prepared request.
func applyDecisionYesOn(t *testing.T, eng *Engine, prepared *Prepared) (*Prepared, string, string) {
	t.Helper()
	target := prepared.DecisionRanges[0]
	decision := core.Decision{Compress: true, Range: target.StartRef + "-" + target.EndRef, Topic: "old setup"}
	applied, err := eng.ApplyDirective(prepared, decision)
	if err != nil {
		t.Fatalf("ApplyDirective: %v", err)
	}
	if !applied {
		t.Fatal("ApplyDirective did not resolve the live range")
	}
	return prepared, target.StartRef, target.EndRef
}

// TestApplyDirectiveInjectsWrappedDirectiveAtTail is the unit-level contract of
// the ported injection: the main body carries the FULL wrapper chain
// (summary-budget + marker-integrity + silence clause), the standing doctrine,
// the compression tools, and the directive text as the last non-system message.
func TestApplyDirectiveInjectsWrappedDirectiveAtTail(t *testing.T) {
	observer := &recordingObserver{}
	eng := decisionEngineWithObserver(t, decisionTestConfig(), observer)
	prepared, startRef, endRef := applyDecisionYes(t, eng)

	body := bodyText(t, prepared.Body)
	for name, want := range map[string]string{
		"directive marker":   core.DirectiveMarker,
		"finalized span":     "Target span: " + startRef + "\u2013" + endRef,
		"summary budget":     core.SummaryBudgetNote,
		"marker integrity":   core.MarkerIntegrityNote,
		"silence clause":     core.MarkerSilenceClause,
		"standing doctrine":  core.SystemDoctrine,
		"topic in directive": `(topic: "old setup")`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("main body lacks %s: %s", name, body)
		}
	}
	if !strings.Contains(string(prepared.Body), `"compress"`) {
		t.Fatal("main body lost the compression tool surface")
	}
	if strings.Contains(body, core.FirstSightDrainNote) {
		t.Fatal("first-sight drain note injected without the kernel marker")
	}
	if strings.Contains(body, "[bili-compress-decision]") {
		t.Fatal("decision prompt leaked into the main body")
	}
	// The wrapper is assembled exactly once: no duplicated notes.
	for name, note := range map[string]string{
		"marker integrity": core.MarkerIntegrityNote,
		"summary budget":   core.SummaryBudgetNote,
		"silence clause":   core.MarkerSilenceClause,
	} {
		if got := strings.Count(body, note); got != 1 {
			t.Fatalf("%s appears %d times, want 1", name, got)
		}
	}
	// The doctrine precedes the directive (standing rules first, the
	// turn-specific directive last), as in the reference's system + tail split.
	if strings.Index(body, core.SystemDoctrine) > strings.Index(body, core.DirectiveMarker) {
		t.Fatal("directive is placed before the standing doctrine")
	}

	position, err := wire.RenderedTailPosition(prepared.Protocol, prepared.Body, core.DirectiveMarker)
	if err != nil {
		t.Fatalf("RenderedTailPosition: %v", err)
	}
	if !position.EphemeralTail() {
		t.Fatalf("directive is not the ephemeral tail: %+v", position)
	}
	if position.Role != "user" {
		t.Fatalf("directive role = %q, want user", position.Role)
	}
	if want := core.WrapNudgeText(core.DirectiveText(startRef, endRef, "old setup"), prepared.Nudge.Reason); prepared.NudgeDirective != want {
		t.Fatalf("NudgeDirective is not the wrapped text:\n got: %q\nwant: %q", prepared.NudgeDirective, want)
	}
	if prepared.HasPendingDecision() {
		t.Fatal("decision prompt still pending after a successful apply")
	}

	// Content-free diagnostics: marker present, body length, tool names, tail
	// position. This is the log line the real-upstream run is read through.
	event, ok := observer.find("directive_injected")
	if !ok {
		t.Fatalf("no directive observability event: %+v", observer.events)
	}
	if !event.DirectivePresent {
		t.Fatal("directive event does not report the marker as present")
	}
	if event.BodyBytes != int64(len(prepared.Body)) {
		t.Fatalf("event body bytes = %d, want %d", event.BodyBytes, len(prepared.Body))
	}
	if !strings.Contains(event.InjectedToolNames, wire.ToolCompress) {
		t.Fatalf("event tool names = %q, want the compress tool", event.InjectedToolNames)
	}
	if event.DirectiveTailTotal != position.Total || event.DirectiveTailIndex != position.Index {
		t.Fatalf("event tail = %d/%d, want %d/%d", event.DirectiveTailIndex, event.DirectiveTailTotal, position.Index, position.Total)
	}
	t.Logf("directive diagnostics: marker=%v tail=%d/%d body_bytes=%d tools=%s",
		event.DirectivePresent, event.DirectiveTailIndex, event.DirectiveTailTotal, event.BodyBytes, event.InjectedToolNames)
}

// TestApplyDirectiveRefusesMisplacedDirective forces the post-render probe to
// report a body the renderer would never produce. The "yes" must then fail
// open (error, body untouched) instead of forwarding a request that carries the
// compression tools but no usable directive.
func TestApplyDirectiveRefusesMisplacedDirective(t *testing.T) {
	cases := []struct {
		name     string
		position wire.TailPosition
		reason   string
	}{
		{"missing", wire.TailPosition{Index: -1}, "marker_missing"},
		{"buried", wire.TailPosition{Found: true, Index: 1, Total: 3, After: 1}, "not_last_non_system"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observer := &recordingObserver{}
			eng := decisionEngineWithObserver(t, decisionTestConfig(), observer)
			prepared := armDecisionTurnOn(t, eng)
			original := string(prepared.Body)

			previous := renderedTailPosition
			renderedTailPosition = func(core.Protocol, []byte, string) (wire.TailPosition, error) {
				return tc.position, nil
			}
			t.Cleanup(func() { renderedTailPosition = previous })

			target := prepared.DecisionRanges[0]
			applied, err := eng.ApplyDirective(prepared, core.Decision{Compress: true, Range: target.StartRef + "-" + target.EndRef})
			if err == nil {
				t.Fatal("ApplyDirective accepted a misplaced directive")
			}
			if applied {
				t.Fatal("ApplyDirective reported success for a misplaced directive")
			}
			if string(prepared.Body) != original {
				t.Fatal("a refused directive still replaced the main body")
			}
			if prepared.NudgeDirective != "" {
				t.Fatal("a refused directive was recorded as injected")
			}
			event, ok := observer.find("directive_misplaced")
			if !ok {
				t.Fatalf("no misplaced event: %+v", observer.events)
			}
			if event.Error != tc.reason {
				t.Fatalf("event error = %q, want %q", event.Error, tc.reason)
			}
			if event.DirectivePresent != tc.position.Found {
				t.Fatalf("event present = %v, want %v", event.DirectivePresent, tc.position.Found)
			}
		})
	}
}

// anthropicToolUseResponse builds a non-streaming Anthropic response carrying
// one compress call over startRef..endRef.
func anthropicToolUseResponse(startRef, endRef string) []byte {
	payload := map[string]any{
		"id":   "msg_tool",
		"type": "message",
		"role": "assistant",
		"content": []any{map[string]any{
			"type": "tool_use",
			"id":   "toolu_1",
			"name": wire.ToolCompress,
			"input": map[string]any{
				"ranges": []any{map[string]any{
					"startRef": startRef,
					"endRef":   endRef,
					"summary":  "Early setup summary with the decisions and paths that still matter.",
					"topic":    "setup",
				}},
			},
		}},
		"usage": map[string]any{"input_tokens": 500, "output_tokens": 20},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

// TestDirectiveThenCompressThenCompressedPrefix is the engine-level mock of the
// real flow the FYT run is meant to show: a "yes" decision produces a main body
// whose directive is executable, the model's compress call folds the span, and
// the next turn renders the compressed prefix instead of the folded messages.
func TestDirectiveThenCompressThenCompressedPrefix(t *testing.T) {
	observer := &recordingObserver{}
	eng := decisionEngineWithObserver(t, decisionTestConfig(), observer)
	prepared, startRef, endRef := applyDecisionYes(t, eng)

	// The model answers the directive with the compress tool call.
	turn, err := eng.HandleUpstreamResponse(context.Background(), prepared, anthropicToolUseResponse(startRef, endRef))
	if err != nil {
		t.Fatalf("HandleUpstreamResponse: %v", err)
	}
	if turn.Done || len(turn.FollowupBody) == 0 {
		t.Fatalf("turn = %+v, want a follow-up round from the compress call", turn)
	}
	if prepared.Rounds != 1 || !prepared.Applied {
		t.Fatalf("rounds = %d applied = %v, want one applied fold", prepared.Rounds, prepared.Applied)
	}
	if !strings.Contains(bodyText(t, turn.FollowupBody), core.SummaryHeader) {
		t.Fatalf("follow-up lacks the folded summary: %s", turn.FollowupBody)
	}
	if !strings.Contains(string(turn.FollowupBody), `"tool_result"`) {
		t.Fatalf("follow-up lacks the compress tool result: %s", turn.FollowupBody)
	}
	if _, err := eng.Settle(context.Background(), prepared, Usage{Input: 40_000, Output: 60}); err != nil {
		t.Fatalf("Settle: %v", err)
	}

	// The next turn from the same session renders the compressed prefix: the
	// summary is present and the folded raw messages are gone.
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "decision-session")
	turn3, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, anthropicTestMessages(16)), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 Prepare = %+v, %v", turn3, err)
	}
	body3 := bodyText(t, turn3.Body)
	if !strings.Contains(body3, core.SummaryHeader) {
		t.Fatalf("next turn does not carry the compressed prefix: %s", turn3.Body)
	}
	for _, folded := range []string{"turn-03", "turn-04"} {
		if strings.Contains(body3, folded) {
			t.Fatalf("next turn still carries folded message %q: %s", folded, body3)
		}
	}
	if !strings.Contains(body3, "turn-16") {
		t.Fatalf("next turn lost the live tail: %s", body3)
	}

	// One more content-free diagnostic assertion: the fold is observable as a
	// tool event naming the compress tool.
	if event, ok := findToolEvent(observer, wire.ToolCompress); !ok {
		t.Fatalf("no compress tool event: %d events", len(observer.events))
	} else if event.Rounds != 1 {
		t.Fatalf("compress event rounds = %d, want 1", event.Rounds)
	}
}

// TestApplyAdvisoryCarriesWrapperChain pins the fallback arm: the legacy
// advisory nudge is wrapped exactly like the directive, as in the reference.
func TestApplyAdvisoryCarriesWrapperChain(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	if err := eng.ApplyAdvisory(prepared); err != nil {
		t.Fatalf("ApplyAdvisory: %v", err)
	}
	body := bodyText(t, prepared.Body)
	for name, want := range map[string]string{
		"advisory text":    "Context upkeep suggestion",
		"summary budget":   core.SummaryBudgetNote,
		"marker integrity": core.MarkerIntegrityNote,
		"silence clause":   core.MarkerSilenceClause,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("advisory body lacks %s: %s", name, body)
		}
	}
	if strings.Contains(body, core.DirectiveMarker) {
		t.Fatal("advisory fallback injected the directive marker")
	}
}

// TestDirectiveReRenderKeepsStandingNotes guards the regression that made the
// FYT main request unable to compress: the post-decision re-render must carry
// the same standing notes as the Prepare render, doctrine included, or the
// model receives compression tools and a directive with none of their rules.
func TestDirectiveReRenderKeepsStandingNotes(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	before := bodyText(t, prepared.Body)
	if !strings.Contains(before, core.SystemDoctrine) {
		t.Fatal("Prepare body lacks the standing doctrine")
	}
	prepared, _, _ = applyDecisionYesOn(t, eng, prepared)
	after := bodyText(t, prepared.Body)
	if strings.Count(after, core.SystemDoctrine) != 1 {
		t.Fatalf("re-rendered body carries the doctrine %d times, want 1", strings.Count(after, core.SystemDoctrine))
	}
	if !strings.Contains(after, core.DirectiveMarker) {
		t.Fatal("re-rendered body lost the directive")
	}
}

// TestNoDoctrineInNoCompressionBody pins the other side of the re-render: the
// fail-open body carries no compression doctrine (and no tools) because
// compression is off for that turn.
func TestNoDoctrineInNoCompressionBody(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	eng.DisableCompression(prepared)
	if strings.Contains(bodyText(t, prepared.Body), core.SystemDoctrine) {
		t.Fatalf("no-compression body carries the doctrine: %s", prepared.Body)
	}
	if strings.Contains(string(prepared.Body), `"compress"`) {
		t.Fatalf("no-compression body advertises the compress tool: %s", prepared.Body)
	}
}

// TestAdvisoryReRenderMatchesPrepareBody pins the re-render invariant the
// doctrine drop violated: rendering the SAME prepared request again with the
// same ephemeral tail must reproduce the Prepare body byte for byte. If the
// re-render loses a standing note (the doctrine), the two bodies diverge here
// long before a real upstream ever sees the request.
func TestAdvisoryReRenderMatchesPrepareBody(t *testing.T) {
	cfg := decisionTestConfig()
	decide := DefaultNudgeDecisionConfig()
	decide.Enabled = false
	cfg.NudgeDecision = &decide
	eng, _ := testEngine(t, cfg)
	prepared := armNudgedTurn(t, eng)

	advisory := core.NudgeText(*prepared.Nudge)
	if !strings.Contains(advisory, "Context upkeep suggestion") {
		t.Fatalf("legacy advisory flow did not inject the advisory: %s", prepared.Body)
	}
	if !strings.Contains(string(prepared.Body), `"compress"`) {
		t.Fatal("advisory body lost the compression tools")
	}

	body := string(prepared.Body)
	if err := eng.ApplyAdvisory(prepared); err != nil {
		t.Fatalf("ApplyAdvisory: %v", err)
	}
	if string(prepared.Body) != body {
		t.Fatalf("ApplyAdvisory re-render diverged from the Prepare body:\nPrepare: %s\nReapply: %s", body, prepared.Body)
	}
}
