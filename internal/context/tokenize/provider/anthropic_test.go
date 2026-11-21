package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

func TestAnthropicCountSuccess(t *testing.T) {
	var sawRequest atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRequest.Store(true)
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1/messages/count_tokens" {
			t.Errorf("path = %q, want /v1/messages/count_tokens", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-test" {
			t.Errorf("x-api-key = %q, want sk-test", got)
		}
		if got := r.Header.Get("anthropic-version"); got != DefaultAnthropicVersion {
			t.Errorf("anthropic-version = %q, want %q", got, DefaultAnthropicVersion)
		}
		if got := r.Header.Get("content-type"); got != "application/json" {
			t.Errorf("content-type = %q, want application/json", got)
		}
		body := readBody(t, r)
		var request struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("request body is not valid JSON: %v (%s)", err, body)
		}
		if request.Model != "claude-3-5-sonnet" {
			t.Errorf("model = %q", request.Model)
		}
		if len(request.Messages) != 1 || request.Messages[0].Role != "user" || request.Messages[0].Content != "hello world" {
			t.Errorf("messages = %+v, want one user message with the text", request.Messages)
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens": 32}`)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"), WithTrust(true))
	n, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello world")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if n != 32 {
		t.Fatalf("Count = %d, want 32", n)
	}
	if !sawRequest.Load() {
		t.Fatal("no request reached the test server")
	}
	if c.Source != tokenize.SourceProvider || c.Confidence != tokenize.ConfidenceLow || c.Name != "anthropic" {
		t.Fatalf("metadata = %q/%q/%v", c.Name, c.Source, c.Confidence)
	}
}

func TestAnthropicCountBodySendsOriginalBody(t *testing.T) {
	original := []byte(`{"model":"claude-3-5-sonnet","max_tokens":1024,"system":"be precise","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		if !bytes.Equal(body, original) {
			t.Errorf("CountBody body was rewritten:\n got %s\nwant %s", body, original)
		}
		_, _ = io.WriteString(w, `{"input_tokens": 123}`)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"), WithTrust(true))
	n, err := c.CountBody(testContext(t), "claude-3-5-sonnet", original)
	if err != nil {
		t.Fatalf("CountBody: %v", err)
	}
	if n != 123 {
		t.Fatalf("CountBody = %d, want 123", n)
	}
}

func TestAnthropicEmptyTextSkipsHTTP(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"input_tokens": 1}`)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"), WithTrust(true))
	for _, text := range []string{"", "   ", "\n\t"} {
		n, err := c.Count(testContext(t), "claude-3-5-sonnet", text)
		if err != nil || n != 0 {
			t.Fatalf("Count(%q) = %d, %v; want 0, nil", text, n, err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("empty text made %d HTTP calls, want 0", got)
	}
}

func TestAnthropicStatusErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized", http.StatusUnauthorized, `{"type":"error","error":{"message":"invalid x-api-key sk-secret"}}`},
		{"server error", http.StatusInternalServerError, `upstream exploded`},
		{"rate limited", http.StatusTooManyRequests, `{"error":"slow down"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-secret"), WithTrust(true))
			n, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello")
			if n != 0 {
				t.Fatalf("count = %d, want 0 on error", n)
			}
			if !errors.Is(err, ErrProvider) {
				t.Fatalf("error = %v, want ErrProvider", err)
			}
			if errors.Is(err, ErrUntrusted) {
				t.Fatalf("error = %v must not claim ErrUntrusted", err)
			}
			if strings.Contains(err.Error(), "sk-secret") {
				t.Fatalf("error leaks the API key: %v", err)
			}
			if !strings.Contains(err.Error(), "HTTP "+strconv.Itoa(tc.status)) {
				t.Fatalf("error %q does not mention HTTP status", err)
			}
		})
	}
}

func TestAnthropicTimeout(t *testing.T) {
	// The handler blocks until the test releases it. During cleanup the release
	// channel lets httptest.Server.Close return immediately even if the server
	// has not yet observed the client-side cancellation.
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	c := NewAnthropicCounter(
		WithBaseURL(srv.URL),
		WithAPIKey("sk-test"),
		WithTrust(true),
		WithTimeout(40*time.Millisecond),
	)
	start := time.Now()
	n, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello")
	elapsed := time.Since(start)
	if n != 0 {
		t.Fatalf("count = %d, want 0 on timeout", n)
	}
	if !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took %v; WithTimeout was not applied", elapsed)
	}
}

func TestAnthropicRejectsMalformedAndAbsurdCounts(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"zero", `{"input_tokens": 0}`},
		{"negative", `{"input_tokens": -7}`},
		{"absurd", `{"input_tokens": 10000001}`},
		{"not json", `{"input_tokens":`},
		{"missing field", `{}`},
		{"wrong type", `{"input_tokens": "32"}`},
		{"float", `{"input_tokens": 3.5}`},
		{"null", `{"input_tokens": null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"), WithTrust(true))
			n, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello")
			if n != 0 {
				t.Fatalf("count = %d, want 0", n)
			}
			if !errors.Is(err, ErrProvider) {
				t.Fatalf("error = %v, want ErrProvider", err)
			}
		})
	}
}

func TestAnthropicMissingKeyFailsClosed(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	c := NewAnthropicCounter(WithBaseURL("http://127.0.0.1:1"), WithAPIKey(""), WithTrust(true))
	if _, err := c.Count(context.Background(), "claude-3-5-sonnet", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider", err)
	} else if !strings.Contains(err.Error(), "api key") {
		t.Fatalf("error %q does not mention the missing key", err)
	}
}

func TestAnthropicEnvironmentConfiguration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-api-key"); got != "env-key" {
			t.Errorf("x-api-key = %q, want env-key", got)
		}
		if got := r.Header.Get("anthropic-version"); got != "2024-06-01" {
			t.Errorf("anthropic-version = %q, want env override", got)
		}
		_, _ = io.WriteString(w, `{"input_tokens": 9}`)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	t.Setenv("ANTHROPIC_VERSION", "2024-06-01")

	c := NewAnthropicCounter(WithTrust(true))
	n, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello")
	if err != nil || n != 9 {
		t.Fatalf("Count = %d, %v; want 9, nil", n, err)
	}
}

func TestAnthropicOptionVersionWinsOverEnv(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("anthropic-version"); got != "2024-10-01" {
			t.Errorf("anthropic-version = %q, want option override", got)
		}
		_, _ = io.WriteString(w, `{"input_tokens": 4}`)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("ANTHROPIC_VERSION", "2020-01-01")
	c := NewAnthropicCounter(
		WithBaseURL(srv.URL),
		WithAPIKey("sk-test"),
		WithTrust(true),
		WithAnthropicVersion("2024-10-01"),
	)
	if _, err := c.Count(testContext(t), "claude-3-5-sonnet", "hi"); err != nil {
		t.Fatalf("Count: %v", err)
	}
}

func TestAnthropicDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
		_, _ = io.WriteString(w, `{"input_tokens": 32}`)
	}))
	t.Cleanup(target.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/messages/count_tokens", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"), WithTrust(true))
	if _, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider for a redirect", err)
	}
	if leaked.Load() {
		t.Fatal("counter followed the redirect and sent credentials to another host")
	}
}
