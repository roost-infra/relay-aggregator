package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// externalSummaryConfig enables the external summary provider on top of the
// preflight test configuration.
func externalSummaryConfig(protocol string) ContextCompressionConfig {
	cfg := preflightTestConfig()
	cfg.Preflight.SummaryProvider = SummaryProviderConfig{
		Enabled:   true,
		Protocol:  protocol,
		BaseURL:   "https://api.deepseek.com",
		Model:     "deepseek-flash",
		APIKeyEnv: "DEEPSEEK_API_KEY",
		Timeout:   60 * time.Second,
		Price:     DefaultSummaryProviderConfig().Price,
	}
	return cfg
}

func decodePreflightBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode summary body: %v\n%s", err, raw)
	}
	return body
}

func TestPreflightExternalProviderOpenAIBody(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolOpenAI)
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	body := decodePreflightBody(t, plan.RequestBody)
	if got := body["model"]; got != "deepseek-flash" {
		t.Fatalf("model = %v, want deepseek-flash", got)
	}
	if stream, _ := body["stream"].(bool); stream {
		t.Fatal("external summary call must be non-streaming")
	}
	if _, ok := body["tools"]; ok {
		t.Fatal("external summary call must not carry tools")
	}
	if strings.Contains(string(plan.RequestBody), `"test-model"`) {
		t.Fatalf("client model leaked to the external provider: %s", plan.RequestBody)
	}
	if !strings.Contains(string(plan.RequestBody), PreflightMarker) {
		t.Fatal("summary prompt is missing")
	}
	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Fatalf("external DeepSeek body must disable thinking: %v", body["thinking"])
	}
}

func TestPreflightExternalProviderAnthropicBodyFromChatClient(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolAnthropic)
	eng, _ := testEngine(t, cfg)
	messages := append([]map[string]any{
		{"role": "system", "content": "You are a careful coding agent. Keep the prefix stable."},
	}, preflightMessages(14)...)
	body, err := json.Marshal(map[string]any{"model": "test-model", "messages": messages})
	if err != nil {
		t.Fatalf("marshal chat request: %v", err)
	}
	prepared, err := prepare(t, eng, body, nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	doc := decodePreflightBody(t, plan.RequestBody)
	if got := doc["model"]; got != "deepseek-flash" {
		t.Fatalf("model = %v", got)
	}
	if system, _ := doc["system"].(string); !strings.Contains(system, "Keep the prefix stable.") {
		t.Fatalf("Anthropic body must carry the client system anchor: %v", doc["system"])
	}
	if _, ok := doc["messages"]; !ok {
		t.Fatalf("Anthropic body must carry messages: %s", plan.RequestBody)
	}
	if strings.Contains(string(plan.RequestBody), `"test-model"`) {
		t.Fatalf("client model leaked to the external provider: %s", plan.RequestBody)
	}
	if stream, _ := doc["stream"].(bool); stream {
		t.Fatal("external summary call must be non-streaming")
	}
}

func TestPreflightExternalProviderOpenAIBodyFromAnthropicClient(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolOpenAI)
	eng, _ := testEngine(t, cfg)
	payload := map[string]any{
		"model":      "claude-test",
		"max_tokens": 4096,
		"system":     "You are a careful coding agent. Keep the prefix stable.",
		"messages":   preflightMessages(14),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal anthropic request: %v", err)
	}
	prepared, err := prepareAnthropic(t, eng, raw, nil, "req-preflight-external")
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	body := decodePreflightBody(t, plan.RequestBody)
	if got := body["model"]; got != "deepseek-flash" {
		t.Fatalf("model = %v", got)
	}
	if _, ok := body["system"]; ok {
		t.Fatalf("OpenAI body must not carry a top-level system slot: %s", plan.RequestBody)
	}
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) == 0 {
		t.Fatalf("OpenAI body must carry messages: %s", plan.RequestBody)
	}
	first, _ := messages[0].(map[string]any)
	if role, _ := first["role"].(string); role != "system" {
		t.Fatalf("first message role = %q, want system (the client system prompt must be preserved)", role)
	}
	if strings.Contains(string(plan.RequestBody), `"claude-test"`) {
		t.Fatalf("client model leaked to the external provider: %s", plan.RequestBody)
	}
}

func TestPreflightExternalProviderDisabledKeepsClientModel(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolOpenAI)
	cfg.Preflight.SummaryProvider.Enabled = false
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	body := decodePreflightBody(t, plan.RequestBody)
	if got := body["model"]; got != "test-model" {
		t.Fatalf("model = %v, want the client model when the provider is disabled", got)
	}
	if _, ok := body["thinking"]; ok {
		t.Fatal("the main-upstream summary body must not gain a DeepSeek-only thinking knob")
	}
}

func TestPreflightSummaryProviderDefaultsAndValidation(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Preflight == nil {
		t.Fatal("DefaultConfig must carry preflight defaults")
	}
	sp := cfg.Preflight.SummaryProvider
	if sp.Enabled || sp.Protocol != SummaryProviderProtocolOpenAI || sp.Model == "" || sp.APIKeyEnv == "" || sp.Timeout <= 0 {
		t.Fatalf("summary provider defaults = %+v", sp)
	}
	if cfg.Preflight.SummaryProvider.CoreProtocol() != core.ProtocolOpenAIChat {
		t.Fatal("default provider protocol must map to OpenAI chat")
	}
	anthropic := sp
	anthropic.Protocol = SummaryProviderProtocolAnthropic
	if anthropic.CoreProtocol() != core.ProtocolAnthropic {
		t.Fatal("anthropic protocol mapping is wrong")
	}

	cases := []struct {
		name   string
		mutate func(*SummaryProviderConfig)
	}{
		{"bad protocol", func(p *SummaryProviderConfig) { p.Protocol = "grpc" }},
		{"http non-loopback", func(p *SummaryProviderConfig) { p.BaseURL = "http://example.com" }},
		{"empty model", func(p *SummaryProviderConfig) { p.Model = "" }},
		{"bad key env", func(p *SummaryProviderConfig) { p.APIKeyEnv = "9-lives" }},
		{"zero timeout", func(p *SummaryProviderConfig) { p.Timeout = 0 }},
		{"negative price", func(p *SummaryProviderConfig) { p.Price.InputPerMillion = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := DefaultConfig()
			pf := *bad.Preflight
			tc.mutate(&pf.SummaryProvider)
			bad.Preflight = &pf
			if err := bad.Validate(); err == nil {
				t.Fatalf("configuration %s must be rejected", tc.name)
			}
		})
	}
}

func TestPreflightExternalProviderLoopbackAccepted(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolOpenAI)
	cfg.Preflight.SummaryProvider.BaseURL = "http://127.0.0.1:18080"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("loopback provider must validate: %v", err)
	}
}

func TestPreflightExternalFallbackBodyUsesMainProtocolAndModel(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolAnthropic)
	cfg.Preflight.SummaryProvider.FallbackToMain = true
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	external := decodePreflightBody(t, plan.RequestBody)
	if got := external["model"]; got != "deepseek-flash" {
		t.Fatalf("external body model = %v", got)
	}
	if len(plan.MainRequestBody) == 0 {
		t.Fatal("fallback_to_main must pre-render the main-protocol summary body")
	}
	main := decodePreflightBody(t, plan.MainRequestBody)
	if got := main["model"]; got != "test-model" {
		t.Fatalf("fallback body model = %v, want the client model", got)
	}
	if _, ok := main["thinking"]; ok {
		t.Fatal("fallback body must not carry the external provider's thinking knob")
	}
	if strings.Contains(string(plan.MainRequestBody), "deepseek-flash") {
		t.Fatalf("fallback body leaked the external model: %s", plan.MainRequestBody)
	}
}

func TestPreflightExternalNoFallbackSkipsMainBody(t *testing.T) {
	cfg := externalSummaryConfig(SummaryProviderProtocolAnthropic)
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, preflightMessages(14)), nil)
	if err != nil || prepared == nil {
		t.Fatalf("Prepare = %v, %v", prepared, err)
	}
	plan := eng.PreflightPlan(prepared)
	if plan == nil {
		t.Fatal("expected a preflight plan")
	}
	if len(plan.MainRequestBody) != 0 {
		t.Fatal("fallback_to_main=false must not render a main-upstream fallback body")
	}
}

func TestSummaryProviderAnthropicDefaultBaseURL(t *testing.T) {
	sp := SummaryProviderConfig{Protocol: SummaryProviderProtocolAnthropic}.resolvedSummaryProvider()
	if sp.BaseURL != "https://api.deepseek.com/anthropic" {
		t.Fatalf("base_url = %q, want the Anthropic default", sp.BaseURL)
	}
	if sp.CoreProtocol() != core.ProtocolAnthropic {
		t.Fatalf("core protocol = %q", sp.CoreProtocol())
	}
}
