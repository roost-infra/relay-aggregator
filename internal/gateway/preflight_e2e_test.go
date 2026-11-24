package gateway_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// preflightGatewayConfig returns a live engine configuration with the preflight
// lane enabled and the model-decided nudge disabled, so the request counts in
// these tests describe preflight traffic only.
func preflightGatewayConfig(window int64) *engine.ContextCompressionConfig {
	cfg := engine.DefaultConfig()
	cfg.Enabled = true
	cfg.Shadow = false
	cfg.MinInputTokens = 1
	cfg.ContextWindow = window
	cfg.Models = []string{"placeholder-chat"}
	cfg.BillingMode = engine.BillingModeOriginal
	cfg.CanaryPct = 100
	cfg.MaxRounds = 2
	// Scripted summaries are tiny; the output-budget gate has its own test.
	cfg.MinFoldOutputTokens = -1
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	cfg.MaxSummaryTokens = 512
	cfg.NudgeDecision = &engine.NudgeDecisionConfig{Enabled: false}
	preflight := engine.DefaultPreflightConfig()
	preflight.Enabled = true
	preflight.TargetPct = 0.75
	preflight.WallPct = 0.95
	preflight.BatchRanges = 8
	preflight.MinGainTokens = 0
	preflight.MaxRounds = 3
	preflight.Timeout = 5 * time.Second
	cfg.Preflight = &preflight
	return &cfg
}

// preflightMessages builds a transcript large enough to cross the test window.
func preflightMessages(n int) []map[string]any {
	messages := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("msg-%02d %s", i+1, strings.Repeat("context detail ", 200)),
		})
	}
	return messages
}

func preflightChatBody(stream bool) string {
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   preflightMessages(14),
	}
	if stream {
		payload["stream"] = true
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func preflightAnthropicBody(stream bool) string {
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"system":     "You are a careful coding agent. Keep the prefix stable.",
		"messages":   preflightMessages(14),
	}
	if stream {
		payload["stream"] = true
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

// preflightUpstream is a mock upstream that answers the preflight summary call
// with per-span summaries derived from the prompt and every other call with a
// normal completion. It records every request so a test can assert exactly what
// the relay sent.
type preflightUpstream struct {
	mu sync.Mutex

	requests      []preflightRecordedRequest
	summaryCalls  int
	mainCalls     int
	summaryStatus int
	summaryText   func(request string) string
}

type preflightRecordedRequest struct {
	path string
	body string
}

var preflightSpanPattern = regexp.MustCompile(`(m\d{5})\s*[–-]\s*(m\d{5})`)

func (u *preflightUpstream) requestsOf(kind string) []preflightRecordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]preflightRecordedRequest, 0, len(u.requests))
	for _, request := range u.requests {
		if kind == "summary" && strings.Contains(request.body, engine.PreflightMarker) {
			out = append(out, request)
		}
		if kind == "main" && !strings.Contains(request.body, engine.PreflightMarker) {
			out = append(out, request)
		}
	}
	return out
}

func (u *preflightUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	body := string(raw)
	isSummary := strings.Contains(body, engine.PreflightMarker)
	u.mu.Lock()
	u.requests = append(u.requests, preflightRecordedRequest{path: r.URL.Path, body: body})
	if isSummary {
		u.summaryCalls++
	} else {
		u.mainCalls++
	}
	status := u.summaryStatus
	summaryText := u.summaryText
	u.mu.Unlock()

	if isSummary {
		if status != 0 && status != http.StatusOK {
			writePreflightJSON(w, status, map[string]any{
				"type":  "error",
				"error": map[string]any{"type": "mock_error", "message": "summary upstream failed"},
			})
			return
		}
		content := defaultPreflightSummary(body)
		if summaryText != nil {
			content = summaryText(body)
		}
		writePreflightCompletion(w, r.URL.Path, content, 900, 120)
		return
	}
	if strings.Contains(body, `"stream":true`) {
		writePreflightStream(w, r.URL.Path, "main answer over the folded context", 1200, 40)
		return
	}
	writePreflightCompletion(w, r.URL.Path, "main answer over the folded context", 1200, 40)
}

// defaultPreflightSummary derives one summary entry per span listed in the
// summary prompt, so the fold targets exactly what the relay requested.
func defaultPreflightSummary(request string) string {
	matches := preflightSpanPattern.FindAllStringSubmatch(request, -1)
	seen := map[string]bool{}
	type entry struct {
		StartRef string `json:"start_ref"`
		EndRef   string `json:"end_ref"`
		Summary  string `json:"summary"`
		Topic    string `json:"topic"`
	}
	entries := make([]entry, 0, len(matches))
	for _, match := range matches {
		key := match[1] + match[2]
		if seen[key] {
			continue
		}
		seen[key] = true
		entries = append(entries, entry{
			StartRef: match[1],
			EndRef:   match[2],
			Summary: fmt.Sprintf("Folded span %s-%s: preserved decisions, exact paths with line numbers, error text and the still-open objective for a later reader.",
				match[1], match[2]),
			Topic: "folded",
		})
	}
	payload, _ := json.Marshal(map[string]any{"summaries": entries})
	return string(payload)
}

// writePreflightStream emits the protocol's terminal-capable SSE shape for a
// streaming client. Chat only: the preflight tests stream through Chat.
func writePreflightStream(w http.ResponseWriter, path, content string, input, output int64) {
	if strings.HasSuffix(path, "/messages") {
		writePreflightCompletion(w, path, content, input, output)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	chunk := map[string]any{
		"id":     "chatcmpl-stream",
		"object": "chat.completion.chunk",
		"model":  "placeholder-chat",
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"role": "assistant", "content": content},
		}},
	}
	encoded, _ := json.Marshal(chunk)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
	final := map[string]any{
		"id":     "chatcmpl-stream",
		"object": "chat.completion.chunk",
		"model":  "placeholder-chat",
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{},
		}},
		"usage": map[string]any{"prompt_tokens": input, "completion_tokens": output, "total_tokens": input + output},
	}
	encodedFinal, _ := json.Marshal(final)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", encodedFinal)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func writePreflightCompletion(w http.ResponseWriter, path, content string, input, output int64) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	var response map[string]any
	if strings.HasSuffix(path, "/messages") {
		response = map[string]any{
			"id":          "msg_mock",
			"type":        "message",
			"role":        "assistant",
			"model":       "placeholder-chat",
			"content":     []any{map[string]any{"type": "text", "text": content}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": input, "output_tokens": output},
		}
	} else {
		response = map[string]any{
			"id":     "chatcmpl-mock",
			"object": "chat.completion",
			"model":  "placeholder-chat",
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": input, "completion_tokens": output, "total_tokens": input + output},
		}
	}
	_ = json.NewEncoder(w).Encode(response)
}

func writePreflightJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// requestIDOf extracts the gateway's request id from a response.
func requestIDOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	requestID := resp.Header.Get("X-Request-Id")
	if requestID == "" {
		t.Fatal("response is missing X-Request-Id")
	}
	return requestID
}

func TestPreflightE2EChatNonStream(t *testing.T) {
	upstream := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(13000),
		upstreamHandler: upstream,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if upstream.summaryCalls != 1 {
		t.Fatalf("summary calls = %d, want 1", upstream.summaryCalls)
	}
	if upstream.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", upstream.mainCalls)
	}
	summaries := upstream.requestsOf("summary")
	if len(summaries) != 1 {
		t.Fatalf("recorded summary requests = %d", len(summaries))
	}
	var summaryBody map[string]any
	if err := json.Unmarshal([]byte(summaries[0].body), &summaryBody); err != nil {
		t.Fatalf("summary body: %v", err)
	}
	if stream, _ := summaryBody["stream"].(bool); stream {
		t.Fatal("preflight summary call must be non-streaming")
	}
	if _, ok := summaryBody["tools"]; ok {
		t.Fatal("preflight summary call must not carry tools")
	}
	mains := upstream.requestsOf("main")
	if len(mains) != 1 {
		t.Fatalf("recorded main requests = %d", len(mains))
	}
	if !strings.Contains(mains[0].body, "Folded span") {
		t.Fatalf("main request does not carry the folded summary: %s", truncateForTest(mains[0].body))
	}
	if strings.Contains(mains[0].body, "msg-03 context detail") {
		t.Fatal("main request still carries a raw folded message")
	}
	if !strings.Contains(string(data), "main answer over the folded context") {
		t.Fatalf("client response = %s", data)
	}
	// The summary call is billed as its own upstream attempt.
	attempts := h.attempts(t, requestIDOf(t, resp))
	var preflightAttempts int
	for _, attempt := range attempts {
		if attempt.Phase == usage.PhaseCompleted && attempt.InputTokens == 900 {
			preflightAttempts++
		}
	}
	if preflightAttempts != 1 {
		t.Fatalf("preflight attempt rows = %d, want 1 (attempts %+v)", preflightAttempts, attempts)
	}
	// Its cost is folded into the settlement's upstream cost (never hidden).
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if plans[0].UpstreamCostMinor == nil || *plans[0].UpstreamCostMinor <= 0 {
		t.Fatalf("settlement upstream cost = %v, want a positive known cost covering both calls", plans[0].UpstreamCostMinor)
	}
}

func TestPreflightE2EAnthropicNonStream(t *testing.T) {
	upstream := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(13000),
		upstreamHandler: upstream,
	})
	headers := map[string]string{"anthropic-version": "2023-06-01"}
	resp, data := h.postJSON("/v1/messages", preflightAnthropicBody(false), headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if upstream.summaryCalls != 1 || upstream.mainCalls != 1 {
		t.Fatalf("calls = summary %d main %d, want 1/1", upstream.summaryCalls, upstream.mainCalls)
	}
	mains := upstream.requestsOf("main")
	if len(mains) != 1 {
		t.Fatalf("recorded main requests = %d", len(mains))
	}
	mainBody := mains[0].body
	if !strings.Contains(mainBody, "Folded span") {
		t.Fatalf("main request does not carry the folded summary: %s", truncateForTest(mainBody))
	}
	// The client system anchor and the cache breakpoints survive the fold.
	if !strings.Contains(mainBody, "Keep the prefix stable.") {
		t.Fatalf("main request lost the client system anchor: %s", truncateForTest(mainBody))
	}
	if !strings.Contains(mainBody, "cache_control") {
		t.Fatalf("main request lost its cache_control marks: %s", truncateForTest(mainBody))
	}
	// The summary side call shares the same stable system bytes.
	summaries := upstream.requestsOf("summary")
	if len(summaries) != 1 || !strings.Contains(summaries[0].body, "Keep the prefix stable.") {
		t.Fatalf("summary request lost the system anchor: %s", truncateForTest(summaries[0].body))
	}
}

func TestPreflightE2EUnderTargetNoSummaryCall(t *testing.T) {
	upstream := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(1_000_000),
		upstreamHandler: upstream,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if upstream.summaryCalls != 0 {
		t.Fatalf("under-target request made %d summary call(s)", upstream.summaryCalls)
	}
	if upstream.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", upstream.mainCalls)
	}
	if strings.Contains(upstream.requestsOf("main")[0].body, "Folded span") {
		t.Fatal("under-target request was folded")
	}
}

func TestPreflightE2EFailOpen(t *testing.T) {
	upstream := &preflightUpstream{summaryStatus: http.StatusInternalServerError}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(13000),
		upstreamHandler: upstream,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request must fail open, got status %d body %s", resp.StatusCode, data)
	}
	if upstream.summaryCalls != 1 {
		t.Fatalf("summary calls = %d, want 1", upstream.summaryCalls)
	}
	if upstream.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", upstream.mainCalls)
	}
	mainBody := upstream.requestsOf("main")[0].body
	if strings.Contains(mainBody, "Folded span") {
		t.Fatal("failed summary must not fold the main request")
	}
	if !strings.Contains(mainBody, "msg-01 context detail") {
		t.Fatal("fail-open must forward the raw conversation")
	}
	if !strings.Contains(string(data), "main answer over the folded context") {
		t.Fatalf("client response = %s", data)
	}
}

func TestPreflightE2EMultipleRounds(t *testing.T) {
	upstream := &preflightUpstream{}
	cfg := preflightGatewayConfig(14000)
	// One range per round and a very low target keep the payload over target
	// after the first fold, forcing a second round over the remaining ranges.
	cfg.Preflight.BatchRanges = 1
	cfg.Preflight.TargetPct = 0.1
	cfg.Preflight.MaxRounds = 2
	cfg.Preflight.MinGainTokens = 1
	h := newHarness(t, harnessOptions{
		contextConfig:   cfg,
		upstreamHandler: upstream,
		mutateConfig: func(c *config.Config) {
			// This test isolates the round loop; the counterfactual net-gain
			// floor has its own gateway test.
			c.ContextCompression.MinNetGainMinor = 0
		},
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if upstream.summaryCalls != 2 {
		t.Fatalf("summary calls = %d, want 2 rounds", upstream.summaryCalls)
	}
	summaries := upstream.requestsOf("summary")
	if summaries[0].body == summaries[1].body {
		t.Fatal("second round repeated the first round's summary request")
	}
	if !strings.Contains(upstream.requestsOf("main")[0].body, "Folded span") {
		t.Fatal("main request does not carry the folds")
	}
}

func TestPreflightE2EStreamPreflightsBeforeMain(t *testing.T) {
	upstream := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(13000),
		upstreamHandler: upstream,
	})
	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(true), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if upstream.summaryCalls != 1 {
		t.Fatalf("summary calls = %d, want 1", upstream.summaryCalls)
	}
	if upstream.mainCalls != 1 {
		t.Fatalf("main calls = %d, want 1", upstream.mainCalls)
	}
	if strings.Contains(upstream.requestsOf("summary")[0].body, `"stream":true`) {
		t.Fatal("summary call must be non-streaming even for a streaming client")
	}
	// The client must never see the summary exchange.
	response := string(data)
	if strings.Contains(response, "Folded span") || strings.Contains(response, engine.PreflightMarker) {
		t.Fatalf("client stream leaked the preflight exchange: %s", response)
	}
}

func TestPreflightE2EDisabledByDefault(t *testing.T) {
	upstream := &preflightUpstream{}
	cfg := preflightGatewayConfig(13000)
	cfg.Preflight = nil // resolve to the documented (disabled) defaults
	h := newHarness(t, harnessOptions{
		contextConfig:   cfg,
		upstreamHandler: upstream,
	})
	resp, _ := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if upstream.summaryCalls != 0 {
		t.Fatalf("disabled preflight made %d summary call(s)", upstream.summaryCalls)
	}
}

func truncateForTest(value string) string {
	const limit = 400
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}
