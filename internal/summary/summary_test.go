package summary

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingServer records the requests one provider makes.
type recordingServer struct {
	mu       sync.Mutex
	path     string
	headers  http.Header
	body     string
	requests int
	handler  func(w http.ResponseWriter, r *http.Request)
}

func (s *recordingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	s.mu.Lock()
	s.path = r.URL.Path
	s.headers = r.Header.Clone()
	s.body = string(raw)
	s.requests++
	handler := s.handler
	s.mu.Unlock()
	if handler != nil {
		handler(w, r)
	}
}

func newOpenAIServer(t *testing.T, content string) (*recordingServer, *httptest.Server) {
	t.Helper()
	rec := &recordingServer{}
	server := httptest.NewServer(rec)
	t.Cleanup(server.Close)
	return rec, server
}

func testConfig(baseURL string) Config {
	price := DefaultPrice()
	return Config{
		Protocol:       ProtocolOpenAI,
		BaseURL:        baseURL,
		Model:          DefaultModel,
		APIKeyEnv:      DefaultAPIKeyEnv,
		Timeout:        5 * time.Second,
		MinorUnitScale: 1_000_000,
		Price:          price,
	}
}

// DefaultPrice mirrors the documented off-peak defaults.
func DefaultPrice() Price {
	return Price{
		Currency:            DefaultCurrency,
		InputPerMillion:     DefaultInputPrice,
		OutputPerMillion:    DefaultOutputPrice,
		CacheReadPerMillion: DefaultCacheReadPrice,
	}
}

func openAIUsageResponse(content string) string {
	payload := map[string]any{
		"id":     "chatcmpl-summary",
		"object": "chat.completion",
		"model":  DefaultModel,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":            900,
			"completion_tokens":        120,
			"prompt_cache_hit_tokens":  300,
			"prompt_cache_miss_tokens": 600,
			"total_tokens":             1020,
		},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func anthropicUsageResponse(content string) string {
	payload := map[string]any{
		"id":          "msg_summary",
		"type":        "message",
		"role":        "assistant",
		"model":       DefaultModel,
		"content":     []any{map[string]any{"type": "text", "text": content}},
		"stop_reason": "end_turn",
		"usage": map[string]any{
			"input_tokens":                600,
			"output_tokens":               120,
			"cache_read_input_tokens":     300,
			"cache_creation_input_tokens": 0,
		},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func TestProviderOpenAIRoutingAuthAndCost(t *testing.T) {
	var rec *recordingServer
	var server *httptest.Server
	rec, server = newOpenAIServer(t, "")
	rec.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openAIUsageResponse(`{"summaries":[]}`))
	}
	provider, err := New(testConfig(server.URL), WithGetenv(func(name string) string {
		if name != DefaultAPIKeyEnv {
			t.Fatalf("getenv name = %q", name)
		}
		return "sk-summary-secret"
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if provider.Endpoint() != server.URL+"/chat/completions" {
		t.Fatalf("endpoint = %q", provider.Endpoint())
	}
	result := provider.Complete(context.Background(), []byte(`{"model":"client-model","stream":true}`))
	if result.Phase != PhaseCompleted {
		t.Fatalf("phase = %q err = %v", result.Phase, result.Err)
	}
	if rec.requests != 1 {
		t.Fatalf("requests = %d", rec.requests)
	}
	if rec.path != "/chat/completions" {
		t.Fatalf("path = %q", rec.path)
	}
	if got := rec.headers.Get("Authorization"); got != "Bearer sk-summary-secret" {
		t.Fatalf("authorization = %q", got)
	}
	if strings.Contains(rec.body, "sk-summary-secret") {
		t.Fatal("API key leaked into the provider request body")
	}
	if !strings.Contains(rec.body, `"model":"client-model"`) {
		t.Fatalf("provider must receive the body it was given: %s", rec.body)
	}
	if !result.UsagePresent {
		t.Fatal("usage must be present")
	}
	if result.Usage.Input != 600 || result.Usage.Output != 120 || result.Usage.CacheRead != 300 {
		t.Fatalf("usage = %+v", result.Usage)
	}
	if result.CostMinor == nil || *result.CostMinor != 163 {
		t.Fatalf("cost = %v, want 163", result.CostMinor)
	}
}

func TestProviderOpenAIStandardCachedTokens(t *testing.T) {
	body := `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":900,"completion_tokens":120,"prompt_tokens_details":{"cached_tokens":300}}}`
	rec, server := newOpenAIServer(t, "")
	rec.handler = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}
	provider, err := New(testConfig(server.URL), WithGetenv(func(string) string { return "sk-test" }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result := provider.Complete(context.Background(), []byte(`{}`))
	if result.Usage.Input != 600 || result.Usage.CacheRead != 300 {
		t.Fatalf("usage = %+v (cached tokens must not be billed twice)", result.Usage)
	}
	if result.CostMinor == nil || *result.CostMinor != 163 {
		t.Fatalf("cost = %v, want 163", result.CostMinor)
	}
}

func TestProviderAnthropicRoutingAuthAndCost(t *testing.T) {
	rec, server := newOpenAIServer(t, "")
	rec.handler = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, anthropicUsageResponse(`{"summaries":[]}`))
	}
	cfg := testConfig(server.URL)
	cfg.Protocol = ProtocolAnthropic
	provider, err := New(cfg, WithGetenv(func(string) string { return "sk-anthropic-secret" }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result := provider.Complete(context.Background(), []byte(`{}`))
	if result.Phase != PhaseCompleted {
		t.Fatalf("phase = %q err = %v", result.Phase, result.Err)
	}
	if rec.path != "/v1/messages" {
		t.Fatalf("path = %q, want /v1/messages", rec.path)
	}
	if got := rec.headers.Get("x-api-key"); got != "sk-anthropic-secret" {
		t.Fatalf("x-api-key = %q", got)
	}
	if got := rec.headers.Get("anthropic-version"); got != AnthropicVersion {
		t.Fatalf("anthropic-version = %q", got)
	}
	if result.Usage.Input != 600 || result.Usage.Output != 120 || result.Usage.CacheRead != 300 {
		t.Fatalf("usage = %+v", result.Usage)
	}
	if result.CostMinor == nil || *result.CostMinor != 163 {
		t.Fatalf("cost = %v, want 163", result.CostMinor)
	}
}

func TestProviderMissingKeyIsContentFreeAndDoesNotCall(t *testing.T) {
	rec, server := newOpenAIServer(t, "")
	provider, err := New(testConfig(server.URL), WithGetenv(func(string) string { return "" }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result := provider.Complete(context.Background(), []byte(`{}`))
	if result.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed", result.Phase)
	}
	if result.ErrorClass != ErrorClassSecret || result.ErrorCode != ErrorCodeKeyUnavailable {
		t.Fatalf("class/code = %q/%q", result.ErrorClass, result.ErrorCode)
	}
	if !errors.Is(result.Err, ErrMissingAPIKey) {
		t.Fatalf("err = %v, want ErrMissingAPIKey", result.Err)
	}
	if strings.Contains(result.Err.Error(), "sk-") {
		t.Fatalf("error leaked key material: %v", result.Err)
	}
	if rec.requests != 0 {
		t.Fatalf("provider called %d times without a key", rec.requests)
	}
}

func TestProviderHTTPErrorIsUnknownCostAndDropsBody(t *testing.T) {
	rec, server := newOpenAIServer(t, "")
	rec.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"bad key sk-summary-secret"}}`)
	}
	provider, err := New(testConfig(server.URL), WithGetenv(func(string) string { return "sk-summary-secret" }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result := provider.Complete(context.Background(), []byte(`{"messages":[]}`))
	if result.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q", result.Phase)
	}
	if result.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("status = %d", result.HTTPStatus)
	}
	if result.CostMinor != nil {
		t.Fatalf("cost = %v, want nil for a failed call", result.CostMinor)
	}
	if result.Body != nil {
		t.Fatalf("failed response body must not be retained: %s", result.Body)
	}
	if strings.Contains(result.Err.Error(), "sk-") {
		t.Fatalf("error leaked key material: %v", result.Err)
	}
}

func TestProviderNoUsageMeansUnknownCost(t *testing.T) {
	rec, server := newOpenAIServer(t, "")
	rec.handler = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}
	provider, err := New(testConfig(server.URL), WithGetenv(func(string) string { return "sk-test" }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result := provider.Complete(context.Background(), []byte(`{}`))
	if result.Phase != PhaseCompleted {
		t.Fatalf("phase = %q", result.Phase)
	}
	if result.UsagePresent {
		t.Fatal("usage must be absent")
	}
	if result.CostMinor != nil {
		t.Fatalf("cost = %v, want nil (unknown)", result.CostMinor)
	}
}

func TestProviderRedirectNotFollowed(t *testing.T) {
	var targetCalls int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalls++
		_, _ = io.WriteString(w, `{}`)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	provider, err := New(testConfig(redirector.URL), WithGetenv(func(string) string { return "sk-test" }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result := provider.Complete(context.Background(), []byte(`{}`))
	if result.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q", result.Phase)
	}
	if result.ErrorClass != ErrorClassRedirect {
		t.Fatalf("class = %q, want redirect", result.ErrorClass)
	}
	if targetCalls != 0 {
		t.Fatalf("redirect target received %d call(s)", targetCalls)
	}
}

func TestValidateBaseURL(t *testing.T) {
	cases := []struct {
		url string
		ok  bool
	}{
		{"https://api.deepseek.com", true},
		{"https://api.deepseek.com/anthropic", true},
		{"http://127.0.0.1:8080", true},
		{"http://localhost:8080", true},
		{"http://[::1]:8080", true},
		{"http://api.deepseek.com", false},
		{"ftp://api.deepseek.com", false},
		{"api.deepseek.com", false},
		{"https://user:pass@api.deepseek.com", false},
		{"https://api.deepseek.com?x=1", false},
		{"https://api.deepseek.com#frag", false},
	}
	for _, tc := range cases {
		err := ValidateBaseURL(tc.url)
		if tc.ok && err != nil {
			t.Errorf("ValidateBaseURL(%q) = %v, want nil", tc.url, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("ValidateBaseURL(%q) = nil, want an error", tc.url)
		}
	}
}

func TestNormalizeProtocol(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ProtocolOpenAI},
		{"openai", ProtocolOpenAI},
		{"OpenAI", ProtocolOpenAI},
		{"anthropic", ProtocolAnthropic},
		{"ANTHROPIC", ProtocolAnthropic},
	} {
		got, err := NormalizeProtocol(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeProtocol(%q) = %q, %v", tc.in, got, err)
		}
	}
	if _, err := NormalizeProtocol("grpc"); err == nil {
		t.Fatal("unknown protocol must be rejected")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	base := testConfig("https://api.deepseek.com")
	badProtocol := base
	badProtocol.Protocol = "grpc"
	if _, err := New(badProtocol); err == nil {
		t.Fatal("bad protocol accepted")
	}
	badEnv := base
	badEnv.APIKeyEnv = "1 BAD"
	if _, err := New(badEnv); err == nil {
		t.Fatal("bad env name accepted")
	}
	badScale := base
	badScale.MinorUnitScale = 0
	if _, err := New(badScale); err == nil {
		t.Fatal("zero minor unit scale accepted")
	}
	badPrice := base
	badPrice.Price.InputPerMillion = -1
	if _, err := New(badPrice); err == nil {
		t.Fatal("negative price accepted")
	}
}

func TestProviderEndpointForAnthropicBase(t *testing.T) {
	cfg := testConfig("https://api.deepseek.com/anthropic")
	cfg.Protocol = ProtocolAnthropic
	provider, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := provider.Endpoint(); got != "https://api.deepseek.com/anthropic/v1/messages" {
		t.Fatalf("endpoint = %q", got)
	}
}

func TestProviderAnthropicDefaultBaseURL(t *testing.T) {
	provider, err := New(Config{
		Protocol:       ProtocolAnthropic,
		Model:          DefaultModel,
		APIKeyEnv:      DefaultAPIKeyEnv,
		Timeout:        time.Second,
		MinorUnitScale: 1_000_000,
		Price:          DefaultPrice(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := provider.Endpoint(); got != "https://api.deepseek.com/anthropic/v1/messages" {
		t.Fatalf("endpoint = %q", got)
	}
}
