package gateway_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/summary"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

const externalSummaryKey = "sk-summary-secret-key"

// externalSummaryUpstream is a mock external provider. It records every request
// and answers with per-span summaries derived from the prompt, in the protocol
// it was configured to speak.
type externalSummaryUpstream struct {
	mu         sync.Mutex
	protocol   string
	url        string
	requests   []preflightRecordedRequest
	headers    []http.Header
	status     int
	calls      int
	noUsage    bool
	badSummary bool
}

func newExternalSummaryUpstream(t *testing.T, protocol string) *externalSummaryUpstream {
	t.Helper()
	upstream := &externalSummaryUpstream{protocol: protocol}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	upstream.url = server.URL
	return upstream
}

func (u *externalSummaryUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	u.mu.Lock()
	u.calls++
	u.requests = append(u.requests, preflightRecordedRequest{path: r.URL.Path, body: string(raw)})
	u.headers = append(u.headers, r.Header.Clone())
	status := u.status
	u.mu.Unlock()

	if status != 0 && status != http.StatusOK {
		writePreflightJSON(w, status, map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "mock_error", "message": "external summary failed"},
		})
		return
	}
	content := defaultPreflightSummary(string(raw))
	u.mu.Lock()
	badSummary := u.badSummary
	noUsage := u.noUsage
	u.mu.Unlock()
	if badSummary {
		content = `{"not_summaries":true}`
	}
	if u.protocol == engine.SummaryProviderProtocolAnthropic {
		response := map[string]any{
			"id":          "msg_summary",
			"type":        "message",
			"role":        "assistant",
			"model":       "deepseek-flash",
			"content":     []any{map[string]any{"type": "text", "text": content}},
			"stop_reason": "end_turn",
		}
		if !noUsage {
			response["usage"] = map[string]any{
				"input_tokens":            600,
				"output_tokens":           120,
				"cache_read_input_tokens": 300,
			}
		}
		writePreflightJSON(w, http.StatusOK, response)
		return
	}
	response := map[string]any{
		"id":     "chatcmpl-summary",
		"object": "chat.completion",
		"model":  "deepseek-flash",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
	}
	if !noUsage {
		response["usage"] = map[string]any{
			"prompt_tokens":            900,
			"completion_tokens":        120,
			"prompt_cache_hit_tokens":  300,
			"prompt_cache_miss_tokens": 600,
			"total_tokens":             1020,
		}
	}
	writePreflightJSON(w, http.StatusOK, response)
}

func (u *externalSummaryUpstream) snapshot() (int, []preflightRecordedRequest, []http.Header) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls, append([]preflightRecordedRequest(nil), u.requests...), append([]http.Header(nil), u.headers...)
}

// externalPreflightConfig enables preflight with the external provider pointed
// at providerURL.
func externalPreflightConfig(t *testing.T, providerURL, protocol string, fallback bool) *engine.ContextCompressionConfig {
	t.Helper()
	cfg := preflightGatewayConfig(13000)
	provider := engine.DefaultSummaryProviderConfig()
	provider.Enabled = true
	provider.Protocol = protocol
	provider.BaseURL = providerURL
	provider.Model = "deepseek-flash"
	provider.APIKeyEnv = "TEST_SUMMARY_KEY"
	provider.Timeout = 5 * time.Second
	provider.FallbackToMain = fallback
	cfg.Preflight.SummaryProvider = provider
	return cfg
}

// Summary cost from the mock usage, the default off-peak prices and the
// example config's billing.minor_unit_scale=1,000,000:
// input 600 * 0.15 + cache 300 * 0.003 + output 120 * 0.6 = 90 + 1 + 72.
const externalSummaryCostMinor = int64(163)

func externalAttempt(t *testing.T, attempts []usage.Attempt) usage.Attempt {
	t.Helper()
	for _, attempt := range attempts {
		if attempt.UpstreamID == summary.AttemptUpstreamID {
			return attempt
		}
	}
	t.Fatalf("no external summary attempt in %+v", attempts)
	return usage.Attempt{}
}

func TestPreflightE2EExternalProviderOpenAINonStream(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	calls, requests, headers := external.snapshot()
	if calls != 1 || len(requests) != 1 {
		t.Fatalf("external calls = %d requests = %d, want 1", calls, len(requests))
	}
	if requests[0].path != "/chat/completions" {
		t.Fatalf("external path = %q", requests[0].path)
	}
	if got := headers[0].Get("Authorization"); got != "Bearer "+externalSummaryKey {
		t.Fatalf("external authorization = %q", got)
	}
	if !strings.Contains(requests[0].body, `"model":"deepseek-flash"`) {
		t.Fatalf("external body did not carry the external model: %s", truncateForTest(requests[0].body))
	}
	if !strings.Contains(requests[0].body, engine.PreflightMarker) {
		t.Fatal("external request is not the summary request")
	}
	if main.summaryCalls != 0 {
		t.Fatalf("main upstream received %d summary call(s); the summary must go external", main.summaryCalls)
	}
	if main.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", main.mainCalls)
	}
	mains := main.requestsOf("main")
	if len(mains) != 1 || !strings.Contains(mains[0].body, "Folded span") {
		t.Fatalf("main request does not carry the external summary fold: %s", truncateForTest(mains[0].body))
	}
	// The external summary exchange never reaches the client.
	client := string(data)
	if strings.Contains(client, "Folded span") || strings.Contains(client, engine.PreflightMarker) {
		t.Fatalf("client response leaked the external summary: %s", client)
	}
	if strings.Contains(client, externalSummaryKey) {
		t.Fatal("client response leaked the external API key")
	}

	attempts := h.attempts(t, requestIDOf(t, resp))
	externalAttempt := externalAttempt(t, attempts)
	if externalAttempt.Model != "deepseek-flash" {
		t.Fatalf("external attempt model = %q", externalAttempt.Model)
	}
	if externalAttempt.UpstreamCostMinor == nil || *externalAttempt.UpstreamCostMinor != externalSummaryCostMinor {
		t.Fatalf("external attempt cost = %v, want %d", externalAttempt.UpstreamCostMinor, externalSummaryCostMinor)
	}
	if externalAttempt.CostStatus != usage.CostKnown {
		t.Fatalf("external attempt cost status = %q", externalAttempt.CostStatus)
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || plans[0].UpstreamCostMinor == nil {
		t.Fatalf("settlement upstream cost = %+v, want a known aggregate", plans)
	}
	if *plans[0].UpstreamCostMinor <= externalSummaryCostMinor {
		t.Fatalf("settlement upstream cost = %d, want main cost + %d", *plans[0].UpstreamCostMinor, externalSummaryCostMinor)
	}
}

func TestPreflightE2EExternalProviderAnthropicCrossWire(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolAnthropic)
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolAnthropic, false),
		upstreamHandler: main,
	})
	// The client speaks OpenAI Chat while the external provider speaks
	// Anthropic: the engine translates the summary body.
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	calls, requests, headers := external.snapshot()
	if calls != 1 || len(requests) != 1 {
		t.Fatalf("external calls = %d, want 1", calls)
	}
	if requests[0].path != "/v1/messages" {
		t.Fatalf("external path = %q, want /v1/messages", requests[0].path)
	}
	if got := headers[0].Get("x-api-key"); got != externalSummaryKey {
		t.Fatalf("x-api-key = %q", got)
	}
	if got := headers[0].Get("anthropic-version"); got == "" {
		t.Fatal("anthropic-version header is missing")
	}
	if !strings.Contains(requests[0].body, `"model":"deepseek-flash"`) {
		t.Fatalf("external body did not carry the external model: %s", truncateForTest(requests[0].body))
	}
	if !strings.Contains(requests[0].body, `"max_tokens"`) {
		t.Fatalf("external Anthropic body is missing max_tokens: %s", truncateForTest(requests[0].body))
	}
	if !strings.Contains(requests[0].body, engine.PreflightMarker) {
		t.Fatal("external request is not the summary request")
	}
	if main.summaryCalls != 0 || main.mainCalls != 1 {
		t.Fatalf("main calls = summary %d main %d, want 0/1", main.summaryCalls, main.mainCalls)
	}
	if !strings.Contains(main.requestsOf("main")[0].body, "Folded span") {
		t.Fatal("main request was not folded by the external Anthropic summary")
	}
	if strings.Contains(string(data), engine.PreflightMarker) {
		t.Fatalf("client response leaked the external summary: %s", data)
	}
	externalAttempt := externalAttempt(t, h.attempts(t, requestIDOf(t, resp)))
	if externalAttempt.UpstreamCostMinor == nil || *externalAttempt.UpstreamCostMinor != externalSummaryCostMinor {
		t.Fatalf("external attempt cost = %v, want %d", externalAttempt.UpstreamCostMinor, externalSummaryCostMinor)
	}
}

func TestPreflightE2EExternalProviderFailOpenNoFallback(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	external.status = http.StatusInternalServerError
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request must fail open, got %d body %s", resp.StatusCode, data)
	}
	if main.summaryCalls != 0 {
		t.Fatalf("main received %d summary call(s) with fallback_to_main=false", main.summaryCalls)
	}
	if main.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", main.mainCalls)
	}
	mainBody := main.requestsOf("main")[0].body
	if strings.Contains(mainBody, "Folded span") {
		t.Fatal("a failed external summary must not fold the main request")
	}
	if !strings.Contains(mainBody, "msg-01 context detail") {
		t.Fatal("fail-open must forward the raw conversation")
	}
	if !strings.Contains(string(data), "main answer over the folded context") {
		t.Fatalf("client response = %s", data)
	}
	attempts := h.attempts(t, requestIDOf(t, resp))
	externalAttempt := externalAttempt(t, attempts)
	if externalAttempt.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("external attempt status = %d", externalAttempt.HTTPStatus)
	}
	if externalAttempt.UpstreamCostMinor != nil {
		t.Fatalf("failed external call cost = %v, want unknown", externalAttempt.UpstreamCostMinor)
	}
	if externalAttempt.CostStatus == usage.CostKnown {
		t.Fatal("failed external call must not claim a known cost")
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || plans[0].UpstreamCostMinor != nil {
		t.Fatalf("settlement upstream cost = %+v, want nil (margin incomplete)", plans)
	}
}

func TestPreflightE2EExternalProviderFallbackToMain(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	// Cross-wire fallback: the external provider speaks Anthropic while the
	// client (and therefore the fallback summary) speaks OpenAI Chat.
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolAnthropic)
	external.status = http.StatusInternalServerError
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolAnthropic, true),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if calls, _, _ := external.snapshot(); calls != 1 {
		t.Fatalf("external calls = %d, want 1 before fallback", calls)
	}
	if main.summaryCalls != 1 {
		t.Fatalf("main summary calls = %d, want 1 fallback", main.summaryCalls)
	}
	if main.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", main.mainCalls)
	}
	if !strings.Contains(main.requestsOf("main")[0].body, "Folded span") {
		t.Fatal("fallback_to_main summary did not fold the request")
	}
	fallbackSummaries := main.requestsOf("summary")
	if len(fallbackSummaries) != 1 {
		t.Fatalf("fallback summary requests = %d, want 1", len(fallbackSummaries))
	}
	if !strings.Contains(fallbackSummaries[0].body, `"model":"placeholder-chat"`) {
		t.Fatalf("fallback body did not use the client model: %s", truncateForTest(fallbackSummaries[0].body))
	}
	if strings.Contains(fallbackSummaries[0].body, "deepseek-flash") {
		t.Fatalf("fallback body reused the external provider model: %s", truncateForTest(fallbackSummaries[0].body))
	}
	if strings.Contains(fallbackSummaries[0].body, `"thinking"`) {
		t.Fatalf("fallback body reused the external provider thinking knob: %s", truncateForTest(fallbackSummaries[0].body))
	}
	if strings.Contains(string(data), engine.PreflightMarker) {
		t.Fatalf("client response leaked the fallback exchange: %s", data)
	}
	attempts := h.attempts(t, requestIDOf(t, resp))
	var externalCount, mainSummaryCount int
	for _, attempt := range attempts {
		if attempt.UpstreamID == summary.AttemptUpstreamID {
			externalCount++
		}
		if attempt.Phase == usage.PhaseCompleted && attempt.InputTokens == 900 {
			mainSummaryCount++
		}
	}
	if externalCount != 1 || mainSummaryCount != 1 {
		t.Fatalf("attempts = external %d main-summary %d, want 1/1 (%+v)", externalCount, mainSummaryCount, attempts)
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || plans[0].UpstreamCostMinor != nil {
		t.Fatalf("settlement upstream cost = %+v, want nil: the failed external call has unknown cost", plans)
	}
}

func TestPreflightE2EExternalProviderMissingKeyFailsOpen(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", "")
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if calls, _, _ := external.snapshot(); calls != 0 {
		t.Fatalf("external provider was called %d time(s) without a key", calls)
	}
	if main.summaryCalls != 0 {
		t.Fatalf("main summary calls = %d, want 0 with fallback_to_main=false", main.summaryCalls)
	}
	if !strings.Contains(main.requestsOf("main")[0].body, "msg-01 context detail") {
		t.Fatal("missing external key must fail open with the raw conversation")
	}
	externalAttempt := externalAttempt(t, h.attempts(t, requestIDOf(t, resp)))
	if externalAttempt.ErrorCode != summary.ErrorCodeKeyUnavailable {
		t.Fatalf("external attempt error code = %q", externalAttempt.ErrorCode)
	}
	if externalAttempt.CostStatus != usage.CostNotApplicable {
		t.Fatalf("external attempt cost status = %q, want not applicable", externalAttempt.CostStatus)
	}
}

func TestPreflightE2EExternalProviderStreamDoesNotLeak(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(true), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if calls, requests, _ := external.snapshot(); calls != 1 || len(requests) != 1 {
		t.Fatalf("external calls = %d, want 1 non-stream summary", calls)
	} else if strings.Contains(requests[0].body, `"stream":true`) {
		t.Fatal("external summary call must never stream")
	}
	if main.summaryCalls != 0 || main.mainCalls != 1 {
		t.Fatalf("main calls = summary %d main %d, want 0/1", main.summaryCalls, main.mainCalls)
	}
	if !strings.Contains(main.requestsOf("main")[0].body, "Folded span") {
		t.Fatal("streaming main request was not folded")
	}
	response := string(data)
	if strings.Contains(response, "Folded span") || strings.Contains(response, engine.PreflightMarker) {
		t.Fatalf("client stream leaked the external summary: %s", response)
	}
	if strings.Contains(response, externalSummaryKey) {
		t.Fatal("client stream leaked the external API key")
	}
	attempts := h.attempts(t, requestIDOf(t, resp))
	externalAttempt := externalAttempt(t, attempts)
	if externalAttempt.UpstreamCostMinor == nil || *externalAttempt.UpstreamCostMinor != externalSummaryCostMinor {
		t.Fatalf("external attempt cost = %v, want %d", externalAttempt.UpstreamCostMinor, externalSummaryCostMinor)
	}
}

func TestPreflightE2EExternalProviderKeyNeverLogged(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	main := &preflightUpstream{}
	var logs bytes.Buffer
	logger := observability.NewLogger(observability.Options{Writer: &logs, MinLevel: observability.LevelDebug})
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
		logger:          logger,
	})
	resp, _ := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if strings.Contains(logs.String(), externalSummaryKey) {
		t.Fatalf("summary API key leaked into logs:\n%s", logs.String())
	}
	// The external lane is visible as a content-free provider label and cost.
	output := logs.String()
	if !strings.Contains(output, `"preflight_provider":"external"`) {
		t.Fatalf("logs do not identify the external provider:\n%s", output)
	}
	if !strings.Contains(output, `"preflight_cost_minor":163`) {
		t.Fatalf("logs do not carry the external cost component:\n%s", output)
	}
}

// externalServerURL returns the provider's loopback URL.
func externalServerURL(u *externalSummaryUpstream) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.url
}

func TestPreflightE2EExternalProviderNotUsedWhenPreflightDisabled(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	main := &preflightUpstream{}
	cfg := externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false)
	cfg.Preflight.Enabled = false
	h := newHarness(t, harnessOptions{
		contextConfig:   cfg,
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if calls, _, _ := external.snapshot(); calls != 0 {
		t.Fatalf("disabled preflight called the external provider %d time(s)", calls)
	}
	if main.summaryCalls != 0 {
		t.Fatalf("disabled preflight made %d main summary call(s)", main.summaryCalls)
	}
	if main.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", main.mainCalls)
	}
}

func TestPreflightE2EExternalProviderUnknownUsageLeavesCostUnknown(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	external.noUsage = true
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if main.summaryCalls != 0 || main.mainCalls != 1 {
		t.Fatalf("main calls = summary %d main %d, want 0/1", main.summaryCalls, main.mainCalls)
	}
	if !strings.Contains(main.requestsOf("main")[0].body, "Folded span") {
		t.Fatal("a completed external summary with unreadable usage must still fold")
	}
	externalAttempt := externalAttempt(t, h.attempts(t, requestIDOf(t, resp)))
	if externalAttempt.UpstreamCostMinor != nil {
		t.Fatalf("external cost = %v, want nil (usage absent)", externalAttempt.UpstreamCostMinor)
	}
	if externalAttempt.CostStatus == usage.CostKnown {
		t.Fatal("missing usage must not claim a known cost")
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || plans[0].UpstreamCostMinor != nil {
		t.Fatalf("settlement upstream cost = %+v, want nil (margin incomplete)", plans)
	}
}

func TestPreflightE2EExternalProviderBadSummaryStillAccountsCost(t *testing.T) {
	t.Setenv("TEST_SUMMARY_KEY", externalSummaryKey)
	external := newExternalSummaryUpstream(t, engine.SummaryProviderProtocolOpenAI)
	external.badSummary = true
	main := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   externalPreflightConfig(t, externalServerURL(external), engine.SummaryProviderProtocolOpenAI, false),
		upstreamHandler: main,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if main.summaryCalls != 0 || main.mainCalls != 1 {
		t.Fatalf("main calls = summary %d main %d, want 0/1", main.summaryCalls, main.mainCalls)
	}
	mainBody := main.requestsOf("main")[0].body
	if strings.Contains(mainBody, "Folded span") {
		t.Fatal("an unparseable external summary must fail open")
	}
	externalAttempt := externalAttempt(t, h.attempts(t, requestIDOf(t, resp)))
	if externalAttempt.UpstreamCostMinor == nil || *externalAttempt.UpstreamCostMinor != externalSummaryCostMinor {
		t.Fatalf("external cost = %v, want %d even when the summary was unparseable", externalAttempt.UpstreamCostMinor, externalSummaryCostMinor)
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || plans[0].UpstreamCostMinor == nil {
		t.Fatalf("settlement upstream cost = %+v, want main + external known cost", plans)
	}
	if *plans[0].UpstreamCostMinor <= externalSummaryCostMinor {
		t.Fatalf("settlement upstream cost = %d, want main cost + %d", *plans[0].UpstreamCostMinor, externalSummaryCostMinor)
	}
}
