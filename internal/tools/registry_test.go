package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

type fakeProvider struct {
	name  string
	defs  []wire.ToolDef
	calls int
}

func (p *fakeProvider) Name() string { return p.name }

func (p *fakeProvider) Definitions() []wire.ToolDef { return p.defs }

func (p *fakeProvider) Execute(context.Context, Call) (Result, error) {
	p.calls++
	return Result{Content: []byte(`{"ok":true}`), Usage: Usage{Calls: 1}, Billable: true}, nil
}

func def(name string) wire.ToolDef {
	return wire.ToolDef{
		Name:        name,
		Description: name + " tool",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
	}
}

func TestRegistryDefaultsAndModelPolicy(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("alpha"), def("beta")}}
	registry, err := New(Options{Providers: []Provider{provider}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !registry.Enabled() {
		t.Fatal("registry is not enabled")
	}
	if registry.MaxCallsPerRequest() != DefaultMaxCallsPerRequest {
		t.Fatalf("max calls = %d", registry.MaxCallsPerRequest())
	}
	if registry.MaxRounds() != DefaultMaxRounds {
		t.Fatalf("max rounds = %d", registry.MaxRounds())
	}
	if got := registry.ToolNames(); len(got) != 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Fatalf("tool names = %v", got)
	}
	if !registry.AllowsModel("anything") {
		t.Fatal("empty model list must allow every model")
	}

	filtered, err := New(Options{
		Providers:          []Provider{provider},
		EnabledProviders:   []string{"fake"},
		MaxCallsPerRequest: 3,
		MaxRounds:          2,
		Models:             []string{"allowed-model"},
		ExcludeModels:      []string{"denied-model"},
	})
	if err != nil {
		t.Fatalf("New filtered: %v", err)
	}
	if filtered.MaxCallsPerRequest() != 3 || filtered.MaxRounds() != 2 {
		t.Fatalf("limits = %d/%d", filtered.MaxCallsPerRequest(), filtered.MaxRounds())
	}
	if !filtered.AllowsModel("allowed-model") {
		t.Fatal("allowlisted model rejected")
	}
	if filtered.AllowsModel("other-model") || filtered.AllowsModel("denied-model") {
		t.Fatal("non-allowlisted or denylisted model accepted")
	}
}

func TestRegistryRejectsDuplicateToolNames(t *testing.T) {
	t.Parallel()
	_, err := New(Options{Providers: []Provider{
		&fakeProvider{name: "one", defs: []wire.ToolDef{def("duplicate")}},
		&fakeProvider{name: "two", defs: []wire.ToolDef{def("duplicate")}},
	}})
	if err == nil {
		t.Fatal("duplicate tool name accepted")
	}
}

func TestRegistryRejectsUnknownEnabledProvider(t *testing.T) {
	t.Parallel()
	_, err := New(Options{
		Providers:        []Provider{&fakeProvider{name: "fake", defs: []wire.ToolDef{def("alpha")}}},
		EnabledProviders: []string{"missing"},
	})
	if err == nil {
		t.Fatal("unknown enabled provider accepted")
	}
}

func TestRegistryRejectsModelOverlap(t *testing.T) {
	t.Parallel()
	_, err := New(Options{
		Providers:     []Provider{&fakeProvider{name: "fake", defs: []wire.ToolDef{def("alpha")}}},
		Models:        []string{"m"},
		ExcludeModels: []string{"m"},
	})
	if err == nil {
		t.Fatal("model in both allowlist and denylist accepted")
	}
}

func TestRegistryExecute(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("alpha")}}
	registry, err := New(Options{Providers: []Provider{provider}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := registry.Execute(context.Background(), Call{Name: "alpha"})
	if err != nil || !result.Billable || string(result.Content) != `{"ok":true}` {
		t.Fatalf("result = %+v err = %v", result, err)
	}
	if provider.calls != 1 {
		t.Fatalf("provider calls = %d", provider.calls)
	}
	unknown, err := registry.Execute(context.Background(), Call{Name: "missing"})
	if err != nil {
		t.Fatalf("unknown execute: %v", err)
	}
	if unknown.Billable || unknown.ErrorCode != ErrorCodeUnknownTool {
		t.Fatalf("unknown result = %+v", unknown)
	}
}

func TestInjectToolsClientWinsCollision(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi <system-reminder>"}],"tools":[{"type":"function","function":{"name":"search","description":"client search","parameters":{"type":"object"}}}]}`)
	out, injected, err := InjectTools(body, wire.ProtocolOpenAIChat, []wire.ToolDef{def("search"), def("fetch")})
	if err != nil {
		t.Fatalf("InjectTools: %v", err)
	}
	if len(injected) != 1 || injected[0] != "fetch" {
		t.Fatalf("injected = %v, want [fetch]", injected)
	}
	var fields struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(out, &fields); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(fields.Tools) != 2 {
		t.Fatalf("tools = %v", fields.Tools)
	}
	if !strings.Contains(string(out), "<system-reminder>") || strings.Contains(string(out), `\u003c`) {
		t.Fatalf("injection altered client prompt bytes: %s", out)
	}
	search := fields.Tools[0]["function"].(map[string]any)
	if search["description"] != "client search" {
		t.Fatalf("client tool was overwritten: %v", search)
	}
	fetch := fields.Tools[1]["function"].(map[string]any)
	if fetch["name"] != "fetch" {
		t.Fatalf("fetch tool = %v", fetch)
	}
}

func TestInjectToolsAllCollideLeavesBody(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","messages":[],"tools":[{"name":"search","description":"client","input_schema":{"type":"object"}}]}`)
	out, injected, err := InjectTools(body, wire.ProtocolAnthropic, []wire.ToolDef{def("search")})
	if err != nil {
		t.Fatalf("InjectTools: %v", err)
	}
	if len(injected) != 0 {
		t.Fatalf("injected = %v", injected)
	}
	if string(out) != string(body) {
		t.Fatalf("body changed even though everything collided: %s", out)
	}
}

func TestBuildFollowupRoundTripsEveryProtocol(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		protocol wire.Protocol
		body     string
	}{
		{
			name:     "anthropic",
			protocol: wire.ProtocolAnthropic,
			body:     `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"search please"}]}`,
		},
		{
			name:     "chat",
			protocol: wire.ProtocolOpenAIChat,
			body:     `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"search please"}]}`,
		},
		{
			name:     "responses",
			protocol: wire.ProtocolOpenAIResponses,
			body:     `{"model":"m","max_output_tokens":16,"input":"search please"}`,
		},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			injectedBody, injected, err := InjectTools([]byte(tc.body), tc.protocol, []wire.ToolDef{def("search"), def("fetch")})
			if err != nil {
				t.Fatalf("InjectTools: %v", err)
			}
			if len(injected) != 2 {
				t.Fatalf("injected = %v", injected)
			}
			calls := []wire.ToolCall{{ID: "call-1", Name: "search", Arguments: `{"query":"x"}`}}
			followup, err := BuildFollowup(tc.protocol, injectedBody, calls, [][]byte{[]byte(`{"ok":true,"results":[]}`)}, nil)
			if err != nil {
				t.Fatalf("BuildFollowup: %v", err)
			}
			adapter, err := wire.NewAdapter(tc.protocol)
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			request, err := adapter.ParseRequest(followup)
			if err != nil {
				t.Fatalf("ParseRequest: %v", err)
			}
			var sawCall, sawResult bool
			for _, message := range request.Messages {
				switch message.ContentType {
				case "tool-call":
					sawCall = true
					if message.ToolCallID != "call-1" || message.ToolName != "search" {
						t.Fatalf("tool-call message = %+v", message)
					}
				case "tool-result":
					sawResult = true
					if message.ToolCallID != "call-1" {
						t.Fatalf("tool-result message = %+v", message)
					}
				}
			}
			if !sawCall || !sawResult {
				t.Fatalf("follow-up lacks the tool exchange: call=%t result=%t", sawCall, sawResult)
			}
			if len(request.Tools) != 2 {
				t.Fatalf("follow-up tools = %v", request.Tools)
			}

			final, err := BuildFollowup(tc.protocol, injectedBody, calls, [][]byte{[]byte(`{"ok":true}`)}, map[string]bool{"search": true, "fetch": true})
			if err != nil {
				t.Fatalf("BuildFollowup remove: %v", err)
			}
			finalReq, err := adapter.ParseRequest(final)
			if err != nil {
				t.Fatalf("ParseRequest final: %v", err)
			}
			if len(finalReq.Tools) != 0 {
				t.Fatalf("final round still advertises tools: %v", finalReq.Tools)
			}
		})
	}
}

func TestRegistryFreeToolsAdvertisedInPricedModeWithoutCharge(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "memory", defs: []wire.ToolDef{def("memory_search"), def("memory_skip")}}
	registry, err := New(Options{
		Providers: []Provider{provider},
		FreeTools: []string{"memory_search", "memory_skip"},
		Pricing: map[string]Price{
			"search": {Unit: UnitCall, UnitPriceMicro: 7000},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !registry.Enabled() || !registry.Priced() {
		t.Fatalf("enabled/priced = %v/%v", registry.Enabled(), registry.Priced())
	}
	names := registry.ToolNames()
	if len(names) != 2 || names[0] != "memory_search" || names[1] != "memory_skip" {
		t.Fatalf("tools = %v", names)
	}
	if !registry.IsFree("memory_search") || registry.IsFree("search") {
		t.Fatal("free marker is wrong")
	}
	if _, ok := registry.PriceFor("memory_search"); ok {
		t.Fatal("free tool has a price")
	}
	if charge, ok := registry.ChargeFor("memory_search", Usage{Calls: 1}); ok {
		t.Fatalf("free tool produced a charge: %+v", charge)
	}
	if reservation, ok := registry.ReservationMinor(); !ok || reservation != 0 {
		t.Fatalf("free-only priced registry reserved tool headroom: %d/%v", reservation, ok)
	}
}

func TestRegistryFreeToolValidation(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("alpha")}}
	cases := []struct {
		name string
		opts Options
		want string
	}{
		{
			name: "duplicate",
			opts: Options{Providers: []Provider{provider}, FreeTools: []string{"alpha", "alpha"}},
			want: "duplicate free tool",
		},
		{
			name: "empty",
			opts: Options{Providers: []Provider{provider}, FreeTools: []string{" "}},
			want: "empty tool name",
		},
		{
			name: "free and priced",
			opts: Options{
				Providers: []Provider{provider},
				FreeTools: []string{"alpha"},
				Pricing:   map[string]Price{"alpha": {Unit: UnitCall, UnitPriceMicro: 1}},
			},
			want: "both free and priced",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRegistryWithoutFiltersDefinitionsAndExecution(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("alpha"), def("beta")}}
	registry, err := New(Options{Providers: []Provider{provider}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	filtered := registry.Without("alpha")
	if filtered == nil {
		t.Fatal("Without returned nil")
	}
	if names := filtered.ToolNames(); len(names) != 1 || names[0] != "beta" {
		t.Fatalf("filtered tools = %v", names)
	}
	if _, ok := filtered.ProviderFor("alpha"); ok {
		t.Fatal("filtered registry still resolves the removed tool")
	}
	if result, _ := filtered.Execute(context.Background(), Call{Name: "alpha"}); result.ErrorCode != ErrorCodeUnknownTool {
		t.Fatalf("removed tool executed: %+v", result)
	}
	if result, _ := filtered.Execute(context.Background(), Call{Name: "beta"}); result.ErrorCode != "" || !result.Billable {
		t.Fatalf("remaining tool did not execute: %+v", result)
	}
	// The original registry is immutable.
	if names := registry.ToolNames(); len(names) != 2 {
		t.Fatalf("original registry mutated: %v", names)
	}
	if all := registry.DefinitionsFiltered(nil); len(all) != 2 {
		t.Fatalf("DefinitionsFiltered(nil) = %d", len(all))
	}
	if one := registry.DefinitionsFiltered(map[string]bool{"alpha": true}); len(one) != 1 || one[0].Name != "beta" {
		t.Fatalf("DefinitionsFiltered = %+v", one)
	}
	if disabled := registry.Without("alpha", "beta"); disabled.Enabled() {
		t.Fatal("view with no tools is still enabled")
	}
}

func TestTruncateText(t *testing.T) {
	t.Parallel()
	out := TruncateText(strings.Repeat("x", 100), 30)
	if got := len([]rune(out)); got > 30 {
		t.Fatalf("truncated length = %d, want <= 30", got)
	}
	if !strings.Contains(out, "truncated") {
		t.Fatalf("missing marker: %q", out)
	}
	small := TruncateText(strings.Repeat("x", 100), 10)
	if got := len([]rune(small)); got > 10 {
		t.Fatalf("small capped length = %d, want <= 10", got)
	}
	if got := TruncateText("short", 30); got != "short" {
		t.Fatalf("short text changed: %q", got)
	}
	if got := TruncateText("anything", 0); got != "" {
		t.Fatalf("max=0 returned %q", got)
	}
}
