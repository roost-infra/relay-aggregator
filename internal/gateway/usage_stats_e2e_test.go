package gateway_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// settleUsageFromPlatform returns the "usage" object of the last settle call
// recorded by the mock platform. It asserts the object is present on the wire.
func (h *harness) settleUsageFromPlatform(t *testing.T) map[string]any {
	t.Helper()
	var body string
	for _, call := range h.platform.Calls() {
		if call.Operation == platformmock.OpSettle {
			body = call.Body
		}
	}
	if body == "" {
		t.Fatal("mock platform received no settle call")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode settle body: %v", err)
	}
	if payload["amount_minor"] != float64(2400) || payload["usage_status"] != "known" {
		t.Fatalf("settle body changed existing fields: %s", body)
	}
	// Settle v2 sends the contract token usage under "usage" and keeps the
	// legacy per-settlement statistics under "usage_stats"; a legacy payload
	// still carries the statistics object in "usage".
	rawStats, ok := payload["usage_stats"]
	if !ok {
		rawStats, ok = payload["usage"]
		if !ok {
			t.Fatalf("settle body lacks usage_stats/usage: %s", body)
		}
	}
	stats, ok := rawStats.(map[string]any)
	if !ok {
		t.Fatalf("usage_stats = %T, want a JSON object", rawStats)
	}
	return stats
}

func TestE2ENonStreamSettleCarriesUsageStats(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		HTTPStatus:   http.StatusOK,
		Content:      "usage stats response",
		InputTokens:  1000,
		OutputTokens: 500,
	})

	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("usage stats request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})

	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	stats := plans[0].UsageStats
	if stats == nil {
		t.Fatal("settle plan has no usage stats")
	}
	if stats.Model != "placeholder-chat" || stats.Requests != 1 {
		t.Fatalf("usage stats model/requests = %q/%d, want placeholder-chat/1", stats.Model, stats.Requests)
	}
	if stats.InputTokens != 1000 || stats.OutputTokens != 500 ||
		stats.CacheReadTokens != 0 || stats.CacheWriteTokens != 0 {
		t.Fatalf("usage stats tokens = %+v, want 1000/500/0/0", stats)
	}
	// The token usage must be exactly the usage the charge was computed from.
	if stats.InputTokens != plans[0].Usage.Input || stats.OutputTokens != plans[0].Usage.Output {
		t.Fatalf("usage stats %+v do not match settled usage %+v", stats, plans[0].Usage)
	}
	if stats.UpstreamCostMinor == nil || *stats.UpstreamCostMinor != 2000 {
		t.Fatalf("usage stats upstream cost = %v, want 2000", stats.UpstreamCostMinor)
	}

	wire := h.settleUsageFromPlatform(t)
	for key, want := range map[string]any{
		"model":               "placeholder-chat",
		"requests":            float64(1),
		"input_tokens":        float64(1000),
		"output_tokens":       float64(500),
		"cache_read_tokens":   float64(0),
		"cache_write_tokens":  float64(0),
		"upstream_cost_minor": float64(2000),
	} {
		if got := wire[key]; got != want {
			t.Errorf("settle usage.%s = %v, want %v", key, got, want)
		}
	}
}

func TestE2EStreamSettleCarriesUsageStats(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStream,
		InputTokens:  1000,
		OutputTokens: 500,
	})

	resp, body := h.chat(streamChatRequestBody(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("stream usage stats request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})

	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	stats := plans[0].UsageStats
	if stats == nil {
		t.Fatal("stream settle plan has no usage stats")
	}
	if stats.Model != "placeholder-chat" || stats.Requests != 1 {
		t.Fatalf("usage stats model/requests = %q/%d, want placeholder-chat/1", stats.Model, stats.Requests)
	}
	if stats.InputTokens != 1000 || stats.OutputTokens != 500 ||
		stats.CacheReadTokens != 0 || stats.CacheWriteTokens != 0 {
		t.Fatalf("stream usage stats tokens = %+v, want 1000/500/0/0", stats)
	}
	if stats.UpstreamCostMinor == nil || *stats.UpstreamCostMinor != 2000 {
		t.Fatalf("stream usage stats upstream cost = %v, want 2000", stats.UpstreamCostMinor)
	}

	wire := h.settleUsageFromPlatform(t)
	for key, want := range map[string]any{
		"model":               "placeholder-chat",
		"requests":            float64(1),
		"input_tokens":        float64(1000),
		"output_tokens":       float64(500),
		"cache_read_tokens":   float64(0),
		"cache_write_tokens":  float64(0),
		"upstream_cost_minor": float64(2000),
	} {
		if got := wire[key]; got != want {
			t.Errorf("stream settle usage.%s = %v, want %v", key, got, want)
		}
	}
}
