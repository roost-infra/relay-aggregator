package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

const (
	anthropicBody       = `{"model":"placeholder-chat","max_tokens":2000,"messages":[{"role":"user","content":"hello"}]}`
	anthropicStreamBody = `{"model":"placeholder-chat","stream":true,"max_tokens":2000,"messages":[{"role":"user","content":"hello"}]}`
	responsesBody       = `{"model":"placeholder-chat","input":"hello","max_output_tokens":2000}`
	responsesStreamBody = `{"model":"placeholder-chat","input":"hello","stream":true,"max_output_tokens":2000}`
)

// post sends a request to an arbitrary relay endpoint. apiKey sets the
// Anthropic x-api-key header when non-empty; bearer sets Authorization.
func (h *harness) post(path, body, apiKey, bearer string, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.server.URL+path, bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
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

func decodeAnthropicError(t *testing.T, body []byte) (statusType, message string) {
	t.Helper()
	var payload struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode Anthropic error %q: %v", body, err)
	}
	if payload.Type != "error" {
		t.Fatalf("envelope type = %q, want error; body=%s", payload.Type, body)
	}
	return payload.Error.Type, payload.Error.Message
}

func decodeResponsesError(t *testing.T, body []byte) (code, message, typ string) {
	t.Helper()
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode Responses error %q: %v", body, err)
	}
	return payload.Error.Code, payload.Error.Message, payload.Error.Type
}

func (h *harness) upstreamRequestCount() int {
	total := 0
	for _, up := range h.upstreams {
		total += up.RequestCount()
	}
	return total
}

func TestE2EAnthropicMessagesNonStreamPassthroughAndSettle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:             upstreammock.ModeSuccess,
		Content:          "anthropic response",
		InputTokens:      1000,
		OutputTokens:     500,
		CacheReadTokens:  100,
		CacheWriteTokens: 50,
	})

	resp, body := h.post("/v1/messages", anthropicBody, testAPIKey, "", map[string]string{
		"anthropic-version": "2023-06-01",
		"anthropic-beta":    "extended-cache-1",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, h.upstreams[0].LastResponse()) {
		t.Fatalf("success body was rewritten:\n got=%q\nwant=%q", body, h.upstreams[0].LastResponse())
	}

	requests := h.upstreams[0].Requests()
	if len(requests) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(requests))
	}
	if requests[0].Path != "/v1/messages" {
		t.Fatalf("upstream path = %q, want /v1/messages", requests[0].Path)
	}
	if requests[0].Body != anthropicBody {
		t.Fatalf("upstream body = %q, want the client body unchanged", requests[0].Body)
	}
	if got := requests[0].Headers.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("forwarded anthropic-version = %q", got)
	}
	if got := requests[0].Headers.Get("anthropic-beta"); got != "extended-cache-1" {
		t.Fatalf("forwarded anthropic-beta = %q", got)
	}

	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("messages request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if !plans[0].UsageKnown || plans[0].Usage.Input != 1000 || plans[0].Usage.Output != 500 ||
		plans[0].Usage.CacheRead != 100 || plans[0].Usage.CacheWrite != 50 {
		t.Fatalf("settle usage = %+v (known=%v), want 1000/500/100/50", plans[0].Usage, plans[0].UsageKnown)
	}
}

func TestE2EAnthropicMessagesStreamPassthroughAndSettle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:             upstreammock.ModeStream,
		InputTokens:      1000,
		OutputTokens:     500,
		CacheReadTokens:  100,
		CacheWriteTokens: 50,
	})

	resp, body := h.post("/v1/messages", anthropicStreamBody, testAPIKey, "", map[string]string{
		"anthropic-version": "2023-06-01",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	if !bytes.Equal(body, h.upstreams[0].LastResponse()) {
		t.Fatalf("stream bytes were rewritten:\n got=%q\nwant=%q", body, h.upstreams[0].LastResponse())
	}
	if !strings.Contains(string(body), "event: message_stop") {
		t.Fatalf("forwarded stream missing message_stop:\n%s", body)
	}

	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("messages stream settled", 2*time.Second, func() bool {
		rec := h.requestRecord(t, requestID)
		return rec.State == usage.RequestSettled && len(h.recorder.settlePlans()) > 0
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if !plans[0].UsageKnown || plans[0].Usage.Input != 1000 || plans[0].Usage.Output != 500 ||
		plans[0].Usage.CacheRead != 100 || plans[0].Usage.CacheWrite != 50 {
		t.Fatalf("settle usage = %+v (known=%v), want 1000/500/100/50", plans[0].Usage, plans[0].UsageKnown)
	}
}

func TestE2EAnthropicMessagesStreamWithoutUsageFallsBack(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStreamNoUsage,
		StreamChunks: []string{"hello", " ", "world"},
	})

	resp, body := h.post("/v1/messages", anthropicStreamBody, testAPIKey, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, h.upstreams[0].LastResponse()) {
		t.Fatalf("stream without usage was rewritten")
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("approximated messages stream settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	// input estimate: 3 + 4 + ceil(len("\"hello\"")/4) = 9.
	// output estimate: len("hello world")/4 = 2.
	if !plans[0].UsageKnown || plans[0].Usage.Input != 9 || plans[0].Usage.Output != 2 {
		t.Fatalf("approximated usage = %+v (known=%v), want 9/2", plans[0].Usage, plans[0].UsageKnown)
	}
}

func TestE2EAnthropicMessagesErrorEnvelope(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:       upstreammock.ModeHTTPError,
		HTTPStatus: http.StatusInternalServerError,
	})

	resp, body := h.post("/v1/messages", anthropicBody, testAPIKey, "", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, body)
	}
	statusType, message := decodeAnthropicError(t, body)
	if statusType != "api_error" {
		t.Fatalf("error type = %q, want api_error", statusType)
	}
	if message == "" {
		t.Fatal("error message is empty")
	}
	if strings.Contains(string(body), "data: ") {
		t.Fatalf("SSE bytes forwarded from an error response:\n%s", body)
	}
}

func TestE2EAnthropicMessagesAuthViaXAPIKey(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	resp, body := h.post("/v1/messages", anthropicBody, "not-a-key", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", resp.StatusCode, body)
	}
	statusType, _ := decodeAnthropicError(t, body)
	if statusType != "authentication_error" {
		t.Fatalf("error type = %q, want authentication_error", statusType)
	}
	if h.upstreamRequestCount() != 0 {
		t.Fatalf("upstream requests = %d, want 0", h.upstreamRequestCount())
	}
}

func TestE2EAnthropicMessagesRejectsMissingFields(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"placeholder-chat"}`,
	} {
		resp, raw := h.post("/v1/messages", body, testAPIKey, "", nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, raw)
		}
		statusType, _ := decodeAnthropicError(t, raw)
		if statusType != "invalid_request_error" {
			t.Fatalf("error type = %q, want invalid_request_error", statusType)
		}
	}
	if h.upstreamRequestCount() != 0 {
		t.Fatalf("upstream requests = %d, want 0", h.upstreamRequestCount())
	}
}

func TestE2EAnthropicStreamClientCancelSettles(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:             upstreammock.ModeStreamSlow,
		StreamChunks:     []string{"hello", " ", "world"},
		StreamChunkDelay: 500 * time.Millisecond,
		InputTokens:      1000,
		OutputTokens:     500,
	})

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.server.URL+"/v1/messages", bytes.NewBufferString(anthropicStreamBody))
	if err != nil {
		t.Fatalf("new stream request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", testAPIKey)
	req.Header.Set("anthropic-version", "2023-06-01")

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

	h.waitFor("canceled native stream settled", 3*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) == 0 {
		t.Fatal("no settle plan recorded after native client cancellation")
	}
	last := plans[len(plans)-1]
	if !last.UsageKnown {
		t.Fatalf("canceled native stream settled with unknown usage: %+v", last)
	}
	if got := h.platform.Held(testSubject); got != 0 {
		t.Fatalf("held amount after native cancellation = %d, want 0", got)
	}
}

func TestE2EResponsesNonStreamPassthroughAndSettle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:            upstreammock.ModeSuccess,
		Content:         "responses output",
		InputTokens:     1000,
		OutputTokens:    500,
		CacheReadTokens: 50,
	})

	resp, body := h.post("/v1/responses", responsesBody, "", testAPIKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, h.upstreams[0].LastResponse()) {
		t.Fatalf("success body was rewritten")
	}
	requests := h.upstreams[0].Requests()
	if len(requests) != 1 || requests[0].Path != "/v1/responses" {
		t.Fatalf("upstream requests = %+v, want one to /v1/responses", requests)
	}
	if requests[0].Body != responsesBody {
		t.Fatalf("upstream body = %q, want the client body unchanged", requests[0].Body)
	}

	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("responses request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if !plans[0].UsageKnown || plans[0].Usage.Input != 1000 || plans[0].Usage.Output != 500 || plans[0].Usage.CacheRead != 50 {
		t.Fatalf("settle usage = %+v (known=%v), want 1000/500/50", plans[0].Usage, plans[0].UsageKnown)
	}
}

func TestE2EResponsesStreamPassthroughAndSettle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:            upstreammock.ModeStream,
		InputTokens:     1000,
		OutputTokens:    500,
		CacheReadTokens: 50,
	})

	resp, body := h.post("/v1/responses", responsesStreamBody, "", testAPIKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	// The mock records its response in a handler defer, so the copy can land a
	// tick after the relay has read EOF. Wait for the recording before comparing
	// bytes (the no-usage variant below does the same).
	h.waitFor("upstream responses stream recorded", 2*time.Second, func() bool {
		return len(h.upstreams[0].LastResponse()) > 0
	})
	if !bytes.Equal(body, h.upstreams[0].LastResponse()) {
		t.Fatalf("responses stream bytes were rewritten")
	}
	if !strings.Contains(string(body), "event: response.completed") {
		t.Fatalf("forwarded stream missing response.completed:\n%s", body)
	}

	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("responses stream settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if !plans[0].UsageKnown || plans[0].Usage.Input != 1000 || plans[0].Usage.Output != 500 || plans[0].Usage.CacheRead != 50 {
		t.Fatalf("settle usage = %+v (known=%v), want 1000/500/50", plans[0].Usage, plans[0].UsageKnown)
	}
}

func TestE2EResponsesStreamWithoutUsageFallsBack(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStreamNoUsage,
		StreamChunks: []string{"hello", " ", "world"},
	})

	resp, body := h.post("/v1/responses", responsesStreamBody, "", testAPIKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	// The mock records its response in a handler defer, so the copy can land a
	// tick after the relay has read EOF. Wait for it before comparing bytes.
	h.waitFor("upstream responses stream recorded", 2*time.Second, func() bool {
		return bytes.Equal(body, h.upstreams[0].LastResponse())
	})
	if !bytes.Equal(body, h.upstreams[0].LastResponse()) {
		t.Fatalf("responses stream without usage was rewritten")
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("approximated responses stream settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	// input estimate: 3 + 4 + ceil(len("\"hello\"")/4) = 9.
	// output estimate: len("hello world")/4 = 2.
	if !plans[0].UsageKnown || plans[0].Usage.Input != 9 || plans[0].Usage.Output != 2 {
		t.Fatalf("approximated usage = %+v (known=%v), want 9/2", plans[0].Usage, plans[0].UsageKnown)
	}
}

func TestE2EResponsesErrorEnvelope(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:       upstreammock.ModeHTTPError,
		HTTPStatus: http.StatusInternalServerError,
	})

	resp, body := h.post("/v1/responses", responsesBody, "", testAPIKey, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, body)
	}
	code, _, typ := decodeResponsesError(t, body)
	if code != "upstream_error" {
		t.Fatalf("error code = %q, want upstream_error", code)
	}
	if typ != "relay_aggregator" {
		t.Fatalf("error type = %q, want relay_aggregator", typ)
	}
}

func TestE2EResponsesRejectsMissingInput(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	for _, body := range []string{
		`{"model":"placeholder-chat"}`,
		`{"model":"placeholder-chat","input":""}`,
		`{"model":"placeholder-chat","input":[]}`,
	} {
		resp, raw := h.post("/v1/responses", body, "", testAPIKey, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, raw)
		}
		code, _, _ := decodeResponsesError(t, raw)
		if code != "invalid_request" {
			t.Fatalf("error code = %q, want invalid_request", code)
		}
	}
}

func TestE2ECountTokensIsLocalEstimate(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	resp, body := h.post("/v1/messages/count_tokens", anthropicBody, testAPIKey, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var payload struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode count_tokens body %q: %v", body, err)
	}
	// 3 request + 4 message + ceil(len("\"hello\"")/4) = 9.
	if payload.InputTokens != 9 {
		t.Fatalf("input_tokens = %d, want 9", payload.InputTokens)
	}
	if h.upstreamRequestCount() != 0 {
		t.Fatalf("count_tokens called the upstream %d times", h.upstreamRequestCount())
	}
}

func TestE2ECountTokensAuthAndValidation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})

	resp, body := h.post("/v1/messages/count_tokens", anthropicBody, "bad-key", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", resp.StatusCode, body)
	}
	if statusType, _ := decodeAnthropicError(t, body); statusType != "authentication_error" {
		t.Fatalf("error type = %q, want authentication_error", statusType)
	}

	resp, body = h.post("/v1/messages/count_tokens", `{"messages":[]}`, testAPIKey, "", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, body)
	}
	if statusType, _ := decodeAnthropicError(t, body); statusType != "invalid_request_error" {
		t.Fatalf("error type = %q, want invalid_request_error", statusType)
	}
}
