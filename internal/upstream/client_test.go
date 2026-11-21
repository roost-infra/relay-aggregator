package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
)

func TestDoSuccessParsesUsageAndBuildsAllowlistedHeaders(t *testing.T) {
	var (
		mu      sync.Mutex
		headers []http.Header
		bodies  []string
	)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		headers = append(headers, r.Header.Clone())
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","usage":{"prompt_tokens":3,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":2}}}`)
	}))

	cfg := testConfig(testUpstreamConfig("up-a", server.URL, "secret://test/up-a"))
	resolver := staticSecretResolver{secrets: map[string]string{"secret://test/up-a": "sk-upstream-secret"}}
	client := newTestClient(t, cfg, nil, resolver, WithTLSConfig(tlsConfig))

	requestBody := []byte(`{"model":"test-model"}`)
	result := mustDo(t, client, AttemptRequest{
		UpstreamID: "up-a",
		Model:      "test-model",
		RequestID:  "req-123",
		Body:       requestBody,
	})
	if result.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v, class=%q)", result.Phase, result.Err, result.ErrorClass)
	}
	if result.HTTPStatus != http.StatusOK {
		t.Fatalf("status = %d, want 200", result.HTTPStatus)
	}
	if !result.UsagePresent {
		t.Fatal("UsagePresent = false, want true")
	}
	wantUsage := TokenUsage{Input: 3, Output: 5, CacheRead: 2, CacheWrite: 0}
	if result.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", result.Usage, wantUsage)
	}
	if result.Latency <= 0 {
		t.Fatalf("latency = %v, want positive", result.Latency)
	}
	if !strings.Contains(string(result.Body), "chatcmpl-1") {
		t.Fatalf("body = %q, want upstream body", string(result.Body))
	}

	mu.Lock()
	if len(headers) != 1 {
		mu.Unlock()
		t.Fatalf("server saw %d requests, want 1", len(headers))
	}
	got := headers[0]
	receivedBody := bodies[0]
	mu.Unlock()
	if receivedBody != string(requestBody) {
		t.Fatalf("upstream body = %q, want %q", receivedBody, string(requestBody))
	}

	allowed := map[string]bool{
		"Authorization":   true,
		"Content-Type":    true,
		"Accept":          true,
		"X-Request-Id":    true,
		"User-Agent":      true,
		"Content-Length":  true,
		"Accept-Encoding": true,
	}
	for name := range got {
		if !allowed[name] {
			t.Errorf("unexpected request header sent upstream: %q", name)
		}
	}
	if got.Get("Authorization") != "Bearer sk-upstream-secret" {
		t.Errorf("Authorization = %q, want only the resolved upstream secret", got.Get("Authorization"))
	}
	if got.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", got.Get("Content-Type"))
	}
	if got.Get("Accept") != "application/json" {
		t.Errorf("Accept = %q", got.Get("Accept"))
	}
	if got.Get("X-Request-Id") != "req-123" {
		t.Errorf("X-Request-Id = %q, want req-123", got.Get("X-Request-Id"))
	}
	if got.Get("Cookie") != "" {
		t.Errorf("Cookie leaked upstream: %q", got.Get("Cookie"))
	}
	if got.Get("X-Forwarded-For") != "" {
		t.Errorf("forwarding header leaked upstream: %q", got.Get("X-Forwarded-For"))
	}
	for name, values := range got {
		for _, value := range values {
			if strings.Contains(value, "downstream-canary") {
				t.Errorf("downstream canary leaked in header %q", name)
			}
		}
	}
}

func TestDoGeneratesRequestIDWhenMissing(t *testing.T) {
	var (
		mu      sync.Mutex
		headers []http.Header
	)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Clone())
		mu.Unlock()
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))

	for i := 0; i < 2; i++ {
		if res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"}); res.Phase != PhaseCompleted {
			t.Fatalf("attempt %d phase = %q, want completed (err=%v)", i, res.Phase, res.Err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(headers) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(headers))
	}
	ids := map[string]bool{}
	for _, header := range headers {
		id := header.Get("X-Request-Id")
		if len(id) != 32 {
			t.Fatalf("generated X-Request-Id = %q, want 32 hex characters", id)
		}
		ids[id] = true
	}
	if len(ids) != 2 {
		t.Fatalf("generated request ids are not unique: %v", ids)
	}
	if headers[0].Get("Authorization") != "" {
		t.Fatalf("no secret ref configured but Authorization = %q", headers[0].Get("Authorization"))
	}
}

func TestDoUsageMissingIsDistinguishedFromZero(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"no usage object", `{"id":"chatcmpl-1","choices":[]}`},
		{"invalid json", `not-json`},
		{"empty body", ``},
		{"usage null", `{"usage":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
			client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
			res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
			if res.Phase != PhaseCompleted {
				t.Fatalf("phase = %q, want completed", res.Phase)
			}
			if res.UsagePresent {
				t.Fatalf("UsagePresent = true for %q", tc.body)
			}
			if res.Usage != (TokenUsage{}) {
				t.Fatalf("usage = %+v, want zero", res.Usage)
			}
		})
	}
}

func TestDoZeroUsageObjectIsPresent(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":0,"completion_tokens":0}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if !res.UsagePresent {
		t.Fatal("UsagePresent = false for an explicit zero usage object")
	}
	if res.Usage != (TokenUsage{}) {
		t.Fatalf("usage = %+v, want zero values", res.Usage)
	}
}

func TestDoSecretUnavailable(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called when the secret cannot be resolved")
	}))
	client := newTestClient(t, testConfig(testUpstreamConfig("up-a", server.URL, "secret://test/missing")), nil,
		staticSecretResolver{err: errTestSecret}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed", res.Phase)
	}
	if !errors.Is(res.Err, ErrSecretUnavailable) {
		t.Fatalf("err = %v, want ErrSecretUnavailable", res.Err)
	}
	if res.ErrorClass != ErrorClassSecretUnavailable {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassSecretUnavailable)
	}
}

func TestDoRedirectIsNotFollowed(t *testing.T) {
	var hits int32
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Redirect(w, r, "https://elsewhere.example.invalid/chat/completions", http.StatusFound)
	}))
	client := newTestClient(t, testConfig(testUpstreamConfig("up-a", server.URL, "")), nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("upstream saw %d requests, want 1 (redirect must not be followed)", got)
	}
	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started", res.Phase)
	}
	if res.HTTPStatus != http.StatusFound {
		t.Fatalf("status = %d, want 302", res.HTTPStatus)
	}
	if !errors.Is(res.Err, ErrRedirectNotAllowed) {
		t.Fatalf("err = %v, want ErrRedirectNotAllowed", res.Err)
	}
	if res.ErrorClass != ErrorClassRedirect {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassRedirect)
	}
}

func TestDoNon2xxStatusIsResponseStarted(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"overloaded"}}`)
	}))
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clock.NewFake(testAsOf))
	client := newTestClient(t, testConfig(testUpstreamConfig("up-a", server.URL, "")), tracker, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started", res.Phase)
	}
	if res.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", res.HTTPStatus)
	}
	var statusErr *StatusError
	if !errors.As(res.Err, &statusErr) || statusErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want *StatusError with 503", res.Err)
	}
	if res.ErrorClass != ErrorClassUpstreamStatus {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassUpstreamStatus)
	}
	if !strings.Contains(string(res.Body), "overloaded") {
		t.Fatalf("body = %q, want upstream error body", string(res.Body))
	}
	// A response-started outcome counts as a passive failure.
	if got := tracker.Snapshot().ByID["up-a"].SuccessRateBPS; got != 0 {
		t.Fatalf("success rate = %d, want 0 after a recorded failure", got)
	}
}

func TestDoConnectionRefusedIsPreConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	cfg := testConfig(testUpstreamConfig("up-a", "https://"+addr, ""))
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clock.NewFake(testAsOf))
	client := newTestClient(t, cfg, tracker, staticSecretResolver{})
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed (err=%v)", res.Phase, res.Err)
	}
	if res.HTTPStatus != 0 {
		t.Fatalf("status = %d, want 0", res.HTTPStatus)
	}
	if res.ErrorClass != ErrorClassConnectionRefused {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassConnectionRefused)
	}
	health := tracker.Snapshot().ByID["up-a"]
	if health.SuccessRateBPS != 0 {
		t.Fatalf("success rate = %d, want 0 after a recorded failure", health.SuccessRateBPS)
	}
}

func TestDoTimeoutAfterSendIsExecutionUnknown(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	upstreamConfig := testUpstreamConfig("up-a", server.URL, "")
	upstreamConfig.Timeout = 100 * time.Millisecond
	cfg := testConfig(upstreamConfig)
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clock.NewFake(testAsOf))
	client := newTestClient(t, cfg, tracker, staticSecretResolver{}, WithTLSConfig(tlsConfig))

	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseExecutionUnknown {
		t.Fatalf("phase = %q, want execution_unknown (err=%v)", res.Phase, res.Err)
	}
	if res.ErrorClass != ErrorClassTimeout {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassTimeout)
	}
	if got := tracker.Snapshot().ByID["up-a"].SuccessRateBPS; got != 0 {
		t.Fatalf("success rate = %d, want 0", got)
	}
}

func TestDoDisconnectAfterFirstByteIsResponseStarted(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer is not a hijacker")
			return
		}
		conn, buf, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\nContent-Type: application/json\r\n\r\n")
		_, _ = buf.WriteString(`{"usage":`)
		_ = buf.Flush()
		_ = conn.Close()
	}))
	client := newTestClient(t, testConfig(testUpstreamConfig("up-a", server.URL, "")), nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started (err=%v)", res.Phase, res.Err)
	}
	if res.HTTPStatus != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.HTTPStatus)
	}
	if res.Err == nil {
		t.Fatal("err = nil, want a body read error")
	}
	if res.ErrorClass != ErrorClassConnectionReset {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassConnectionReset)
	}
	if res.UsagePresent {
		t.Fatal("UsagePresent = true for a truncated body")
	}
}

func TestDoResponseBodyLimit(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":2},"padding":"`)
		_, _ = io.WriteString(w, strings.Repeat("x", 512))
		_, _ = io.WriteString(w, `"}`)
	}))
	client := newTestClient(t, testConfig(testUpstreamConfig("up-a", server.URL, "")), nil,
		staticSecretResolver{}, WithTLSConfig(tlsConfig), WithMaxBodyBytes(64))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseResponseStarted {
		t.Fatalf("phase = %q, want response_started", res.Phase)
	}
	if !errors.Is(res.Err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", res.Err)
	}
	if res.Body != nil {
		t.Fatalf("body = %q, want nil truncated body", string(res.Body))
	}
	if res.ErrorClass != ErrorClassResponseTooLarge {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassResponseTooLarge)
	}
}

func TestDoMaxInFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	upstreamConfig := testUpstreamConfig("up-a", server.URL, "")
	upstreamConfig.MaxInFlight = 1
	upstreamConfig.Timeout = 2 * time.Second
	client := newTestClient(t, testConfig(upstreamConfig), nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))

	first := make(chan AttemptResult, 1)
	go func() {
		first <- client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	}()
	<-started

	second := mustDo(t, client, AttemptRequest{
		UpstreamID: "up-a",
		Model:      "test-model",
		Deadline:   time.Now().Add(100 * time.Millisecond),
	})
	if second.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed", second.Phase)
	}
	if !errors.Is(second.Err, ErrMaxInFlight) {
		t.Fatalf("err = %v, want ErrMaxInFlight", second.Err)
	}
	if second.ErrorClass != ErrorClassMaxInFlight {
		t.Fatalf("error class = %q, want %q", second.ErrorClass, ErrorClassMaxInFlight)
	}

	close(release)
	res := <-first
	if res.Phase != PhaseCompleted {
		t.Fatalf("first attempt phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
}

func TestProbeUsesConfiguredPathAndDoesNotRecordHealth(t *testing.T) {
	var (
		mu     sync.Mutex
		method string
		path   string
		auth   string
	)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		method = r.Method
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, "secret://test/up-a"))
	cfg.Upstreams[0].HealthCheck.Path = "/internal/healthz"
	cfg.Upstreams[0].HealthCheck.ExpectStatus = http.StatusOK
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clock.NewFake(testAsOf))
	resolver := staticSecretResolver{secrets: map[string]string{"secret://test/up-a": "sk-probe"}}
	client := newTestClient(t, cfg, tracker, resolver, WithTLSConfig(tlsConfig))

	result := client.Probe(context.Background(), ProbeRequest{UpstreamID: "up-a"})
	if result.Err != nil {
		t.Fatalf("Probe: %v", result.Err)
	}
	if !result.OK {
		t.Fatal("Probe OK = false, want true")
	}
	if result.HTTPStatus != http.StatusOK {
		t.Fatalf("status = %d, want 200", result.HTTPStatus)
	}
	if result.Latency <= 0 {
		t.Fatalf("latency = %v, want positive", result.Latency)
	}
	mu.Lock()
	gotMethod, gotPath, gotAuth := method, path, auth
	mu.Unlock()
	if gotMethod != http.MethodGet {
		t.Fatalf("probe method = %q, want GET", gotMethod)
	}
	if gotPath != "/internal/healthz" {
		t.Fatalf("probe path = %q, want the configured health check path", gotPath)
	}
	if gotAuth != "Bearer sk-probe" {
		t.Fatalf("probe Authorization = %q", gotAuth)
	}
	// Probes are recorded by the caller's probe scheduler, not by the client.
	health := tracker.Snapshot().ByID["up-a"]
	if health.EWMALatency != 0 || health.SuccessRateBPS != 10_000 {
		t.Fatalf("probe recorded health: %+v", health)
	}
}

func TestProbeExpectStatusMismatch(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	cfg.Upstreams[0].HealthCheck.ExpectStatus = http.StatusNoContent
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	result := client.Probe(context.Background(), ProbeRequest{UpstreamID: "up-a"})
	if result.Err != nil {
		t.Fatalf("Probe: %v", result.Err)
	}
	if result.OK {
		t.Fatal("Probe OK = true, want false for a status mismatch")
	}
	if result.HTTPStatus != http.StatusOK {
		t.Fatalf("status = %d, want 200", result.HTTPStatus)
	}
}

func TestProbeUnknownUpstream(t *testing.T) {
	cfg := testConfig(testUpstreamConfig("up-a", "https://a.example.invalid/v1", ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{})
	result := client.Probe(context.Background(), ProbeRequest{UpstreamID: "missing"})
	if result.Err == nil {
		t.Fatal("Probe(missing) = nil error")
	}
}

func TestDoUnknownUpstream(t *testing.T) {
	cfg := testConfig(testUpstreamConfig("up-a", "https://a.example.invalid/v1", ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{})
	res := mustDo(t, client, AttemptRequest{UpstreamID: "missing", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed", res.Phase)
	}
	if res.ErrorClass != ErrorClassUnknownUpstream {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassUnknownUpstream)
	}
}

func TestWithTransportInjection(t *testing.T) {
	server, _ := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":2,"completion_tokens":3}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	catalog := testCatalog(t, cfg)
	client, err := NewHTTPClient(cfg, catalog, nil, staticSecretResolver{}, nil, nil,
		WithIPPolicy(allowAllPolicy{}), WithTransport(server.Client().Transport))
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	if res.Usage.Input != 2 || res.Usage.Output != 3 {
		t.Fatalf("usage = %+v", res.Usage)
	}
}

func TestNewHTTPClientValidatesConfiguration(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		wantErr error
	}{
		{"plain http", "http://a.example.invalid/v1", ErrInvalidUpstreamURL},
		{"userinfo", "https://user:pass@a.example.invalid/v1", ErrInvalidUpstreamURL},
		{"empty host", "https:///v1", ErrInvalidUpstreamURL},
		{"query", "https://a.example.invalid/v1?x=1", ErrInvalidUpstreamURL},
		{"localhost", "https://localhost/v1", ErrForbiddenAddress},
		{"loopback literal", "https://127.0.0.1/v1", ErrForbiddenAddress},
		{"metadata literal", "https://169.254.169.254/v1", ErrForbiddenAddress},
		{"private literal", "https://10.1.2.3/v1", ErrForbiddenAddress},
		{"unique local v6", "https://[fc00::1]/v1", ErrForbiddenAddress},
		{"mapped v6 literal", "https://[::ffff:8.8.8.8]/v1", ErrForbiddenAddress},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(testUpstreamConfig("up-a", tc.baseURL, ""))
			_, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewHTTPClient error = %v, want %v", err, tc.wantErr)
			}
		})
	}

	t.Run("public literal is accepted", func(t *testing.T) {
		cfg := testConfig(testUpstreamConfig("up-a", "https://8.8.8.8/v1", ""))
		if _, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil); err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
	})

	t.Run("insecure TLS rejected", func(t *testing.T) {
		cfg := testConfig(testUpstreamConfig("up-a", "https://a.example.invalid/v1", ""))
		_, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil,
			WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
		if !errors.Is(err, ErrInsecureTLS) {
			t.Fatalf("NewHTTPClient error = %v, want ErrInsecureTLS", err)
		}
	})

	t.Run("nil config", func(t *testing.T) {
		if _, err := NewHTTPClient(nil, nil, nil, nil, nil, nil); err == nil {
			t.Fatal("NewHTTPClient(nil) = nil error")
		}
	})

	t.Run("nil catalog", func(t *testing.T) {
		cfg := testConfig()
		if _, err := NewHTTPClient(cfg, nil, nil, nil, nil, nil); err == nil {
			t.Fatal("NewHTTPClient with nil catalog = nil error")
		}
	})

	t.Run("transport and TLS config are exclusive", func(t *testing.T) {
		cfg := testConfig(testUpstreamConfig("up-a", "https://a.example.invalid/v1", ""))
		_, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil,
			WithTransport(http.DefaultTransport), WithTLSConfig(&tls.Config{}))
		if err == nil {
			t.Fatal("NewHTTPClient accepted both WithTransport and WithTLSConfig")
		}
	})
}

func TestDoRecordsSuccessLatency(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clock.NewFake(testAsOf))
	client := newTestClient(t, testConfig(testUpstreamConfig("up-a", server.URL, "")), tracker, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed", res.Phase)
	}
	health := tracker.Snapshot().ByID["up-a"]
	if health.EWMALatency <= 0 {
		t.Fatalf("EWMA latency = %v, want the recorded success latency", health.EWMALatency)
	}
	if health.SuccessRateBPS != 10_000 {
		t.Fatalf("success rate = %d, want 10000", health.SuccessRateBPS)
	}
}

type fakeMetrics struct {
	mu        sync.Mutex
	requests  []string
	latencies []float64
}

func (m *fakeMetrics) RouteDecision(strategy, result string) {}

func (m *fakeMetrics) UpstreamRequest(upstreamID, statusClass string) {
	m.mu.Lock()
	m.requests = append(m.requests, upstreamID+"/"+statusClass)
	m.mu.Unlock()
}

func (m *fakeMetrics) UpstreamLatency(upstreamID string, seconds float64) {
	m.mu.Lock()
	m.latencies = append(m.latencies, seconds)
	m.mu.Unlock()
}

func (m *fakeMetrics) OutboxPending(n int64)          {}
func (m *fakeMetrics) ReconciliationPending(n int64)  {}
func (m *fakeMetrics) PlatformCall(op, result string) {}

func (m *fakeMetrics) snapshot() ([]string, []float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.requests...), append([]float64(nil), m.latencies...)
}

func TestDoRecordsMetrics(t *testing.T) {
	t.Run("completed is ok", func(t *testing.T) {
		server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))
		cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
		metrics := &fakeMetrics{}
		client, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, metrics,
			WithIPPolicy(allowAllPolicy{}), WithTLSConfig(tlsConfig))
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		if res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"}); res.Phase != PhaseCompleted {
			t.Fatalf("phase = %q, want completed", res.Phase)
		}
		requests, latencies := metrics.snapshot()
		if len(requests) != 1 || requests[0] != "up-a/ok" {
			t.Fatalf("metric requests = %v, want [up-a/ok]", requests)
		}
		if len(latencies) != 1 || latencies[0] <= 0 {
			t.Fatalf("metric latencies = %v, want one positive sample", latencies)
		}
	})

	t.Run("5xx is 5xx", func(t *testing.T) {
		server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
		metrics := &fakeMetrics{}
		client, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, metrics,
			WithIPPolicy(allowAllPolicy{}), WithTLSConfig(tlsConfig))
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		if res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"}); res.Phase != PhaseResponseStarted {
			t.Fatalf("phase = %q, want response_started", res.Phase)
		}
		requests, _ := metrics.snapshot()
		if len(requests) != 1 || requests[0] != "up-a/5xx" {
			t.Fatalf("metric requests = %v, want [up-a/5xx]", requests)
		}
	})
}

func TestDoUsesConfiguredServerBodyLimit(t *testing.T) {
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", 128))
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	cfg.Server.MaxBodyBytes = 32
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if !errors.Is(res.Err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge from server.max_body_bytes", res.Err)
	}
}
