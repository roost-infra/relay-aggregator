package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

func streamChatRequestBody() string {
	return `{"model":"placeholder-chat","stream":true,"max_tokens":2000,"messages":[{"role":"user","content":"hello"}]}`
}

// TestE2EStreamForwardsSSEAndSettlesReportedUsage covers the happy path: the
// upstream emits content chunks, an empty keep-alive chunk, a usage chunk and
// [DONE]; the relay forwards the data lines, drops the empty chunk, and settles
// the reported usage.
func TestE2EStreamForwardsSSEAndSettlesReportedUsage(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStream,
		InputTokens:  1000,
		OutputTokens: 500,
	})

	resp, raw := h.chat(streamChatRequestBody(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache", got)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", got)
	}

	text := string(raw)
	for _, want := range []string{
		`"content":"hello"`,
		`"content":" "`,
		`"content":"world"`,
		`"usage"`,
		"data: [DONE]",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stream body missing %q:\n%s", want, text)
		}
	}
	// The mock emits one empty keep-alive chunk with no choices and no usage;
	// the relay must not forward it. Only the usage chunk legitimately carries
	// an empty choices array.
	if got := strings.Count(text, `"choices":[]`); got != 1 {
		t.Fatalf("forwarded empty choices chunks = %d, want only the usage chunk (1):\n%s", got, text)
	}

	// The upstream body must have the usage option injected without losing the
	// original fields.
	requests := h.upstreams[0].Requests()
	if len(requests) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(requests))
	}
	var upstreamBody map[string]any
	if err := json.Unmarshal([]byte(requests[0].Body), &upstreamBody); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	if upstreamBody["model"] != "placeholder-chat" {
		t.Fatalf("upstream model = %v, want placeholder-chat", upstreamBody["model"])
	}
	if upstreamBody["stream"] != true {
		t.Fatalf("upstream stream = %v, want true", upstreamBody["stream"])
	}
	options, ok := upstreamBody["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("upstream stream_options = %#v, want an object", upstreamBody["stream_options"])
	}
	if options["include_usage"] != true {
		t.Fatalf("include_usage = %v, want true", options["include_usage"])
	}
	messages, ok := upstreamBody["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("upstream messages = %#v, want one message", upstreamBody["messages"])
	}

	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("stream settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if !plans[0].UsageKnown || plans[0].Usage.Input != 1000 || plans[0].Usage.Output != 500 {
		t.Fatalf("settle usage = %+v (known=%v), want 1000/500", plans[0].Usage, plans[0].UsageKnown)
	}
	if plans[0].RateCard == nil {
		t.Fatal("stream settle plan has no rate card")
	}
	if plans[0].RequestStartedAt.IsZero() {
		t.Fatal("stream settle plan has no request start instant")
	}
	record := h.requestRecord(t, requestID)
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != 2400 {
		t.Fatalf("downstream revenue = %v, want 2400", record.DownstreamRevenueMinor)
	}
	if got := h.platform.Balance(testSubject); got != 10_000_000-2400 {
		t.Fatalf("platform balance = %d, want %d", got, 10_000_000-2400)
	}
}

// TestE2EStreamWithoutUsageSettlesApproximation covers a stream whose final
// usage chunk is missing: the prompt estimate comes from the request messages
// and completion tokens from len(accumulated content)/4.
func TestE2EStreamWithoutUsageSettlesApproximation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStreamNoUsage,
		StreamChunks: []string{"hello", " ", "world"},
	})

	resp, raw := h.chat(streamChatRequestBody(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("stream settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})

	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	// input estimate: 3 overhead + 4 message overhead + ceil(7/4)=2 => 9.
	// completion estimate: 11 content bytes / 4 => 2.
	if !plans[0].UsageKnown || plans[0].Usage.Input != 9 || plans[0].Usage.Output != 2 {
		t.Fatalf("approximated usage = %+v (known=%v), want 9/2", plans[0].Usage, plans[0].UsageKnown)
	}
	record := h.requestRecord(t, requestID)
	// 9 input * 1.0 + 2 output * 2.0 = 13 upstream minor; 1.2 multiplier => 16.
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != 16 {
		t.Fatalf("downstream revenue = %v, want 16", record.DownstreamRevenueMinor)
	}
	if got := h.platform.CallCount("settle"); got != 1 {
		t.Fatalf("settle calls = %d, want 1", got)
	}
}

// TestE2EStreamMissingDoneSettles covers a stream that ends without [DONE].
// Bytes were already forwarded, so the relay closes the stream and settles the
// usage it saw instead of writing an error envelope.
func TestE2EStreamMissingDoneSettles(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStreamNoDone,
		InputTokens:  1000,
		OutputTokens: 500,
	})

	resp, raw := h.chat(streamChatRequestBody(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	text := string(raw)
	if !strings.Contains(text, `"content":"world"`) {
		t.Fatalf("stream did not forward content:\n%s", text)
	}
	if strings.Contains(text, "[DONE]") {
		t.Fatalf("test scenario unexpectedly forwarded [DONE]:\n%s", text)
	}
	if strings.Contains(text, `"error"`) {
		t.Fatalf("error envelope appended after SSE bytes:\n%s", text)
	}

	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("stream settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || !plans[0].UsageKnown || plans[0].Usage.Input != 1000 || plans[0].Usage.Output != 500 {
		t.Fatalf("settle plans = %+v, want one known 1000/500 settlement", plans)
	}
	record := h.requestRecord(t, requestID)
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != 2400 {
		t.Fatalf("downstream revenue = %v, want 2400", record.DownstreamRevenueMinor)
	}
}

// TestE2EStreamClientCancelSettles covers a downstream disconnect: the relay
// stops forwarding but still settles the delivered prefix, so the reservation
// is not left held.
func TestE2EStreamClientCancelSettles(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:             upstreammock.ModeStreamSlow,
		StreamChunks:     []string{"hello", " ", "world"},
		StreamChunkDelay: 500 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.server.URL+"/v1/chat/completions", bytes.NewBufferString(streamChatRequestBody()))
	if err != nil {
		t.Fatalf("new stream request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAPIKey)

	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("do stream request: %v", err)
	}
	requestID := resp.Header.Get("X-Request-Id")
	reader := bufio.NewReader(resp.Body)
	if _, err := reader.ReadString('\n'); err != nil {
		cancel()
		_ = resp.Body.Close()
		t.Fatalf("read first stream line: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	h.waitFor("canceled stream settled", 3*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) == 0 {
		t.Fatal("no settle plan recorded after client cancellation")
	}
	last := plans[len(plans)-1]
	if !last.UsageKnown {
		t.Fatalf("canceled stream settled with unknown usage: %+v", last)
	}
	if last.Usage.Input != 9 {
		t.Fatalf("canceled stream input estimate = %d, want 9", last.Usage.Input)
	}
	if got := h.platform.Held(testSubject); got != 0 {
		t.Fatalf("held amount after cancellation = %d, want 0", got)
	}
}

// TestE2EStreamUpstreamErrorUsesErrorEnvelope covers a non-2xx upstream
// response before any SSE byte: the existing JSON error path and reconciliation
// are preserved.
func TestE2EStreamUpstreamErrorUsesErrorEnvelope(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:       upstreammock.ModeHTTPError,
		HTTPStatus: http.StatusInternalServerError,
	})

	resp, raw := h.chat(streamChatRequestBody(), nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, raw)
	}
	if code := parseErrorCode(t, raw); code != "upstream_error" {
		t.Fatalf("code = %q, want upstream_error", code)
	}
	if got := resp.Header.Get("Content-Type"); strings.Contains(got, "event-stream") {
		t.Fatalf("Content-Type = %q, want a JSON error response", got)
	}
	if strings.Contains(string(raw), "data: ") {
		t.Fatalf("SSE bytes forwarded from an error response:\n%s", raw)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("stream error reconciled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestReconcilePending
	})
	if got := h.platform.CallCount("settle"); got != 0 {
		t.Fatalf("settle calls = %d, want 0 for an unknown-cost stream failure", got)
	}
}
