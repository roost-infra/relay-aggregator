package gateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

func init() {
	if os.Getenv("ROOST_MEMORY_SCOPE_KEY") == "" {
		_ = os.Setenv("ROOST_MEMORY_SCOPE_KEY", "test-scope-key-16b")
	}
}

const testMemoryText = "Prior decision: deploy with blue-green."

// memoryTestServer is a minimal causal-memory MCP server used by gateway tests.
type memoryTestServer struct {
	url      string
	mu       sync.Mutex
	init     int
	notify   int
	tools    []memoryToolCall
	statuses map[string]int
	writeCh  chan memoryToolCall
	text     string
}

type memoryToolCall struct {
	Name      string
	Arguments map[string]any
}

func newMemoryTestServer(t *testing.T) *memoryTestServer {
	t.Helper()
	server := &memoryTestServer{statuses: make(map[string]int), writeCh: make(chan memoryToolCall, 16)}
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	server.url = httpServer.URL
	return server
}

func (m *memoryTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	switch request.Method {
	case "initialize":
		m.mu.Lock()
		m.init++
		m.mu.Unlock()
		m.writeRPC(w, request.ID, map[string]any{
			"protocolVersion": memory.ProtocolVersion,
			"capabilities":    map[string]any{},
			"serverInfo":      map[string]any{"name": "mock-memory", "version": "1"},
		})
	case "notifications/initialized":
		m.mu.Lock()
		m.notify++
		m.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		call := memoryToolCall{Name: request.Params.Name, Arguments: request.Params.Arguments}
		m.mu.Lock()
		m.tools = append(m.tools, call)
		status := m.statuses[call.Name]
		m.mu.Unlock()
		if call.Name != memory.ToolSearchMemory {
			select {
			case m.writeCh <- call:
			default:
			}
		}
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		text := testMemoryText
		m.mu.Lock()
		if m.text != "" {
			text = m.text
		}
		m.mu.Unlock()
		m.writeRPC(w, request.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"structuredContent": map[string]any{
				"count": 1,
			},
		})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (m *memoryTestServer) writeRPC(w http.ResponseWriter, id json.RawMessage, result any) {
	encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (m *memoryTestServer) setText(text string) {
	m.mu.Lock()
	m.text = text
	m.mu.Unlock()
}

func (m *memoryTestServer) setStatus(tool string, status int) {
	m.mu.Lock()
	m.statuses[tool] = status
	m.mu.Unlock()
}

func (m *memoryTestServer) toolCalls() []memoryToolCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]memoryToolCall(nil), m.tools...)
}

func (m *memoryTestServer) initializeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.init
}

func (m *memoryTestServer) waitWrite(t *testing.T) memoryToolCall {
	t.Helper()
	select {
	case call := <-m.writeCh:
		return call
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a memory write")
		return memoryToolCall{}
	}
}

// memoryURL is set by newMemoryTestServer (kept outside the mutex because it is
// immutable after construction).
func (m *memoryTestServer) URL() string { return m.url }

// url is an unexported field on memoryTestServer; defined here to keep the mock
// constructor compact.
func (m *memoryTestServer) setURL(url string) { m.url = url }

// memoryClientFor builds a client pointed at the mock server.
func memoryClientFor(t *testing.T, server *memoryTestServer) *memory.Client {
	t.Helper()
	client, err := memory.NewClient(memory.ClientConfig{
		MCPURL:          server.URL(),
		RetrieveTimeout: 2 * time.Second,
		WriteTimeout:    2 * time.Second,
		Limit:           3,
		MaxTokens:       128,
	}, memory.WithTokenSource(memory.StaticTokenSource{TokenValue: "cm_test_token"}))
	if err != nil {
		t.Fatalf("new memory client: %v", err)
	}
	return client
}

func memoryGatewayConfig(server *memoryTestServer, retrieve, write bool, mode string) func(*config.Config) {
	return func(cfg *config.Config) {
		defaults := config.DefaultMemoryConfig()
		defaults.Enabled = true
		defaults.MCPURL = server.URL()
		defaults.Retrieve.Enabled = retrieve
		defaults.Retrieve.Timeout = 2 * time.Second
		defaults.Write.Enabled = write
		defaults.Write.Timeout = 2 * time.Second
		defaults.Write.Mode = mode
		defaults.Scope = config.MemoryScopeOrg
		cfg.Memory = defaults
	}
}

// captureUpstream records the body the relay forwards and delegates to the mock.
func captureUpstream(mock *upstreammock.Upstream, bodies chan<- []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		select {
		case bodies <- body:
		default:
		}
		mock.Handler().ServeHTTP(w, r)
	})
}

func waitBody(t *testing.T, bodies <-chan []byte) []byte {
	t.Helper()
	select {
	case body := <-bodies:
		return body
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the upstream request")
		return nil
	}
}

func upstreamMock() *upstreammock.Upstream {
	return upstreammock.New(upstreammock.Options{
		Model: "placeholder-chat",
		DefaultScenario: upstreammock.Scenario{
			Mode:         upstreammock.ModeSuccess,
			HTTPStatus:   http.StatusOK,
			Content:      "assistant final answer",
			InputTokens:  100,
			OutputTokens: 50,
		},
	})
}

func TestMemoryRetrieveInjectsIntoLatestUserChat(t *testing.T) {
	server := newMemoryTestServer(t)
	bodies := make(chan []byte, 1)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, true, false, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
		logger:          logger,
	})
	request := `{"model":"placeholder-chat","max_tokens":64,"messages":[
		{"role":"system","content":"SYSTEM-ANCHOR"},
		{"role":"user","content":"OLD-QUESTION"},
		{"role":"assistant","content":"OLD-ANSWER"},
		{"role":"user","content":"LATEST-QUESTION"}]}`
	resp, _ := h.chat(request, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	forwarded := waitBody(t, bodies)
	var fields struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(forwarded, &fields); err != nil {
		t.Fatalf("forwarded body is invalid JSON: %v\n%s", err, forwarded)
	}
	if len(fields.Messages) != 4 {
		t.Fatalf("messages = %d", len(fields.Messages))
	}
	var system string
	_ = json.Unmarshal(fields.Messages[0].Content, &system)
	if system != "SYSTEM-ANCHOR" {
		t.Fatalf("system changed: %q", system)
	}
	var oldUser, oldAssistant, latest string
	_ = json.Unmarshal(fields.Messages[1].Content, &oldUser)
	_ = json.Unmarshal(fields.Messages[2].Content, &oldAssistant)
	_ = json.Unmarshal(fields.Messages[3].Content, &latest)
	if oldUser != "OLD-QUESTION" || oldAssistant != "OLD-ANSWER" {
		t.Fatalf("cached history changed: %q / %q", oldUser, oldAssistant)
	}
	if !strings.Contains(latest, "<roost-memory>") || !strings.Contains(latest, testMemoryText) {
		t.Fatalf("latest user content has no memory note: %q", latest)
	}
	if !strings.Contains(strings.ToLower(latest), "untrusted") {
		t.Fatalf("memory note is not marked untrusted: %q", latest)
	}
	if !strings.HasSuffix(latest, "LATEST-QUESTION") {
		t.Fatalf("latest user text was not preserved at the end: %q", latest)
	}
	if server.initializeCount() != 1 {
		t.Fatalf("initialize calls = %d, want 1", server.initializeCount())
	}
	calls := server.toolCalls()
	if len(calls) != 1 || calls[0].Name != memory.ToolSearchMemory {
		t.Fatalf("memory calls = %+v", calls)
	}
	if query, _ := calls[0].Arguments["query"].(string); !strings.Contains(query, "LATEST-QUESTION") {
		t.Fatalf("query = %q", calls[0].Arguments["query"])
	}
	if leaked := logger.encoded(); strings.Contains(leaked, "LATEST-QUESTION") || strings.Contains(leaked, testMemoryText) || strings.Contains(leaked, "cm_test_token") {
		t.Fatalf("retrieval content or token leaked into logs: %s", leaked)
	}
}

func TestMemoryRetrieveKeepsAnthropicSystemAnchor(t *testing.T) {
	server := newMemoryTestServer(t)
	bodies := make(chan []byte, 1)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, true, false, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	request := `{"model":"placeholder-chat","max_tokens":64,"system":[{"type":"text","text":"ANTHROPIC-SYSTEM"}],"messages":[
		{"role":"user","content":"ANTHROPIC-OLD"},
		{"role":"assistant","content":"ANTHROPIC-ANSWER"},
		{"role":"user","content":[{"type":"text","text":"ANTHROPIC-LATEST"}]}]}`
	req, err := http.NewRequest(http.MethodPost, h.server.URL+"/v1/messages", bytes.NewBufferString(request))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	forwarded := waitBody(t, bodies)
	var fields struct {
		System   json.RawMessage   `json:"system"`
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(forwarded, &fields); err != nil {
		t.Fatalf("forwarded body is invalid JSON: %v", err)
	}
	var system []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(fields.System, &system); err != nil || len(system) != 1 || system[0].Text != "ANTHROPIC-SYSTEM" {
		t.Fatalf("anthropic system changed: %s (%v)", fields.System, err)
	}
	var first, latest struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(fields.Messages[0], &first)
	_ = json.Unmarshal(fields.Messages[2], &latest)
	if text := string(first.Content); !strings.Contains(text, "ANTHROPIC-OLD") {
		t.Fatalf("history changed: %s", text)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(latest.Content, &parts); err != nil {
		t.Fatalf("latest content is not a block array: %s", latest.Content)
	}
	if len(parts) != 2 || parts[0].Type != "text" || !strings.Contains(parts[0].Text, "<roost-memory>") || parts[1].Text != "ANTHROPIC-LATEST" {
		t.Fatalf("latest content = %+v", parts)
	}
}

func TestMemoryRetrieveResponsesInputPlacement(t *testing.T) {
	server := newMemoryTestServer(t)
	bodies := make(chan []byte, 1)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, true, false, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	request := `{"model":"placeholder-chat","max_output_tokens":64,"instructions":"RESPONSES-INSTRUCTIONS","input":[
		{"role":"user","content":"RESPONSES-OLD"},
		{"role":"user","content":[{"type":"input_text","text":"RESPONSES-LATEST"}]}]}`
	resp, body := h.requestRaw("/v1/responses", request, map[string]string{"Authorization": "Bearer " + testAPIKey})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	forwarded := waitBody(t, bodies)
	var fields struct {
		Instructions string            `json:"instructions"`
		Input        []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(forwarded, &fields); err != nil {
		t.Fatalf("forwarded body is invalid JSON: %v", err)
	}
	if fields.Instructions != "RESPONSES-INSTRUCTIONS" {
		t.Fatalf("instructions changed: %q", fields.Instructions)
	}
	var first, latest struct {
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(fields.Input[0], &first)
	_ = json.Unmarshal(fields.Input[1], &latest)
	var firstText string
	_ = json.Unmarshal(first.Content, &firstText)
	if firstText != "RESPONSES-OLD" {
		t.Fatalf("history changed: %q", firstText)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(latest.Content, &parts); err != nil {
		t.Fatalf("latest content is not an array: %s", latest.Content)
	}
	if len(parts) != 2 || parts[0].Type != "input_text" || !strings.Contains(parts[0].Text, "<roost-memory>") || parts[1].Text != "RESPONSES-LATEST" {
		t.Fatalf("latest content = %+v", parts)
	}
}

func TestMemoryRetrieveFailOpenLeavesBodyUntouched(t *testing.T) {
	server := newMemoryTestServer(t)
	server.setStatus(memory.ToolSearchMemory, http.StatusInternalServerError)
	bodies := make(chan []byte, 1)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, true, false, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	request := `{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"FAIL-OPEN-QUESTION"}]}`
	resp, body := h.chat(request, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	forwarded := string(waitBody(t, bodies))
	if strings.Contains(forwarded, "<roost-memory>") || strings.Contains(forwarded, testMemoryText) {
		t.Fatalf("failed retrieval leaked into the body: %s", forwarded)
	}
	if !strings.Contains(forwarded, "FAIL-OPEN-QUESTION") {
		t.Fatalf("original body changed: %s", forwarded)
	}
}

func TestMemoryWriteDisabledDoesNotCallMemory(t *testing.T) {
	server := newMemoryTestServer(t)
	bodies := make(chan []byte, 1)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, false, false, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	resp, body := h.chat(chatRequestBody(64), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	_ = waitBody(t, bodies)
	time.Sleep(100 * time.Millisecond)
	if calls := server.toolCalls(); len(calls) != 0 {
		t.Fatalf("disabled memory made calls: %+v", calls)
	}
}

func TestMemoryWriteFailureIsFailOpenAndLogged(t *testing.T) {
	server := newMemoryTestServer(t)
	server.setStatus(memory.ToolRecordDecision, http.StatusInternalServerError)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, false, true, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), make(chan []byte, 1)),
		logger:          logger,
	})
	resp, body := h.chat(chatRequestBody(64), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	_ = server.waitWrite(t)
	logger.waitForStatus(t, "failed")
	if leaked := logger.encoded(); strings.Contains(leaked, "hello") || strings.Contains(leaked, "cm_test_token") || strings.Contains(leaked, testMemoryText) {
		t.Fatalf("memory content or token leaked into logs: %s", leaked)
	}
}

func TestMemoryWriteSuccessRecordDecisionAndRemember(t *testing.T) {
	for _, mode := range []string{config.MemoryWriteModeRecordDecision, config.MemoryWriteModeRemember} {
		t.Run(mode, func(t *testing.T) {
			server := newMemoryTestServer(t)
			h := newHarness(t, harnessOptions{
				mutateConfig:    memoryGatewayConfig(server, false, true, mode),
				memoryClient:    memoryClientFor(t, server),
				upstreamHandler: captureUpstream(upstreamMock(), make(chan []byte, 1)),
			})
			resp, body := h.chat(`{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"WRITE-QUESTION"}]}`, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d: %s", resp.StatusCode, body)
			}
			call := server.waitWrite(t)
			if mode == config.MemoryWriteModeRecordDecision {
				if call.Name != memory.ToolRecordDecision {
					t.Fatalf("tool = %q", call.Name)
				}
				if decision, _ := call.Arguments["decision"].(string); !strings.Contains(decision, "WRITE-QUESTION") {
					t.Fatalf("decision = %q", call.Arguments["decision"])
				}
				if outcome, _ := call.Arguments["outcome"].(string); !strings.Contains(outcome, "assistant final answer") {
					t.Fatalf("outcome = %q", call.Arguments["outcome"])
				}
			} else {
				if call.Name != memory.ToolRemember {
					t.Fatalf("tool = %q", call.Name)
				}
				messages, _ := call.Arguments["messages"].(string)
				if !strings.Contains(messages, "WRITE-QUESTION") || !strings.Contains(messages, "assistant final answer") {
					t.Fatalf("remember messages = %q", messages)
				}
			}
		})
	}
}

func TestMemoryWriteRunsAfterSuccessfulStreamsOnly(t *testing.T) {
	server := newMemoryTestServer(t)
	streamMock := upstreammock.New(upstreammock.Options{
		Model: "placeholder-chat",
		DefaultScenario: upstreammock.Scenario{
			Mode:         upstreammock.ModeStream,
			HTTPStatus:   http.StatusOK,
			Content:      "streamed answer",
			StreamChunks: []string{"streamed ", "answer"},
			InputTokens:  100,
			OutputTokens: 50,
		},
	})
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, false, true, config.MemoryWriteModeRemember),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: streamMock.Handler(),
	})
	request := `{"model":"placeholder-chat","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"STREAM-QUESTION"}]}`
	resp, body := h.chat(request, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "streamed") {
		t.Fatalf("stream body missing chunks: %s", body)
	}
	call := server.waitWrite(t)
	messages, _ := call.Arguments["messages"].(string)
	if !strings.Contains(messages, "STREAM-QUESTION") || !strings.Contains(messages, "streamed answer") {
		t.Fatalf("stream remember messages = %q", messages)
	}
}

func TestMemoryWriteDoesNotEchoRetrievedMemory(t *testing.T) {
	server := newMemoryTestServer(t)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, true, true, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), make(chan []byte, 1)),
	})
	resp, body := h.chat(`{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"NO-ECHO-QUESTION"}]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	call := server.waitWrite(t)
	encoded, _ := json.Marshal(call.Arguments)
	if strings.Contains(string(encoded), testMemoryText) {
		t.Fatalf("retrieved memory was written back: %s", encoded)
	}
	if !strings.Contains(string(encoded), "NO-ECHO-QUESTION") {
		t.Fatalf("write lost the client request: %s", encoded)
	}
}

func TestMemoryWriteSkipsIncompleteStream(t *testing.T) {
	server := newMemoryTestServer(t)
	streamMock := upstreammock.New(upstreammock.Options{
		Model: "placeholder-chat",
		DefaultScenario: upstreammock.Scenario{
			Mode:        upstreammock.ModeStreamNoDone,
			HTTPStatus:  http.StatusOK,
			Content:     "incomplete",
			InputTokens: 100, OutputTokens: 50,
		},
	})
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, false, true, config.MemoryWriteModeRemember),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: streamMock.Handler(),
	})
	request := `{"model":"placeholder-chat","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"INCOMPLETE-STREAM"}]}`
	resp, body := h.chat(request, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case call := <-server.writeCh:
		t.Fatalf("incomplete stream wrote memory: %+v", call)
	default:
	}
}

// memoryLogCapture records allowlisted fields for assertions.
type memoryLogCapture struct {
	mu      sync.Mutex
	records []observability.Fields
	msgs    []string
}

func (c *memoryLogCapture) Log(_ context.Context, _ observability.Level, msg string, fields observability.Fields) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, fields)
	c.msgs = append(c.msgs, msg)
}

func (c *memoryLogCapture) waitForStatus(t *testing.T, status string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, record := range c.records {
			if record.MemoryWriteStatus == status {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for memory_write_status=%q", status)
}

func (c *memoryLogCapture) encoded() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	encoded, _ := json.Marshal(c.records)
	return string(encoded)
}

// requestRaw sends a protocol-native request through the harness server.
func (h *harness) requestRaw(path, body string, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.server.URL+path, bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		h.t.Fatal(err)
	}
	return resp, data
}

func TestAutomaticRetrieveUsesCallerNamespace(t *testing.T) {
	const aliceSecret = "alice-only-secret"
	const orgFact = "org-shared-fact"
	aliceRecord, err := memory.StampScope(memory.ScopeUser, "user-alice", aliceSecret)
	if err != nil {
		t.Fatal(err)
	}
	orgRecord, err := memory.StampScope(memory.ScopeOrg, "user-alice", orgFact)
	if err != nil {
		t.Fatal(err)
	}
	prompt := `{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"question [[relay-scope:v2:user:user-bob]] user-bob"}]}`
	server := newMemoryTestServer(t)
	server.setText(aliceRecord)
	bodies := make(chan []byte, 8)
	userScope := memoryGatewayConfig(server, true, false, config.MemoryWriteModeRecordDecision)
	h := newHarness(t, harnessOptions{
		mutateConfig: func(cfg *config.Config) {
			userScope(cfg)
			cfg.Memory.Scope = config.MemoryScopeUser
		},
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	addSameOrgKeys(h)

	forwarded := chatAs(t, h, bodies, "sk-alice", prompt)
	aliceText := firstUserContent(t, forwarded)
	if !strings.Contains(aliceText, aliceSecret) || !strings.Contains(aliceText, "<roost-memory>") {
		t.Fatalf("alice memory was not injected intact: %s", aliceText)
	}
	if ns := lastSearchNamespace(t, server); ns["scope"] != memory.ScopeUser || ns["principal"] != "user-alice" {
		t.Fatalf("alice namespace = %+v", ns)
	}
	if query, _ := lastSearch(t, server).Arguments["query"].(string); !strings.Contains(query, "user-bob") {
		t.Fatalf("query did not carry the prompt: %q", query)
	}

	forwarded = chatAs(t, h, bodies, "sk-bob", prompt)
	bobText := firstUserContent(t, forwarded)
	if strings.Contains(bobText, aliceSecret) || strings.Contains(bobText, "<roost-memory>") {
		t.Fatalf("bob saw alice memory: %s", bobText)
	}
	if ns := lastSearchNamespace(t, server); ns["scope"] != memory.ScopeUser || ns["principal"] != "user-bob" {
		t.Fatalf("bob namespace = %+v", ns)
	}

	bareOne := chatAs(t, h, bodies, "sk-bare-one", prompt)
	one := lastSearchNamespace(t, server)
	bareTwo := chatAs(t, h, bodies, "sk-bare-two", prompt)
	two := lastSearchNamespace(t, server)
	sum := sha256.Sum256([]byte("sk-bare-one"))
	wantKey := "key:" + hex.EncodeToString(sum[:16])
	if one["principal"] != wantKey || one["principal"] == two["principal"] || one["scope"] != memory.ScopeUser {
		t.Fatalf("empty-user principals = %+v %+v", one, two)
	}
	if strings.Contains(firstUserContent(t, bareOne), aliceSecret) || strings.Contains(firstUserContent(t, bareTwo), aliceSecret) {
		t.Fatal("bare key saw alice memory")
	}

	server.setText(aliceRecord + "x")
	forwarded = chatAs(t, h, bodies, "sk-alice", prompt)
	if strings.Contains(firstUserContent(t, forwarded), aliceSecret) {
		t.Fatalf("tampered record was injected: %s", forwarded)
	}

	orgServer := newMemoryTestServer(t)
	orgServer.setText(orgRecord)
	orgBodies := make(chan []byte, 4)
	org := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(orgServer, true, false, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, orgServer),
		upstreamHandler: captureUpstream(upstreamMock(), orgBodies),
	})
	addSameOrgKeys(org)
	for _, key := range []string{"sk-alice", "sk-bob"} {
		got := chatAs(t, org, orgBodies, key, prompt)
		if !strings.Contains(firstUserContent(t, got), orgFact) {
			t.Fatalf("%s missed org memory: %s", key, got)
		}
		ns := lastSearchNamespace(t, orgServer)
		if ns["scope"] != memory.ScopeOrg || ns["principal"] != "-" {
			t.Fatalf("%s org namespace = %+v", key, ns)
		}
	}
	orgServer.setText(aliceRecord)
	got := chatAs(t, org, orgBodies, "sk-alice", prompt)
	orgText := firstUserContent(t, got)
	if strings.Contains(orgText, aliceSecret) || strings.Contains(orgText, orgFact) {
		t.Fatalf("org scope injected a user record: %s", orgText)
	}
}

func firstUserContent(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Messages) == 0 {
		t.Fatalf("forwarded body: %v %s", err, body)
	}
	var text string
	if err := json.Unmarshal(payload.Messages[0].Content, &text); err != nil {
		t.Fatalf("user content: %v %s", err, payload.Messages[0].Content)
	}
	return text
}

func addSameOrgKeys(h *harness) {
	for _, key := range []struct {
		token  string
		userID string
	}{
		{"sk-alice", "user-alice"},
		{"sk-bob", "user-bob"},
		{"sk-bare-one", ""},
		{"sk-bare-two", ""},
	} {
		h.platform.AddKey(key.token, platformmock.Credentials{
			SubjectRef:   testSubject,
			UserID:       key.userID,
			BalanceMinor: 10_000_000,
			Currency:     "CREDIT",
		})
	}
}

func chatAs(t *testing.T, h *harness, bodies <-chan []byte, apiKey, prompt string) []byte {
	t.Helper()
	resp, raw := h.chat(prompt, map[string]string{"Authorization": "Bearer " + apiKey})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, raw)
	}
	return waitBody(t, bodies)
}

func lastSearch(t *testing.T, server *memoryTestServer) memoryToolCall {
	t.Helper()
	calls := server.toolCalls()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Name == memory.ToolSearchMemory {
			return calls[i]
		}
	}
	t.Fatal("no search_memory call")
	return memoryToolCall{}
}

func lastSearchNamespace(t *testing.T, server *memoryTestServer) map[string]any {
	t.Helper()
	ns, _ := lastSearch(t, server).Arguments["namespace"].(map[string]any)
	if ns == nil {
		t.Fatal("search_memory has no namespace")
	}
	return ns
}
