package gateway_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

// memoryModelDecidedConfig enables model-decided memory with the documented
// default session requirement.
func memoryModelDecidedConfig(server *memoryTestServer, requireSession bool) func(*config.Config) {
	return func(cfg *config.Config) {
		memoryGatewayConfig(server, true, true, config.MemoryWriteModeRecordDecision)(cfg)
		cfg.Memory.Mode = config.MemoryModeModelDecided
		cfg.Memory.RequireSession = requireSession
		cfg.ACP.SessionHeader = "X-Roost-Session"
	}
}

// memoryOnlyToolRegistry is a priced registry whose only provider is memory.
// The memory tools are free, so they must still be advertised and never billed.
func memoryOnlyToolRegistry(t *testing.T, server *memoryTestServer) *tools.Registry {
	t.Helper()
	provider, err := memory.NewProvider(memory.ProviderOptions{Client: memoryClientFor(t, server), Scope: memory.ScopeOrg})
	if err != nil {
		t.Fatalf("memory.NewProvider: %v", err)
	}
	registry, err := tools.New(tools.Options{
		Providers:        []tools.Provider{provider},
		EnabledProviders: []string{memory.ProviderName},
		FreeTools:        memory.ToolNames(),
		Pricing: map[string]tools.Price{
			"search": {Unit: tools.UnitCall, UnitPriceMicro: 7000, ProviderCostMicro: 750},
		},
	})
	if err != nil {
		t.Fatalf("tools.New: %v", err)
	}
	return registry
}

func TestMemoryModelDecidedNoSessionNoToolsOrAutoMemory(t *testing.T) {
	t.Parallel()
	server := newMemoryTestServer(t)
	bodies := make(chan []byte, 1)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryModelDecidedConfig(server, true),
		memoryClient:    memoryClientFor(t, server),
		toolsRegistry:   memoryOnlyToolRegistry(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	response, body := h.chat(chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	forwarded := waitBody(t, bodies)
	for _, name := range memory.ToolNames() {
		if strings.Contains(string(forwarded), name) {
			t.Fatalf("no-session request advertised %s: %s", name, forwarded)
		}
	}
	for _, name := range requestTools(t, string(forwarded)) {
		if name == memory.ToolSearchMemory || name == memory.ToolMemoryWrite || name == memory.ToolMemorySkip {
			t.Fatalf("no-session request advertised memory tool %q", name)
		}
	}
	// model_decided disables BOTH auto paths: no retrieval and no post-response
	// write may happen without an explicit model tool call.
	time.Sleep(100 * time.Millisecond)
	if calls := server.toolCalls(); len(calls) != 0 {
		t.Fatalf("no-session model_decided request made memory calls: %+v", calls)
	}
	if server.initializeCount() != 0 {
		t.Fatalf("no-session request initialized MCP %d times", server.initializeCount())
	}
}

func TestMemoryModelDecidedSessionModelCallsSearchAndWrite(t *testing.T) {
	t.Parallel()
	server := newMemoryTestServer(t)
	h := newHarness(t, harnessOptions{
		mutateConfig:  memoryModelDecidedConfig(server, true),
		memoryClient:  memoryClientFor(t, server),
		toolsRegistry: memoryOnlyToolRegistry(t, server),
	})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", memory.ToolMemorySearch, `{"query":"deploy history"}`))
	h.upstreams[0].PushScenario(toolCallScenario("call_write", memory.ToolMemoryWrite, `{"kind":"decision","decision":"use blue-green","outcome":"no downtime"}`))
	h.upstreams[0].PushScenario(finalScenario("final answer"))

	response, body := h.chat(chatRequestBody(64), map[string]string{"X-Roost-Session": "session-memory-1"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "final answer") {
		t.Fatalf("client missed the final answer: %s", body)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 3 {
		t.Fatalf("upstream requests = %d, want 3", len(requests))
	}
	advertised := requestTools(t, requests[0].Body)
	for _, want := range memory.ToolNames() {
		found := false
		for _, name := range advertised {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("session request did not advertise %s: %v", want, advertised)
		}
	}
	if !strings.Contains(requests[1].Body, testMemoryText) {
		t.Fatalf("search result was not returned to the model: %s", requests[1].Body)
	}
	if !strings.Contains(requests[1].Body, `\"ok\":true`) {
		t.Fatalf("search tool result missing: %s", requests[1].Body)
	}

	calls := server.toolCalls()
	if len(calls) != 2 {
		t.Fatalf("memory MCP calls = %+v, want search + one decision write", calls)
	}
	if calls[0].Name != memory.ToolSearchMemory || calls[1].Name != memory.ToolRecordDecision {
		t.Fatalf("memory MCP calls = %+v", calls)
	}
	decision, _ := calls[1].Arguments["decision"].(string)
	if memory.FilterScope(memory.ScopeOrg, "", decision) != "use blue-green" {
		t.Fatalf("decision = %q", decision)
	}
	if _, ok := calls[1].Arguments["messages"]; ok {
		t.Fatal("decision write used remember")
	}

	// No automatic post-response write: the call count stays exactly two.
	time.Sleep(100 * time.Millisecond)
	if calls := server.toolCalls(); len(calls) != 2 {
		t.Fatalf("model_decided still auto-wrote memory: %+v", calls)
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d", len(plans))
	}
	if len(plans[0].ToolCharges) != 0 {
		t.Fatalf("free memory tools produced charges: %+v", plans[0].ToolCharges)
	}
}

func TestMemoryModelDecidedSearchToolFailureIsFailOpen(t *testing.T) {
	t.Parallel()
	server := newMemoryTestServer(t)
	server.setStatus(memory.ToolSearchMemory, http.StatusInternalServerError)
	h := newHarness(t, harnessOptions{
		mutateConfig:  memoryModelDecidedConfig(server, true),
		memoryClient:  memoryClientFor(t, server),
		toolsRegistry: memoryOnlyToolRegistry(t, server),
	})
	h.upstreams[0].PushScenario(toolCallScenario("call_search", memory.ToolMemorySearch, `{"query":"fail"}`))
	h.upstreams[0].PushScenario(finalScenario("answered without memory"))

	response, body := h.chat(chatRequestBody(64), map[string]string{"X-Roost-Session": "session-memory-fail"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "answered without memory") {
		t.Fatalf("client missed the final answer: %s", body)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) < 2 {
		t.Fatalf("upstream requests = %d", len(requests))
	}
	if !strings.Contains(requests[1].Body, memory.ErrorCodeMCPHTTPStatus) {
		t.Fatalf("follow-up lacks the stable memory error code: %s", requests[1].Body)
	}
	if strings.Contains(requests[1].Body, "cm_test_token") {
		t.Fatal("tool result leaked the memory token")
	}
}

func TestMemoryModelDecidedRequireSessionFalseAdvertisesWithoutSession(t *testing.T) {
	t.Parallel()
	server := newMemoryTestServer(t)
	bodies := make(chan []byte, 1)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryModelDecidedConfig(server, false),
		memoryClient:    memoryClientFor(t, server),
		toolsRegistry:   memoryOnlyToolRegistry(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	h.upstreams[0].PushScenario(finalScenario("no tool needed"))
	response, body := h.chat(chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	forwarded := waitBody(t, bodies)
	names := requestTools(t, string(forwarded))
	found := false
	for _, name := range names {
		if name == memory.ToolMemorySearch {
			found = true
		}
	}
	if !found {
		t.Fatalf("require_session=false did not advertise memory tools: %v", names)
	}
}

func TestMemoryAutoModeKeepsAutomaticRetrieveAndWrite(t *testing.T) {
	t.Parallel()
	server := newMemoryTestServer(t)
	h := newHarness(t, harnessOptions{
		mutateConfig:    memoryGatewayConfig(server, true, true, config.MemoryWriteModeRecordDecision),
		memoryClient:    memoryClientFor(t, server),
		upstreamHandler: captureUpstream(upstreamMock(), make(chan []byte, 1)),
	})
	response, body := h.chat(chatRequestBody(64), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	write := server.waitWrite(t)
	if write.Name != memory.ToolRecordDecision {
		t.Fatalf("auto write = %q", write.Name)
	}
	calls := server.toolCalls()
	if len(calls) != 2 || calls[0].Name != memory.ToolSearchMemory || calls[1].Name != memory.ToolRecordDecision {
		t.Fatalf("auto mode calls = %+v, want search + record_decision", calls)
	}
}

func TestMemoryModelDecidedWritesOnlyWhatTheModelCalls(t *testing.T) {
	t.Parallel()
	server := newMemoryTestServer(t)
	h := newHarness(t, harnessOptions{
		mutateConfig:  memoryModelDecidedConfig(server, true),
		memoryClient:  memoryClientFor(t, server),
		toolsRegistry: memoryOnlyToolRegistry(t, server),
	})
	h.upstreams[0].PushScenario(toolCallScenario("call_write", memory.ToolMemoryWrite, `{"kind":"decision","decision":"keep only the decision","outcome":"recorded"}`))
	h.upstreams[0].PushScenario(toolCallScenario("call_write_2", memory.ToolMemoryWrite, `{"kind":"remember","conversation":"user: only decision should be written"}`))
	h.upstreams[0].PushScenario(finalScenario("done"))
	response, body := h.chat(chatRequestBody(64), map[string]string{"X-Roost-Session": "session-memory-decision"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	calls := server.toolCalls()
	if len(calls) != 2 {
		t.Fatalf("memory calls = %+v", calls)
	}
	if calls[0].Name != memory.ToolRecordDecision {
		t.Fatalf("first write = %q, want record_decision", calls[0].Name)
	}
	// No automatic record_decision was added: the two calls are exactly the
	// model's decision and remember calls.
	if calls[1].Name != memory.ToolRemember {
		t.Fatalf("second write = %q, want remember", calls[1].Name)
	}
	if _, ok := calls[0].Arguments["messages"]; ok {
		t.Fatal("decision write used remember")
	}
	encoded, _ := json.Marshal(calls)
	if strings.Contains(string(encoded), "cm_test_token") {
		t.Fatal("memory call leaked the token")
	}
}
