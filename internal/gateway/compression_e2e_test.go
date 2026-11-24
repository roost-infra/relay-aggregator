package gateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
)

func compressionEngineConfig() *engine.ContextCompressionConfig {
	cfg := engine.DefaultConfig()
	cfg.Enabled = true
	cfg.Shadow = false
	cfg.MinInputTokens = 1
	cfg.ContextWindow = 1_000_000
	cfg.Models = []string{"placeholder-chat"}
	cfg.BillingMode = engine.BillingModeOriginal
	cfg.CanaryPct = 100
	cfg.MaxRounds = 2
	// Scripted upstream replies are intentionally tiny; the output-budget
	// gate has its own engine test and must not stand this harness down.
	cfg.MinFoldOutputTokens = -1
	cfg.PreserveRecentTokens = 1
	return &cfg
}

func longTurnMessages(n int) []map[string]any {
	messages := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("msg-%02d %s", i+1, strings.Repeat("long context detail ", 10)),
		})
	}
	return messages
}

func chatCompressionBody(stream bool) string {
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   longTurnMessages(12),
	}
	if stream {
		payload["stream"] = true
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func anthropicCompressionBody(stream bool) string {
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   longTurnMessages(12),
	}
	if stream {
		payload["stream"] = true
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func responsesCompressionBody(stream bool) string {
	input := longTurnMessages(12)
	payload := map[string]any{
		"model":             "placeholder-chat",
		"max_output_tokens": 64,
		"input":             input,
	}
	if stream {
		payload["stream"] = true
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func (h *harness) postJSON(path, body string, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.server.URL+path, bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("do request: %v", err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	return resp, data
}

func compressionToolScenario() upstreammock.Scenario {
	return upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "",
		InputTokens:  900,
		OutputTokens: 30,
		ToolCalls: []upstreammock.ToolCall{{
			ID:        "call_compress_1",
			Name:      "compress",
			Arguments: `{"ranges":[{"startRef":"m00003","endRef":"m00005","summary":"Early setup summary with decisions and constraints.","topic":"setup"}]}`,
		}},
	}
}

func setupCompressionUpstream(h *harness) {
	h.upstreams[0].SetDefaultScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "final answer after compression",
		InputTokens:  100,
		OutputTokens: 10,
	})
	h.upstreams[0].PushScenario(compressionToolScenario())
}

func TestCompressionToolLoopAllProtocols(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		body   func(bool) string
		stream bool
	}{
		{name: "chat", path: "/v1/chat/completions", body: chatCompressionBody},
		{name: "chat_stream", path: "/v1/chat/completions", body: chatCompressionBody, stream: true},
		{name: "anthropic", path: "/v1/messages", body: anthropicCompressionBody},
		{name: "anthropic_stream", path: "/v1/messages", body: anthropicCompressionBody, stream: true},
		{name: "responses", path: "/v1/responses", body: responsesCompressionBody},
		{name: "responses_stream", path: "/v1/responses", body: responsesCompressionBody, stream: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOptions{contextConfig: compressionEngineConfig()})
			setupCompressionUpstream(h)

			resp, data := h.postJSON(tc.path, tc.body(tc.stream), nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d body = %s", resp.StatusCode, data)
			}
			if !strings.Contains(string(data), "final answer after compression") {
				t.Fatalf("client body lacks final answer: %s", data)
			}
			if strings.Contains(string(data), `"name":"compress"`) || strings.Contains(string(data), "call_compress_1") {
				t.Fatalf("client saw a compression tool call: %s", data)
			}

			requests := h.upstreams[0].Requests()
			if len(requests) != 2 {
				t.Fatalf("upstream requests = %d, want 2", len(requests))
			}
			if !strings.Contains(requests[0].Body, `"compress"`) {
				t.Fatalf("first upstream request has no injected tools: %s", requests[0].Body)
			}
			if !strings.Contains(requests[1].Body, "Early setup summary") {
				t.Fatalf("follow-up request has no summary: %s", requests[1].Body)
			}
			if strings.Contains(requests[1].Body, "msg-03") {
				t.Fatalf("follow-up still carries the compressed messages: %s", requests[1].Body)
			}
			if !strings.Contains(requests[1].Body, `"role":"tool"`) &&
				!strings.Contains(requests[1].Body, `"tool_result"`) &&
				!strings.Contains(requests[1].Body, `"function_call_output"`) {
				t.Fatalf("follow-up has no tool result: %s", requests[1].Body)
			}

			plans := h.recorder.settlePlans()
			if len(plans) == 0 {
				t.Fatal("no settle plan recorded")
			}
			plan := plans[len(plans)-1]
			if plan.BillableUsage == nil || plan.UpstreamUsage == nil {
				t.Fatalf("plan lacks dual accounting: %+v", plan)
			}
			// Compression-spread billing charges the original estimate with a
			// small undercharge buffer, never the compressed upstream meter.
			if plan.Usage.Input < plan.UpstreamUsage.Input || plan.Usage.Input > plan.BillableUsage.Input*102/100+1 {
				t.Fatalf("billing_mode=original charged %d, billable %d", plan.Usage.Input, plan.BillableUsage.Input)
			}
			if plan.UpstreamUsage.Input != 100 {
				t.Fatalf("upstream input = %d, want 100", plan.UpstreamUsage.Input)
			}
			if plan.BillableUsage.Input <= plan.UpstreamUsage.Input {
				t.Fatalf("billable %d should exceed upstream %d", plan.BillableUsage.Input, plan.UpstreamUsage.Input)
			}
			if plan.Compression == nil || !plan.Compression.Applied || plan.Compression.Rounds < 1 {
				t.Fatalf("compression accounting = %+v", plan.Compression)
			}
			assertCompressionContract(t, h, plan)
			if !tc.stream {
				// The non-stream finalize path exposes the counterfactual net
				// gain to the client as a content-free header.
				if got, want := resp.Header.Get("X-Roost-Net-Gain-Minor"), strconv.FormatInt(plan.Compression.NetGainMinor, 10); got != want {
					t.Fatalf("X-Roost-Net-Gain-Minor = %q, want %q", got, want)
				}
			}
		})
	}
}

// assertCompressionContract checks the optional console object on both the
// settle plan and the outbox/platform wire body. The example config prices
// placeholder-chat at 1 minor per input token, so the user share in minor units
// equals the share token count.
func assertCompressionContract(t *testing.T, h *harness, plan billing.SettlePlan) {
	t.Helper()
	if plan.Compression == nil {
		t.Fatal("settle plan lacks compression accounting")
	}
	accounting := plan.Compression
	if accounting.OriginalInputTokens != plan.BillableUsage.Input {
		t.Fatalf("original_input_tokens = %d, want billable %d", accounting.OriginalInputTokens, plan.BillableUsage.Input)
	}
	if accounting.CompressedInputTokens != plan.UpstreamUsage.Input {
		t.Fatalf("compressed_input_tokens = %d, want upstream %d", accounting.CompressedInputTokens, plan.UpstreamUsage.Input)
	}
	// Billing V2 contract §6: the saving is measured against the buffered
	// original input (before_b = before + ceil(before × 200 / 10000)).
	buffered := plan.BillableUsage.Input + (plan.BillableUsage.Input*200+9999)/10000
	wantSaved := buffered - plan.UpstreamUsage.Input
	if wantSaved < 0 {
		wantSaved = 0
	}
	if accounting.SavedTokens != wantSaved {
		t.Fatalf("saved_tokens = %d, want %d", accounting.SavedTokens, wantSaved)
	}
	wantShare := wantSaved * 2500 / 10000
	if accounting.UserShareTokens != wantShare {
		t.Fatalf("user_share_tokens = %d, want %d", accounting.UserShareTokens, wantShare)
	}
	if accounting.UserShareMinor != wantShare {
		t.Fatalf("user_share_minor = %d, want %d at 1 minor/token", accounting.UserShareMinor, wantShare)
	}
	if accounting.SummaryCostMinor != plan.CompressionChargeMinor {
		t.Fatalf("summary_cost_minor = %d, want %d", accounting.SummaryCostMinor, plan.CompressionChargeMinor)
	}

	// The outbox worker sends the same object to the platform. Settle is
	// asynchronous, so wait for the call before inspecting the wire body.
	var settleBody map[string]any
	h.waitFor("compression settle call", 2*time.Second, func() bool {
		for _, call := range h.platform.Calls() {
			if call.Operation != platformmock.OpSettle {
				continue
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(call.Body), &body); err != nil {
				t.Fatalf("decode settle body: %v", err)
			}
			if body["idempotency_key"] == "settle:"+plan.RequestID {
				settleBody = body
				return true
			}
		}
		return false
	})
	raw, ok := settleBody["compression"]
	if !ok {
		t.Fatalf("platform settle body lacks compression: %+v", settleBody)
	}
	wire, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("platform compression = %T, want an object", raw)
	}
	if wire["applied"] != true ||
		wire["original_input_tokens"] != float64(accounting.OriginalInputTokens) ||
		wire["compressed_input_tokens"] != float64(accounting.CompressedInputTokens) ||
		wire["saved_tokens"] != float64(accounting.SavedTokens) ||
		wire["user_share_tokens"] != float64(accounting.UserShareTokens) ||
		wire["user_share_minor"] != float64(accounting.UserShareMinor) ||
		wire["summary_cost_minor"] != float64(accounting.SummaryCostMinor) {
		t.Fatalf("platform compression = %+v, want %+v", wire, accounting)
	}

	// The per-settlement usage object is sent on compressed settlements too.
	// Settle v2 keeps that legacy statistics object under "usage_stats" and
	// sends the contract token usage under "usage": the pre-compression input
	// plus the actual output/cache components.
	if plan.UsageStats == nil {
		t.Fatal("compressed settle plan lacks usage stats")
	}
	// usage_stats reports the actual upstream meter for a compressed request
	// (the cache-hit denominator must be what the provider served), not the
	// pre-compression charge view.
	if plan.UpstreamUsage == nil {
		t.Fatal("compressed settle plan lacks upstream usage")
	}
	if plan.UsageStats.Model != "placeholder-chat" || plan.UsageStats.Requests != 1 ||
		plan.UsageStats.InputTokens != plan.UpstreamUsage.Input ||
		plan.UsageStats.OutputTokens != plan.UpstreamUsage.Output ||
		plan.UsageStats.CacheReadTokens != plan.UpstreamUsage.CacheRead ||
		plan.UsageStats.CacheWriteTokens != plan.UpstreamUsage.CacheWrite {
		t.Fatalf("compressed usage stats = %+v, want model placeholder-chat and upstream usage %+v", plan.UsageStats, plan.UpstreamUsage)
	}
	usageRaw, ok := settleBody["usage"]
	if !ok {
		t.Fatalf("platform settle body lacks usage: %+v", settleBody)
	}
	usageWire, ok := usageRaw.(map[string]any)
	if !ok {
		t.Fatalf("platform usage = %T, want an object", usageRaw)
	}
	// Contract v2 usage: input is the pre-compression input the console
	// re-prices with basis, output/cache are the actual upstream meter.
	if plan.BillableUsage == nil {
		t.Fatal("compressed settle plan lacks billable usage")
	}
	if usageWire["input"] != float64(plan.BillableUsage.Input) ||
		usageWire["output"] != float64(plan.UpstreamUsage.Output) ||
		usageWire["cache_read"] != float64(plan.UpstreamUsage.CacheRead) ||
		usageWire["cache_write"] != float64(plan.UpstreamUsage.CacheWrite) {
		t.Fatalf("platform usage = %+v, want contract token usage from %+v/%+v", usageWire, plan.BillableUsage, plan.UpstreamUsage)
	}
	statsRaw, ok := settleBody["usage_stats"]
	if !ok {
		t.Fatalf("platform settle body lacks usage_stats: %+v", settleBody)
	}
	statsWire, ok := statsRaw.(map[string]any)
	if !ok {
		t.Fatalf("platform usage_stats = %T, want an object", statsRaw)
	}
	if statsWire["model"] != "placeholder-chat" ||
		statsWire["requests"] != float64(1) ||
		statsWire["input_tokens"] != float64(plan.UpstreamUsage.Input) ||
		statsWire["output_tokens"] != float64(plan.UpstreamUsage.Output) {
		t.Fatalf("platform usage_stats = %+v, want stats %+v", statsWire, plan.UsageStats)
	}
}

func TestCompressionBillingModeCompressed(t *testing.T) {
	cfg := compressionEngineConfig()
	cfg.BillingMode = engine.BillingModeCompressed
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	setupCompressionUpstream(h)

	resp, data := h.postJSON("/v1/chat/completions", chatCompressionBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	plans := h.recorder.settlePlans()
	if len(plans) == 0 {
		t.Fatal("no settle plan recorded")
	}
	plan := plans[len(plans)-1]
	if plan.Usage.Input != 100 {
		t.Fatalf("charged input = %d, want compressed upstream 100", plan.Usage.Input)
	}
	if plan.BillableUsage == nil || plan.UpstreamUsage == nil {
		t.Fatalf("plan lacks dual accounting: %+v", plan)
	}
	if plan.BillableUsage.Input <= plan.UpstreamUsage.Input {
		t.Fatalf("billable %d should exceed upstream %d", plan.BillableUsage.Input, plan.UpstreamUsage.Input)
	}
}

func TestCompressionShadowDoesNotRewrite(t *testing.T) {
	cfg := compressionEngineConfig()
	cfg.Shadow = true
	h := newHarness(t, harnessOptions{contextConfig: cfg})
	h.upstreams[0].SetDefaultScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "plain answer",
		InputTokens:  100,
		OutputTokens: 10,
	})

	body := chatCompressionBody(false)
	resp, data := h.postJSON("/v1/chat/completions", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(requests))
	}
	if strings.Contains(requests[0].Body, `"compress"`) {
		t.Fatalf("shadow mode rewrote the upstream request: %s", requests[0].Body)
	}
	if requests[0].Body != body {
		t.Fatalf("shadow upstream body = %s, want original %s", requests[0].Body, body)
	}
	plans := h.recorder.settlePlans()
	if len(plans) == 0 {
		t.Fatal("no settle plan recorded")
	}
	plan := plans[len(plans)-1]
	if plan.BillableUsage != nil || plan.Compression != nil {
		t.Fatalf("shadow settlement applied compression accounting: %+v", plan)
	}
}

func TestCompressionDisabledPathUnchanged(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	body := chatCompressionBody(false)
	resp, data := h.postJSON("/v1/chat/completions", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "e2e upstream response") {
		t.Fatalf("unexpected body: %s", data)
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(requests))
	}
	if requests[0].Body != body {
		t.Fatalf("disabled path rewrote the request body: %s", requests[0].Body)
	}
	plans := h.recorder.settlePlans()
	if len(plans) == 0 {
		t.Fatal("no settle plan recorded")
	}
	if plan := plans[len(plans)-1]; plan.Compression != nil {
		t.Fatalf("uncompressed settlement carries compression: %+v", plan.Compression)
	}
	h.waitFor("plain settle call", 2*time.Second, func() bool {
		return h.platform.CallCount(platformmock.OpSettle) >= 1
	})
	for _, call := range h.platform.Calls() {
		if call.Operation != platformmock.OpSettle {
			continue
		}
		var settleBody map[string]any
		if err := json.Unmarshal([]byte(call.Body), &settleBody); err != nil {
			t.Fatalf("decode settle body: %v", err)
		}
		if _, ok := settleBody["compression"]; ok {
			t.Fatalf("uncompressed platform settle body has compression: %s", call.Body)
		}
	}
}

func TestCompressionFailOpenOnUpstreamError(t *testing.T) {
	h := newHarness(t, harnessOptions{contextConfig: compressionEngineConfig()})
	h.upstreams[0].SetDefaultScenario(upstreammock.Scenario{
		Mode:       upstreammock.ModeHTTPError,
		HTTPStatus: http.StatusInternalServerError,
	})
	resp, data := h.postJSON("/v1/chat/completions", chatCompressionBody(false), nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if code := parseErrorCode(t, data); code != "upstream_unavailable" && code != "upstream_error" {
		t.Fatalf("error code = %q", code)
	}
}
