package memory

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

const testServiceSecret = "test-service-secret"

func TestConsoleMinterSignsCanonicalRequest(t *testing.T) {
	type captured struct {
		method      string
		path        string
		body        string
		service     string
		timestamp   string
		nonce       string
		signature   string
		contentType string
	}
	got := make(chan captured, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- captured{
			method:      r.Method,
			path:        r.URL.Path,
			body:        string(body),
			service:     r.Header.Get("X-Roost-Service"),
			timestamp:   r.Header.Get("X-Roost-Timestamp"),
			nonce:       r.Header.Get("X-Roost-Nonce"),
			signature:   r.Header.Get("X-Roost-Signature"),
			contentType: r.Header.Get("Content-Type"),
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"cm_test_token","token_hash":"hash","org_id":"org-1","mcp_url":"https://causal-memory.com/memory/mcp"}`))
	}))
	defer server.Close()

	fixedNow := time.Unix(1700000000, 0).UTC()
	minter, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL:       server.URL + "/console-api",
		ServiceName:   "relay",
		ServiceSecret: testServiceSecret,
	}, WithMinterClock(func() time.Time { return fixedNow }), WithMinterNonce(func() (string, error) {
		return "nonce-123", nil
	}))
	if err != nil {
		t.Fatalf("NewConsoleMinter: %v", err)
	}
	token, err := minter.Mint(context.Background(), "org-1")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if token.Token != "cm_test_token" || token.OrgID != "org-1" || token.TokenHash != "hash" {
		t.Fatalf("minted = %+v", token)
	}

	request := <-got
	if request.method != http.MethodPost {
		t.Fatalf("method = %q", request.method)
	}
	if request.path != "/console-api/internal/v1/products/causal-memory/tokens" {
		t.Fatalf("path = %q", request.path)
	}
	if request.body != `{"org_id":"org-1"}` {
		t.Fatalf("body = %q", request.body)
	}
	if request.service != "relay" || request.timestamp != "1700000000" || request.nonce != "nonce-123" {
		t.Fatalf("hmac headers = %+v", request)
	}
	if request.contentType != "application/json" {
		t.Fatalf("content type = %q", request.contentType)
	}
	digest := sha256.Sum256([]byte(request.body))
	canonical := strings.Join([]string{
		"relay", request.timestamp, request.nonce, http.MethodPost, request.path, hex.EncodeToString(digest[:]),
	}, "\n")
	mac := hmac.New(sha256.New, []byte(testServiceSecret))
	_, _ = mac.Write([]byte(canonical))
	want := hex.EncodeToString(mac.Sum(nil))
	if request.signature != want {
		t.Fatalf("signature = %q, want %q", request.signature, want)
	}
}

func TestConsoleMinterFallsBackToBaseRelativePath(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var secondPath, secondSignature, secondTimestamp, secondNonce string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		call := calls
		if call == 2 {
			secondPath = r.URL.Path
			secondSignature = r.Header.Get("X-Roost-Signature")
			secondTimestamp = r.Header.Get("X-Roost-Timestamp")
			secondNonce = r.Header.Get("X-Roost-Nonce")
		}
		mu.Unlock()
		if call == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"cm_fallback_token","org_id":"org-1"}`))
	}))
	defer server.Close()

	minter, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL: server.URL + "/console-api", ServiceName: "relay", ServiceSecret: testServiceSecret,
	})
	if err != nil {
		t.Fatalf("NewConsoleMinter: %v", err)
	}
	token, err := minter.Mint(context.Background(), "org-1")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if token.Token != "cm_fallback_token" {
		t.Fatalf("token = %+v", token)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if secondPath != "/console-api/internal/v1/products/causal-memory/tokens" {
		t.Fatalf("request path = %q", secondPath)
	}
	body := `{"org_id":"org-1"}`
	digest := sha256.Sum256([]byte(body))
	relative := "/internal/v1/products/causal-memory/tokens"
	canonical := strings.Join([]string{
		"relay", secondTimestamp, secondNonce, http.MethodPost, relative, hex.EncodeToString(digest[:]),
	}, "\n")
	mac := hmac.New(sha256.New, []byte(testServiceSecret))
	_, _ = mac.Write([]byte(canonical))
	if secondSignature != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("fallback signature did not use the base-relative path")
	}
}

func TestConsoleMinterErrorsNeverContainToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"token":"cm_leaked_token","error":"boom"}`))
	}))
	defer server.Close()

	minter, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL:       server.URL,
		ServiceName:   "relay",
		ServiceSecret: testServiceSecret,
	})
	if err != nil {
		t.Fatalf("NewConsoleMinter: %v", err)
	}
	_, mintErr := minter.Mint(context.Background(), "org-1")
	if mintErr == nil {
		t.Fatal("Mint() error = nil, want failure")
	}
	if strings.Contains(mintErr.Error(), "cm_leaked_token") || strings.Contains(mintErr.Error(), "boom") {
		t.Fatalf("error leaked response body: %v", mintErr)
	}
	var adapterErr *Error
	if !errors.As(mintErr, &adapterErr) || adapterErr.Code != ErrorCodeMintHTTPStatus {
		t.Fatalf("error = %#v, want content-free mint status error", mintErr)
	}
}

func TestConsoleMinterUnauthorizedMapping(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	minter, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL: server.URL, ServiceName: "relay", ServiceSecret: testServiceSecret,
	})
	if err != nil {
		t.Fatalf("NewConsoleMinter: %v", err)
	}
	_, err = minter.Mint(context.Background(), "org-1")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v, want ErrUnauthorized", err)
	}
}

func TestConsoleMinterRejectsUnsafeConfig(t *testing.T) {
	if _, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL: "http://console.example.invalid", ServiceName: "relay", ServiceSecret: testServiceSecret,
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("non-loopback http error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL: "https://console.example.invalid", ServiceName: "relay",
	}); !errors.Is(err, ErrMissingServiceKey) {
		t.Fatalf("missing secret error = %v, want ErrMissingServiceKey", err)
	}
	if _, err := NewConsoleMinter(ConsoleMinterConfig{
		BaseURL: "http://127.0.0.1:1234", ServiceName: "relay", ServiceSecret: testServiceSecret,
	}); err != nil {
		t.Fatalf("loopback http should be accepted: %v", err)
	}
}

// fakeMinter counts mints and returns deterministic tokens.
type fakeMinter struct {
	mu     sync.Mutex
	calls  int
	tokens []string
}

func (m *fakeMinter) Mint(context.Context, string) (MintedToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	token := "token"
	if len(m.tokens) > 0 {
		index := m.calls - 1
		if index >= len(m.tokens) {
			index = len(m.tokens) - 1
		}
		token = m.tokens[index]
	}
	return MintedToken{Token: token}, nil
}

func (m *fakeMinter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func TestTokenCacheHitExpiryAndInvalidation(t *testing.T) {
	now := time.Unix(1700000000, 0)
	minter := &fakeMinter{tokens: []string{"t1", "t2", "t3"}}
	cache, err := NewTokenCache(minter, time.Hour, WithTokenCacheClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewTokenCache: %v", err)
	}
	if token, err := cache.Token(context.Background(), "org-1"); err != nil || token != "t1" {
		t.Fatalf("first token = %q, %v", token, err)
	}
	if token, err := cache.Token(context.Background(), "org-1"); err != nil || token != "t1" {
		t.Fatalf("cached token = %q, %v", token, err)
	}
	if minter.count() != 1 {
		t.Fatalf("mints = %d, want 1", minter.count())
	}

	now = now.Add(2 * time.Hour)
	if token, err := cache.Token(context.Background(), "org-1"); err != nil || token != "t2" {
		t.Fatalf("expired token = %q, %v", token, err)
	}
	if minter.count() != 2 {
		t.Fatalf("mints after expiry = %d, want 2", minter.count())
	}

	// A stale token must not evict the current entry.
	cache.Invalidate("org-1", "t1")
	if token, _ := cache.Token(context.Background(), "org-1"); token != "t2" || minter.count() != 2 {
		t.Fatalf("stale invalidation changed token: %q, mints=%d", token, minter.count())
	}
	cache.Invalidate("org-1", "t2")
	if token, _ := cache.Token(context.Background(), "org-1"); token != "t3" || minter.count() != 3 {
		t.Fatalf("invalidation did not refresh: %q, mints=%d", token, minter.count())
	}
}

func TestTokenCacheIsBounded(t *testing.T) {
	now := time.Unix(1700000000, 0)
	minter := &fakeMinter{tokens: []string{"t1", "t2", "t3", "t4"}}
	cache, err := NewTokenCache(minter, time.Hour,
		WithTokenCacheClock(func() time.Time { return now }),
		WithTokenCacheMaxEntries(2),
	)
	if err != nil {
		t.Fatalf("NewTokenCache: %v", err)
	}
	for _, org := range []string{"org-1", "org-2", "org-3"} {
		if _, err := cache.Token(context.Background(), org); err != nil {
			t.Fatalf("Token(%s): %v", org, err)
		}
		now = now.Add(time.Minute)
	}
	// org-1 was the earliest expiring entry and was evicted; the next lookup
	// mints again.
	before := minter.count()
	if _, err := cache.Token(context.Background(), "org-1"); err != nil {
		t.Fatalf("Token(org-1) after eviction: %v", err)
	}
	if minter.count() != before+1 {
		t.Fatalf("mints = %d, want %d", minter.count(), before+1)
	}
}

func TestTokenCacheDeduplicatesConcurrentMints(t *testing.T) {
	minter := &slowMinter{started: make(chan struct{}), release: make(chan struct{})}
	cache, err := NewTokenCache(minter, time.Hour)
	if err != nil {
		t.Fatalf("NewTokenCache: %v", err)
	}
	const workers = 8
	results := make(chan string, workers)
	for i := 0; i < workers; i++ {
		go func() {
			token, _ := cache.Token(context.Background(), "org-1")
			results <- token
		}()
	}
	<-minter.started
	close(minter.release)
	for i := 0; i < workers; i++ {
		if token := <-results; token != "shared" {
			t.Fatalf("token = %q", token)
		}
	}
	if minter.count() != 1 {
		t.Fatalf("mints = %d, want 1", minter.count())
	}
}

type slowMinter struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *slowMinter) Mint(context.Context, string) (MintedToken, error) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
	m.once.Do(func() { close(m.started) })
	<-m.release
	return MintedToken{Token: "shared"}, nil
}

func (m *slowMinter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func TestMCPClientInitializesOnceAndCallsTool(t *testing.T) {
	mock := &mockMCP{}
	server := httptest.NewServer(mock)
	defer server.Close()

	client, err := NewClient(ClientConfig{
		MCPURL:          server.URL + "/memory/mcp",
		RetrieveTimeout: time.Second,
		WriteTimeout:    time.Second,
		Limit:           3,
		MaxTokens:       256,
	}, WithTokenSource(StaticTokenSource{TokenValue: "cm_org_token"}))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	for i := 0; i < 2; i++ {
		result, err := client.Search(context.Background(), "org-1", "how do we deploy?")
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if result.Text != "deployment runbook" || result.Count != 2 || result.Chars == 0 {
			t.Fatalf("result = %+v", result)
		}
	}
	if mock.initCount() != 1 {
		t.Fatalf("initialize calls = %d, want 1", mock.initCount())
	}
	if mock.notificationCount() != 1 {
		t.Fatalf("initialized notifications = %d, want 1", mock.notificationCount())
	}
	if mock.toolCount() != 2 {
		t.Fatalf("tool calls = %d, want 2", mock.toolCount())
	}
	requests := mock.toolRequests()
	if len(requests) != 2 {
		t.Fatalf("recorded tool requests = %d", len(requests))
	}
	last := requests[len(requests)-1]
	if last.Authorization != "Bearer cm_org_token" {
		t.Fatalf("authorization = %q", last.Authorization)
	}
	if last.Method != "tools/call" || last.ToolName != ToolSearchMemory {
		t.Fatalf("rpc = %+v", last)
	}
	if last.Arguments["query"] != "how do we deploy?" || last.Arguments["limit"] != float64(3) || last.Arguments["max_tokens"] != float64(256) {
		t.Fatalf("arguments = %+v", last.Arguments)
	}
	if last.Arguments["detail_level"] != DetailLevel {
		t.Fatalf("detail_level = %v", last.Arguments["detail_level"])
	}
}

func TestMCPClientInvalidatesTokenOn401AndRetries(t *testing.T) {
	mock := &mockMCP{rejectToken: "old-token"}
	server := httptest.NewServer(mock)
	defer server.Close()

	tokens := &rotatingTokenSource{token: "old-token", next: "new-token"}
	client, err := NewClient(ClientConfig{
		MCPURL: server.URL, RetrieveTimeout: time.Second, WriteTimeout: time.Second,
	}, WithTokenSource(tokens))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.Search(context.Background(), "org-1", "query"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if tokens.invalidations != 1 {
		t.Fatalf("invalidations = %d, want 1", tokens.invalidations)
	}
	if mock.lastAuthorization() != "Bearer new-token" {
		t.Fatalf("last authorization = %q", mock.lastAuthorization())
	}
}

func TestMCPClientInvalidatesToolTokenOn401(t *testing.T) {
	mock := &mockMCP{rejectToolToken: "old-token"}
	server := httptest.NewServer(mock)
	defer server.Close()
	tokens := &rotatingTokenSource{token: "old-token", next: "new-token"}
	client, err := NewClient(ClientConfig{
		MCPURL: server.URL, RetrieveTimeout: time.Second, WriteTimeout: time.Second,
	}, WithTokenSource(tokens))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.Search(context.Background(), "org-1", "query"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if tokens.invalidations != 1 {
		t.Fatalf("invalidations = %d, want 1", tokens.invalidations)
	}
	if mock.initCount() != 1 {
		t.Fatalf("initialize calls = %d, want 1", mock.initCount())
	}
}

func TestMCPClientErrorsAreContentFree(t *testing.T) {
	mock := &mockMCP{toolError: true}
	server := httptest.NewServer(mock)
	defer server.Close()
	client, err := NewClient(ClientConfig{
		MCPURL: server.URL, RetrieveTimeout: time.Second, WriteTimeout: time.Second,
	}, WithTokenSource(StaticTokenSource{TokenValue: "cm_secret_token"}))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.Search(context.Background(), "org-1", "secret prompt text")
	if err == nil {
		t.Fatal("Search() error = nil, want RPC error")
	}
	for _, leaked := range []string{"cm_secret_token", "secret prompt text", "secret memory body"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("error leaked %q: %v", leaked, err)
		}
	}
	if !errors.Is(err, ErrToolFailed) {
		t.Fatalf("error = %v, want ErrToolFailed", err)
	}
}

func TestMCPClientRecordsAndRemembers(t *testing.T) {
	mock := &mockMCP{}
	server := httptest.NewServer(mock)
	defer server.Close()
	client, err := NewClient(ClientConfig{
		MCPURL: server.URL, RetrieveTimeout: time.Second, WriteTimeout: time.Second,
	}, WithTokenSource(StaticTokenSource{TokenValue: "cm_org_token"}))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := client.RecordDecision(context.Background(), "org-1", Decision{
		Decision: "ship the adapter", Outcome: "tests pass", Relation: "responded", TaskTag: "relay",
	}); err != nil {
		t.Fatalf("RecordDecision: %v", err)
	}
	if err := client.Remember(context.Background(), "org-1", RememberInput{
		Messages: "user: hello\nassistant: hi",
	}); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	requests := mock.toolRequests()
	if len(requests) != 2 {
		t.Fatalf("tool requests = %d, want 2", len(requests))
	}
	if requests[0].ToolName != ToolRecordDecision || requests[0].Arguments["decision"] != "ship the adapter" {
		t.Fatalf("record_decision = %+v", requests[0])
	}
	if requests[1].ToolName != ToolRemember {
		t.Fatalf("remember = %+v", requests[1])
	}
	if messages, _ := requests[1].Arguments["messages"].(string); messages != "user: hello\nassistant: hi" {
		t.Fatalf("remember messages = %#v", requests[1].Arguments["messages"])
	}
}

func TestMCPClientAcceptsSSEInitialize(t *testing.T) {
	mock := &mockMCP{sse: true}
	server := httptest.NewServer(mock)
	defer server.Close()
	client, err := NewClient(ClientConfig{
		MCPURL: server.URL, RetrieveTimeout: time.Second, WriteTimeout: time.Second,
	}, WithTokenSource(StaticTokenSource{TokenValue: "cm_org_token"}))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.Search(context.Background(), "org-1", "query"); err != nil {
		t.Fatalf("Search with SSE initialize: %v", err)
	}
}

func TestNewClientRejectsUnsafeURL(t *testing.T) {
	if _, err := NewClient(ClientConfig{MCPURL: "http://memory.example.invalid/mcp"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewClient(ClientConfig{MCPURL: "https://memory.example.invalid/mcp", Limit: 1}); err != nil {
		t.Fatalf("https URL should be accepted: %v", err)
	}
}

// mockMCP is a minimal Streamable HTTP MCP server.
type mockMCP struct {
	mu        sync.Mutex
	initCalls int
	notify    int
	tools     int
	requests  []mcpRecorded
	lastAuth  string
	// rejectToken, when set, answers 401 while any request uses it.
	rejectToken string
	// rejectToolToken answers 401 only for tools/call with that token.
	rejectToolToken string
	toolError       bool
	sse             bool
	// toolText overrides the default search result text when non-empty.
	toolText string
}

type mcpRecorded struct {
	Authorization string
	Method        string
	ToolName      string
	Arguments     map[string]any
}

func (m *mockMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &request)
	auth := r.Header.Get("Authorization")
	m.mu.Lock()
	m.lastAuth = auth
	if request.Method == "initialize" {
		m.initCalls++
		m.requests = append(m.requests, mcpRecorded{Authorization: auth, Method: request.Method})
		reject := m.rejectToken != "" && auth == "Bearer "+m.rejectToken
		m.mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		result := map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{},
			"serverInfo":      map[string]any{"name": "mock-memory", "version": "1"},
		}
		m.writeRPC(w, request.ID, result, nil)
		return
	}
	if request.Method == "notifications/initialized" {
		m.notify++
		m.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if request.Method == "tools/call" {
		m.tools++
		m.requests = append(m.requests, mcpRecorded{
			Authorization: auth, Method: request.Method, ToolName: request.Params.Name, Arguments: request.Params.Arguments,
		})
		reject := (m.rejectToken != "" && auth == "Bearer "+m.rejectToken) ||
			(m.rejectToolToken != "" && auth == "Bearer "+m.rejectToolToken)
		toolError := m.toolError
		text := "deployment runbook"
		if m.toolText != "" {
			text = m.toolText
		}
		m.mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if toolError {
			m.writeRPC(w, request.ID, map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": "secret memory body"}},
			}, nil)
			return
		}
		result := map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"structuredContent": map[string]any{
				"count": 2,
			},
		}
		m.writeRPC(w, request.ID, result, nil)
		return
	}
	m.mu.Unlock()
	w.WriteHeader(http.StatusBadRequest)
}

func (m *mockMCP) writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *rpcError) {
	response := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		response["error"] = map[string]any{"code": rpcErr.Code, "message": "secret memory body"}
	} else {
		response["result"] = result
	}
	encoded, _ := json.Marshal(response)
	m.mu.Lock()
	sse := m.sse
	m.mu.Unlock()
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: message\ndata: " + string(encoded) + "\n\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (m *mockMCP) initCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initCalls
}

func (m *mockMCP) notificationCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notify
}

func (m *mockMCP) toolCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tools
}

func (m *mockMCP) toolRequests() []mcpRecorded {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []mcpRecorded
	for _, request := range m.requests {
		if request.Method == "tools/call" {
			out = append(out, request)
		}
	}
	return out
}

func (m *mockMCP) lastAuthorization() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastAuth
}

type rotatingTokenSource struct {
	mu            sync.Mutex
	token         string
	next          string
	invalidations int
}

func (s *rotatingTokenSource) Token(context.Context, string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, nil
}

func (s *rotatingTokenSource) Invalidate(string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidations++
	s.token = s.next
}
