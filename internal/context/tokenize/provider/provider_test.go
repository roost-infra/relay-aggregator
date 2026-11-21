package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// testContext returns a context with a generous deadline so a hung test fails
// quickly instead of blocking the suite.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// readBody reads and closes a request body from an httptest handler.
func readBody(t *testing.T, r *http.Request) []byte {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read request body: %v", err)
	}
	return data
}

func TestNilAndZeroCounterFailClosed(t *testing.T) {
	var nilCounter *Counter
	if _, err := nilCounter.Count(context.Background(), "m", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("nil Count error = %v, want ErrProvider", err)
	}
	if _, err := nilCounter.CountBody(context.Background(), "m", []byte(`{}`)); !errors.Is(err, ErrProvider) {
		t.Fatalf("nil CountBody error = %v, want ErrProvider", err)
	}

	var zero Counter
	zero.Trust = true
	if _, err := zero.Count(context.Background(), "m", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("zero Count error = %v, want ErrProvider", err)
	}
	if _, err := zero.CountBody(context.Background(), "m", []byte(`{}`)); !errors.Is(err, ErrProvider) {
		t.Fatalf("zero CountBody error = %v, want ErrProvider", err)
	}
}

func TestCountBodyRejectsInvalidInputWithoutHTTP(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"input_tokens": 1}`)
	}))
	defer srv.Close()

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("k"), WithTrust(true))
	cases := []struct {
		name   string
		model  string
		body   []byte
		reason string
	}{
		{"nil body", "m", nil, "request body"},
		{"blank body", "m", []byte("  \n"), "request body"},
		{"not json", "m", []byte("hello"), "JSON object"},
		{"json array", "m", []byte(`[{"role":"user"}]`), "JSON object"},
		{"missing model", "", []byte(`{"messages":[]}`), "model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := c.CountBody(context.Background(), tc.model, tc.body); !errors.Is(err, ErrProvider) {
				t.Fatalf("CountBody error = %v, want ErrProvider", err)
			} else if !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("error %q does not mention %q", err, tc.reason)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("invalid bodies caused %d HTTP calls, want 0", got)
	}
}

func TestAnthropicTrustFalseSkipsHTTP(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"input_tokens": 32}`)
	}))
	defer srv.Close()

	// No WithTrust: the Anthropic default must be false.
	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"))
	if c.Trust {
		t.Fatal("Anthropic counter is trusted by default; want trust=false")
	}
	if c.Name != "anthropic" || c.Source != tokenize.SourceProvider || c.Confidence != tokenize.ConfidenceLow {
		t.Fatalf("metadata = %q/%q/%v", c.Name, c.Source, c.Confidence)
	}
	if _, err := c.Count(context.Background(), "claude-3-5-sonnet", "hello world"); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("Count error = %v, want ErrUntrusted", err)
	}
	if _, err := c.CountBody(context.Background(), "claude-3-5-sonnet", []byte(`{"model":"claude-3-5-sonnet","messages":[]}`)); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("CountBody error = %v, want ErrUntrusted", err)
	}
	if _, err := c.Count(context.Background(), "claude-3-5-sonnet", "   "); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("Count(blank) error = %v, want ErrUntrusted", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("untrusted counter made %d HTTP calls, want 0", got)
	}
}

func TestUntrustedErrorMentionsProvider(t *testing.T) {
	c := NewGeminiCounter(WithAPIKey("k"), WithTrust(false))
	_, err := c.Count(context.Background(), "gemini-2.0-flash", "hello")
	if !errors.Is(err, ErrUntrusted) {
		t.Fatalf("error = %v, want ErrUntrusted", err)
	}
	if !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("error %q does not name the provider", err)
	}
}

func TestInvalidBaseURLFailsClosed(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	c := NewAnthropicCounter(WithBaseURL("ftp://example.com"), WithAPIKey("sk-test"), WithTrust(true))
	if _, err := c.Count(context.Background(), "claude-3-5-sonnet", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider for a non-http base URL", err)
	}

	c = NewAnthropicCounter(WithBaseURL("https://user:pass@example.com"), WithAPIKey("sk-test"), WithTrust(true))
	if _, err := c.Count(context.Background(), "claude-3-5-sonnet", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider for a base URL with credentials", err)
	} else if strings.Contains(err.Error(), "pass") {
		t.Fatalf("error leaks base URL credentials: %v", err)
	}
}

func TestCountModelAliasesCount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"input_tokens": 21}`)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("k"), WithTrust(true))
	n, err := c.CountModel(testContext(t), "claude-3-5-sonnet", "hello")
	if err != nil || n != 21 {
		t.Fatalf("CountModel = %d, %v; want 21, nil", n, err)
	}
}

func TestCountRequiresModel(t *testing.T) {
	c := NewAnthropicCounter(WithBaseURL("http://127.0.0.1:1"), WithAPIKey("k"), WithTrust(true))
	if _, err := c.Count(context.Background(), "", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("Count error = %v, want ErrProvider for an empty model", err)
	}
}

// headerTransport proves WithHTTPClient is actually used for the count call.
type headerTransport struct {
	next http.RoundTripper
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("x-test-transport", "injected")
	return t.next.RoundTrip(clone)
}

func TestWithHTTPClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-test-transport"); got != "injected" {
			t.Errorf("x-test-transport = %q, want injected", got)
		}
		_, _ = io.WriteString(w, `{"input_tokens": 5}`)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(
		WithBaseURL(srv.URL),
		WithAPIKey("k"),
		WithTrust(true),
		WithHTTPClient(&http.Client{Transport: &headerTransport{next: http.DefaultTransport}}),
	)
	n, err := c.Count(testContext(t), "claude-3-5-sonnet", "hello")
	if err != nil || n != 5 {
		t.Fatalf("Count = %d, %v; want 5, nil", n, err)
	}
}
