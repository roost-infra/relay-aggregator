package provider

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestGeminiCountSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1beta/models/gemini-2.0-flash:countTokens" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("x-goog-api-key"); got != "g-key" {
			t.Errorf("x-goog-api-key = %q, want g-key", got)
		}
		if r.URL.Query().Get("key") != "" {
			t.Errorf("key must not be in the query by default: %q", r.URL.RawQuery)
		}
		if got := r.Header.Get("content-type"); got != "application/json" {
			t.Errorf("content-type = %q", got)
		}
		body := readBody(t, r)
		var request struct {
			Contents []struct {
				Role  string `json:"role"`
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("request body is not valid JSON: %v (%s)", err, body)
		}
		if len(request.Contents) != 1 || request.Contents[0].Role != "user" {
			t.Errorf("contents = %+v, want one user content", request.Contents)
		} else if len(request.Contents[0].Parts) != 1 || request.Contents[0].Parts[0].Text != "hello" {
			t.Errorf("parts = %+v, want one text part", request.Contents[0].Parts)
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"totalTokens": 12, "cachedContentTokenCount": 0}`)
	}))
	t.Cleanup(srv.Close)

	c := NewGeminiCounter(WithBaseURL(srv.URL), WithAPIKey("g-key"))
	if !c.Trust {
		t.Fatal("Gemini counter must be trusted by default")
	}
	n, err := c.Count(testContext(t), "gemini-2.0-flash", "hello")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if n != 12 {
		t.Fatalf("Count = %d, want 12", n)
	}
	if c.Name != "gemini" || c.Source != tokenize.SourceProvider || c.Confidence != tokenize.ConfidenceMedium {
		t.Fatalf("metadata = %q/%q/%v", c.Name, c.Source, c.Confidence)
	}
}

func TestGeminiCountBodySendsOriginalBody(t *testing.T) {
	original := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"temperature":0}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body := readBody(t, r); !bytes.Equal(body, original) {
			t.Errorf("CountBody body was rewritten:\n got %s\nwant %s", body, original)
		}
		_, _ = io.WriteString(w, `{"totalTokens": 55}`)
	}))
	t.Cleanup(srv.Close)

	c := NewGeminiCounter(WithBaseURL(srv.URL), WithAPIKey("g-key"))
	n, err := c.CountBody(testContext(t), "gemini-2.0-flash", original)
	if err != nil || n != 55 {
		t.Fatalf("CountBody = %d, %v; want 55, nil", n, err)
	}
}

func TestGeminiBaseAndModelPrefixAreNotDoubled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-2.0-flash:countTokens" {
			t.Errorf("path = %q, want no doubled /v1beta and no models/ prefix", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"totalTokens": 3}`)
	}))
	t.Cleanup(srv.Close)

	c := NewGeminiCounter(WithBaseURL(srv.URL+"/v1beta/"), WithAPIKey("g-key"))
	n, err := c.Count(testContext(t), "models/gemini-2.0-flash", "hi")
	if err != nil || n != 3 {
		t.Fatalf("Count = %d, %v; want 3, nil", n, err)
	}
}

func TestGeminiKeyInQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("key"); got != "g-key" {
			t.Errorf("query key = %q, want g-key", got)
		}
		if got := r.Header.Get("x-goog-api-key"); got != "" {
			t.Errorf("x-goog-api-key = %q, want empty when the key is in the query", got)
		}
		_, _ = io.WriteString(w, `{"totalTokens": 8}`)
	}))
	t.Cleanup(srv.Close)

	c := NewGeminiCounter(
		WithBaseURL(srv.URL),
		WithAPIKey("g-key"),
		WithGeminiKeyInQuery(true),
	)
	n, err := c.Count(testContext(t), "gemini-2.0-flash", "hi")
	if err != nil || n != 8 {
		t.Fatalf("Count = %d, %v; want 8, nil", n, err)
	}
}

func TestGeminiStatusErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized", http.StatusUnauthorized, `{"error":{"message":"bad key g-secret"}}`},
		{"quota", http.StatusTooManyRequests, `{"error":{"message":"quota exceeded"}}`},
		{"server error", http.StatusBadGateway, `bad gateway`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			c := NewGeminiCounter(WithBaseURL(srv.URL), WithAPIKey("g-secret"))
			n, err := c.Count(testContext(t), "gemini-2.0-flash", "hello")
			if n != 0 {
				t.Fatalf("count = %d, want 0 on error", n)
			}
			if !errors.Is(err, ErrProvider) {
				t.Fatalf("error = %v, want ErrProvider", err)
			}
			if strings.Contains(err.Error(), "g-secret") {
				t.Fatalf("error leaks the API key: %v", err)
			}
		})
	}
}

func TestGeminiRejectsMalformedAndAbsurdCounts(t *testing.T) {
	cases := []string{
		`{"totalTokens": 0}`,
		`{"totalTokens": -1}`,
		`{"totalTokens": 10000001}`,
		`{"totalTokens":`,
		`{}`,
		`{"totalTokens": "12"}`,
	}
	for _, response := range cases {
		response := response
		t.Run(response, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, response)
			}))
			t.Cleanup(srv.Close)

			c := NewGeminiCounter(WithBaseURL(srv.URL), WithAPIKey("g-key"))
			n, err := c.Count(testContext(t), "gemini-2.0-flash", "hello")
			if n != 0 {
				t.Fatalf("count = %d, want 0", n)
			}
			if !errors.Is(err, ErrProvider) {
				t.Fatalf("error = %v, want ErrProvider", err)
			}
		})
	}
}

func TestGeminiMissingKeyFailsClosed(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	c := NewGeminiCounter(WithBaseURL("http://127.0.0.1:1"), WithAPIKey(""))
	if _, err := c.Count(context.Background(), "gemini-2.0-flash", "hello"); !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider", err)
	} else if !strings.Contains(err.Error(), "api key") {
		t.Fatalf("error %q does not mention the missing key", err)
	}
}

func TestGeminiEnvironmentConfiguration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-goog-api-key"); got != "google-env-key" {
			t.Errorf("x-goog-api-key = %q, want google-env-key", got)
		}
		_, _ = io.WriteString(w, `{"totalTokens": 6}`)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("GEMINI_BASE_URL", srv.URL)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "google-env-key")

	c := NewGeminiCounter()
	n, err := c.Count(testContext(t), "gemini-2.0-flash", "hello")
	if err != nil || n != 6 {
		t.Fatalf("Count = %d, %v; want 6, nil", n, err)
	}
}

func TestGeminiNetworkErrorRedactsQueryKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // force a transport error

	c := NewGeminiCounter(
		WithBaseURL(url),
		WithAPIKey("top-secret-key"),
		WithGeminiKeyInQuery(true),
		WithTimeout(500*time.Millisecond),
	)
	_, err := c.Count(context.Background(), "gemini-2.0-flash", "hello")
	if !errors.Is(err, ErrProvider) {
		t.Fatalf("error = %v, want ErrProvider", err)
	}
	if strings.Contains(err.Error(), "top-secret-key") {
		t.Fatalf("transport error leaks the query API key: %v", err)
	}
}

func TestGeminiTrustFalseSkipsHTTP(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"totalTokens": 1}`)
	}))
	t.Cleanup(srv.Close)

	c := NewGeminiCounter(WithBaseURL(srv.URL), WithAPIKey("g-key"), WithTrust(false))
	if _, err := c.Count(testContext(t), "gemini-2.0-flash", "hello"); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("Count error = %v, want ErrUntrusted", err)
	}
	if _, err := c.CountBody(testContext(t), "gemini-2.0-flash", []byte(`{"contents":[]}`)); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("CountBody error = %v, want ErrUntrusted", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("untrusted counter made %d HTTP calls, want 0", got)
	}
}
