package gateway_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
)

// decisionEngineConfig arms the two-phase nudge flow. The context window is
// deliberately small: the first response reports 900 input tokens, so the
// second turn is above the fill floor and growth-armed; after a fold the
// follow-up reports 100 tokens and the nudge stays quiet again.
func decisionEngineConfig() *engine.ContextCompressionConfig {
	cfg := engine.DefaultConfig()
	cfg.Enabled = true
	cfg.Shadow = false
	cfg.MinInputTokens = 1
	cfg.ContextWindow = 1_000
	cfg.Models = []string{"placeholder-chat"}
	cfg.BillingMode = engine.BillingModeOriginal
	cfg.CanaryPct = 100
	cfg.MaxRounds = 2
	// Scripted upstream replies are intentionally tiny; the output-budget
	// gate has its own engine test and must not stand this harness down.
	cfg.MinFoldOutputTokens = -1
	cfg.PreserveRecentTokens = 1
	// The synthetic transcript's ranges are ~1.2k characters, below the
	// production 5000-character floor; that floor has its own tests.
	cfg.MinCompressRangeChars = 0
	cfg.GrowthFloorTokens = 1
	cfg.GrowthEffectiveFloor = 0.4
	cfg.FillFloorPct = 0.45
	// The 1000-token test window would derive a 5000-token pressure benefit
	// (larger than the whole window); keep the gate meaningful for this harness.
	cfg.MinPressureBenefitTokens = 1
	decide := engine.DefaultNudgeDecisionConfig()
	decide.MaxAttempts = 1
	decide.Timeout = 2 * time.Second
	decide.MaxTokens = 64
	cfg.NudgeDecision = &decide
	return &cfg
}

// prepareDecisionSession performs the first turn, which cannot arm the nudge
// (no upstream measurement yet), and resets the mock so the second turn's
// scripted decision/compression responses start at offset zero.
func prepareDecisionSession(t *testing.T, h *harness, body string) {
	t.Helper()
	h.upstreams[0].SetDefaultScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "first answer",
		InputTokens:  900,
		OutputTokens: 20,
	})
	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first turn status = %d body = %s", resp.StatusCode, data)
	}
	if got := h.upstreams[0].RequestCount(); got != 1 {
		t.Fatalf("first turn upstream requests = %d, want 1 (no decision on turn 1)", got)
	}
	h.upstreams[0].Reset()
	h.upstreams[0].SetDefaultScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "final answer after decision",
		InputTokens:  100,
		OutputTokens: 10,
	})
}

func TestNudgeDecisionYesInjectsDirectiveAndFold(t *testing.T) {
	cfg := decisionEngineConfig()
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	body := anthropicCompressionBody(false)
	prepareDecisionSession(t, h, body)

	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      `{"compress": true, "topic": "old setup"}`,
		InputTokens:  900,
		OutputTokens: 12,
	})
	h.upstreams[0].PushScenario(compressionToolScenario())

	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "final answer after decision") {
		t.Fatalf("client body lacks the final answer: %s", data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 3 {
		t.Fatalf("upstream requests = %d, want decision + main + follow-up", len(requests))
	}

	decision := requests[0].Body
	for _, want := range []string{"[bili-compress-decision]", `"max_tokens":64`, `"stream":false`} {
		if !strings.Contains(decision, want) {
			t.Fatalf("decision request lacks %q: %s", want, decision)
		}
	}
	if strings.Contains(decision, `"tools"`) {
		t.Fatalf("decision request advertised tools: %s", decision)
	}

	main := requests[1].Body
	if !strings.Contains(main, "[bili-compress-directive]") {
		t.Fatalf("main request lacks the directive: %s", main)
	}
	if !strings.Contains(main, "Target span: ") {
		t.Fatalf("main request lacks the program-finalized span: %s", main)
	}
	if strings.Contains(main, "[bili-compress-decision]") {
		t.Fatalf("decision prompt leaked into the main request: %s", main)
	}
	if strings.Contains(main, "Context upkeep suggestion") {
		t.Fatalf("main request carries the advisory nudge instead of the directive: %s", main)
	}
	if !strings.Contains(main, `"compress"`) {
		t.Fatalf("main request lost the compression tools: %s", main)
	}
	// The directive carries the reference's wrapper chain and the standing
	// doctrine travels with it (the re-render after the decision must not drop
	// it, or the model gets a directive with none of its rules).
	for _, want := range []string{"ACP marker integrity", "Per-summary length budget", "Context compression"} {
		if !strings.Contains(main, want) {
			t.Fatalf("main request lacks %q: %s", want, main)
		}
	}
	position, err := wire.RenderedTailPosition(core.ProtocolAnthropic, []byte(main), core.DirectiveMarker)
	if err != nil {
		t.Fatalf("locate directive: %v", err)
	}
	if !position.EphemeralTail() || position.Role != "user" {
		t.Fatalf("directive is not the trailing ephemeral user turn: %+v", position)
	}

	followup := requests[2].Body
	if !strings.Contains(followup, "Early setup summary") {
		t.Fatalf("follow-up lacks the fold summary: %s", followup)
	}
	if strings.Contains(followup, "msg-03") {
		t.Fatalf("follow-up still carries the compressed messages: %s", followup)
	}

	// Next turn: the persisted compressed prefix is resent, not the original
	// span, and the nudge is quiet again after the fold.
	resp, data = h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("third turn status = %d body = %s", resp.StatusCode, data)
	}
	requests = h.upstreams[0].Requests()
	if len(requests) != 4 {
		t.Fatalf("upstream requests after third turn = %d, want 4 (nudge quiet)", len(requests))
	}
	next := requests[3].Body
	if !strings.Contains(next, coreSummaryMarker) {
		t.Fatalf("next turn lost the compressed prefix: %s", next)
	}
	if strings.Contains(next, "msg-03") {
		t.Fatalf("next turn re-expanded compressed history: %s", next)
	}
}

// coreSummaryMarker is the summary section header the core renders; matching
// the marker keeps the test independent of the exact summary wording.
const coreSummaryMarker = "[Compressed conversation section]"

func TestNudgeDecisionNoSendsByteIdenticalNoCompressionBody(t *testing.T) {
	cfg := decisionEngineConfig()
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	body := anthropicCompressionBody(false)
	prepareDecisionSession(t, h, body)

	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      `{"compress": false}`,
		InputTokens:  900,
		OutputTokens: 8,
	})

	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want decision + main only", len(requests))
	}
	if !strings.Contains(requests[0].Body, "[bili-compress-decision]") {
		t.Fatalf("decision request missing prompt: %s", requests[0].Body)
	}
	main := requests[1].Body
	if main != body {
		t.Fatalf("decision=no body is not byte-identical to the no-compression path:\n got %s\nwant %s", main, body)
	}
	for _, banned := range []string{`"tools"`, "[bili-compress-directive]", "[bili-compress-decision]", "Context upkeep suggestion"} {
		if strings.Contains(main, banned) {
			t.Fatalf("decision=no body carries %q: %s", banned, main)
		}
	}
}

func TestNudgeDecisionMalformedRetriesThenSkipsCompression(t *testing.T) {
	cfg := decisionEngineConfig()
	cfg.NudgeDecision.MaxAttempts = 2
	cfg.NudgeDecision.Fallback = "none"
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	body := anthropicCompressionBody(false)
	prepareDecisionSession(t, h, body)

	malformed := upstreammock.Scenario{Mode: upstreammock.ModeSuccess, Content: "sure, compress it", InputTokens: 900, OutputTokens: 3}
	h.upstreams[0].PushScenario(malformed)
	h.upstreams[0].PushScenario(malformed)

	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 3 {
		t.Fatalf("upstream requests = %d, want 2 decision attempts + main", len(requests))
	}
	if !strings.Contains(requests[0].Body, "[bili-compress-decision]") || !strings.Contains(requests[1].Body, "[bili-compress-decision]") {
		t.Fatal("retry attempts did not carry the decision prompt")
	}
	main := requests[2].Body
	if main != body {
		t.Fatalf("failed decision body is not byte-identical to the no-compression path:\n got %s\nwant %s", main, body)
	}
}

func TestNudgeDecisionFailureAdvisoryFallback(t *testing.T) {
	cfg := decisionEngineConfig()
	cfg.NudgeDecision.MaxAttempts = 1
	cfg.NudgeDecision.Fallback = "advisory"
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	body := anthropicCompressionBody(false)
	prepareDecisionSession(t, h, body)

	h.upstreams[0].PushScenario(upstreammock.Scenario{Mode: upstreammock.ModeSuccess, Content: "not json", InputTokens: 900, OutputTokens: 3})

	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want decision + main", len(requests))
	}
	main := requests[1].Body
	if !strings.Contains(main, "Context upkeep suggestion") {
		t.Fatalf("advisory fallback missing: %s", main)
	}
	if !strings.Contains(main, `"compress"`) {
		t.Fatalf("advisory fallback lost the compression tools: %s", main)
	}
	if strings.Contains(main, "[bili-compress-decision]") {
		t.Fatalf("decision prompt leaked into the main request: %s", main)
	}
}

func TestNudgeDecisionUpstreamErrorFailsOpen(t *testing.T) {
	cfg := decisionEngineConfig()
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	body := anthropicCompressionBody(false)
	prepareDecisionSession(t, h, body)

	h.upstreams[0].PushScenario(upstreammock.Scenario{Mode: upstreammock.ModeHTTPError, HTTPStatus: http.StatusInternalServerError})

	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s (a failed decision must not 5xx)", resp.StatusCode, data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want decision + main", len(requests))
	}
	if requests[1].Body != body {
		t.Fatalf("side-call failure changed the main body:\n got %s\nwant %s", requests[1].Body, body)
	}
}

func TestNudgeDecisionTimeoutFailsOpen(t *testing.T) {
	cfg := decisionEngineConfig()
	cfg.NudgeDecision.Timeout = 20 * time.Millisecond
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	body := anthropicCompressionBody(false)
	prepareDecisionSession(t, h, body)

	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeHangBeforeHeaders,
		Delay:        500 * time.Millisecond,
		InputTokens:  900,
		OutputTokens: 3,
	})

	started := time.Now()
	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s (a timed-out decision must not 5xx)", resp.StatusCode, data)
	}
	if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
		t.Fatalf("decision timeout did not bound the wait: %s", elapsed)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want timed-out decision + main", len(requests))
	}
	if requests[1].Body != body {
		t.Fatalf("timed-out decision changed the main body:\n got %s\nwant %s", requests[1].Body, body)
	}
}
