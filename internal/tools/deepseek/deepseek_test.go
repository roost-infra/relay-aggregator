package deepseek

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

const testKey = "sk-deepseek-test-canary-key"

type recordedRequest struct {
	path   string
	auth   string
	body   string
	method string
}

type testServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []recordedRequest
	respond  func(w http.ResponseWriter, r *http.Request, attempt int)
}

func newTestServer(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, attempt int)) *testServer {
	t.Helper()
	s := &testServer{respond: respond}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		s.mu.Lock()
		attempt := len(s.requests)
		s.requests = append(s.requests, recordedRequest{
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			body:   body,
			method: r.Method,
		})
		s.mu.Unlock()
		s.respond(w, r, attempt)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *testServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *testServer) request(i int) recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[i]
}

func newProvider(t *testing.T, baseURL string, timeout time.Duration) *Provider {
	t.Helper()
	provider, err := New(Options{
		BaseURL:      baseURL,
		APIKey:       testKey,
		Timeout:      timeout,
		RetryBackoff: time.Millisecond,
		Sleep:        func(context.Context, time.Duration) bool { return true },
	})
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	return provider
}

func execute(t *testing.T, provider *Provider, name, arguments string) tools.Result {
	t.Helper()
	result, err := provider.Execute(context.Background(), tools.Call{
		ID:    "call-1",
		Name:  name,
		Input: json.RawMessage(arguments),
		Model: "placeholder-chat",
		OrgID: "org-1",
	})
	if err != nil {
		t.Fatalf("execute %s: %v", name, err)
	}
	if len(result.Content) == 0 {
		t.Fatalf("execute %s returned empty content", name)
	}
	return result
}

func TestSearchSuccess(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Go docs","url":"https://go.dev","content":"The Go programming language."}]}`))
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"golang","count":3,"need_content":true}`)
	if !result.Billable || result.Usage.Calls != 1 || result.HTTPStatus != http.StatusOK {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(string(result.Content), `"title":"Go docs"`) {
		t.Fatalf("content = %s", result.Content)
	}
	if server.count() != 1 {
		t.Fatalf("requests = %d, want 1", server.count())
	}
	recorded := server.request(0)
	if recorded.method != http.MethodPost || recorded.path != "/v1/tools/search" {
		t.Fatalf("request = %+v", recorded)
	}
	if recorded.auth != "Bearer "+testKey {
		t.Fatalf("auth header is not the injected bearer token")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(recorded.body), &payload); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if payload["query"] != "golang" || payload["count"] != float64(3) || payload["need_content"] != true {
		t.Fatalf("payload = %v", payload)
	}
}

func TestFetchSuccess(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = w.Write([]byte(`{"title":"Example","content":"page body"}`))
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "fetch", `{"url":"https://example.com/doc"}`)
	if !result.Billable || result.Usage.Calls != 1 {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(string(result.Content), `"content":"page body"`) {
		t.Fatalf("content = %s", result.Content)
	}
	if server.request(0).path != "/v1/tools/fetch" {
		t.Fatalf("path = %q", server.request(0).path)
	}
}

func TestSearchRetriesOnceOn500ThenSucceeds(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, attempt int) {
		if attempt == 0 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"ok"}]}`))
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"retry"}`)
	if !result.Billable {
		t.Fatalf("result = %+v, want billable success", result)
	}
	if server.count() != 2 {
		t.Fatalf("requests = %d, want 2 (one retry)", server.count())
	}
}

func TestSearch500ReturnsErrorResultAfterOneRetry(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		http.Error(w, "boom", http.StatusBadGateway)
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"fail"}`)
	if result.Billable || result.ErrorCode != tools.ErrorCodeUpstream5xx || result.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("result = %+v", result)
	}
	if server.count() != 2 {
		t.Fatalf("requests = %d, want 2", server.count())
	}
	if !strings.Contains(string(result.Content), tools.ErrorCodeUpstream5xx) {
		t.Fatalf("content = %s", result.Content)
	}
}

func TestSearch429RetriesOnce(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"limited"}`)
	if result.Billable || result.ErrorCode != tools.ErrorCodeRateLimited {
		t.Fatalf("result = %+v", result)
	}
	if server.count() != 2 {
		t.Fatalf("requests = %d, want 2", server.count())
	}
}

func TestSearch4xxDoesNotRetry(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		http.Error(w, "bad request", http.StatusBadRequest)
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"bad"}`)
	if result.Billable || result.ErrorCode != tools.ErrorCodeProvider4xx {
		t.Fatalf("result = %+v", result)
	}
	if server.count() != 1 {
		t.Fatalf("requests = %d, want 1 (no retry for 4xx)", server.count())
	}
}

func TestSearchTimeoutReturnsErrorResult(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	provider := newProvider(t, server.server.URL, 20*time.Millisecond)
	result := execute(t, provider, "search", `{"query":"slow"}`)
	if result.Billable || result.ErrorCode != tools.ErrorCodeTimeout {
		t.Fatalf("result = %+v", result)
	}
	if server.count() != 2 {
		t.Fatalf("requests = %d, want 2 (one retry for timeout)", server.count())
	}
}

func TestProviderKeyNeverAppearsInResult(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		http.Error(w, "provider failure", http.StatusInternalServerError)
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"secret"}`)
	if strings.Contains(string(result.Content), testKey) {
		t.Fatalf("result content leaked the provider key")
	}
	for i := 0; i < server.count(); i++ {
		if strings.Contains(server.request(i).body, testKey) {
			t.Fatalf("request body leaked the provider key")
		}
	}
}

func TestSearchContentIsCapped(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 30000)
	payload, err := json.Marshal(map[string]any{
		"results": []map[string]any{
			{"title": "one", "url": "https://example.com/1", "content": long},
			{"title": "two", "url": "https://example.com/2", "content": long},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = w.Write(payload)
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"cap"}`)
	var decoded struct {
		Results []struct {
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(result.Content, &decoded); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	total := 0
	for _, item := range decoded.Results {
		total += len([]rune(item.Content))
	}
	if total > searchContentLimit {
		t.Fatalf("returned content = %d runes, want <= %d", total, searchContentLimit)
	}
}

func TestFetchContentIsCapped(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("b", 50000)
	payload, err := json.Marshal(map[string]any{"title": "big", "content": long})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = w.Write(payload)
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "fetch", `{"url":"https://example.com/big"}`)
	var decoded struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(result.Content, &decoded); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if got := len([]rune(decoded.Content)); got > fetchContentLimit {
		t.Fatalf("fetch content = %d runes, want <= %d", got, fetchContentLimit)
	}
}

func TestInvalidArgumentsDoNotCallProvider(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		t.Errorf("provider should not be called for invalid arguments")
	})
	provider := newProvider(t, server.server.URL, time.Second)
	for _, tc := range []struct {
		name string
		args string
	}{
		{"search", `{"query":"   "}`},
		{"search", `{"query":1}`},
		{"fetch", `{}`},
		{"fetch", `{"url":"ftp://example.com/x"}`},
		{"fetch", `{"url":"http://127.0.0.1/admin"}`},
		{"fetch", `{"url":"http://localhost/admin"}`},
	} {
		result := execute(t, provider, tc.name, tc.args)
		if result.Billable || result.ErrorCode != tools.ErrorCodeInvalidArguments {
			t.Fatalf("%s %s result = %+v", tc.name, tc.args, result)
		}
	}
	if server.count() != 0 {
		t.Fatalf("provider was called %d times", server.count())
	}
}

func TestSearchAcceptsArrayRoot(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = w.Write([]byte(`[{"title":"array root","url":"https://example.com","snippet":"snippet text"}]`))
	})
	provider := newProvider(t, server.server.URL, time.Second)
	result := execute(t, provider, "search", `{"query":"array"}`)
	if !result.Billable || !strings.Contains(string(result.Content), "array root") {
		t.Fatalf("result = %+v content=%s", result, result.Content)
	}
}

func TestUnknownTool(t *testing.T) {
	t.Parallel()
	provider := newProvider(t, "https://api.deepseek.com", time.Second)
	result := execute(t, provider, "ocr", `{}`)
	if result.Billable || result.ErrorCode != tools.ErrorCodeUnknownTool {
		t.Fatalf("result = %+v", result)
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	t.Parallel()
	if _, err := New(Options{BaseURL: "https://api.deepseek.com"}); err == nil {
		t.Fatal("New without an API key succeeded")
	}
}

func TestEndpointDoesNotDuplicateV1(t *testing.T) {
	t.Parallel()
	provider := newProvider(t, "https://api.deepseek.com/v1", time.Second)
	if got := provider.endpoint("/v1/tools/search"); got != "https://api.deepseek.com/v1/tools/search" {
		t.Fatalf("endpoint = %q", got)
	}
	if got := provider.endpoint("/v1/tools/fetch"); got != "https://api.deepseek.com/v1/tools/fetch" {
		t.Fatalf("endpoint = %q", got)
	}
}

func TestFailureResultNeverEmpty(t *testing.T) {
	t.Parallel()
	result := failureResult("search", nil)
	if len(result.Content) == 0 || result.Billable {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(string(result.Content), `"ok":false`) {
		t.Fatalf("content = %s", result.Content)
	}
}
