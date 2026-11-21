package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func collectSink() (StreamSink, func() []string) {
	var (
		mu    sync.Mutex
		lines []string
	)
	sink := func(line []byte) error {
		mu.Lock()
		lines = append(lines, string(append([]byte(nil), line...)))
		mu.Unlock()
		return nil
	}
	return sink, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func TestStreamForwardsOnlyDataLinesAndParsesUsage(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": keep-alive comment\n\n")
		_, _ = io.WriteString(w, "event: message\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID:  "up-a",
		Model:       "test-model",
		RequestID:   "req-stream",
		Body:        []byte(`{"model":"test-model","stream":true}`),
		IdleTimeout: 2 * time.Second,
	}, sink)

	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v class=%q)", res.Phase, res.Err, res.ErrorClass)
	}
	if !res.SawData || !res.SawDone {
		t.Fatalf("SawData/SawDone = %v/%v, want true/true", res.SawData, res.SawDone)
	}
	if !res.UsagePresent || res.Usage.Input != 7 || res.Usage.Output != 2 || res.Usage.CacheRead != 1 {
		t.Fatalf("usage = %+v (present=%v), want 7/2/1", res.Usage, res.UsagePresent)
	}
	if res.CompletionChars != 5 {
		t.Fatalf("CompletionChars = %d, want 5", res.CompletionChars)
	}

	got := lines()
	want := []string{
		`data: {"choices":[{"delta":{"content":"hel"}}]}`,
		`data: {"choices":[{"delta":{"content":"lo"}}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}}`,
		`data: [DONE]`,
	}
	if len(got) != len(want) {
		t.Fatalf("forwarded %d lines, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("forwarded[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestStreamMissingDoneIsIncomplete(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID:  "up-a",
		Model:       "test-model",
		IdleTimeout: 2 * time.Second,
	}, sink)

	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started", res.Phase)
	}
	if res.ErrorClass != ErrorClassStreamIncomplete {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassStreamIncomplete)
	}
	if !res.SawData || res.SawDone {
		t.Fatalf("SawData/SawDone = %v/%v, want true/false", res.SawData, res.SawDone)
	}
	if res.CompletionChars != 5 {
		t.Fatalf("CompletionChars = %d, want 5", res.CompletionChars)
	}
	if res.UsagePresent {
		t.Fatalf("UsagePresent = true for a stream without a usage chunk")
	}
	if got := len(lines()); got != 1 {
		t.Fatalf("forwarded lines = %d, want 1", got)
	}
}

func TestStreamNon2xxDoesNotForward(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID:  "up-a",
		Model:       "test-model",
		IdleTimeout: 2 * time.Second,
	}, sink)

	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started", res.Phase)
	}
	if res.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.HTTPStatus)
	}
	if res.ErrorClass != ErrorClassUpstreamStatus {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassUpstreamStatus)
	}
	var statusErr *StatusError
	if !errors.As(res.Err, &statusErr) || statusErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("err = %v, want StatusError 429", res.Err)
	}
	if len(lines()) != 0 || res.SawData {
		t.Fatalf("forwarded lines = %d SawData=%v, want none", len(lines()), res.SawData)
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	release := make(chan struct{})
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release) })
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	sink, lines := collectSink()
	start := time.Now()
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID:  "up-a",
		Model:       "test-model",
		IdleTimeout: 50 * time.Millisecond,
	}, sink)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("Stream took %s, want it to return after the idle timeout", elapsed)
	}
	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started", res.Phase)
	}
	if !errors.Is(res.Err, ErrStreamIdleTimeout) {
		t.Fatalf("err = %v, want ErrStreamIdleTimeout", res.Err)
	}
	if res.ErrorClass != ErrorClassTimeout {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassTimeout)
	}
	if !res.SawData || res.CompletionChars != 5 {
		t.Fatalf("SawData/CompletionChars = %v/%d, want true/5", res.SawData, res.CompletionChars)
	}
	if got := len(lines()); got != 1 {
		t.Fatalf("forwarded lines = %d, want 1", got)
	}
}

func TestStreamSinkErrorStopsForwarding(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for i := 0; i < 3; i++ {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		<-r.Context().Done()
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)

	wantErr := errors.New("downstream gone")
	calls := 0
	var mu sync.Mutex
	sink := func([]byte) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return wantErr
	}
	res := client.Stream(context.Background(), AttemptRequest{
		UpstreamID:  "up-a",
		Model:       "test-model",
		IdleTimeout: 2 * time.Second,
	}, sink)
	if !errors.Is(res.Err, wantErr) {
		t.Fatalf("err = %v, want the sink error", res.Err)
	}
	if res.ErrorClass != ErrorClassClientWrite {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassClientWrite)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("sink calls = %d, want 1", calls)
	}
}

func TestParseStreamChunk(t *testing.T) {
	tests := []struct {
		name        string
		payload     string
		parsed      bool
		choices     int
		contentLen  int64
		usage       bool
		hasUsageVal bool
	}{
		{name: "content", payload: `{"choices":[{"delta":{"content":"abc"}}]}`, parsed: true, choices: 1, contentLen: 3},
		{name: "role only", payload: `{"choices":[{"delta":{"role":"assistant"}}]}`, parsed: true, choices: 1},
		{name: "empty", payload: `{"choices":[]}`, parsed: true},
		{name: "usage", payload: `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`, parsed: true, usage: true, hasUsageVal: true},
		{name: "null usage", payload: `{"choices":[],"usage":null}`, parsed: true},
		{name: "not json", payload: `not-json`, parsed: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chunk, parsed := parseStreamChunk([]byte(tc.payload))
			if parsed != tc.parsed {
				t.Fatalf("parsed = %v, want %v", parsed, tc.parsed)
			}
			if !parsed {
				return
			}
			if chunk.choiceCount != tc.choices || chunk.contentChars != tc.contentLen || chunk.usagePresent != tc.usage {
				t.Fatalf("chunk = %+v, want choices=%d chars=%d usage=%v", chunk, tc.choices, tc.contentLen, tc.usage)
			}
			if tc.hasUsageVal && (chunk.usage.Input != 1 || chunk.usage.Output != 2) {
				t.Fatalf("usage = %+v, want 1/2", chunk.usage)
			}
		})
	}
}

func TestStreamAcceptHeader(t *testing.T) {
	var accept string
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig)).(Streamer)
	sink, _ := collectSink()
	res := client.Stream(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"}, sink)
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if accept != "text/event-stream" {
		t.Fatalf("Accept = %q, want text/event-stream", accept)
	}
}
