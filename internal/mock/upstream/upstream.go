// Package upstreammock implements an OpenAI-compatible upstream chat
// completions endpoint with scripted behaviour. It is a simulation double used
// by tests and by --simulate; it is not a real upstream.
package upstreammock

import (
	"bytes"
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
	// Streaming modes emit OpenAI-compatible SSE. ModeStream includes a final
	// usage chunk and data: [DONE]; ModeStreamNoUsage omits usage;
	// ModeStreamNoDone omits the terminal [DONE]; ModeStreamSlow emits the
	// first chunk and then stalls until the client disconnects.
	ModeStream        = "stream"
	ModeStreamNoUsage = "stream_no_usage"
	ModeStreamNoDone  = "stream_no_done"
	ModeStreamSlow    = "stream_slow"
)

// ToolCall is one scripted tool/function call. Arguments is raw JSON text.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Scenario scripts one chat completion response.
type Scenario struct {
	Mode             string
	HTTPStatus       int
	Content          string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// Delay applies to ModeHangBeforeHeaders and as a pre-response delay in
	// ModeSuccess.
	Delay time.Duration
	// StreamChunks are the content pieces emitted by the streaming modes. When
	// empty, a default ["hello", " ", "world"] is used.
	StreamChunks []string
	// StreamChunkDelay delays each stream chunk after the first one. It is
	// used by ModeStreamSlow and by tests that need a slow stream.
	StreamChunkDelay time.Duration
	// ToolCalls scripts tool/function calls for every protocol. In streaming
	// modes the calls are emitted as native SSE tool-call events.
	ToolCalls []ToolCall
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
	mu           sync.Mutex
	model        string
	def          Scenario
	scenarios    []Scenario
	requests     []RecordedRequest
	lastResponse []byte
	now          func() time.Time
	healthOK     bool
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
	mux.HandleFunc("POST /v1/messages", u.handleMessages)
	mux.HandleFunc("POST /v1/responses", u.handleResponses)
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

// LastResponse returns a copy of the last native (Anthropic/Responses) response
// body. Tests use it to assert byte-for-byte passthrough.
func (u *Upstream) LastResponse() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]byte(nil), u.lastResponse...)
}

func (u *Upstream) setLastResponse(body []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastResponse = append([]byte(nil), body...)
}

// Reset clears recorded requests and queued scenarios.
func (u *Upstream) Reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.requests = nil
	u.scenarios = nil
	u.lastResponse = nil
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

	var requestShape struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(raw, &requestShape)
	// The default success scenarios also serve stream=true so --simulate can
	// exercise SSE without a special scenario.
	if requestShape.Stream {
		switch scenario.Mode {
		case ModeSuccess:
			u.writeStream(w, r, scenario, raw, true, true, false)
			return
		case ModeSuccessNoUsage:
			u.writeStream(w, r, scenario, raw, false, true, false)
			return
		}
	}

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
	case ModeStream:
		u.writeStream(w, r, scenario, raw, true, true, false)
	case ModeStreamNoUsage:
		u.writeStream(w, r, scenario, raw, false, true, false)
	case ModeStreamNoDone:
		u.writeStream(w, r, scenario, raw, true, false, false)
	case ModeStreamSlow:
		u.writeStream(w, r, scenario, raw, false, false, true)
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
	if content == "" && len(scenario.ToolCalls) == 0 {
		content = "hello from mock upstream"
	}
	message := map[string]any{"role": "assistant", "content": content}
	finishReason := "stop"
	if len(scenario.ToolCalls) > 0 {
		if content == "" {
			message["content"] = nil
		}
		calls := make([]any, 0, len(scenario.ToolCalls))
		for _, call := range scenario.ToolCalls {
			calls = append(calls, map[string]any{
				"id":   call.ID,
				"type": "function",
				"function": map[string]any{
					"name":      call.Name,
					"arguments": call.Arguments,
				},
			})
		}
		message["tool_calls"] = calls
		finishReason = "tool_calls"
	}
	payload := map[string]any{
		"id":      "chatcmpl-mock",
		"object":  "chat.completion",
		"created": u.now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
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

func (u *Upstream) writeStream(
	w http.ResponseWriter,
	r *http.Request,
	scenario Scenario,
	raw []byte,
	includeUsage, includeDone, slow bool,
) {
	model := u.model
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Model != "" {
		model = parsed.Model
	}
	chunks := scenario.StreamChunks
	if len(chunks) == 0 {
		if scenario.Content != "" {
			chunks = []string{scenario.Content}
		} else {
			chunks = []string{"hello", " ", "world"}
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	for i, content := range chunks {
		if i > 0 {
			delay := scenario.StreamChunkDelay
			if slow && delay <= 0 {
				delay = 50 * time.Millisecond
			}
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
		}
		if !u.emitStreamChunk(w, flusher, model, content) {
			return
		}
		if i == 0 {
			// An empty keep-alive chunk: the relay must not forward it.
			payload, _ := json.Marshal(map[string]any{
				"id":      "chatcmpl-mock-stream",
				"object":  "chat.completion.chunk",
				"created": u.now().Unix(),
				"model":   model,
				"choices": []any{},
			})
			if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
	if len(scenario.ToolCalls) > 0 {
		for i, call := range scenario.ToolCalls {
			payload, err := json.Marshal(map[string]any{
				"id":      "chatcmpl-mock-stream",
				"object":  "chat.completion.chunk",
				"created": u.now().Unix(),
				"model":   model,
				"choices": []any{
					map[string]any{
						"index": 0,
						"delta": map[string]any{
							"tool_calls": []any{map[string]any{
								"index": i,
								"id":    call.ID,
								"type":  "function",
								"function": map[string]any{
									"name":      call.Name,
									"arguments": call.Arguments,
								},
							}},
						},
						"finish_reason": nil,
					},
				},
			})
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		finish, _ := json.Marshal(map[string]any{
			"id":      "chatcmpl-mock-stream",
			"object":  "chat.completion.chunk",
			"created": u.now().Unix(),
			"model":   model,
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls",
			}},
		})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", finish); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if includeUsage {
		if !u.emitStreamUsage(w, flusher, model, scenario) {
			return
		}
	}
	if includeDone {
		if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if slow {
		<-r.Context().Done()
	}
}

func (u *Upstream) emitStreamChunk(w http.ResponseWriter, flusher http.Flusher, model, content string) bool {
	payload, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-mock-stream",
		"object":  "chat.completion.chunk",
		"created": u.now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         map[string]any{"content": content},
				"finish_reason": nil,
			},
		},
	})
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return false
	}
	if flusher != nil {
		flusher.Flush()
	}
	return true
}

func (u *Upstream) emitStreamUsage(w http.ResponseWriter, flusher http.Flusher, model string, scenario Scenario) bool {
	input := scenario.InputTokens
	output := scenario.OutputTokens
	if input == 0 {
		input = 1
	}
	if output == 0 {
		output = 1
	}
	payload, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-mock-stream",
		"object":  "chat.completion.chunk",
		"created": u.now().Unix(),
		"model":   model,
		"choices": []any{},
		"usage": map[string]any{
			"prompt_tokens":     input,
			"completion_tokens": output,
			"total_tokens":      input + output,
			"prompt_tokens_details": map[string]any{
				"cached_tokens": scenario.CacheReadTokens,
			},
		},
	})
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return false
	}
	if flusher != nil {
		flusher.Flush()
	}
	return true
}

// handleMessages serves the native Anthropic Messages API. Non-stream and SSE
// responses both record the exact bytes written so tests can assert passthrough.
func (u *Upstream) handleMessages(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	u.record(r, string(raw))
	scenario := u.nextScenario()
	rec := &responseRecorder{ResponseWriter: w}
	defer func() { u.setLastResponse(rec.buf.Bytes()) }()

	var shape struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(raw, &shape)

	if scenario.Mode == ModeHTTPError {
		status := scenario.HTTPStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		writeJSON(rec, status, map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": fmt.Sprintf("mock upstream error %d", status),
			},
		})
		return
	}
	if !shape.Stream {
		includeUsage := scenario.Mode != ModeSuccessNoUsage
		u.writeAnthropicCompletion(rec, scenario, raw, includeUsage)
		return
	}
	includeUsage := scenario.Mode != ModeStreamNoUsage && scenario.Mode != ModeSuccessNoUsage
	includeTerminal := scenario.Mode != ModeStreamNoDone
	slow := scenario.Mode == ModeStreamSlow
	u.writeAnthropicStream(rec, r, scenario, raw, includeUsage, includeTerminal, slow)
}

// handleResponses serves the native OpenAI Responses API.
func (u *Upstream) handleResponses(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	u.record(r, string(raw))
	scenario := u.nextScenario()
	rec := &responseRecorder{ResponseWriter: w}
	defer func() { u.setLastResponse(rec.buf.Bytes()) }()

	var shape struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(raw, &shape)

	if scenario.Mode == ModeHTTPError {
		status := scenario.HTTPStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		writeJSON(rec, status, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("mock upstream error %d", status),
				"type":    "mock_upstream",
				"code":    "mock_error",
			},
		})
		return
	}
	if !shape.Stream {
		includeUsage := scenario.Mode != ModeSuccessNoUsage
		u.writeResponsesCompletion(rec, scenario, raw, includeUsage)
		return
	}
	includeUsage := scenario.Mode != ModeStreamNoUsage && scenario.Mode != ModeSuccessNoUsage
	includeTerminal := scenario.Mode != ModeStreamNoDone
	slow := scenario.Mode == ModeStreamSlow
	u.writeResponsesStream(rec, r, scenario, raw, includeUsage, includeTerminal, slow)
}

// responseRecorder tees the response body so LastResponse exposes the exact
// upstream bytes (including SSE framing) to a test.
type responseRecorder struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	r.buf.Write(p)
	return r.ResponseWriter.Write(p)
}

func (r *responseRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (u *Upstream) requestModel(raw []byte) string {
	model := u.model
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Model != "" {
		model = parsed.Model
	}
	return model
}

func scenarioContent(scenario Scenario) string {
	if scenario.Content != "" {
		return scenario.Content
	}
	return "hello from mock upstream"
}

func scenarioChunks(scenario Scenario) []string {
	if len(scenario.StreamChunks) > 0 {
		return scenario.StreamChunks
	}
	if scenario.Content != "" {
		return []string{scenario.Content}
	}
	return []string{"hello", " ", "world"}
}

func positiveOrOne(v int64) int64 {
	if v == 0 {
		return 1
	}
	return v
}

func (u *Upstream) writeAnthropicCompletion(w http.ResponseWriter, scenario Scenario, raw []byte, includeUsage bool) {
	model := u.requestModel(raw)
	content := make([]any, 0, 1+len(scenario.ToolCalls))
	if scenarioContent(scenario) != "" || len(scenario.ToolCalls) == 0 {
		content = append(content, map[string]any{"type": "text", "text": scenarioContent(scenario)})
	}
	stopReason := "end_turn"
	for _, call := range scenario.ToolCalls {
		var input any
		if err := json.Unmarshal([]byte(call.Arguments), &input); err != nil {
			input = map[string]any{}
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    call.ID,
			"name":  call.Name,
			"input": input,
		})
		stopReason = "tool_use"
	}
	payload := map[string]any{
		"id":            "msg_mock",
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
	}
	if includeUsage {
		payload["usage"] = map[string]any{
			"input_tokens":                positiveOrOne(scenario.InputTokens),
			"output_tokens":               positiveOrOne(scenario.OutputTokens),
			"cache_read_input_tokens":     scenario.CacheReadTokens,
			"cache_creation_input_tokens": scenario.CacheWriteTokens,
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (u *Upstream) writeAnthropicStream(
	w http.ResponseWriter,
	r *http.Request,
	scenario Scenario,
	raw []byte,
	includeUsage, includeTerminal, slow bool,
) {
	model := u.requestModel(raw)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	message := map[string]any{
		"id":      "msg_mock",
		"type":    "message",
		"role":    "assistant",
		"model":   model,
		"content": []any{},
	}
	if includeUsage {
		message["usage"] = map[string]any{
			"input_tokens":                positiveOrOne(scenario.InputTokens),
			"output_tokens":               0,
			"cache_read_input_tokens":     scenario.CacheReadTokens,
			"cache_creation_input_tokens": scenario.CacheWriteTokens,
		}
	}
	if !writeSSEEvent(w, flusher, "message_start", map[string]any{"type": "message_start", "message": message}) {
		return
	}
	if !writeSSEEvent(w, flusher, "content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""},
	}) {
		return
	}
	for i, content := range scenarioChunks(scenario) {
		if i > 0 && scenario.StreamChunkDelay > 0 {
			select {
			case <-time.After(scenario.StreamChunkDelay):
			case <-r.Context().Done():
				return
			}
		}
		if !writeSSEEvent(w, flusher, "content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": content},
		}) {
			return
		}
	}
	if !writeSSEEvent(w, flusher, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}) {
		return
	}
	stopReason := "end_turn"
	for i, call := range scenario.ToolCalls {
		index := i + 1
		if !writeSSEEvent(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": map[string]any{}},
		}) {
			return
		}
		if !writeSSEEvent(w, flusher, "content_block_delta", map[string]any{
			"type": "content_block_delta", "index": index,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": call.Arguments},
		}) {
			return
		}
		if !writeSSEEvent(w, flusher, "content_block_stop", map[string]any{"type": "content_block_stop", "index": index}) {
			return
		}
		stopReason = "tool_use"
	}
	delta := map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
	}
	if includeUsage {
		delta["usage"] = map[string]any{"output_tokens": positiveOrOne(scenario.OutputTokens)}
	}
	if !writeSSEEvent(w, flusher, "message_delta", delta) {
		return
	}
	if includeTerminal {
		if !writeSSEEvent(w, flusher, "message_stop", map[string]any{"type": "message_stop"}) {
			return
		}
	}
	if slow {
		<-r.Context().Done()
	}
}

func (u *Upstream) writeResponsesCompletion(w http.ResponseWriter, scenario Scenario, raw []byte, includeUsage bool) {
	model := u.requestModel(raw)
	output := make([]any, 0, 1+len(scenario.ToolCalls))
	if scenarioContent(scenario) != "" || len(scenario.ToolCalls) == 0 {
		output = append(output, map[string]any{
			"type":   "message",
			"id":     "msg_mock",
			"role":   "assistant",
			"status": "completed",
			"content": []any{map[string]any{
				"type": "output_text", "text": scenarioContent(scenario), "annotations": []any{},
			}},
		})
	}
	for i, call := range scenario.ToolCalls {
		output = append(output, map[string]any{
			"type":      "function_call",
			"id":        fmt.Sprintf("fc_mock_%d", i+1),
			"call_id":   call.ID,
			"name":      call.Name,
			"arguments": call.Arguments,
			"status":    "completed",
		})
	}
	payload := map[string]any{
		"id":     "resp_mock",
		"object": "response",
		"status": "completed",
		"model":  model,
		"output": output,
	}
	if includeUsage {
		input := positiveOrOne(scenario.InputTokens)
		output := positiveOrOne(scenario.OutputTokens)
		payload["usage"] = map[string]any{
			"input_tokens":         input,
			"input_tokens_details": map[string]any{"cached_tokens": scenario.CacheReadTokens},
			"output_tokens":        output,
			"output_tokens_details": map[string]any{
				"reasoning_tokens": 0,
			},
			"total_tokens": input + output,
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (u *Upstream) writeResponsesStream(
	w http.ResponseWriter,
	r *http.Request,
	scenario Scenario,
	raw []byte,
	includeUsage, includeTerminal, slow bool,
) {
	model := u.requestModel(raw)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	if !writeSSEEvent(w, flusher, "response.created", map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id": "resp_mock", "object": "response", "status": "in_progress", "model": model,
		},
	}) {
		return
	}
	for i, content := range scenarioChunks(scenario) {
		if i > 0 && scenario.StreamChunkDelay > 0 {
			select {
			case <-time.After(scenario.StreamChunkDelay):
			case <-r.Context().Done():
				return
			}
		}
		if !writeSSEEvent(w, flusher, "response.output_text.delta", map[string]any{
			"type": "response.output_text.delta", "item_id": "msg_mock",
			"output_index": 0, "content_index": 0, "delta": content,
		}) {
			return
		}
	}
	for i, call := range scenario.ToolCalls {
		itemID := fmt.Sprintf("fc_mock_%d", i+1)
		outputIndex := i + 1
		if !writeSSEEvent(w, flusher, "response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": outputIndex,
			"item": map[string]any{
				"type": "function_call", "id": itemID, "call_id": call.ID,
				"name": call.Name, "arguments": "", "status": "in_progress",
			},
		}) {
			return
		}
		if !writeSSEEvent(w, flusher, "response.function_call_arguments.delta", map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": itemID,
			"output_index": outputIndex, "delta": call.Arguments,
		}) {
			return
		}
		if !writeSSEEvent(w, flusher, "response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": outputIndex,
			"item": map[string]any{
				"type": "function_call", "id": itemID, "call_id": call.ID,
				"name": call.Name, "arguments": call.Arguments, "status": "completed",
			},
		}) {
			return
		}
	}
	if includeTerminal {
		response := map[string]any{
			"id": "resp_mock", "object": "response", "status": "completed", "model": model,
		}
		if includeUsage {
			input := positiveOrOne(scenario.InputTokens)
			output := positiveOrOne(scenario.OutputTokens)
			response["usage"] = map[string]any{
				"input_tokens":          input,
				"input_tokens_details":  map[string]any{"cached_tokens": scenario.CacheReadTokens},
				"output_tokens":         output,
				"output_tokens_details": map[string]any{"reasoning_tokens": 0},
				"total_tokens":          input + output,
			}
		}
		if !writeSSEEvent(w, flusher, "response.completed", map[string]any{
			"type": "response.completed", "response": response,
		}) {
			return
		}
	}
	if slow {
		<-r.Context().Done()
	}
}

func writeSSEEvent(w io.Writer, flusher http.Flusher, event string, payload any) bool {
	data, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
		return false
	}
	if flusher != nil {
		flusher.Flush()
	}
	return true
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
