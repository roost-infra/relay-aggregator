package upstream

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func writeSSE(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, body); err != nil {
		t.Fatalf("write SSE body: %v", err)
	}
}

func TestAnthropicMessagesNonStreamUsesConfiguredPathHeadersAndUsage(t *testing.T) {
	var (
		mu      sync.Mutex
		path    string
		version string
		beta    string
		body    string
	)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		path = r.URL.Path
		version = r.Header.Get("anthropic-version")
		beta = r.Header.Get("anthropic-beta")
		body = string(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":25,"output_tokens":10,"cache_read_input_tokens":3,"cache_creation_input_tokens":4}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL+"/v1", ""))
	cfg.Upstreams[0].Paths.Messages = "/v1/messages"
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))

	requestBody := []byte(`{"model":"test-model","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)
	res := client.Do(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolMessages,
		RequestID:  "req-native",
		Body:       requestBody,
		ForwardHeaders: http.Header{
			"anthropic-version": {"2023-06-01"},
			"anthropic-beta":    {"extended-cache-1"},
		},
	})
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if !res.UsagePresent || res.Usage.Input != 25 || res.Usage.Output != 10 ||
		res.Usage.CacheRead != 3 || res.Usage.CacheWrite != 4 {
		t.Fatalf("usage = %+v (present=%v), want 25/10/3/4", res.Usage, res.UsagePresent)
	}
	mu.Lock()
	defer mu.Unlock()
	if path != "/v1/messages" {
		t.Fatalf("upstream path = %q, want /v1/messages", path)
	}
	if body != string(requestBody) {
		t.Fatalf("upstream body = %q, want the client body unchanged", body)
	}
	if version != "2023-06-01" || beta != "extended-cache-1" {
		t.Fatalf("forwarded anthropic headers = %q/%q", version, beta)
	}
}

func TestResponsesNonStreamUsesDefaultPathAndUsage(t *testing.T) {
	var (
		mu   sync.Mutex
		path string
	)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","usage":{"input_tokens":36,"input_tokens_details":{"cached_tokens":6},"output_tokens":87}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))

	res := client.Do(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolResponses,
		Body:       []byte(`{"model":"test-model","input":"hello"}`),
	})
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if !res.UsagePresent || res.Usage.Input != 36 || res.Usage.Output != 87 || res.Usage.CacheRead != 6 {
		t.Fatalf("usage = %+v (present=%v), want 36/87/6", res.Usage, res.UsagePresent)
	}
	mu.Lock()
	defer mu.Unlock()
	if path != "/v1/responses" {
		t.Fatalf("upstream path = %q, want /v1/responses", path)
	}
}

const anthropicStreamFixture = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","usage":{"input_tokens":25,"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":4}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}

event: message_stop
data: {"type":"message_stop"}

`

func TestAnthropicStreamForwardsEveryLineAndParsesUsage(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(t, w, anthropicStreamFixture)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL+"/v1", ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolMessages,
		Body:       []byte(`{"model":"test-model","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
	}, sink)
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if !res.SawData || !res.SawDone {
		t.Fatalf("SawData/SawDone = %v/%v, want true/true", res.SawData, res.SawDone)
	}
	if !res.UsagePresent || res.Usage.Input != 25 || res.Usage.Output != 10 ||
		res.Usage.CacheRead != 3 || res.Usage.CacheWrite != 4 {
		t.Fatalf("usage = %+v (present=%v), want 25/10/3/4", res.Usage, res.UsagePresent)
	}
	if res.CompletionChars != int64(len("hello world")) {
		t.Fatalf("CompletionChars = %d, want %d", res.CompletionChars, len("hello world"))
	}
	got := strings.Join(lines(), "\n") + "\n"
	if got != anthropicStreamFixture {
		t.Fatalf("forwarded bytes differ from upstream:\n got=%q\nwant=%q", got, anthropicStreamFixture)
	}
}

func TestAnthropicStreamWithoutUsageLeavesUsageUnknown(t *testing.T) {
	fixture := strings.ReplaceAll(anthropicStreamFixture,
		`"usage":{"input_tokens":25,"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":4}`, `"x":0`)
	fixture = strings.ReplaceAll(fixture,
		`"usage":{"output_tokens":10}`, `"x":0`)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(t, w, fixture)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL+"/v1", ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolMessages,
	}, sink)
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if res.UsagePresent {
		t.Fatalf("UsagePresent = true without a usage object")
	}
	if res.CompletionChars != int64(len("hello world")) {
		t.Fatalf("CompletionChars = %d, want %d", res.CompletionChars, len("hello world"))
	}
	if got := strings.Join(lines(), "\n") + "\n"; got != fixture {
		t.Fatalf("forwarded bytes differ from upstream fixture")
	}
}

const responsesStreamFixture = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":" world"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","usage":{"input_tokens":36,"input_tokens_details":{"cached_tokens":6},"output_tokens":87}}}

`

func TestResponsesStreamForwardsEveryLineAndParsesUsage(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(t, w, responsesStreamFixture)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolResponses,
		Body:       []byte(`{"model":"test-model","stream":true,"input":"hi"}`),
	}, sink)
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if !res.UsagePresent || res.Usage.Input != 36 || res.Usage.Output != 87 || res.Usage.CacheRead != 6 {
		t.Fatalf("usage = %+v (present=%v), want 36/87/6", res.Usage, res.UsagePresent)
	}
	if res.CompletionChars != int64(len("hello world")) {
		t.Fatalf("CompletionChars = %d, want %d", res.CompletionChars, len("hello world"))
	}
	if got := strings.Join(lines(), "\n") + "\n"; got != responsesStreamFixture {
		t.Fatalf("forwarded bytes differ from upstream:\n got=%q\nwant=%q", got, responsesStreamFixture)
	}
}

func TestResponsesStreamWithoutUsageLeavesUsageUnknown(t *testing.T) {
	fixture := strings.Replace(responsesStreamFixture,
		`"usage":{"input_tokens":36,"input_tokens_details":{"cached_tokens":6},"output_tokens":87}`, `"x":0`, 1)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(t, w, fixture)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, _ := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolResponses,
	}, sink)
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if res.UsagePresent {
		t.Fatalf("UsagePresent = true without a usage object")
	}
	if res.CompletionChars != int64(len("hello world")) {
		t.Fatalf("CompletionChars = %d, want %d", res.CompletionChars, len("hello world"))
	}
}

func TestNativeNon2xxIsNotForwarded(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL+"/v1", ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID: "up-a",
		Protocol:   ProtocolMessages,
	}, sink)
	if res.Phase != PhaseResponseStarted || res.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("result = %+v, want response_started/429", res)
	}
	if len(lines()) != 0 || res.SawData {
		t.Fatalf("forwarded %d lines from an error response", len(lines()))
	}
}
