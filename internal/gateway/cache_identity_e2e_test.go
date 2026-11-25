package gateway_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// cacheBenchmarkPrompt builds a ~20k-token Anthropic Messages request: a stable
// system prompt, a tool list and a single large user message. It is deliberately
// deterministic so two sends carry the same cache prefix.
func cacheBenchmarkPrompt(firstUser string) string {
	context := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 2000)
	root := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 256,
		"stream":     false,
		"system":     "You are a careful coding agent. Keep answers short and factual.",
		"tools": []any{
			map[string]any{
				"name":        "lookup",
				"description": "Look up a single fact.",
				"input_schema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"query": map[string]any{"type": "string"}},
				},
			},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": firstUser + "\n\n" + context},
		},
	}
	body, err := json.Marshal(root)
	if err != nil {
		panic(err)
	}
	return string(body)
}

func enableCacheBenchmark(t *testing.T) func(*config.Config) {
	t.Helper()
	return func(cfg *config.Config) {
		cfg.CacheIdentity.AnonymousSession = true
		cfg.CacheIdentity.CachePrefixKey = true
		cfg.CacheIdentity.PrefixMessages = 16
		cfg.CacheIdentity.UpstreamAffinity = true
		cfg.CacheIdentity.AutoCacheControl = true
		cfg.CacheIdentity.AutoCacheControlCanaryPct = 100
	}
}

func pushCacheScenarios(h *harness) {
	cold := upstreammock.Scenario{
		Mode:             upstreammock.ModeSuccess,
		HTTPStatus:       http.StatusOK,
		Content:          "cold",
		InputTokens:      20000,
		OutputTokens:     100,
		CacheWriteTokens: 20000,
	}
	warm := upstreammock.Scenario{
		Mode:            upstreammock.ModeSuccess,
		HTTPStatus:      http.StatusOK,
		Content:         "warm",
		InputTokens:     1000,
		OutputTokens:    100,
		CacheReadTokens: 19000,
	}
	for _, upstream := range h.upstreams {
		upstream.PushScenario(cold)
		upstream.PushScenario(warm)
		upstream.PushScenario(cold)
	}
}

func waitSettled(t *testing.T, h *harness, requestID string) {
	t.Helper()
	h.waitFor("request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
}

func lastUsageStats(t *testing.T, h *harness) *usage.UsageStats {
	t.Helper()
	plans := h.recorder.settlePlans()
	if len(plans) == 0 {
		t.Fatal("no settle plan recorded")
	}
	plan := plans[len(plans)-1]
	if plan.UsageStats == nil {
		t.Fatalf("settle plan has no usage stats: %+v", plan)
	}
	return plan.UsageStats
}

// platformUsageStats returns the last "usage_stats" object the relay sent to
// the console. This is the object the console persists into usage_events.
func platformUsageStats(t *testing.T, h *harness) map[string]any {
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
	raw, ok := payload["usage_stats"]
	if !ok {
		t.Fatalf("settle body lacks usage_stats: %s", body)
	}
	stats, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("usage_stats = %T, want object", raw)
	}
	return stats
}

func cacheHitRate(stats *usage.UsageStats) float64 {
	denom := stats.InputTokens + stats.CacheReadTokens + stats.CacheWriteTokens
	if denom <= 0 {
		return 0
	}
	return float64(stats.CacheReadTokens) / float64(denom)
}

// TestCachePrefixBenchmarkSamePromptTwice is the acceptance benchmark: an
// anonymous (no session header) 20k-token prompt sent twice must resolve to one
// session, one cache prefix key, one upstream, and the second response must
// report a >90% cache-read hit rate with cache_write included in the denominator.
func TestCachePrefixBenchmarkSamePromptTwice(t *testing.T) {
	h := newHarness(t, harnessOptions{mutateConfig: enableCacheBenchmark(t)})
	pushCacheScenarios(h)

	body := cacheBenchmarkPrompt("Summarize the architecture of the relay.")

	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d body = %s", resp.StatusCode, data)
	}
	firstRequestID := resp.Header.Get("X-Request-Id")
	waitSettled(t, h, firstRequestID)
	firstStats := lastUsageStats(t, h)

	resp, data = h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d body = %s", resp.StatusCode, data)
	}
	secondRequestID := resp.Header.Get("X-Request-Id")
	waitSettled(t, h, secondRequestID)
	secondStats := lastUsageStats(t, h)

	if firstStats.CacheWriteTokens == 0 {
		t.Fatalf("first request did not report a cache write: %+v", firstStats)
	}
	if secondStats.CacheReadTokens == 0 {
		t.Fatalf("second request did not report a cache read: %+v", secondStats)
	}
	if hit := cacheHitRate(secondStats); hit <= 0.90 {
		t.Fatalf("cache hit = %.4f, want > 0.90; stats=%+v", hit, secondStats)
	}
	if firstStats.SessionID == "" || secondStats.SessionID == "" {
		t.Fatalf("anonymous session missing from usage events: %+v / %+v", firstStats, secondStats)
	}
	if firstStats.SessionID != secondStats.SessionID {
		t.Fatalf("anonymous session split across replay: %q vs %q", firstStats.SessionID, secondStats.SessionID)
	}
	// The console's usage_events.session_id comes from this wire object.
	if got := platformUsageStats(t, h)["session_id"]; got != secondStats.SessionID {
		t.Fatalf("wire usage_stats.session_id = %v, want %q", got, secondStats.SessionID)
	}

	firstAttempts := h.attempts(t, firstRequestID)
	secondAttempts := h.attempts(t, secondRequestID)
	if len(firstAttempts) != 1 || len(secondAttempts) != 1 {
		t.Fatalf("attempts = %d/%d, want 1/1", len(firstAttempts), len(secondAttempts))
	}
	firstKey := firstAttempts[0].CachePrefixKey
	secondKey := secondAttempts[0].CachePrefixKey
	if firstKey == "" || secondKey == "" {
		t.Fatalf("attempt lacks cache prefix key: %q / %q", firstKey, secondKey)
	}
	if firstKey != secondKey {
		t.Fatalf("same prompt produced different cache prefix keys: %q vs %q", firstKey, secondKey)
	}

	// Consistent hashing must keep the repeated prefix on one upstream.
	requestsA := h.upstreams[0].RequestCount()
	requestsB := h.upstreams[1].RequestCount()
	if requestsA+requestsB != 2 {
		t.Fatalf("upstream requests = %d + %d, want 2 total", requestsA, requestsB)
	}
	if requestsA != 2 && requestsB != 2 {
		t.Fatalf("same cache key split across upstreams: %d / %d", requestsA, requestsB)
	}

	// The opt-in injector must have placed system/tools/last-message markers.
	recorded := h.upstreams[0].Requests()
	if requestsB == 2 {
		recorded = h.upstreams[1].Requests()
	}
	markers := countCacheControlMarkers(t, recorded[1].Body)
	if markers != 3 {
		t.Fatalf("upstream body markers = %d, want 3 (system/tools/last message): %s", markers, recorded[1].Body)
	}

	// A different first message is a different prefix and a different session.
	otherBody := cacheBenchmarkPrompt("Explain the deployment topology.")
	resp, data = h.postJSON("/v1/messages", otherBody, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("third status = %d body = %s", resp.StatusCode, data)
	}
	thirdRequestID := resp.Header.Get("X-Request-Id")
	waitSettled(t, h, thirdRequestID)
	thirdStats := lastUsageStats(t, h)
	thirdAttempts := h.attempts(t, thirdRequestID)
	if thirdStats.SessionID == firstStats.SessionID {
		t.Fatalf("different prompt reused session %q", thirdStats.SessionID)
	}
	if len(thirdAttempts) != 1 || thirdAttempts[0].CachePrefixKey == firstKey {
		t.Fatalf("different prompt produced the same cache prefix key: %+v", thirdAttempts)
	}
}

func countCacheControlMarkers(t *testing.T, body string) int {
	t.Helper()
	var root map[string]any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	return countCacheControlValue(root)
}

func countCacheControlValue(value any) int {
	switch typed := value.(type) {
	case map[string]any:
		count := 0
		for key, item := range typed {
			if key == "cache_control" {
				count++
				continue
			}
			count += countCacheControlValue(item)
		}
		return count
	case []any:
		count := 0
		for _, item := range typed {
			count += countCacheControlValue(item)
		}
		return count
	}
	return 0
}

func TestAnonymousSessionFallbackDoesNotOverrideExplicitHeader(t *testing.T) {
	h := newHarness(t, harnessOptions{mutateConfig: enableCacheBenchmark(t)})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode: upstreammock.ModeSuccess, HTTPStatus: http.StatusOK, Content: "ok", InputTokens: 10, OutputTokens: 5,
	})
	h.upstreams[1].PushScenario(upstreammock.Scenario{
		Mode: upstreammock.ModeSuccess, HTTPStatus: http.StatusOK, Content: "ok", InputTokens: 10, OutputTokens: 5,
	})

	body := cacheBenchmarkPrompt("Explicit session must win.")
	resp, data := h.postJSON("/v1/messages", body, map[string]string{"X-Roost-Session": "client-session-xyz"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	waitSettled(t, h, resp.Header.Get("X-Request-Id"))
	stats := lastUsageStats(t, h)
	if stats.SessionID != "client-session-xyz" {
		t.Fatalf("usage stats session = %q, want the explicit header", stats.SessionID)
	}
}

func TestAutoCacheControlNeverTouchesExistingMarker(t *testing.T) {
	h := newHarness(t, harnessOptions{mutateConfig: enableCacheBenchmark(t)})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode: upstreammock.ModeSuccess, HTTPStatus: http.StatusOK, Content: "ok", InputTokens: 10, OutputTokens: 5,
	})
	h.upstreams[1].PushScenario(upstreammock.Scenario{
		Mode: upstreammock.ModeSuccess, HTTPStatus: http.StatusOK, Content: "ok", InputTokens: 10, OutputTokens: 5,
	})

	body := `{"model":"placeholder-chat","max_tokens":256,"system":[{"type":"text","text":"env","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello"}]}`
	resp, data := h.postJSON("/v1/messages", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	waitSettled(t, h, resp.Header.Get("X-Request-Id"))

	recorded := h.upstreams[0].Requests()
	if h.upstreams[1].RequestCount() > 0 {
		recorded = h.upstreams[1].Requests()
	}
	if len(recorded) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(recorded))
	}
	if recorded[0].Body != body {
		t.Fatalf("existing cache_control body was rewritten:\n%s\n%s", recorded[0].Body, body)
	}
}
