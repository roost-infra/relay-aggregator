// Package upstreammock implements an OpenAI-compatible upstream chat
// completions endpoint with scripted behaviour. It is a simulation double used
// by tests and by --simulate; it is not a real upstream.
package upstreammock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// Scenario modes.
const (
	ModeSuccess           = "success"
	ModeSuccessNoUsage    = "success_no_usage"
	ModeHTTPError         = "http_error"
	ModeHangBeforeHeaders = "hang"
	ModeResetAfterBody    = "reset_after_body"
	ModeTruncatedBody     = "truncated_body"
)

// Scenario scripts one chat completion response.
type Scenario struct {
	Mode            string
	HTTPStatus      int
	Content         string
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	// Delay applies to ModeHangBeforeHeaders and as a pre-response delay in
	// ModeSuccess.
	Delay time.Duration
}

// Options configures a mock upstream.
type Options struct {
	Model           string
	DefaultScenario Scenario
	Now             func() time.Time
}

// RecordedRequest is one recorded chat completion request.
type RecordedRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Body    string
	At      time.Time
}

// Upstream is a scripted OpenAI-compatible upstream.
type Upstream struct {
	mu        sync.Mutex
	model     string
	def       Scenario
	scenarios []Scenario
	requests  []RecordedRequest
	now       func() time.Time
	healthOK  bool
}

// New returns a mock upstream.
func New(opts Options) *Upstream {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	model := opts.Model
	if model == "" {
		model = "placeholder-chat"
	}
	def := opts.DefaultScenario
	if def.Mode == "" {
		def = Scenario{
			Mode:         ModeSuccess,
			HTTPStatus:   http.StatusOK,
			Content:      "hello from mock upstream",
			InputTokens:  1000,
			OutputTokens: 500,
		}
	}
	return &Upstream{model: model, def: def, now: now, healthOK: true}
}

// Handler returns the HTTP handler of the mock upstream.
func (u *Upstream) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", u.handleChat)
	mux.HandleFunc("GET /v1/models", u.handleModels)
	return mux
}

// PushScenario appends a scenario consumed by the next chat request.
func (u *Upstream) PushScenario(s Scenario) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.scenarios = append(u.scenarios, s)
}

// SetDefaultScenario replaces the default scenario.
func (u *Upstream) SetDefaultScenario(s Scenario) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.def = s
}

// SetHealthOK controls the /v1/models probe result.
func (u *Upstream) SetHealthOK(ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.healthOK = ok
}

// Requests returns a copy of the recorded chat requests.
func (u *Upstream) Requests() []RecordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]RecordedRequest, len(u.requests))
	for i, r := range u.requests {
		r.Headers = r.Headers.Clone()
		out[i] = r
	}
	return out
}

// RequestCount returns the number of recorded chat requests.
func (u *Upstream) RequestCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

// Reset clears recorded requests and queued scenarios.
func (u *Upstream) Reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.requests = nil
	u.scenarios = nil
}

func (u *Upstream) nextScenario() Scenario {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.scenarios) == 0 {
		return u.def
	}
	s := u.scenarios[0]
	u.scenarios = u.scenarios[1:]
	return s
}

func (u *Upstream) record(r *http.Request, body string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.requests = append(u.requests, RecordedRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		Headers: r.Header.Clone(),
		Body:    body,
		At:      u.now(),
	})
}

func (u *Upstream) handleChat(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	u.record(r, string(raw))
	scenario := u.nextScenario()

	switch scenario.Mode {
	case ModeHTTPError:
		status := scenario.HTTPStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("mock upstream error %d", status),
				"type":    "mock_upstream",
				"code":    "mock_error",
			},
		})
	case ModeHangBeforeHeaders:
		delay := scenario.Delay
		if delay <= 0 {
			delay = 2 * time.Second
		}
		select {
		case <-time.After(delay):
			u.writeCompletion(w, scenario, raw)
		case <-r.Context().Done():
		}
	case ModeResetAfterBody:
		// The request body was read and recorded; drop the connection without
		// a response so the client cannot tell whether the upstream executed.
		if hijacker, ok := w.(http.Hijacker); ok {
			conn, _, err := hijacker.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "reset"})
	case ModeTruncatedBody:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-truncated","choices":[{"index":0,`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	case ModeSuccessNoUsage:
		u.writeCompletionNoUsage(w, scenario, raw)
	default:
		if scenario.Delay > 0 {
			select {
			case <-time.After(scenario.Delay):
			case <-r.Context().Done():
				return
			}
		}
		u.writeCompletion(w, scenario, raw)
	}
}

func (u *Upstream) writeCompletion(w http.ResponseWriter, scenario Scenario, raw []byte) {
	model := u.model
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Model != "" {
		model = parsed.Model
	}
	input := scenario.InputTokens
	output := scenario.OutputTokens
	if input == 0 {
		input = 1
	}
	if output == 0 {
		output = 1
	}
	content := scenario.Content
	if content == "" {
		content = "hello from mock upstream"
	}
	payload := map[string]any{
		"id":      "chatcmpl-mock",
		"object":  "chat.completion",
		"created": u.now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     input,
			"completion_tokens": output,
			"total_tokens":      input + output,
			"prompt_tokens_details": map[string]any{
				"cached_tokens": scenario.CacheReadTokens,
			},
		},
	}
	writeJSON(w, http.StatusOK, payload)
}

func (u *Upstream) writeCompletionNoUsage(w http.ResponseWriter, scenario Scenario, raw []byte) {
	model := u.model
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Model != "" {
		model = parsed.Model
	}
	content := scenario.Content
	if content == "" {
		content = "hello from mock upstream"
	}
	payload := map[string]any{
		"id":      "chatcmpl-mock-no-usage",
		"object":  "chat.completion",
		"created": u.now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
				"finish_reason": "stop",
			},
		},
	}
	writeJSON(w, http.StatusOK, payload)
}

func (u *Upstream) handleModels(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	ok := u.healthOK
	u.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unhealthy"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{"id": u.model, "object": "model"},
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
