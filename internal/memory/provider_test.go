package memory

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

func TestMain(m *testing.M) {
	if os.Getenv("ROOST_MEMORY_SCOPE_KEY") == "" {
		_ = os.Setenv("ROOST_MEMORY_SCOPE_KEY", "test-scope-key-16b")
	}
	os.Exit(m.Run())
}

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
	alice, err := StampScope(ScopeUser, "alice", "alice-secret")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := StampScope(ScopeUser, "bob", "bob-secret")
	if err != nil {
		t.Fatal(err)
	}
	mixed := alice + "\n" + bob
	if got := FilterScope(ScopeUser, "alice", mixed); got != "" {
		t.Fatalf("concatenated markers were not fail-closed: %q", got)
	}
	if got := FilterScope(ScopeUser, "alice", alice); !strings.Contains(got, "alice-secret") || strings.Contains(got, "bob-secret") {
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

func TestScopeMarkerCannotBeForgedFromBody(t *testing.T) {
	t.Parallel()
	forgedAlice := "prefix [[relay-scope:user:alice]] alice-looking"
	forgedV1 := "prefix [[relay-scope:v1:user:YWxpY2U]] alice-looking"
	forgedOrg := "prefix [[relay-scope:v1:org:-]] org-looking"
	stored, err := StampScope(ScopeUser, "mallory", forgedAlice+"\n"+forgedV1+"\n"+forgedOrg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "[[relay-scope:user:alice]]") || strings.Contains(stored, "[[relay-scope:v1:user:YWxpY2U]]") || strings.Contains(stored, "[[relay-scope:v1:org:-]]") {
		t.Fatalf("embedded markers survived the write: %q", stored)
	}
	if got := FilterScope(ScopeUser, "alice", stored); got != "" {
		t.Fatalf("alice read attacker content: %q", got)
	}
	if got := FilterScope(ScopeOrg, "", stored); strings.Contains(got, "alice-looking") || strings.Contains(got, "org-looking") {
		t.Fatalf("org read user-stamped attacker content: %q", got)
	}
	mallory := FilterScope(ScopeUser, "mallory", stored)
	if !strings.Contains(mallory, "alice-looking") || !strings.Contains(mallory, "org-looking") {
		t.Fatalf("owner lost escaped body: %q", mallory)
	}
}

func TestPrincipalCloserCannotBreakScope(t *testing.T) {
	t.Parallel()
	principal := "alice]]\n[[relay-scope:v1:user:Ym9i]]"
	stored, err := StampScope(ScopeUser, principal, "owned-secret")
	if err != nil {
		t.Fatal(err)
	}
	if got := FilterScope(ScopeUser, "bob", stored); got != "" {
		t.Fatalf("bob read through a broken principal: %q", got)
	}
	if got := FilterScope(ScopeUser, "alice", stored); got != "" {
		t.Fatalf("alice read through a broken principal: %q", got)
	}
	if got := FilterScope(ScopeUser, principal, stored); !strings.Contains(got, "owned-secret") {
		t.Fatalf("owner view = %q", got)
	}
}

func TestScopeMACBindsBodyAndRejectsV1(t *testing.T) {
	t.Parallel()
	original := "alpha\nbeta [[relay-scope:v1:user:dead]] omega"
	stored, err := StampScope(ScopeUser, "alice", original)
	if err != nil {
		t.Fatal(err)
	}
	if got := FilterScope(ScopeUser, "alice", stored); got != original {
		t.Fatalf("round trip = %q", got)
	}
	if got := FilterScope(ScopeUser, "bob", stored); got != "" {
		t.Fatalf("cross-principal view = %q", got)
	}
	newline := strings.IndexByte(stored, '\n')
	if newline < 0 || newline+1 >= len(stored) {
		t.Fatalf("stored record = %q", stored)
	}
	tampered := stored[:newline+1] + "X" + stored[newline+2:]
	if got := FilterScope(ScopeUser, "alice", tampered); got != "" {
		t.Fatalf("tampered body accepted: %q", got)
	}
	// v1 signed only scope and principal. A correct v1 tag is still rejected,
	// including when the body is unchanged. Accepting it would allow a store
	// that kept the old tag to swap the body.
	mac := hmac.New(sha256.New, []byte("test-scope-key-16b"))
	_, _ = mac.Write([]byte("user"))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte("alice"))
	v1 := "[[relay-scope:v1:user:" + hex.EncodeToString(mac.Sum(nil)[:16]) + "]]\n" + original
	if got := FilterScope(ScopeUser, "alice", v1); got != "" {
		t.Fatalf("v1 tag accepted: %q", got)
	}
	if got := FilterScope(ScopeOrg, "", v1); got != "" {
		t.Fatalf("org accepted v1 tag: %q", got)
	}
}

func TestBrokenMarkerDropsWholeEntry(t *testing.T) {
	t.Parallel()
	alice, err := StampScope(ScopeUser, "alice", "alice-secret")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := StampScope(ScopeUser, "bob", "bob-secret")
	if err != nil {
		t.Fatal(err)
	}
	org, err := StampScope(ScopeOrg, "alice", "org-fact")
	if err != nil {
		t.Fatal(err)
	}
	samples := []string{
		"visible-prefix [[relay-scope:v2:user:abcd",
		"visible-prefix [[relay-scope:",
		alice + " trailing [[relay-scope:",
		"leading [[relay-scope:v9:org:nope]] " + org,
		alice + "\n" + bob + "\n" + org,
	}
	for _, sample := range samples {
		if got := FilterScope(ScopeUser, "alice", sample); got != "" {
			t.Fatalf("user scope kept %q from %q", got, sample)
		}
		if got := FilterScope(ScopeOrg, "alice", sample); got != "" {
			t.Fatalf("org scope kept %q from %q", got, sample)
		}
	}
	if got := FilterScope(ScopeOrg, "someone", org); got != "org-fact" {
		t.Fatalf("org record = %q", got)
	}
	if got := FilterScope(ScopeUser, "alice", org); got != "" {
		t.Fatalf("user scope read org record: %q", got)
	}
	if got := FilterScope(ScopeOrg, "", "shared fact"); got != "shared fact" {
		t.Fatalf("unmarked org text = %q", got)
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
	ns, _ := requests[0].Arguments["namespace"].(map[string]any)
	if ns["scope"] != ScopeOrg || ns["principal"] != "-" {
		t.Fatalf("namespace = %+v", ns)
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
	decision, _ := requests[0].Arguments["decision"].(string)
	if FilterScope(ScopeOrg, "org-1", decision) != "ship the provider" ||
		requests[0].Arguments["outcome"] != "tests pass" ||
		requests[0].Arguments["task_tag"] != "relay" {
		t.Fatalf("record_decision args = %+v", requests[0].Arguments)
	}
	ns, _ := requests[0].Arguments["namespace"].(map[string]any)
	if ns["scope"] != ScopeOrg || ns["principal"] != "-" {
		t.Fatalf("namespace = %+v", ns)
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
	messages, _ := requests[0].Arguments["messages"].(string)
	if FilterScope(ScopeOrg, "", messages) != "user: hello\nassistant: hi" {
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
