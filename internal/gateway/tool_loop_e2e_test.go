package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
	"github.com/JingxuanC/relay-aggregator/internal/tools/deepseek"
)

const toolTestKey = "sk-deepseek-super-secret-canary-key"

const (
	searchToolResponse = `{"results":[{"title":"Go docs","url":"https://go.dev","content":"Go is a programming language."}]}`
	fetchToolResponse  = `{"title":"Example page","content":"fetched page content"}`
)

// toolStub is a fake DeepSeek tool API. It records the exact requests so a test
// can prove the platform key stayed in the Authorization header and out of the
// relay's downstream/log surfaces.
type toolStub struct {
	server *httptest.Server
	mu     sync.Mutex
	hits   int
	paths  []string
	bodies []string
	auths  []string
}

func newToolStub(t *testing.T, respond func(w http.ResponseWriter, path, body string, attempt int)) *toolStub {
	t.Helper()
	stub := &toolStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		attempt := stub.hits
		stub.hits++
		stub.paths = append(stub.paths, r.URL.Path)
		stub.bodies = append(stub.bodies, string(raw))
		stub.auths = append(stub.auths, r.Header.Get("Authorization"))
		stub.mu.Unlock()
		respond(w, r.URL.Path, string(raw), attempt)
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *toolStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func (s *toolStub) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.bodies) {
		return ""
	}
	return s.bodies[i]
}

func (s *toolStub) auth(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.auths) {
		return ""
	}
	return s.auths[i]
}

func defaultToolResponder(w http.ResponseWriter, path, _ string, _ int) {
	w.Header().Set("Content-Type", "application/json")
	switch path {
	case "/v1/tools/search":
		_, _ = w.Write([]byte(searchToolResponse))
	case "/v1/tools/fetch":
		_, _ = w.Write([]byte(fetchToolResponse))
	default:
		http.NotFound(w, nil)
	}
}

func newToolRegistry(t *testing.T, baseURL string, maxCalls, maxRounds int) *tools.Registry {
	t.Helper()
	return newToolRegistryWithOptions(t, baseURL, maxCalls, maxRounds, nil, nil, nil)
}

// pricedToolPricing is the default Phase 2 price book used by the e2e tests:
// 7 minor per call and 750 micro upstream cost.
func pricedToolPricing() map[string]tools.Price {
	return map[string]tools.Price{
		"search": {Unit: tools.UnitCall, UnitPriceMicro: 7000, ProviderCostMicro: 750},
		"fetch":  {Unit: tools.UnitCall, UnitPriceMicro: 7000, ProviderCostMicro: 750},
	}
}

func newPricedToolRegistry(t *testing.T, baseURL string, maxCalls, maxRounds int) *tools.Registry {
	t.Helper()
	return newToolRegistryWithOptions(t, baseURL, maxCalls, maxRounds, pricedToolPricing(), nil, nil)
}

func newToolRegistryWithOptions(t *testing.T, baseURL string, maxCalls, maxRounds int, pricingBook map[string]tools.Price, models, excludeModels []string) *tools.Registry {
	t.Helper()
	provider, err := deepseek.New(deepseek.Options{
		BaseURL:      baseURL,
		APIKey:       toolTestKey,
		Timeout:      500 * time.Millisecond,
		RetryBackoff: time.Millisecond,
		Sleep:        func(context.Context, time.Duration) bool { return true },
	})
	if err != nil {
		t.Fatalf("new deepseek provider: %v", err)
	}
	registry, err := tools.New(tools.Options{
		Providers:          []tools.Provider{provider},
		EnabledProviders:   []string{deepseek.ProviderName},
		MaxCallsPerRequest: maxCalls,
		MaxRounds:          maxRounds,
		Pricing:            pricingBook,
		Models:             models,
		ExcludeModels:      excludeModels,
	})
	if err != nil {
		t.Fatalf("new tool registry: %v", err)
	}
	return registry
}

// tokenChargeOf recomputes the token-only part of a recorded settle plan so a
// test can prove the tool lines are additive and included exactly once.
func tokenChargeOf(t *testing.T, plan billing.SettlePlan) int64 {
	t.Helper()
	if plan.RateCard == nil {
		t.Fatal("settle plan has no rate card")
	}
	price, err := plan.RateCard.PriceFor(plan.Usage.Input, plan.RequestStartedAt)
	if err != nil {
		t.Fatalf("select price: %v", err)
	}
	charge, err := pricing.Charge(plan.Usage, price, plan.Mode)
	if err != nil {
		t.Fatalf("compute token charge: %v", err)
	}
	return charge
}

func sumToolCharges(charges []billing.ToolCharge) int64 {
	var total int64
	for _, charge := range charges {
		total += charge.AmountMinor
	}
	return total
}

func toolCallScenario(id, name, arguments string) upstreammock.Scenario {
	return upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		InputTokens:  20,
		OutputTokens: 10,
		ToolCalls:    []upstreammock.ToolCall{{ID: id, Name: name, Arguments: arguments}},
	}
}

func finalScenario(text string) upstreammock.Scenario {
	return upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      text,
		InputTokens:  20,
		OutputTokens: 10,
	}
}

// requestTools decodes the model-visible tools array from a forwarded request.
func requestTools(t *testing.T, body string) []string {
	t.Helper()
	var document struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal([]byte(body), &document); err != nil {
		t.Fatalf("decode forwarded request: %v\n%s", err, body)
	}
	names := make([]string, 0, len(document.Tools))
	for _, tool := range document.Tools {
		if function, ok := tool["function"].(map[string]any); ok {
			if name, ok := function["name"].(string); ok {
				names = append(names, name)
			}
			continue
		}
		if name, ok := tool["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func TestRoostSearchChatNonStreamHidesToolExchange(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"golang"}`))
	h.upstreams[0].PushScenario(finalScenario("the final answer"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "the final answer") {
		t.Fatalf("client does not see the final answer: %s", body)
	}
	if strings.Contains(string(body), "tool_calls") || strings.Contains(string(body), "search") {
		t.Fatalf("internal tool exchange leaked to the client: %s", body)
	}
	if stub.count() != 1 {
		t.Fatalf("tool calls = %d, want 1", stub.count())
	}
	if got := stub.auth(0); got != "Bearer "+toolTestKey {
		t.Fatalf("provider did not use the injected platform key")
	}
	if strings.Contains(string(body), toolTestKey) {
		t.Fatal("client response leaked the provider key")
	}

	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(requests))
	}
	followup := requests[1].Body
	if !strings.Contains(followup, `"tool_call_id":"call_search"`) {
		t.Fatalf("follow-up lacks the tool result pairing: %s", followup)
	}
	if !strings.Contains(followup, "Go is a programming language.") {
		t.Fatalf("follow-up lacks the tool result content: %s", followup)
	}
	if names := requestTools(t, followup); len(names) != 2 || names[0] != "search" || names[1] != "fetch" {
		t.Fatalf("follow-up tools = %v", names)
	}
	if strings.Contains(followup, toolTestKey) {
		t.Fatal("model-visible request leaked the provider key")
	}
}

func TestRoostFetchChatNonStream(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_fetch", "fetch", `{"url":"https://example.com/page"}`))
	h.upstreams[0].PushScenario(finalScenario("fetched and summarized"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "fetched and summarized") {
		t.Fatalf("body = %s", body)
	}
	if stub.count() != 1 {
		t.Fatalf("fetch calls = %d, want 1", stub.count())
	}
	followup := h.upstreams[0].Requests()[1].Body
	if !strings.Contains(followup, "fetched page content") {
		t.Fatalf("follow-up lacks the fetched content: %s", followup)
	}
}

func TestRoostProviderFailureStillReturns200(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := observability.NewLogger(observability.Options{Writer: &logs, MinLevel: observability.LevelDebug})
	stub := newToolStub(t, func(w http.ResponseWriter, _ string, _ string, _ int) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	h := newHarness(t, harnessOptions{
		toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4),
		logger:        logger,
	})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"fail"}`))
	h.upstreams[0].PushScenario(finalScenario("answered without the tool"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "answered without the tool") {
		t.Fatalf("body = %s", body)
	}
	if stub.count() != 2 {
		t.Fatalf("provider attempts = %d, want 2 (one retry)", stub.count())
	}
	followup := h.upstreams[0].Requests()[1].Body
	if !strings.Contains(followup, `\"ok\":false`) || !strings.Contains(followup, "upstream_5xx") {
		t.Fatalf("follow-up lacks the tool error result: %s", followup)
	}
	if strings.Contains(logs.String(), toolTestKey) {
		t.Fatal("logs leaked the provider key")
	}
	if strings.Contains(string(body), toolTestKey) {
		t.Fatal("response leaked the provider key")
	}
	for i, request := range h.upstreams[0].Requests() {
		if strings.Contains(request.Body, toolTestKey) {
			t.Fatalf("upstream request %d leaked the provider key", i)
		}
	}
	for i := 0; i < stub.count(); i++ {
		if strings.Contains(stub.body(i), toolTestKey) {
			t.Fatalf("provider request %d leaked the key in its body", i)
		}
	}
}

func TestRoostProviderTimeoutStillReturns200(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, func(w http.ResponseWriter, _ string, _ string, _ int) {
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(searchToolResponse))
	})
	provider, err := deepseek.New(deepseek.Options{
		BaseURL:      stub.server.URL,
		APIKey:       toolTestKey,
		Timeout:      20 * time.Millisecond,
		RetryBackoff: time.Millisecond,
		Sleep:        func(context.Context, time.Duration) bool { return true },
	})
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	registry, err := tools.New(tools.Options{Providers: []tools.Provider{provider}})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	h := newHarness(t, harnessOptions{toolsRegistry: registry})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"slow"}`))
	h.upstreams[0].PushScenario(finalScenario("timed out but answered"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "timed out but answered") {
		t.Fatalf("body = %s", body)
	}
	followup := h.upstreams[0].Requests()[1].Body
	if !strings.Contains(followup, "timeout") {
		t.Fatalf("follow-up lacks the timeout error result: %s", followup)
	}
}

func TestRoostMixedToolCallsFailOpen(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		InputTokens:  20,
		OutputTokens: 10,
		ToolCalls: []upstreammock.ToolCall{
			{ID: "call_client", Name: "client_tool", Arguments: `{"x":1}`},
			{ID: "call_roost", Name: "search", Arguments: `{"query":"mixed"}`},
		},
	})

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 0 {
		t.Fatalf("mixed response executed %d Roost calls, want 0", stub.count())
	}
	if !strings.Contains(string(body), "client_tool") || !strings.Contains(string(body), "search") {
		t.Fatalf("fail-open did not forward the original response: %s", body)
	}
	if h.upstreams[0].RequestCount() != 1 {
		t.Fatalf("upstream requests = %d, want 1", h.upstreams[0].RequestCount())
	}
}

func TestRoostClientToolCollisionClientWins(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_client", "search", `{"q":"client"}`))
	body := `{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"search"}],"tools":[{"type":"function","function":{"name":"search","description":"client search","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}]}`

	response, responseBody := h.postJSON("/v1/chat/completions", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, responseBody)
	}
	if stub.count() != 0 {
		t.Fatalf("client-owned search was executed by the relay %d times", stub.count())
	}
	if !strings.Contains(string(responseBody), "client_tool") && !strings.Contains(string(responseBody), "search") {
		t.Fatalf("client tool call was not forwarded: %s", responseBody)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(requests))
	}
	names := requestTools(t, requests[0].Body)
	if len(names) != 2 || names[0] != "search" || names[1] != "fetch" {
		t.Fatalf("tools = %v, want the client search plus the injected fetch", names)
	}
	var document struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal([]byte(requests[0].Body), &document); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	function, _ := document.Tools[0]["function"].(map[string]any)
	if function["description"] != "client search" {
		t.Fatalf("client tool definition was overwritten: %v", function)
	}
}

func TestRoostMaxCallsEnforced(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 2, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_1", "search", `{"query":"one"}`))
	h.upstreams[0].PushScenario(toolCallScenario("call_2", "search", `{"query":"two"}`))
	h.upstreams[0].PushScenario(finalScenario("done within budget"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 2 {
		t.Fatalf("provider calls = %d, want 2", stub.count())
	}
	if h.upstreams[0].RequestCount() != 3 {
		t.Fatalf("upstream requests = %d, want 3", h.upstreams[0].RequestCount())
	}
	if !strings.Contains(string(body), "done within budget") {
		t.Fatalf("body = %s", body)
	}
	finalRequest := h.upstreams[0].Requests()[2].Body
	if names := requestTools(t, finalRequest); len(names) != 0 {
		t.Fatalf("final budget round still advertises tools: %v", names)
	}
}

func TestRoostMaxRoundsEnforced(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 1)})
	h.upstreams[0].PushScenario(toolCallScenario("call_1", "search", `{"query":"one"}`))
	h.upstreams[0].PushScenario(finalScenario("one round only"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 1 {
		t.Fatalf("provider calls = %d, want 1", stub.count())
	}
	if h.upstreams[0].RequestCount() != 2 {
		t.Fatalf("upstream requests = %d, want 2", h.upstreams[0].RequestCount())
	}
	if !strings.Contains(string(body), "one round only") {
		t.Fatalf("body = %s", body)
	}
	if names := requestTools(t, h.upstreams[0].Requests()[1].Body); len(names) != 0 {
		t.Fatalf("round-limit follow-up still advertises tools: %v", names)
	}
}

func TestRoostSearchChatStream(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"stream"}`))
	h.upstreams[0].PushScenario(finalScenario("streamed final answer"))
	body := `{"model":"placeholder-chat","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"search"}]}`

	response, data := h.postJSON("/v1/chat/completions", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, data)
	}
	if !strings.Contains(string(data), "streamed final answer") {
		t.Fatalf("client stream misses the final answer: %s", data)
	}
	if strings.Contains(string(data), "tool_calls") || strings.Contains(string(data), "search") {
		t.Fatalf("internal tool exchange leaked into the stream: %s", data)
	}
	if stub.count() != 1 {
		t.Fatalf("tool calls = %d, want 1", stub.count())
	}
}

func TestRoostSearchAnthropicNonStream(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("toolu_1", "search", `{"query":"anthropic"}`))
	h.upstreams[0].PushScenario(finalScenario("anthropic final answer"))
	body := `{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"search"}]}`

	response, data := h.postJSON("/v1/messages", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, data)
	}
	if !strings.Contains(string(data), "anthropic final answer") {
		t.Fatalf("body = %s", data)
	}
	if strings.Contains(string(data), "tool_use") || strings.Contains(string(data), `"search"`) {
		t.Fatalf("internal tool exchange leaked: %s", data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(requests))
	}
	followup := requests[1].Body
	if !strings.Contains(followup, `"type":"tool_result"`) || !strings.Contains(followup, "toolu_1") {
		t.Fatalf("follow-up lacks the Anthropic tool_result: %s", followup)
	}
	if !strings.Contains(followup, "Go is a programming language.") {
		t.Fatalf("follow-up lacks the tool content: %s", followup)
	}
	if names := requestTools(t, followup); len(names) != 2 || names[0] != "search" || names[1] != "fetch" {
		t.Fatalf("follow-up tools = %v", names)
	}
}

func TestRoostSearchAnthropicStream(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("toolu_1", "search", `{"query":"anthropic stream"}`))
	h.upstreams[0].PushScenario(finalScenario("anthropic streamed answer"))
	body := `{"model":"placeholder-chat","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"search"}]}`

	response, data := h.postJSON("/v1/messages", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, data)
	}
	if !strings.Contains(string(data), "anthropic streamed answer") {
		t.Fatalf("stream misses the final answer: %s", data)
	}
	if strings.Contains(string(data), "tool_use") || strings.Contains(string(data), `"search"`) {
		t.Fatalf("internal tool exchange leaked into the stream: %s", data)
	}
	if stub.count() != 1 {
		t.Fatalf("tool calls = %d, want 1", stub.count())
	}
}

func TestRoostSearchResponsesNonStream(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_resp", "search", `{"query":"responses"}`))
	h.upstreams[0].PushScenario(finalScenario("responses final answer"))
	body := `{"model":"placeholder-chat","max_output_tokens":64,"input":"search"}`

	response, data := h.postJSON("/v1/responses", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, data)
	}
	if !strings.Contains(string(data), "responses final answer") {
		t.Fatalf("body = %s", data)
	}
	if strings.Contains(string(data), "function_call") || strings.Contains(string(data), "search") {
		t.Fatalf("internal tool exchange leaked: %s", data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(requests))
	}
	followup := requests[1].Body
	if !strings.Contains(followup, "function_call_output") || !strings.Contains(followup, "call_resp") {
		t.Fatalf("follow-up lacks the Responses tool output: %s", followup)
	}
}

func TestRoostToolsCoexistWithCompressionLoop(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{
		contextConfig: compressionEngineConfig(),
		toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4),
	})
	// Round 1: the model folds the long conversation.
	h.upstreams[0].PushScenario(compressionToolScenario())
	// Round 2: the model, now on the compressed view, calls a Roost tool.
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"after fold"}`))
	// Round 3: final answer.
	h.upstreams[0].SetDefaultScenario(finalScenario("final answer after tools and compression"))

	response, body := h.postJSON("/v1/chat/completions", chatCompressionBody(false), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "final answer after tools and compression") {
		t.Fatalf("body = %s", body)
	}
	if strings.Contains(string(body), `"name":"compress"`) || strings.Contains(string(body), "tool_calls") {
		t.Fatalf("internal loop leaked to the client: %s", body)
	}
	if stub.count() != 1 {
		t.Fatalf("Roost tool calls = %d, want 1", stub.count())
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 3 {
		t.Fatalf("upstream requests = %d, want 3", len(requests))
	}
	if !strings.Contains(requests[1].Body, "Early setup summary") || strings.Contains(requests[1].Body, "msg-03") {
		t.Fatalf("compression follow-up does not carry the folded view: %s", requests[1].Body)
	}
	// The Roost follow-up must be built on top of the folded view, not the
	// original client transcript, and must not re-advertise compression tools.
	toolFollowup := requests[2].Body
	if !strings.Contains(toolFollowup, "Early setup summary") {
		t.Fatalf("Roost follow-up lost the compression fold: %s", toolFollowup)
	}
	if strings.Contains(toolFollowup, "msg-03") {
		t.Fatalf("Roost follow-up restored the compressed messages: %s", toolFollowup)
	}
	if !strings.Contains(toolFollowup, "Go is a programming language.") {
		t.Fatalf("Roost follow-up lacks the tool result: %s", toolFollowup)
	}
	names := requestTools(t, toolFollowup)
	for _, name := range names {
		if name == "compress" || name == "decompress" || name == "search_context" || name == "acp_status" {
			t.Fatalf("Roost follow-up still advertises compression tool %q: %v", name, names)
		}
	}
	if len(names) != 2 || names[0] != "search" || names[1] != "fetch" {
		t.Fatalf("Roost follow-up tools = %v", names)
	}
}

func TestRoostSearchResponsesStream(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_resp", "search", `{"query":"responses stream"}`))
	h.upstreams[0].PushScenario(finalScenario("responses streamed answer"))
	body := `{"model":"placeholder-chat","max_output_tokens":64,"stream":true,"input":"search"}`

	response, data := h.postJSON("/v1/responses", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, data)
	}
	if !strings.Contains(string(data), "responses streamed answer") {
		t.Fatalf("stream misses the final answer: %s", data)
	}
	if strings.Contains(string(data), "function_call") || strings.Contains(string(data), `"search"`) {
		t.Fatalf("internal tool exchange leaked into the stream: %s", data)
	}
	if stub.count() != 1 {
		t.Fatalf("tool calls = %d, want 1", stub.count())
	}
}

func TestRoostToolChargeIncludedInSettlement(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newPricedToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"billing"}`))
	h.upstreams[0].PushScenario(finalScenario("billed answer"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	plan := plans[0]
	if len(plan.ToolCharges) != 1 {
		t.Fatalf("tool charges = %+v, want one successful search call", plan.ToolCharges)
	}
	charge := plan.ToolCharges[0]
	if charge.Tool != "search" || charge.Unit != "call" || charge.Quantity != 1 {
		t.Fatalf("tool charge identity = %+v", charge)
	}
	if charge.UnitPriceMicro != 7000 || charge.AmountMinor != 7 || charge.ProviderCostMicro != 750 || charge.Status != "succeeded" {
		t.Fatalf("tool charge price = %+v", charge)
	}

	requestID := response.Header.Get("X-Request-Id")
	record := h.requestRecord(t, requestID)
	expected := tokenChargeOf(t, plan) + 7
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != expected {
		t.Fatalf("downstream revenue = %v, want token %d + tool 7 = %d", record.DownstreamRevenueMinor, expected-7, expected)
	}
	// The upstream token cost does not absorb the provider tool cost; margin
	// reporting keeps them separate.
	if record.UpstreamCostMinor == nil {
		t.Fatal("upstream token cost is missing")
	}
}

func TestRoostFailedProviderProducesNoToolCharge(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, func(w http.ResponseWriter, _ string, _ string, _ int) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	h := newHarness(t, harnessOptions{toolsRegistry: newPricedToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"fail"}`))
	h.upstreams[0].PushScenario(finalScenario("answered without billing"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 2 {
		t.Fatalf("provider attempts = %d, want 2", stub.count())
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || len(plans[0].ToolCharges) != 0 {
		t.Fatalf("failed tool produced charges: %+v", plans)
	}
	record := h.requestRecord(t, response.Header.Get("X-Request-Id"))
	expected := tokenChargeOf(t, plans[0])
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != expected {
		t.Fatalf("downstream revenue = %v, want token-only %d", record.DownstreamRevenueMinor, expected)
	}
}

func TestRoostProviderRetryChargesOnce(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, func(w http.ResponseWriter, path, _ string, attempt int) {
		if attempt == 0 {
			http.Error(w, "retry me", http.StatusInternalServerError)
			return
		}
		defaultToolResponder(w, path, "", attempt)
	})
	h := newHarness(t, harnessOptions{toolsRegistry: newPricedToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"retry"}`))
	h.upstreams[0].PushScenario(finalScenario("answered after retry"))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 2 {
		t.Fatalf("provider attempts = %d, want 2", stub.count())
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || len(plans[0].ToolCharges) != 1 {
		t.Fatalf("retried call charges = %+v, want exactly one", plans)
	}
	if plans[0].ToolCharges[0].AmountMinor != 7 {
		t.Fatalf("retried call amount = %d, want 7", plans[0].ToolCharges[0].AmountMinor)
	}
}

func TestRoostStreamToolChargeIncludedOnce(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newPricedToolRegistry(t, stub.server.URL, 8, 4)})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"stream billing"}`))
	h.upstreams[0].PushScenario(finalScenario("streamed billed answer"))
	body := `{"model":"placeholder-chat","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"search"}]}`

	response, data := h.postJSON("/v1/chat/completions", body, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, data)
	}
	if stub.count() != 1 {
		t.Fatalf("tool calls = %d, want 1", stub.count())
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if len(plans[0].ToolCharges) != 1 || plans[0].ToolCharges[0].AmountMinor != 7 {
		t.Fatalf("stream tool charges = %+v, want one 7-minor search", plans[0].ToolCharges)
	}
	record := h.requestRecord(t, response.Header.Get("X-Request-Id"))
	expected := tokenChargeOf(t, plans[0]) + 7
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != expected {
		t.Fatalf("stream revenue = %v, want %d", record.DownstreamRevenueMinor, expected)
	}
}

func TestRoostUnpricedToolIsNotExecuted(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	registry := newToolRegistryWithOptions(t, stub.server.URL, 8, 4, map[string]tools.Price{
		"search": {Unit: tools.UnitCall, UnitPriceMicro: 7000, ProviderCostMicro: 750},
	}, nil, nil)
	if got := registry.ToolNames(); len(got) != 1 || got[0] != "search" {
		t.Fatalf("advertised tools = %v, want search only", got)
	}
	h := newHarness(t, harnessOptions{toolsRegistry: registry})
	h.upstreams[0].PushScenario(toolCallScenario("call_fetch", "fetch", `{"url":"https://example.com"}`))

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 0 {
		t.Fatalf("unpriced fetch executed %d times", stub.count())
	}
	if h.upstreams[0].RequestCount() != 1 {
		t.Fatalf("upstream requests = %d, want the fail-open response only", h.upstreams[0].RequestCount())
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || len(plans[0].ToolCharges) != 0 {
		t.Fatalf("unpriced tool produced charges: %+v", plans)
	}
}

func TestRoostPricedToolsReserveHeadroom(t *testing.T) {
	t.Parallel()
	// Free mode advertises the same two tools and injects the same definition
	// bytes, so the difference in the reservation is exactly the tool budget.
	freeStub := newToolStub(t, defaultToolResponder)
	freeHarness := newHarness(t, harnessOptions{toolsRegistry: newToolRegistry(t, freeStub.server.URL, 8, 4)})
	freeResponse, freeBody := freeHarness.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if freeResponse.StatusCode != http.StatusOK {
		t.Fatalf("free status = %d body = %s", freeResponse.StatusCode, freeBody)
	}
	freeRecord := freeHarness.requestRecord(t, freeResponse.Header.Get("X-Request-Id"))

	pricedStub := newToolStub(t, defaultToolResponder)
	pricedHarness := newHarness(t, harnessOptions{toolsRegistry: newPricedToolRegistry(t, pricedStub.server.URL, 8, 4)})
	pricedResponse, pricedBody := pricedHarness.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if pricedResponse.StatusCode != http.StatusOK {
		t.Fatalf("priced status = %d body = %s", pricedResponse.StatusCode, pricedBody)
	}
	pricedRecord := pricedHarness.requestRecord(t, pricedResponse.Header.Get("X-Request-Id"))

	if freeRecord.ReservedAmountMinor == nil || pricedRecord.ReservedAmountMinor == nil {
		t.Fatalf("reservations = %v/%v", freeRecord.ReservedAmountMinor, pricedRecord.ReservedAmountMinor)
	}
	// max_calls_per_request 8 * 7 minor = 56 minor of worst-case tool budget.
	extra := *pricedRecord.ReservedAmountMinor - *freeRecord.ReservedAmountMinor
	if extra != 56 {
		t.Fatalf("tool reservation headroom = %d, want 56", extra)
	}
}

func TestRoostToolsNotAllowedForModelNoChargeNoReserve(t *testing.T) {
	t.Parallel()
	// Baseline: no tool registry at all.
	plainHarness := newHarness(t, harnessOptions{})
	plainResponse, plainBody := plainHarness.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if plainResponse.StatusCode != http.StatusOK {
		t.Fatalf("plain status = %d body = %s", plainResponse.StatusCode, plainBody)
	}
	plainRecord := plainHarness.requestRecord(t, plainResponse.Header.Get("X-Request-Id"))

	// A priced registry whose model allowlist excludes placeholder-chat must
	// inject nothing, reserve nothing extra and bill nothing.
	stub := newToolStub(t, defaultToolResponder)
	notAllowed := newToolRegistryWithOptions(t, stub.server.URL, 8, 4, pricedToolPricing(),
		[]string{"some-other-model"}, nil)
	harness := newHarness(t, harnessOptions{toolsRegistry: notAllowed})
	response, body := harness.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 0 {
		t.Fatalf("model outside the allowlist executed %d tools", stub.count())
	}
	record := harness.requestRecord(t, response.Header.Get("X-Request-Id"))
	if plainRecord.ReservedAmountMinor == nil || record.ReservedAmountMinor == nil ||
		*record.ReservedAmountMinor != *plainRecord.ReservedAmountMinor {
		t.Fatalf("reservation = %v, want no extra over the no-tool baseline %v", record.ReservedAmountMinor, plainRecord.ReservedAmountMinor)
	}
	plans := harness.recorder.settlePlans()
	if len(plans) != 1 || len(plans[0].ToolCharges) != 0 {
		t.Fatalf("model not in the allowlist produced charges: %+v", plans)
	}
}

func TestRoostFailOpenKeepsEarlierToolCharge(t *testing.T) {
	t.Parallel()
	stub := newToolStub(t, defaultToolResponder)
	h := newHarness(t, harnessOptions{toolsRegistry: newPricedToolRegistry(t, stub.server.URL, 8, 4)})
	// Round 1: a billable Roost search.
	h.upstreams[0].PushScenario(toolCallScenario("call_search", "search", `{"query":"billed before fail-open"}`))
	// Round 2: mixed client + Roost calls; the design forwards the original
	// response unchanged instead of executing the Roost call.
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		InputTokens:  20,
		OutputTokens: 10,
		ToolCalls: []upstreammock.ToolCall{
			{ID: "call_client", Name: "client_tool", Arguments: `{"x":1}`},
			{ID: "call_roost", Name: "search", Arguments: `{"query":"not executed"}`},
		},
	})

	response, body := h.postJSON("/v1/chat/completions", chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if stub.count() != 1 {
		t.Fatalf("provider calls = %d, want only the first successful search", stub.count())
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || len(plans[0].ToolCharges) != 1 {
		t.Fatalf("fail-open settle charges = %+v, want the one executed search", plans)
	}
	if plans[0].ToolCharges[0].AmountMinor != 7 {
		t.Fatalf("charge = %+v, want 7 minor", plans[0].ToolCharges[0])
	}
}
