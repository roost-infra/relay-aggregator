package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// armDecisionTurn prepares a second turn whose growth gate arms the nudge.
func armDecisionTurn(t *testing.T, cfg ContextCompressionConfig) (*Engine, *Prepared) {
	t.Helper()
	eng, _ := testEngine(t, cfg)
	return eng, armDecisionTurnOn(t, eng)
}

// armDecisionTurnOn is armDecisionTurn against an engine supplied by the
// caller, so a test can observe its events.
func armDecisionTurnOn(t *testing.T, eng *Engine) *Prepared {
	t.Helper()
	turn2 := armNudgedTurn(t, eng)
	if !turn2.HasPendingDecision() {
		t.Fatalf("turn 2 did not arm the decision flow: nudge=%+v", turn2.Nudge)
	}
	if len(turn2.DecisionRanges) == 0 {
		t.Fatal("decision ranges are empty")
	}
	if turn2.DecisionMaxAttempts != 1 || turn2.DecisionMaxTokens != core.DefaultDecisionMaxTokens {
		t.Fatalf("decision policy = attempts %d max_tokens %d", turn2.DecisionMaxAttempts, turn2.DecisionMaxTokens)
	}
	return turn2
}

// armNudgedTurn prepares the two-turn session whose growth gate arms a nudge,
// returning turn 2 without asserting which injection arm it carries (the
// two-phase decision flow or the legacy advisory nudge).
func armNudgedTurn(t *testing.T, eng *Engine) *Prepared {
	t.Helper()
	ctx := context.Background()
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "decision-session")

	turn1, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, anthropicTestMessages(12)), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 Prepare = %+v, %v", turn1, err)
	}
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 120, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle turn 1: %v", err)
	}
	turn2, err := prepareAnthropic(t, eng, anthropicTestBody(t, anthropicSystemHead, anthropicTestMessages(14)), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 Prepare = %+v, %v", turn2, err)
	}
	if turn2.Nudge == nil || !turn2.Nudge.ShouldInject {
		t.Fatalf("turn 2 did not arm a nudge: %+v", turn2.Nudge)
	}
	return turn2
}

func decisionTestConfig() ContextCompressionConfig {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	// The harness transcript is small: keep the growth step below its ready
	// mass so the first-sight rule (mass >= step) can arm the decision flow.
	cfg.GrowthFloorTokens = 100
	cfg.GrowthEffectiveFloor = 0.5
	cfg.FillFloorPct = 0.45
	cfg.MinContextLimitPct = 0.45
	return cfg
}

func TestPrepareDecisionExposesPromptWithoutInjectingIt(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	if strings.Contains(string(prepared.Body), "[bili-compress-decision]") {
		t.Fatal("decision prompt leaked into the main request")
	}
	if strings.Contains(string(prepared.Body), "Context upkeep suggestion") {
		t.Fatal("advisory nudge injected while the decision flow is pending")
	}
	if !strings.Contains(string(prepared.Body), `"compress"`) {
		t.Fatal("main request lost the compression tools")
	}
	if !strings.Contains(prepared.DecisionPrompt, "[bili-compress-decision]") {
		t.Fatal("DecisionPrompt not exposed")
	}

	body, err := eng.DecisionRequestBody(prepared)
	if err != nil {
		t.Fatalf("DecisionRequestBody: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode decision body: %v", err)
	}
	if _, exists := doc["tools"]; exists {
		t.Fatalf("decision body carries tools: %s", body)
	}
	if stream, _ := doc["stream"].(bool); stream {
		t.Fatal("decision body is streaming")
	}
	if maxTokens, _ := doc["max_tokens"].(float64); int(maxTokens) != core.DefaultDecisionMaxTokens {
		t.Fatalf("decision max_tokens = %v, want %d", doc["max_tokens"], core.DefaultDecisionMaxTokens)
	}
	messages, _ := doc["messages"].([]any)
	last, _ := messages[len(messages)-1].(map[string]any)
	if !strings.Contains(messageTextOf(last), "[bili-compress-decision]") {
		t.Fatalf("decision prompt is not the trailing message: %#v", last)
	}
}

func TestApplyDirectiveKeepsToolsAndAddsFinalizedSpan(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	target := prepared.DecisionRanges[0]
	decision := core.Decision{Compress: true, Range: target.StartRef + "-" + target.EndRef, Topic: "old setup"}
	applied, err := eng.ApplyDirective(prepared, decision)
	if err != nil {
		t.Fatalf("ApplyDirective: %v", err)
	}
	if !applied {
		t.Fatal("ApplyDirective did not resolve the live range")
	}
	if !strings.Contains(string(prepared.Body), "[bili-compress-directive]") {
		t.Fatalf("directive missing from main body: %s", prepared.Body)
	}
	if !strings.Contains(string(prepared.Body), "Target span: "+target.StartRef+"\u2013"+target.EndRef) {
		t.Fatalf("finalized span missing: %s", prepared.Body)
	}
	if !strings.Contains(string(prepared.Body), `"compress"`) {
		t.Fatal("directive body lost the compression tools")
	}
	if prepared.HasPendingDecision() {
		t.Fatal("decision prompt still pending after apply")
	}
}

func TestApplyDirectiveNoLiveRangeDoesNotInventTarget(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	prepared.DecisionRanges = nil
	applied, err := eng.ApplyDirective(prepared, core.Decision{Compress: true})
	if err != nil {
		t.Fatalf("ApplyDirective: %v", err)
	}
	if applied {
		t.Fatal("ApplyDirective invented a target with no live range")
	}
}

func TestDisableCompressionRestoresOriginalBody(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	original := append([]byte(nil), prepared.OriginalBody...)
	eng.DisableCompression(prepared)
	if string(prepared.Body) != string(original) {
		t.Fatalf("disable body differs from the no-compression path:\n got %s\nwant %s", prepared.Body, original)
	}
	if prepared.InjectedTools != nil {
		t.Fatal("compression tools still intercepted after disable")
	}
	if prepared.HasPendingDecision() {
		t.Fatal("decision prompt still pending after disable")
	}
}

func TestApplyAdvisoryFallbackInjectsLegacyNudge(t *testing.T) {
	eng, prepared := armDecisionTurn(t, decisionTestConfig())
	if err := eng.ApplyAdvisory(prepared); err != nil {
		t.Fatalf("ApplyAdvisory: %v", err)
	}
	if !strings.Contains(string(prepared.Body), "Context upkeep suggestion") {
		t.Fatal("advisory fallback did not inject the legacy nudge")
	}
	if !strings.Contains(string(prepared.Body), `"compress"`) {
		t.Fatal("advisory fallback lost the compression tools")
	}
}
