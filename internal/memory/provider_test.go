package memory

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

func newProviderTestClient(t *testing.T, mock *mockMCP) *Client {
	t.Helper()
	server := httptest.NewServer(mock)
	t.Cleanup(server.Close)
	client, err := NewClient(ClientConfig{
		MCPURL:          server.URL,
		RetrieveTimeout: time.Second,
		WriteTimeout:    time.Second,
		Limit:           3,
		MaxTokens:       128,
	}, WithTokenSource(StaticTokenSource{TokenValue: "cm_provider_token"}))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

func newProviderForTest(t *testing.T, mock *mockMCP, maxOutput int) *Provider {
	t.Helper()
	provider, err := NewProvider(ProviderOptions{
		Client:         newProviderTestClient(t, mock),
		MaxOutputChars: maxOutput,
		Scope:          ScopeOrg,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return provider
}

func decodeToolContent(t *testing.T, result tools.Result) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(result.Content, &payload); err != nil {
		t.Fatalf("tool content is not JSON: %v: %s", err, result.Content)
	}
	return payload
}

func TestUserScopeHidesOtherUsersAndUnmarkedMemory(t *testing.T) {
	t.Parallel()
	alice := StampScope(ScopeUser, "alice", "alice-secret")
	bob := StampScope(ScopeUser, "bob", "bob-secret")
	mixed := alice + "\n" + bob
	got := FilterScope(ScopeUser, "alice", mixed)
	if strings.Contains(got, "bob-secret") || !strings.Contains(got, "alice-secret") {
		t.Fatalf("alice view = %q", got)
	}
	if unmarked := FilterScope(ScopeUser, "alice", "org-wide fact"); unmarked != "" {
		t.Fatalf("unmarked memory leaked into user scope: %q", unmarked)
	}
	if org := FilterScope(ScopeOrg, "alice", mixed); strings.Contains(org, "alice-secret") || strings.Contains(org, "bob-secret") {
		t.Fatalf("org scope returned private memory: %q", org)
	}
	if org := FilterScope(ScopeOrg, "alice", "shared fact"); org != "shared fact" {
		t.Fatalf("org scope dropped unmarked memory: %q", org)
	}
}

func TestProviderDefinitions(t *testing.T) {
	t.Parallel()
	provider, err := NewProvider(ProviderOptions{Client: newProviderTestClient(t, &mockMCP{})})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if provider.Name() != ProviderName || ProviderName != "memory" {
		t.Fatalf("provider name = %q", provider.Name())
	}
	defs := provider.Definitions()
	if len(defs) != 3 {
		t.Fatalf("definitions = %d, want 3", len(defs))
	}
	want := []string{ToolMemorySearch, ToolMemoryWrite, ToolMemorySkip}
	for i, def := range defs {
		if def.Name != want[i] {
			t.Fatalf("definition %d = %q, want %q", i, def.Name, want[i])
		}
		if def.Description == "" || def.Schema == nil {
			t.Fatalf("definition %q lacks a description or schema", def.Name)
		}
	}
	if names := ToolNames(); strings.Join(names, ",") != "memory_search,memory_write,memory_skip" {
		t.Fatalf("ToolNames = %v", names)
	}
	search := defs[0].Schema["properties"].(map[string]any)["query"].(map[string]any)
	if search["type"] != "string" {
		t.Fatalf("query schema = %+v", search)
	}
	if _, err := NewProvider(ProviderOptions{}); err == nil {
		t.Fatal("NewProvider(nil client) error = nil")
	}
}

func TestProviderSearchCallsMCPAndReturnsBoundedJSON(t *testing.T) {
	t.Parallel()
	mock := &mockMCP{}
	provider := newProviderForTest(t, mock, 100)
	result, err := provider.Execute(context.Background(), tools.Call{
		Name:  ToolMemorySearch,
		Input: json.RawMessage(`{"query":"how do we deploy?","limit":3}`),
		OrgID: "org-1",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Billable || result.Usage.Calls != 1 || result.ErrorCode != "" {
		t.Fatalf("result metadata = %+v", result)
	}
	payload := decodeToolContent(t, result)
	if payload["ok"] != true || payload["tool"] != ToolMemorySearch {
		t.Fatalf("payload = %+v", payload)
	}
	if text, _ := payload["results"].(string); !strings.Contains(text, "deployment runbook") {
		t.Fatalf("results = %q", payload["results"])
	}
	if int(payload["count"].(float64)) != 2 {
		t.Fatalf("count = %v", payload["count"])
	}
	requests := mock.toolRequests()
	if len(requests) != 1 || requests[0].ToolName != ToolSearchMemory {
		t.Fatalf("MCP calls = %+v", requests)
	}
	if query := requests[0].Arguments["query"]; query != "how do we deploy?" {
		t.Fatalf("query = %v", query)
	}
}

func TestProviderSearchOutputIsBound(t *testing.T) {
	t.Parallel()
	mock := &mockMCP{toolText: strings.Repeat("x", 5000)}
	provider := newProviderForTest(t, mock, 120)
	result, err := provider.Execute(context.Background(), tools.Call{
		Name:  ToolMemorySearch,
		Input: json.RawMessage(`{"query":"large"}`),
		OrgID: "org-1",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	payload := decodeToolContent(t, result)
	text, _ := payload["results"].(string)
	if got := len([]rune(text)); got > 120 {
		t.Fatalf("bounded text length = %d, want <= 120", got)
	}
	if !strings.Contains(text, "truncated") {
		t.Fatalf("bounded text has no truncation marker: %q", text)
	}
}

func TestProviderWriteDecision(t *testing.T) {
	t.Parallel()
	mock := &mockMCP{}
	provider := newProviderForTest(t, mock, 0)
	result, err := provider.Execute(context.Background(), tools.Call{
		Name:  ToolMemoryWrite,
		Input: json.RawMessage(`{"kind":"decision","decision":"ship the provider","outcome":"tests pass","task_tag":"relay"}`),
		OrgID: "org-1",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Billable || result.Usage.Calls != 1 || result.ErrorCode != "" {
		t.Fatalf("result metadata = %+v", result)
	}
	payload := decodeToolContent(t, result)
	if payload["ok"] != true || payload["kind"] != MemoryWriteKindDecision {
		t.Fatalf("payload = %+v", payload)
	}
	requests := mock.toolRequests()
	if len(requests) != 1 || requests[0].ToolName != ToolRecordDecision {
		t.Fatalf("MCP calls = %+v", requests)
	}
	if requests[0].Arguments["decision"] != "ship the provider" ||
		requests[0].Arguments["outcome"] != "tests pass" ||
		requests[0].Arguments["task_tag"] != "relay" {
		t.Fatalf("record_decision args = %+v", requests[0].Arguments)
	}
}

func TestProviderWriteRemember(t *testing.T) {
	t.Parallel()
	mock := &mockMCP{}
	provider := newProviderForTest(t, mock, 0)
	result, err := provider.Execute(context.Background(), tools.Call{
		Name:  ToolMemoryWrite,
		Input: json.RawMessage(`{"kind":"remember","conversation":"user: hello\nassistant: hi"}`),
		OrgID: "org-1",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.ErrorCode != "" || result.Billable {
		t.Fatalf("result = %+v", result)
	}
	requests := mock.toolRequests()
	if len(requests) != 1 || requests[0].ToolName != ToolRemember {
		t.Fatalf("MCP calls = %+v", requests)
	}
	if messages, _ := requests[0].Arguments["messages"].(string); messages != "user: hello\nassistant: hi" {
		t.Fatalf("remember messages = %q", messages)
	}
}

func TestProviderSkipDoesNotCallMCP(t *testing.T) {
	t.Parallel()
	mock := &mockMCP{}
	provider := newProviderForTest(t, mock, 0)
	result, err := provider.Execute(context.Background(), tools.Call{Name: ToolMemorySkip, OrgID: "org-1"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Billable || result.Usage.Calls != 1 || result.ErrorCode != "" {
		t.Fatalf("result metadata = %+v", result)
	}
	payload := decodeToolContent(t, result)
	if payload["ok"] != true || payload["skipped"] != true {
		t.Fatalf("payload = %+v", payload)
	}
	if mock.initCount() != 0 || mock.toolCount() != 0 {
		t.Fatalf("skip contacted MCP: init=%d tools=%d", mock.initCount(), mock.toolCount())
	}
}

func TestProviderErrorsAreStableAndContentFree(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		mock      *mockMCP
		call      tools.Call
		wantCode  string
		wantNoMCP bool
	}{
		{
			name:     "mcp tool error",
			mock:     &mockMCP{toolError: true},
			call:     tools.Call{Name: ToolMemorySearch, Input: json.RawMessage(`{"query":"secret prompt text"}`), OrgID: "org-1"},
			wantCode: ErrorCodeMCPTool,
		},
		{
			name:     "empty query",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemorySearch, Input: json.RawMessage(`{"query":"  "}`), OrgID: "org-1"},
			wantCode: tools.ErrorCodeInvalidArguments,
		},
		{
			name:     "bad limit",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemorySearch, Input: json.RawMessage(`{"query":"q","limit":99}`), OrgID: "org-1"},
			wantCode: tools.ErrorCodeInvalidArguments,
		},
		{
			name:     "bad json",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemoryWrite, Input: json.RawMessage(`not-json`), OrgID: "org-1"},
			wantCode: tools.ErrorCodeInvalidArguments,
		},
		{
			name:     "missing org",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemorySearch, Input: json.RawMessage(`{"query":"q"}`)},
			wantCode: ErrorCodeMissingOrg,
		},
		{
			name:     "unknown kind",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemoryWrite, Input: json.RawMessage(`{"kind":"upsert","decision":"x"}`), OrgID: "org-1"},
			wantCode: tools.ErrorCodeInvalidArguments,
		},
		{
			name:     "decision without text",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemoryWrite, Input: json.RawMessage(`{"kind":"decision"}`), OrgID: "org-1"},
			wantCode: tools.ErrorCodeInvalidArguments,
		},
		{
			name:     "remember without text",
			mock:     &mockMCP{},
			call:     tools.Call{Name: ToolMemoryWrite, Input: json.RawMessage(`{"kind":"remember","conversation":"  "}`), OrgID: "org-1"},
			wantCode: tools.ErrorCodeInvalidArguments,
		},
		{
			name:      "unknown tool",
			mock:      &mockMCP{},
			call:      tools.Call{Name: "memory_other", OrgID: "org-1"},
			wantCode:  tools.ErrorCodeUnknownTool,
			wantNoMCP: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newProviderForTest(t, tc.mock, 0)
			result, err := provider.Execute(context.Background(), tc.call)
			if err != nil {
				t.Fatalf("Execute returned a Go error: %v", err)
			}
			if result.ErrorCode != tc.wantCode {
				t.Fatalf("ErrorCode = %q, want %q (content %s)", result.ErrorCode, tc.wantCode, result.Content)
			}
			if result.Billable || result.Usage.Calls != 1 {
				t.Fatalf("failed result metadata = %+v", result)
			}
			payload := decodeToolContent(t, result)
			if payload["ok"] != false {
				t.Fatalf("failure payload = %+v", payload)
			}
			encoded := string(result.Content)
			for _, leaked := range []string{"secret prompt text", "secret memory body", "cm_provider_token"} {
				if strings.Contains(encoded, leaked) {
					t.Fatalf("error content leaked %q: %s", leaked, encoded)
				}
			}
			if tc.wantNoMCP && (tc.mock.initCount() != 0 || tc.mock.toolCount() != 0) {
				t.Fatalf("unknown tool contacted MCP")
			}
		})
	}
}
