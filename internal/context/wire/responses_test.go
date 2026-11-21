package wire

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// responsesMessagesOfType returns all messages with a content type.
func responsesMessagesOfType(messages []core.Message, contentType string) []core.Message {
	var out []core.Message
	for _, msg := range messages {
		if msg.ContentType == contentType {
			out = append(out, msg)
		}
	}
	return out
}

// TestResponsesParseRequestFullFixture parses the all-features fixture.
func TestResponsesParseRequestFullFixture(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := readFixture(t, "responses_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if req.Protocol != ProtocolOpenAIResponses {
		t.Fatalf("Protocol = %q", req.Protocol)
	}
	if req.Model != "gpt-6-luna" || req.MaxTokens != 512 || !req.Stream {
		t.Fatalf("model=%q max=%d stream=%v", req.Model, req.MaxTokens, req.Stream)
	}
	if want := "Be brief.\n\ndev note"; req.System != want {
		t.Fatalf("System = %q, want %q", req.System, want)
	}
	if len(req.Messages) != 8 {
		t.Fatalf("len(Messages) = %d, want 8: %+v", len(req.Messages), req.Messages)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "lookup" || req.Tools[0].Schema == nil {
		t.Fatalf("Tools = %+v", req.Tools)
	}

	if req.Messages[0].Text != "hi" || req.Messages[0].Role != "user" {
		t.Fatalf("message 0 = %+v", req.Messages[0])
	}
	if req.Messages[0].Meta[MetaMsgIndex] != "1" {
		t.Fatalf("message 0 msg_index = %q", req.Messages[0].Meta[MetaMsgIndex])
	}

	images := responsesMessagesOfType(req.Messages, "image")
	if len(images) != 1 || images[0].Text != "https://example.com/a.png" {
		t.Fatalf("images = %+v", images)
	}

	reasoning := responsesMessagesOfType(req.Messages, "reasoning")
	if len(reasoning) != 1 || reasoning[0].Text != "thinking" {
		t.Fatalf("reasoning = %+v", reasoning)
	}
	if reasoning[0].Meta[MetaEncryptedContent] != "enc" {
		t.Fatalf("encrypted_content = %q", reasoning[0].Meta[MetaEncryptedContent])
	}

	calls := responsesMessagesOfType(req.Messages, "tool-call")
	if len(calls) != 1 {
		t.Fatalf("tool calls = %+v", calls)
	}
	if calls[0].ToolCallID != "call_1" || calls[0].ToolName != "lookup" || calls[0].Text != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", calls[0])
	}
	if calls[0].Meta[MetaItemID] != "fc_1" {
		t.Fatalf("item id = %q", calls[0].Meta[MetaItemID])
	}

	results := responsesMessagesOfType(req.Messages, "tool-result")
	if len(results) != 1 || results[0].ToolCallID != "call_1" || results[0].Text != "result" {
		t.Fatalf("tool results = %+v", results)
	}

	// item_reference is opaque but must be represented so it can be replayed.
	var opaque core.Message
	for _, msg := range req.Messages {
		if strings.Contains(msg.Meta[MetaRawBlock], "item_reference") {
			opaque = msg
			break
		}
	}
	if opaque.Meta[MetaRawBlock] == "" {
		t.Fatalf("item_reference not represented: %+v", req.Messages)
	}

	last := req.Messages[len(req.Messages)-1]
	if last.Role != "assistant" || last.Text != "answer" {
		t.Fatalf("last message = %+v", last)
	}
}

// TestResponsesParseRequestVariants covers input shapes.
func TestResponsesParseRequestVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		body       string
		wantSystem string
		wantMsgs   int
		check      func(t *testing.T, req *Request)
	}{
		{
			name:     "string input",
			body:     `{"model":"m","input":"hi"}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.Messages[0].Text != "hi" || req.Messages[0].Meta[MetaContentString] != "true" {
					t.Fatalf("message = %+v", req.Messages[0])
				}
			},
		},
		{
			name:     "empty input with previous id",
			body:     `{"model":"m","previous_response_id":"resp_1","input":[]}`,
			wantMsgs: 0,
		},
		{
			name:     "missing input",
			body:     `{"model":"m","previous_response_id":"resp_1"}`,
			wantMsgs: 0,
		},
		{
			name:       "instructions",
			body:       `{"model":"m","instructions":"sys","input":[]}`,
			wantSystem: "sys",
			wantMsgs:   0,
		},
		{
			name:       "developer item",
			body:       `{"model":"m","input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"dev"}]}]}`,
			wantSystem: "dev",
			wantMsgs:   0,
		},
		{
			name:       "system item",
			body:       `{"model":"m","input":[{"role":"system","content":"sys"}]}`,
			wantSystem: "sys",
			wantMsgs:   0,
		},
		{
			name:     "constraints in original",
			body:     `{"model":"m","temperature":0.7,"top_p":0.8,"metadata":{"k":"v"},"store":false,"truncation":"auto","input":[]}`,
			wantMsgs: 0,
			check: func(t *testing.T, req *Request) {
				if !bytes.Contains(req.Original, []byte(`"temperature"`)) {
					t.Fatalf("original lost temperature")
				}
			},
		},
		{
			name:     "max output tokens",
			body:     `{"model":"m","max_output_tokens":99,"input":[]}`,
			wantMsgs: 0,
			check: func(t *testing.T, req *Request) {
				if req.MaxTokens != 99 {
					t.Fatalf("MaxTokens = %d", req.MaxTokens)
				}
			},
		},
		{
			name:     "output text part",
			body:     `{"model":"m","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.Messages[0].Role != "assistant" || req.Messages[0].Text != "a" {
					t.Fatalf("message = %+v", req.Messages[0])
				}
			},
		},
		{
			name:     "function call output array",
			body:     `{"model":"m","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"output_text","text":"a"},{"type":"output_text","text":"b"}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.Messages[0].Text != "a\nb" {
					t.Fatalf("output = %q", req.Messages[0].Text)
				}
			},
		},
		{
			name:     "flat and nested tools",
			body:     `{"model":"m","tools":[{"type":"function","name":"flat","parameters":{"type":"object"}},{"type":"function","function":{"name":"nested","parameters":{"type":"object"}}}],"input":[]}`,
			wantMsgs: 0,
			check: func(t *testing.T, req *Request) {
				if len(req.Tools) != 2 || req.Tools[0].Name != "flat" || req.Tools[1].Name != "nested" {
					t.Fatalf("Tools = %+v", req.Tools)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := NewResponsesAdapter().ParseRequest([]byte(tc.body))
			if err != nil {
				t.Fatalf("ParseRequest: %v", err)
			}
			if len(req.Messages) != tc.wantMsgs {
				t.Fatalf("len(Messages) = %d, want %d: %+v", len(req.Messages), tc.wantMsgs, req.Messages)
			}
			if tc.wantSystem != "" && req.System != tc.wantSystem {
				t.Fatalf("System = %q, want %q", req.System, tc.wantSystem)
			}
			if tc.check != nil {
				tc.check(t, req)
			}
		})
	}
}

// TestResponsesParseRequestErrors covers malformed request shapes.
func TestResponsesParseRequestErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"null", `null`},
		{"array", `[]`},
		{"invalid", `{"input":`},
		{"input number", `{"model":"m","input":5}`},
		{"input object", `{"model":"m","input":{}}`},
		{"input item number", `{"model":"m","input":[5]}`},
		{"input item null", `{"model":"m","input":[null]}`},
		{"instructions number", `{"model":"m","instructions":5,"input":[]}`},
		{"content number", `{"model":"m","input":[{"role":"user","content":5}]}`},
		{"content part number", `{"model":"m","input":[{"role":"user","content":[5]}]}`},
		{"tool number", `{"model":"m","tools":[5],"input":[]}`},
		{"tool parameters number", `{"model":"m","tools":[{"type":"function","name":"x","parameters":5}],"input":[]}`},
		{"max output string", `{"model":"m","max_output_tokens":"10","input":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewResponsesAdapter().ParseRequest([]byte(tc.body)); err == nil {
				t.Fatalf("ParseRequest(%q) = nil error", tc.body)
			} else if !errors.Is(err, ErrMalformedRequest) {
				t.Fatalf("ParseRequest(%q) error = %v, want ErrMalformedRequest", tc.body, err)
			}
		})
	}
}

// TestResponsesRenderRoundTripFullFixture verifies fields and items survive.
func TestResponsesRenderRoundTripFullFixture(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := readFixture(t, "responses_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	assertJSONEqual(t, out, body)

	rendered := decodeObject(t, out)
	for _, field := range []string{"temperature", "top_p", "metadata", "store", "truncation", "reasoning", "text", "tool_choice", "parallel_tool_calls", "x_vendor"} {
		if _, ok := rendered[field]; !ok {
			t.Fatalf("rendered body lost %q: %s", field, out)
		}
	}
	if rendered["previous_response_id"] != "resp_prev" {
		t.Fatalf("previous_response_id = %#v, want preserved on round-trip", rendered["previous_response_id"])
	}
	if rendered["max_output_tokens"] != float64(512) || rendered["stream"] != true {
		t.Fatalf("max_output_tokens/stream changed: %s", out)
	}
	items, _ := rendered["input"].([]any)
	if len(items) != 8 {
		t.Fatalf("input items = %d, want 8: %s", len(items), out)
	}
	tools, _ := rendered["tools"].([]any)
	tool, _ := tools[0].(map[string]any)
	if tool["strict"] != true {
		t.Fatalf("tool strict lost: %#v", tool)
	}
}

// TestResponsesRenderInstructionsAppend verifies instructions append and
// system item preservation.
func TestResponsesRenderInstructionsAppend(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()

	t.Run("append to existing instructions", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","instructions":"base","input":[]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine", NudgeText: "nudge"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		if rendered["instructions"] != "base\n\ndoctrine" {
			t.Fatalf("instructions = %#v", rendered["instructions"])
		}
		items, _ := rendered["input"].([]any)
		nudge, _ := items[len(items)-1].(map[string]any)
		if nudge["role"] != "user" || nudge["content"] != "nudge" {
			t.Fatalf("nudge item = %#v", nudge)
		}
	})

	t.Run("create instructions", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","input":[]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{NudgeText: "nudge"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		if _, ok := rendered["instructions"]; ok {
			t.Fatalf("nudge must not become instructions: %#v", rendered["instructions"])
		}
		items, _ := rendered["input"].([]any)
		nudge, _ := items[0].(map[string]any)
		if nudge["role"] != "user" || nudge["content"] != "nudge" {
			t.Fatalf("nudge item = %#v", nudge)
		}
	})

	t.Run("preserve developer item", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","input":[{"type":"message","role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		items, _ := rendered["input"].([]any)
		if len(items) != 2 {
			t.Fatalf("input items = %d, want 2: %s", len(items), out)
		}
		first, _ := items[0].(map[string]any)
		if first["role"] != "developer" || first["content"] != "dev" {
			t.Fatalf("developer item = %#v", first)
		}
		if rendered["instructions"] != "doctrine" {
			t.Fatalf("instructions = %#v", rendered["instructions"])
		}
	})
}

// TestResponsesPreviousResponseIDInvalidated verifies the plan §5.4 behavior:
// a rewritten context drops the stale chain id.
func TestResponsesPreviousResponseIDInvalidated(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := readFixture(t, "responses_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}

	// A synthetic summary means the context was rewritten: the previous
	// response chain no longer describes the rendered input.
	messages := []core.Message{
		{Role: "user", ContentType: "text", Text: "[Compressed conversation section] summary"},
		req.Messages[len(req.Messages)-1],
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if _, ok := rendered["previous_response_id"]; ok {
		t.Fatalf("previous_response_id survived a rewritten context: %s", out)
	}

	// Injecting a nudge is also a rewrite.
	out, err = adapter.RenderRequest(req, req.Messages, RenderOptions{NudgeText: "please compress"})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered = decodeObject(t, out)
	if _, ok := rendered["previous_response_id"]; ok {
		t.Fatalf("previous_response_id survived nudge injection: %s", out)
	}

	// An untouched render keeps it.
	out, err = adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered = decodeObject(t, out)
	if rendered["previous_response_id"] != "resp_prev" {
		t.Fatalf("previous_response_id dropped on round-trip: %s", out)
	}
}

// TestResponsesRenderToolInjection verifies compression tools are appended.
func TestResponsesRenderToolInjection(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := readFixture(t, "responses_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	tools := append(append([]ToolDef(nil), req.Tools...), CompressionToolDefs()...)
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{Tools: tools})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	renderedTools, _ := rendered["tools"].([]any)
	if len(renderedTools) != 5 {
		t.Fatalf("tools = %d, want 5", len(renderedTools))
	}
	lookup := renderedTools[0].(map[string]any)
	if lookup["strict"] != true {
		t.Fatalf("lookup strict lost: %#v", lookup)
	}
	compress := renderedTools[1].(map[string]any)
	if compress["type"] != "function" || compress["name"] != ToolCompress {
		t.Fatalf("compress tool = %#v", compress)
	}
	if _, ok := compress["parameters"]; !ok {
		t.Fatalf("compress parameters missing: %#v", compress)
	}
	// Flat Responses tools must not nest a "function" object.
	if _, ok := compress["function"]; ok {
		t.Fatalf("compress tool used nested function shape: %#v", compress)
	}
}

// TestResponsesRenderToolResult verifies function_call_output rendering.
func TestResponsesRenderToolResult(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	req, err := adapter.ParseRequest([]byte(`{"model":"m","input":[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}]}`))
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	extended, err := adapter.RenderToolResult(ToolCall{ID: "call_1", Name: "lookup"}, []byte(`{"ok":1}`), req.Messages)
	if err != nil {
		t.Fatalf("RenderToolResult: %v", err)
	}
	last := extended[len(extended)-1]
	if last.Role != "tool" || last.ContentType != "tool-result" || last.ToolCallID != "call_1" {
		t.Fatalf("tool result = %+v", last)
	}
	out, err := adapter.RenderRequest(req, extended, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	items, _ := rendered["input"].([]any)
	if len(items) != 2 {
		t.Fatalf("input items = %d, want 2", len(items))
	}
	result, _ := items[1].(map[string]any)
	if result["type"] != "function_call_output" || result["call_id"] != "call_1" || result["output"] != `{"ok":1}` {
		t.Fatalf("function_call_output = %#v", result)
	}
	reparsed, err := adapter.ParseRequest(out)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	results := responsesMessagesOfType(reparsed.Messages, "tool-result")
	if len(results) != 1 || results[0].ToolCallID != "call_1" || results[0].Text != `{"ok":1}` {
		t.Fatalf("reparsed results = %+v", results)
	}
	if _, err := adapter.RenderToolResult(ToolCall{Name: "x"}, nil, nil); !errors.Is(err, ErrEmptyToolCallID) {
		t.Fatalf("empty id error = %v", err)
	}
}

// TestResponsesRenderStringInputPreserved verifies a bare string input stays a
// string when unchanged.
func TestResponsesRenderStringInputPreserved(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := []byte(`{"model":"m","input":"hello","store":false}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	assertJSONEqual(t, out, body)
	rendered := decodeObject(t, out)
	if rendered["input"] != "hello" {
		t.Fatalf("input = %#v, want string", rendered["input"])
	}
}

// TestResponsesRenderSynthetic verifies a Request without Original.
func TestResponsesRenderSynthetic(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	req := &Request{
		Protocol:  ProtocolOpenAIResponses,
		Model:     "m",
		MaxTokens: 42,
		Stream:    true,
	}
	messages := []core.Message{
		{Role: "user", ContentType: "text", Text: "hi"},
		{Role: "assistant", ContentType: "text", Text: "hello"},
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{SystemAppend: "doctrine"})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if rendered["model"] != "m" || rendered["max_output_tokens"] != float64(42) || rendered["stream"] != true {
		t.Fatalf("synthetic fields = %#v", rendered)
	}
	if rendered["instructions"] != "doctrine" {
		t.Fatalf("instructions = %#v", rendered["instructions"])
	}
	items, _ := rendered["input"].([]any)
	if len(items) != 2 {
		t.Fatalf("input items = %d, want 2: %s", len(items), out)
	}
}

// TestResponsesRenderGolden verifies stable byte output.
func TestResponsesRenderGolden(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := []byte(`{"model":"m","input":"hi","stream":true}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	want := `{"input":"hi","model":"m","stream":true}`
	if string(out) != want {
		t.Fatalf("golden mismatch\n got: %s\nwant: %s", out, want)
	}
}

// TestResponsesParseResponse covers non-stream usage and function calls.
func TestResponsesParseResponse(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()

	t.Run("fyt incomplete response", func(t *testing.T) {
		t.Parallel()
		body := readFixture(t, "responses_response_fyt.json")
		usage, tools, err := adapter.ParseResponse(body)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		want := Usage{Input: 31, Output: 10, CacheRead: 0}
		if usage == nil || *usage != want {
			t.Fatalf("usage = %+v, want %+v", usage, want)
		}
		if len(tools) != 0 {
			t.Fatalf("tools = %+v", tools)
		}
	})

	t.Run("function calls and cached usage", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"t"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"calling"}]},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"compress","arguments":"{\"ranges\":[]}"},{"type":"function_call","id":"fc_2","call_id":"call_2","name":"acp_status","arguments":"{}"}],"usage":{"input_tokens":20,"output_tokens":8,"input_tokens_details":{"cached_tokens":6}}}`)
		usage, tools, err := adapter.ParseResponse(body)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		want := Usage{Input: 20, Output: 8, CacheRead: 6}
		if usage == nil || *usage != want {
			t.Fatalf("usage = %+v, want %+v", usage, want)
		}
		if len(tools) != 2 {
			t.Fatalf("tools = %+v", tools)
		}
		if tools[0].ID != "call_1" || tools[0].Name != "compress" || tools[0].Index != 2 {
			t.Fatalf("tools[0] = %+v", tools[0])
		}
		if tools[1].ID != "call_2" || tools[1].Name != "acp_status" || tools[1].Index != 3 {
			t.Fatalf("tools[1] = %+v", tools[1])
		}
	})

	t.Run("no usage", func(t *testing.T) {
		t.Parallel()
		usage, tools, err := adapter.ParseResponse([]byte(`{"output":[]}`))
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		if usage != nil || tools != nil {
			t.Fatalf("usage=%+v tools=%+v", usage, tools)
		}
	})

	t.Run("upstream error", func(t *testing.T) {
		t.Parallel()
		_, _, err := adapter.ParseResponse([]byte(`{"error":{"message":"bad","type":"invalid_request_error"}}`))
		if !errors.Is(err, ErrUpstreamError) || !strings.Contains(err.Error(), "bad") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		t.Parallel()
		if _, _, err := adapter.ParseResponse([]byte(`{`)); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("error = %v", err)
		}
		if _, _, err := adapter.ParseResponse([]byte(`null`)); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("null error = %v", err)
		}
		if _, _, err := adapter.ParseResponse([]byte(`{"output":[5]}`)); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("bad output error = %v", err)
		}
	})
}

// TestResponsesParseStreamRealFixture consumes the real FYT stream.
func TestResponsesParseStreamRealFixture(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	stream := readFixture(t, "responses_stream_fyt.sse")
	usageDeltas, toolDeltas := feedSSE(t, adapter, acc, stream)

	if !acc.Done {
		t.Fatalf("Done = false")
	}
	if acc.ResponseID == "" {
		t.Fatalf("ResponseID is empty")
	}
	if acc.StopReason != "incomplete" {
		t.Fatalf("StopReason = %q", acc.StopReason)
	}
	if !strings.Contains(acc.Reasoning(), "We need answer") {
		t.Fatalf("reasoning = %q", acc.Reasoning())
	}
	if acc.Text() != "" {
		t.Fatalf("text = %q, want empty", acc.Text())
	}
	usage := acc.Usage()
	if usage.Input != 31 || usage.Output != 10 || usage.CacheRead != 0 {
		t.Fatalf("usage = %+v", usage)
	}
	if len(usageDeltas) != 1 {
		t.Fatalf("usage deltas = %+v", usageDeltas)
	}
	if len(toolDeltas) != 0 || len(acc.ToolCalls()) != 0 {
		t.Fatalf("unexpected tool calls: %+v %+v", toolDeltas, acc.ToolCalls())
	}
}

// TestResponsesParseStreamToolCall verifies function_call streaming.
func TestResponsesParseStreamToolCall(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	stream := []byte(`event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"compress","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"ranges\":"}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"s\"}]}"}

event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"ranges\":[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"s\"}]}"}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"compress","arguments":"{\"ranges\":[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"s\"}]}","status":"completed"}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":15,"output_tokens":9,"input_tokens_details":{"cached_tokens":4}},"output":[]}}
`)
	usageDeltas, toolDeltas := feedSSE(t, adapter, acc, stream)

	if !acc.Done {
		t.Fatalf("Done = false")
	}
	if acc.ResponseID != "resp_1" {
		t.Fatalf("ResponseID = %q", acc.ResponseID)
	}
	if acc.StopReason != "completed" {
		t.Fatalf("StopReason = %q", acc.StopReason)
	}
	if acc.Usage() != (Usage{Input: 15, Output: 9, CacheRead: 4}) {
		t.Fatalf("usage = %+v", acc.Usage())
	}
	if len(usageDeltas) != 1 {
		t.Fatalf("usage deltas = %+v", usageDeltas)
	}
	calls := acc.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("ToolCalls = %+v", calls)
	}
	wantArgs := `{"ranges":[{"startRef":"m1","endRef":"m2","summary":"s"}]}`
	if calls[0].ID != "call_1" || calls[0].Name != "compress" || calls[0].Arguments != wantArgs {
		t.Fatalf("call = %+v", calls[0])
	}
	if finished := acc.FinishedToolCalls(); len(finished) != 1 {
		t.Fatalf("FinishedToolCalls = %+v", finished)
	}
	var nameSeen, doneSeen bool
	var args bytes.Buffer
	for _, delta := range toolDeltas {
		if delta.Name == "compress" && delta.ID == "call_1" {
			nameSeen = true
		}
		if delta.Done {
			doneSeen = true
		}
		args.WriteString(delta.ArgumentsDelta)
	}
	if !nameSeen || !doneSeen {
		t.Fatalf("tool deltas = %+v", toolDeltas)
	}
	if args.String() != wantArgs {
		t.Fatalf("delta args = %q, want %q", args.String(), wantArgs)
	}
}

// TestResponsesParseStreamTerminalOnly verifies function calls delivered only
// in the terminal response output.
func TestResponsesParseStreamTerminalOnly(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	feedSSE(t, adapter, acc, []byte(`event: response.incomplete
data: {"type":"response.incomplete","response":{"id":"resp_2","status":"incomplete","usage":{"input_tokens":5,"output_tokens":2},"output":[{"type":"function_call","id":"fc_9","call_id":"call_9","name":"decompress","arguments":"{\"blockId\":\"b1\"}"}]}}
`))
	if !acc.Done {
		t.Fatalf("Done = false")
	}
	calls := acc.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("ToolCalls = %+v", calls)
	}
	if calls[0].ID != "call_9" || calls[0].Name != "decompress" || calls[0].Arguments != `{"blockId":"b1"}` {
		t.Fatalf("call = %+v", calls[0])
	}
	if len(acc.FinishedToolCalls()) != 1 {
		t.Fatalf("finished = %+v", acc.FinishedToolCalls())
	}
	if acc.Usage() != (Usage{Input: 5, Output: 2}) {
		t.Fatalf("usage = %+v", acc.Usage())
	}
}

// TestResponsesParseStreamTextAndReasoning verifies text/reasoning deltas.
func TestResponsesParseStreamTextAndReasoning(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	feedSSE(t, adapter, acc, []byte(`event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","delta":"think"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"hello "}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"world"}

event: response.done
data: {"type":"response.done","response":{"id":"resp_3","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"input_tokens_details":{"cached_tokens":1}}}}
`))
	if acc.Text() != "hello world" {
		t.Fatalf("Text = %q", acc.Text())
	}
	if acc.Reasoning() != "think" {
		t.Fatalf("Reasoning = %q", acc.Reasoning())
	}
	if !acc.Done || acc.StopReason != "completed" {
		t.Fatalf("done=%v stop=%q", acc.Done, acc.StopReason)
	}
	if acc.Usage() != (Usage{Input: 1, Output: 2, CacheRead: 1}) {
		t.Fatalf("usage = %+v", acc.Usage())
	}
}

// TestResponsesParseStreamErrors covers malformed events and failed responses.
func TestResponsesParseStreamErrors(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	cases := []struct {
		name string
		line string
		want error
	}{
		{"malformed", `data: {"type":`, ErrMalformedStream},
		{"error event", `data: {"type":"error","error":{"message":"boom","type":"server_error"}}`, ErrUpstreamError},
		{"response failed", `data: {"type":"response.failed","response":{"id":"r","status":"failed","error":{"message":"failed hard","type":"server_error"}}}`, ErrUpstreamError},
		{"response failed no error", `data: {"type":"response.failed","response":{"id":"r","status":"failed"}}`, ErrUpstreamError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acc := NewStreamAcc(ProtocolOpenAIResponses)
			if _, _, err := adapter.ParseStreamLine([]byte(tc.line), acc); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestResponsesStreamLineHandling verifies comments, unknown events, done
// marker and event fallback.
func TestResponsesStreamLineHandling(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	for _, line := range []string{
		": ping",
		"",
		"event: response.created",
		`data: {"response":{"id":"resp_x"}}`,
		"event: response.some_future_event",
		`data: {"foo":"bar"}`,
		"data: [DONE]",
	} {
		if _, _, err := adapter.ParseStreamLine([]byte(line), acc); err != nil {
			t.Fatalf("ParseStreamLine(%q): %v", line, err)
		}
	}
	if acc.ResponseID != "resp_x" {
		t.Fatalf("ResponseID = %q", acc.ResponseID)
	}
	if !acc.Done {
		t.Fatalf("[DONE] did not mark Done")
	}
}

// TestResponsesStreamCRLF verifies CRLF framing.
func TestResponsesStreamCRLF(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	feedSSE(t, adapter, acc, []byte("event: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"crlf\"}\r\n\r\n"))
	if acc.Text() != "crlf" {
		t.Fatalf("Text = %q", acc.Text())
	}
}

// TestResponsesStreamUsageWithoutChoices verifies usage-only events are
// recorded even when no output items are present.
func TestResponsesStreamUsageWithoutChoices(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	feedSSE(t, adapter, acc, []byte(`event: response.completed
data: {"type":"response.completed","response":{"id":"r","status":"completed","usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":0}}}}
`))
	if !acc.HasUsage() {
		t.Fatalf("HasUsage = false")
	}
	if acc.Usage() != (Usage{}) {
		t.Fatalf("usage = %+v", acc.Usage())
	}
}

// TestResponsesStreamArgumentsBeforeAdded verifies a delta that arrives before
// output_item.added still creates an accumulator.
func TestResponsesStreamArgumentsBeforeAdded(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	acc := NewStreamAcc(ProtocolOpenAIResponses)
	feedSSE(t, adapter, acc, []byte(`data: {"type":"response.function_call_arguments.delta","item_id":"fc_x","output_index":2,"delta":"{\"a\":1}"}
data: {"type":"response.output_item.done","output_index":2,"item":{"id":"fc_x","type":"function_call","call_id":"call_x","name":"acp_status","arguments":"{\"a\":1}"}}
`))
	calls := acc.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "call_x" || calls[0].Name != "acp_status" || calls[0].Arguments != `{"a":1}` {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestResponsesRenderReasoningPreserved verifies reasoning summary and
// encrypted content round-trip after edits.
func TestResponsesRenderReasoningPreserved(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := readFixture(t, "responses_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	messages := append([]core.Message(nil), req.Messages...)
	for i, msg := range messages {
		if msg.ContentType == "reasoning" {
			messages[i].Text = "edited reasoning"
		}
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	items, _ := rendered["input"].([]any)
	var reasoning map[string]any
	for _, entry := range items {
		item, _ := entry.(map[string]any)
		if item["type"] == "reasoning" {
			reasoning = item
			break
		}
	}
	if reasoning == nil {
		t.Fatalf("reasoning item missing: %s", out)
	}
	if reasoning["encrypted_content"] != "enc" {
		t.Fatalf("encrypted_content = %#v", reasoning["encrypted_content"])
	}
	summary, _ := reasoning["summary"].([]any)
	part, _ := summary[0].(map[string]any)
	if part["text"] != "edited reasoning" {
		t.Fatalf("summary = %#v", summary)
	}
}

// TestResponsesImageDetail verifies input_image detail is captured in Meta.
func TestResponsesImageDetail(t *testing.T) {
	t.Parallel()
	req, err := NewResponsesAdapter().ParseRequest(readFixture(t, "responses_request_full.json"))
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	images := responsesMessagesOfType(req.Messages, "image")
	if len(images) != 1 || images[0].Meta[MetaImageDetail] != "high" {
		t.Fatalf("images = %+v", images)
	}
}

// TestResponsesOutputArrayPreserved verifies a function_call_output content
// array keeps its shape when the extracted text is unchanged.
func TestResponsesOutputArrayPreserved(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"output_text","text":"result","x_part":1}]}]}`)
	adapter := NewResponsesAdapter()
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	assertJSONEqual(t, out, body)
}

// TestResponsesRenderCoreSummaryInPlace verifies a compressed-section summary
// stays at its input position as an inline system message item.
func TestResponsesRenderCoreSummaryInPlace(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	body := []byte(`{"model":"m","instructions":"sys","input":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	summary := core.Message{
		RawID:       core.SummaryMessageID("b1"),
		Role:        "system",
		ContentType: "text",
		Text:        core.SummaryHeader + "\nsummary body",
	}
	messages := []core.Message{req.Messages[0], summary, req.Messages[1], req.Messages[2]}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{SystemAppend: "doctrine"})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if rendered["instructions"] != "sys\n\ndoctrine" {
		t.Fatalf("instructions = %#v", rendered["instructions"])
	}
	items, _ := rendered["input"].([]any)
	if len(items) != 4 {
		t.Fatalf("input items = %d, want 4: %s", len(items), out)
	}
	inline, _ := items[1].(map[string]any)
	if inline["role"] != "system" || inline["type"] != "message" {
		t.Fatalf("inline summary = %#v", inline)
	}
	text, _ := inline["content"].(string)
	if !strings.Contains(text, core.SummaryHeader) {
		t.Fatalf("inline summary content = %#v", inline["content"])
	}
}

// TestResponsesStripCoreRefTagsFromToolContent verifies core citation tags do
// not leak into function_call_output.
func TestResponsesStripCoreRefTagsFromToolContent(t *testing.T) {
	t.Parallel()
	adapter := NewResponsesAdapter()
	req := &Request{Protocol: ProtocolOpenAIResponses, Model: "m"}
	messages := []core.Message{
		{Role: "assistant", ContentType: "tool-call", Text: `{}`, ToolName: "lookup", ToolCallID: "c1"},
		{
			Role:        "tool",
			ContentType: "tool-result",
			Text:        "[ref=m00002] result",
			ToolCallID:  "c1",
			Meta:        map[string]string{MetaOriginalText: "result"},
		},
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	items, _ := rendered["input"].([]any)
	result, _ := items[1].(map[string]any)
	if result["output"] != "result" {
		t.Fatalf("output = %#v", result["output"])
	}
}
