package wire

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// chatMessagesOfType returns all messages with a content type.
func chatMessagesOfType(messages []core.Message, contentType string) []core.Message {
	var out []core.Message
	for _, msg := range messages {
		if msg.ContentType == contentType {
			out = append(out, msg)
		}
	}
	return out
}

// TestChatParseRequestFullFixture parses the all-features fixture.
func TestChatParseRequestFullFixture(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := readFixture(t, "chat_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if req.Protocol != ProtocolOpenAIChat {
		t.Fatalf("Protocol = %q", req.Protocol)
	}
	if req.Model != "gpt-6-luna" || req.MaxTokens != 100 || !req.Stream {
		t.Fatalf("model=%q max=%d stream=%v", req.Model, req.MaxTokens, req.Stream)
	}
	if want := "You are terse.\n\ndev note"; req.System != want {
		t.Fatalf("System = %q, want %q", req.System, want)
	}
	if len(req.Messages) != 7 {
		t.Fatalf("len(Messages) = %d, want 7: %+v", len(req.Messages), req.Messages)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "lookup" || req.Tools[0].Schema == nil {
		t.Fatalf("Tools = %+v", req.Tools)
	}

	// User string content.
	if req.Messages[0].Role != "user" || req.Messages[0].Text != "hi" {
		t.Fatalf("message 0 = %+v", req.Messages[0])
	}
	if req.Messages[0].Meta[MetaMsgIndex] != "2" {
		t.Fatalf("message 0 msg_index = %q", req.Messages[0].Meta[MetaMsgIndex])
	}

	// Multimodal user message.
	images := chatMessagesOfType(req.Messages, "image")
	if len(images) != 1 {
		t.Fatalf("images = %+v", images)
	}
	if images[0].Text != "https://example.com/a.png" || images[0].Meta[MetaImageDetail] != "high" {
		t.Fatalf("image = %+v", images[0])
	}

	// Assistant reasoning + tool call.
	reasoning := chatMessagesOfType(req.Messages, "reasoning")
	if len(reasoning) != 1 || reasoning[0].Text != "thinking" {
		t.Fatalf("reasoning = %+v", reasoning)
	}
	calls := chatMessagesOfType(req.Messages, "tool-call")
	if len(calls) != 1 {
		t.Fatalf("tool calls = %+v", calls)
	}
	if calls[0].ToolCallID != "call_1" || calls[0].ToolName != "lookup" || calls[0].Text != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", calls[0])
	}
	if !strings.Contains(calls[0].Meta[MetaRawBlock], `"call_1"`) {
		t.Fatalf("tool call raw = %q", calls[0].Meta[MetaRawBlock])
	}

	// Tool result.
	results := chatMessagesOfType(req.Messages, "tool-result")
	if len(results) != 1 || results[0].ToolCallID != "call_1" || results[0].Text != "result" {
		t.Fatalf("tool results = %+v", results)
	}
	if results[0].Role != "tool" {
		t.Fatalf("tool result role = %q", results[0].Role)
	}
}

// TestChatParseRequestVariants covers message shapes and fallbacks.
func TestChatParseRequestVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		body       string
		wantSystem string
		wantMsgs   int
		check      func(t *testing.T, req *Request)
	}{
		{
			name:     "minimal",
			body:     `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			wantMsgs: 1,
		},
		{
			name:       "system array",
			body:       `{"model":"m","messages":[{"role":"system","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},{"role":"user","content":"hi"}]}`,
			wantSystem: "a\nb",
			wantMsgs:   1,
		},
		{
			name:       "developer role",
			body:       `{"model":"m","messages":[{"role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`,
			wantSystem: "dev",
			wantMsgs:   1,
		},
		{
			name:     "content array text only",
			body:     `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`,
			wantMsgs: 2,
		},
		{
			name:     "content null assistant",
			body:     `{"model":"m","messages":[{"role":"assistant","content":null}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.Messages[0].Text != "" {
					t.Fatalf("empty assistant = %+v", req.Messages[0])
				}
			},
		},
		{
			name:     "legacy function_call",
			body:     `{"model":"m","messages":[{"role":"assistant","content":null,"function_call":{"name":"lookup","arguments":"{\"q\":1}"}}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				call := req.Messages[0]
				if call.ContentType != "tool-call" || call.ToolName != "lookup" || call.Text != `{"q":1}` {
					t.Fatalf("function_call = %+v", call)
				}
			},
		},
		{
			name:     "reasoning alias",
			body:     `{"model":"m","messages":[{"role":"assistant","content":"x","reasoning":"r"}]}`,
			wantMsgs: 2,
			check: func(t *testing.T, req *Request) {
				if req.Messages[0].ContentType != "reasoning" || req.Messages[0].Text != "r" {
					t.Fatalf("reasoning = %+v", req.Messages[0])
				}
			},
		},
		{
			name:     "unknown part preserved",
			body:     `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if !strings.Contains(req.Messages[0].Meta[MetaRawBlock], "input_audio") {
					t.Fatalf("raw part = %q", req.Messages[0].Meta[MetaRawBlock])
				}
			},
		},
		{
			name:     "max_completion_tokens fallback",
			body:     `{"model":"m","max_completion_tokens":321,"messages":[{"role":"user","content":"hi"}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.MaxTokens != 321 {
					t.Fatalf("MaxTokens = %d", req.MaxTokens)
				}
			},
		},
		{
			name:     "flat tool shape",
			body:     `{"model":"m","tools":[{"type":"function","name":"flat","description":"d","parameters":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if len(req.Tools) != 1 || req.Tools[0].Name != "flat" {
					t.Fatalf("Tools = %+v", req.Tools)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := NewChatAdapter().ParseRequest([]byte(tc.body))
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

// TestChatParseRequestErrors covers malformed requests.
func TestChatParseRequestErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"null", `null`},
		{"array", `[]`},
		{"invalid", `{"messages":`},
		{"messages wrong type", `{"model":"m","messages":{}}`},
		{"message wrong type", `{"model":"m","messages":[5]}`},
		{"message missing role", `{"model":"m","messages":[{"content":"hi"}]}`},
		{"content number", `{"model":"m","messages":[{"role":"user","content":5}]}`},
		{"content part not object", `{"model":"m","messages":[{"role":"user","content":[5]}]}`},
		{"tool wrong type", `{"model":"m","tools":[5],"messages":[{"role":"user","content":"hi"}]}`},
		{"tool parameters wrong type", `{"model":"m","tools":[{"type":"function","function":{"name":"x","parameters":5}}],"messages":[{"role":"user","content":"hi"}]}`},
		{"max tokens string", `{"model":"m","max_tokens":"10","messages":[{"role":"user","content":"hi"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewChatAdapter().ParseRequest([]byte(tc.body)); err == nil {
				t.Fatalf("ParseRequest(%q) = nil error", tc.body)
			} else if !errors.Is(err, ErrMalformedRequest) {
				t.Fatalf("ParseRequest(%q) error = %v, want ErrMalformedRequest", tc.body, err)
			}
		})
	}
}

// TestChatRenderRoundTripFullFixture verifies unknown fields and message
// structure survive.
func TestChatRenderRoundTripFullFixture(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := readFixture(t, "chat_request_full.json")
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
	for _, field := range []string{"temperature", "top_p", "stop", "seed", "stream_options", "metadata", "response_format", "logit_bias", "tool_choice", "parallel_tool_calls", "x_vendor"} {
		if _, ok := rendered[field]; !ok {
			t.Fatalf("rendered body lost %q: %s", field, out)
		}
	}
	if rendered["max_tokens"] != float64(100) || rendered["stream"] != true {
		t.Fatalf("max_tokens/stream changed: %s", out)
	}
	messages, _ := rendered["messages"].([]any)
	if len(messages) != 7 {
		t.Fatalf("rendered messages = %d, want 7 (5 core + 2 system)", len(messages))
	}
	system, _ := messages[0].(map[string]any)
	if system["role"] != "system" || system["name"] != "sys" || system["x_vendor"] != float64(1) {
		t.Fatalf("system message lost fields: %#v", system)
	}
	tools, _ := rendered["tools"].([]any)
	tool, _ := tools[0].(map[string]any)
	if tool["x_extra"] != true {
		t.Fatalf("tool extension lost: %#v", tool)
	}
}

// TestChatRenderSystemHandling verifies system reinsertion and appending.
func TestChatRenderSystemHandling(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()

	t.Run("append to last system", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","messages":[{"role":"system","content":"base"},{"role":"developer","content":[{"type":"text","text":"dev"}]},{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine", NudgeText: "nudge"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		messages, _ := rendered["messages"].([]any)
		if len(messages) != 4 {
			t.Fatalf("messages = %d, want 4: %s", len(messages), out)
		}
		first, _ := messages[0].(map[string]any)
		if first["content"] != "base" {
			t.Fatalf("first system changed: %#v", first)
		}
		developer, _ := messages[1].(map[string]any)
		parts, _ := developer["content"].([]any)
		if len(parts) != 2 {
			t.Fatalf("developer content = %#v", developer["content"])
		}
		part, _ := parts[1].(map[string]any)
		if part["text"] != "doctrine" {
			t.Fatalf("appended text = %#v", part)
		}
		nudge, _ := messages[3].(map[string]any)
		if nudge["role"] != "user" || nudge["content"] != "nudge" {
			t.Fatalf("nudge = %#v", nudge)
		}
	})

	t.Run("no system creates one", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		messages, _ := rendered["messages"].([]any)
		if len(messages) != 2 {
			t.Fatalf("messages = %d, want 2", len(messages))
		}
		system, _ := messages[0].(map[string]any)
		if system["role"] != "system" || system["content"] != "doctrine" {
			t.Fatalf("synthetic system = %#v", system)
		}
	})

	t.Run("core system messages render inline", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		messages := append([]core.Message{{Role: "system", ContentType: "text", Text: "core system"}}, req.Messages...)
		out, err := adapter.RenderRequest(req, messages, RenderOptions{})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		renderedMessages, _ := rendered["messages"].([]any)
		if len(renderedMessages) != 2 {
			t.Fatalf("messages = %d, want 2", len(renderedMessages))
		}
		system, _ := renderedMessages[0].(map[string]any)
		if system["content"] != "core system" {
			t.Fatalf("core system not folded: %#v", system)
		}
	})
}

// TestChatRenderToolInjection verifies tool upsert and compression schemas.
func TestChatRenderToolInjection(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := readFixture(t, "chat_request_full.json")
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
	if lookup["x_extra"] != true {
		t.Fatalf("original tool extension lost: %#v", lookup)
	}
	fn, _ := lookup["function"].(map[string]any)
	if fn["name"] != "lookup" {
		t.Fatalf("lookup function changed: %#v", fn)
	}
	compress := renderedTools[1].(map[string]any)
	fn, _ = compress["function"].(map[string]any)
	if compress["type"] != "function" || fn["name"] != ToolCompress {
		t.Fatalf("compress tool = %#v", compress)
	}
	if _, ok := fn["parameters"]; !ok {
		t.Fatalf("compress parameters missing: %#v", fn)
	}
}

// TestChatRenderToolResult verifies RenderToolResult round-trips.
func TestChatRenderToolResult(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	req, err := adapter.ParseRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`))
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	extended, err := adapter.RenderToolResult(ToolCall{ID: "call_1", Name: "lookup"}, []byte(`{"ok":1}`), req.Messages)
	if err != nil {
		t.Fatalf("RenderToolResult: %v", err)
	}
	last := extended[len(extended)-1]
	if last.Role != "tool" || last.ToolCallID != "call_1" || last.Text != `{"ok":1}` {
		t.Fatalf("tool result = %+v", last)
	}
	out, err := adapter.RenderRequest(req, extended, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages, _ := rendered["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(messages))
	}
	result, _ := messages[1].(map[string]any)
	if result["role"] != "tool" || result["tool_call_id"] != "call_1" || result["content"] != `{"ok":1}` {
		t.Fatalf("rendered tool result = %#v", result)
	}
	reparsed, err := adapter.ParseRequest(out)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	results := chatMessagesOfType(reparsed.Messages, "tool-result")
	if len(results) != 1 || results[0].ToolCallID != "call_1" || results[0].Text != `{"ok":1}` {
		t.Fatalf("reparsed tool results = %+v", results)
	}
	if _, err := adapter.RenderToolResult(ToolCall{Name: "x"}, nil, nil); !errors.Is(err, ErrEmptyToolCallID) {
		t.Fatalf("empty id error = %v", err)
	}
}

// TestChatRenderSyntheticMessageShapes verifies grouping and content shapes
// for messages with no original counterpart.
func TestChatRenderSyntheticMessageShapes(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	req := &Request{
		Protocol:  ProtocolOpenAIChat,
		Model:     "m",
		MaxTokens: 50,
		Stream:    true,
	}
	messages := []core.Message{
		{Role: "user", ContentType: "text", Text: "summary"},
		{Role: "assistant", ContentType: "reasoning", Text: "think"},
		{Role: "assistant", ContentType: "text", Text: "calling tools"},
		{Role: "assistant", ContentType: "tool-call", Text: `{"a":1}`, ToolName: "compress", ToolCallID: "call_9"},
		{Role: "tool", ContentType: "tool-result", Text: "ok", ToolCallID: "call_9"},
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{SystemAppend: "doctrine"})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if rendered["model"] != "m" || rendered["max_tokens"] != float64(50) || rendered["stream"] != true {
		t.Fatalf("synthetic fields = %#v", rendered)
	}
	renderedMessages, _ := rendered["messages"].([]any)
	if len(renderedMessages) != 4 {
		t.Fatalf("messages = %d, want 4: %s", len(renderedMessages), out)
	}
	system, _ := renderedMessages[0].(map[string]any)
	if system["role"] != "system" || system["content"] != "doctrine" {
		t.Fatalf("system = %#v", system)
	}
	assistant, _ := renderedMessages[2].(map[string]any)
	if assistant["content"] != "calling tools" {
		t.Fatalf("assistant content = %#v", assistant["content"])
	}
	if assistant["reasoning_content"] != "think" {
		t.Fatalf("reasoning = %#v", assistant["reasoning_content"])
	}
	calls, _ := assistant["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("tool calls = %#v", calls)
	}
	call, _ := calls[0].(map[string]any)
	fn, _ := call["function"].(map[string]any)
	if call["id"] != "call_9" || fn["name"] != "compress" || fn["arguments"] != `{"a":1}` {
		t.Fatalf("tool call = %#v", call)
	}
	tool, _ := renderedMessages[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "call_9" || tool["content"] != "ok" {
		t.Fatalf("tool = %#v", tool)
	}
}

// TestChatRenderGolden verifies stable byte output.
func TestChatRenderGolden(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	want := `{"messages":[{"content":"hi","role":"user"}],"model":"m","stream":true}`
	if string(out) != want {
		t.Fatalf("golden mismatch\n got: %s\nwant: %s", out, want)
	}
}

// TestChatParseResponse covers non-stream usage and tool calls.
func TestChatParseResponse(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()

	t.Run("tool calls and cached usage", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"calling","tool_calls":[{"id":"call_1","type":"function","function":{"name":"compress","arguments":"{\"ranges\":[]}"}},{"id":"call_2","type":"function","function":{"name":"acp_status","arguments":"{}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":3}}}`)
		usage, tools, err := adapter.ParseResponse(body)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		want := Usage{Input: 10, Output: 5, CacheRead: 3}
		if usage == nil || *usage != want {
			t.Fatalf("usage = %+v, want %+v", usage, want)
		}
		if len(tools) != 2 {
			t.Fatalf("tools = %+v", tools)
		}
		if tools[0].ID != "call_1" || tools[0].Name != "compress" || tools[0].Index != 0 {
			t.Fatalf("tools[0] = %+v", tools[0])
		}
		if tools[1].ID != "call_2" || tools[1].Name != "acp_status" || tools[1].Index != 1 {
			t.Fatalf("tools[1] = %+v", tools[1])
		}
		if _, err := tools[0].Input(); err != nil {
			t.Fatalf("tools[0].Input: %v", err)
		}
	})

	t.Run("anthropic-shaped usage aliases", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"choices":[{"message":{"content":"x"}}],"usage":{"input_tokens":7,"output_tokens":2,"cache_read_input_tokens":4,"cache_creation_input_tokens":1}}`)
		usage, _, err := adapter.ParseResponse(body)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		want := Usage{Input: 7, Output: 2, CacheRead: 4, CacheWrite: 1}
		if usage == nil || *usage != want {
			t.Fatalf("usage = %+v, want %+v", usage, want)
		}
	})

	t.Run("no usage", func(t *testing.T) {
		t.Parallel()
		usage, tools, err := adapter.ParseResponse([]byte(`{"choices":[{"message":{"content":"x"}}]}`))
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		if usage != nil || tools != nil {
			t.Fatalf("usage=%+v tools=%+v", usage, tools)
		}
	})

	t.Run("upstream error", func(t *testing.T) {
		t.Parallel()
		_, _, err := adapter.ParseResponse([]byte(`{"error":{"message":"rate limited","type":"rate_limit"}}`))
		if !errors.Is(err, ErrUpstreamError) || !strings.Contains(err.Error(), "rate limited") {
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
		if _, _, err := adapter.ParseResponse([]byte(`{"choices":[{"message":{"tool_calls":[5]}}]}`)); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("bad tool call error = %v", err)
		}
	})
}

// TestChatParseStreamToolCalls verifies streaming accumulation.
func TestChatParseStreamToolCalls(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	acc := NewStreamAcc(ProtocolOpenAIChat)
	stream := []byte(`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":"I"}}]}

data: {"choices":[{"index":0,"delta":{"content":" will"}}]}

data: {"choices":[{"index":0,"delta":{"reasoning_content":"think"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"compress","arguments":"{\"ranges\":"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"s\"}]}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":2}}}

data: [DONE]
`)
	usageDeltas, toolDeltas := feedSSE(t, adapter, acc, stream)

	if !acc.Done {
		t.Fatalf("Done = false")
	}
	if acc.ResponseID != "chatcmpl-1" {
		t.Fatalf("ResponseID = %q", acc.ResponseID)
	}
	if acc.Text() != "I will" {
		t.Fatalf("Text = %q", acc.Text())
	}
	if acc.Reasoning() != "think" {
		t.Fatalf("Reasoning = %q", acc.Reasoning())
	}
	if acc.StopReason != "tool_calls" {
		t.Fatalf("StopReason = %q", acc.StopReason)
	}
	usage := acc.Usage()
	if usage.Input != 11 || usage.Output != 7 || usage.CacheRead != 2 {
		t.Fatalf("usage = %+v", usage)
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

// TestChatParseStreamVariants covers content arrays, legacy calls and usage
// placement.
func TestChatParseStreamVariants(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()

	t.Run("content array and usage before done", func(t *testing.T) {
		t.Parallel()
		acc := NewStreamAcc(ProtocolOpenAIChat)
		feedSSE(t, adapter, acc, []byte(`data: {"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}]}
data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2}}
data: [DONE]
`))
		if acc.Text() != "ab" {
			t.Fatalf("Text = %q", acc.Text())
		}
		if acc.Usage() != (Usage{Input: 3, Output: 2}) {
			t.Fatalf("Usage = %+v", acc.Usage())
		}
		if !acc.Done {
			t.Fatalf("Done = false")
		}
	})

	t.Run("legacy function_call", func(t *testing.T) {
		t.Parallel()
		acc := NewStreamAcc(ProtocolOpenAIChat)
		feedSSE(t, adapter, acc, []byte(`data: {"choices":[{"index":0,"delta":{"function_call":{"name":"lookup","arguments":"{\"q\":"}}}]}
data: {"choices":[{"index":0,"delta":{"function_call":{"arguments":"1}"}}}]}
data: [DONE]
`))
		calls := acc.ToolCalls()
		if len(calls) != 1 || calls[0].Name != "lookup" || calls[0].Arguments != `{"q":1}` {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("finish without done", func(t *testing.T) {
		t.Parallel()
		acc := NewStreamAcc(ProtocolOpenAIChat)
		feedSSE(t, adapter, acc, []byte(`data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"stop"}]}
`))
		if acc.Done {
			t.Fatalf("Done = true, want false without [DONE]")
		}
		if acc.StopReason != "stop" {
			t.Fatalf("StopReason = %q", acc.StopReason)
		}
		if acc.Text() != "x" {
			t.Fatalf("Text = %q", acc.Text())
		}
	})

	t.Run("multiple tool calls", func(t *testing.T) {
		t.Parallel()
		acc := NewStreamAcc(ProtocolOpenAIChat)
		feedSSE(t, adapter, acc, []byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"compress","arguments":"{}"}},{"index":1,"id":"b","function":{"name":"acp_status","arguments":"{}"}}]}}]}
data: [DONE]
`))
		calls := acc.ToolCalls()
		if len(calls) != 2 || calls[0].Name != "compress" || calls[1].Name != "acp_status" {
			t.Fatalf("calls = %+v", calls)
		}
		if len(acc.FinishedToolCalls()) != 2 {
			t.Fatalf("finished = %+v", acc.FinishedToolCalls())
		}
	})
}

// TestChatParseStreamErrors covers malformed and error chunks.
func TestChatParseStreamErrors(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	cases := []struct {
		name string
		line string
		want error
	}{
		{"malformed", `data: {"choices":`, ErrMalformedStream},
		{"error object", `data: {"error":{"message":"boom","type":"server_error"}}`, ErrUpstreamError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acc := NewStreamAcc(ProtocolOpenAIChat)
			if _, _, err := adapter.ParseStreamLine([]byte(tc.line), acc); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestChatStreamLineHandling verifies event/id/comment/blank tolerance.
func TestChatStreamLineHandling(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	acc := NewStreamAcc(ProtocolOpenAIChat)
	for _, line := range []string{
		": ping",
		"",
		"event: message",
		"id: 1",
		`data:{"choices":[{"index":0,"delta":{"content":"x"}}]}`,
		"data:",
		"retry: 1000",
		"data: [DONE]",
	} {
		if _, _, err := adapter.ParseStreamLine([]byte(line), acc); err != nil {
			t.Fatalf("ParseStreamLine(%q): %v", line, err)
		}
	}
	if acc.Text() != "x" || !acc.Done {
		t.Fatalf("text=%q done=%v", acc.Text(), acc.Done)
	}
}

// TestChatStreamCRLF verifies CRLF framing.
func TestChatStreamCRLF(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	acc := NewStreamAcc(ProtocolOpenAIChat)
	feedSSE(t, adapter, acc, []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"crlf\"}}]}\r\n\r\ndata: [DONE]\r\n"))
	if acc.Text() != "crlf" || !acc.Done {
		t.Fatalf("text=%q done=%v", acc.Text(), acc.Done)
	}
}

// TestChatStreamZeroUsage verifies an explicit zero usage object is recorded.
func TestChatStreamZeroUsage(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	acc := NewStreamAcc(ProtocolOpenAIChat)
	feedSSE(t, adapter, acc, []byte(`data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}
data: [DONE]
`))
	if !acc.HasUsage() {
		t.Fatalf("HasUsage = false for explicit zero usage")
	}
	if acc.Usage() != (Usage{}) {
		t.Fatalf("Usage = %+v", acc.Usage())
	}
}

// TestChatParseRequestUnknownPartRender verifies opaque parts survive.
func TestChatParseRequestUnknownPartRender(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}`)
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

// TestChatRenderOpaqueAssistantPart verifies an unrecognized assistant content
// part is not replaced by a text part.
func TestChatRenderOpaqueAssistantPart(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":[{"type":"refusal","refusal":"no"}]}]}`)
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

// TestChatRequestToolResultWithoutContent verifies empty tool output is legal.
func TestChatRequestToolResultWithoutContent(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"x","arguments":""}}]},{"role":"tool","tool_call_id":"c","content":null}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	results := chatMessagesOfType(req.Messages, "tool-result")
	if len(results) != 1 || results[0].Text != "" {
		t.Fatalf("results = %+v", results)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages, _ := rendered["messages"].([]any)
	tool, _ := messages[1].(map[string]any)
	if tool["content"] != "" {
		t.Fatalf("empty tool content = %#v", tool["content"])
	}
}

// TestChatRenderPrunedMessages verifies a summary is inserted when originals
// are pruned.
func TestChatRenderPrunedMessages(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	messages := []core.Message{
		{Role: "user", ContentType: "text", Text: "summary"},
		req.Messages[2],
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	renderedMessages, _ := rendered["messages"].([]any)
	if len(renderedMessages) != 2 {
		t.Fatalf("messages = %d, want 2: %s", len(renderedMessages), out)
	}
	first, _ := renderedMessages[0].(map[string]any)
	if first["content"] != "summary" {
		t.Fatalf("summary = %#v", first)
	}
	second, _ := renderedMessages[1].(map[string]any)
	if second["content"] != "three" {
		t.Fatalf("last = %#v", second)
	}
}

// TestChatToolCallArgumentsObject verifies non-standard object arguments are
// stringified rather than dropped.
func TestChatToolCallArgumentsObject(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"choices":[{"message":{"tool_calls":[{"id":"c","function":{"name":"x","arguments":{"a":1}}}]}}]}`)
	_, tools, err := adapter.ParseResponse(body)
	if err != nil {
		t.Fatalf("ParseResponse: %v", err)
	}
	if len(tools) != 1 || tools[0].Arguments != `{"a":1}` {
		t.Fatalf("tools = %+v", tools)
	}
	input, err := tools[0].Input()
	if err != nil {
		t.Fatalf("Input: %v", err)
	}
	if input["a"] != float64(1) {
		t.Fatalf("Input = %#v", input)
	}
}

// TestChatStreamErrorEvent verifies an SSE "event: error" line followed by a
// non-OpenAI-shaped data payload is still surfaced as an upstream error.
func TestChatStreamErrorEvent(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	acc := NewStreamAcc(ProtocolOpenAIChat)
	if _, _, err := adapter.ParseStreamLine([]byte(`event: error`), acc); err != nil {
		t.Fatalf("event line: %v", err)
	}
	_, _, err := adapter.ParseStreamLine([]byte(`data: {"message":"boom","code":"x"}`), acc)
	if !errors.Is(err, ErrUpstreamError) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v, want upstream error containing boom", err)
	}
}

// TestChatRenderLegacyFunctionCallRoundTrip verifies a legacy assistant
// function_call keeps its flat shape.
func TestChatRenderLegacyFunctionCallRoundTrip(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":null,"function_call":{"name":"lookup","arguments":"{\"q\":1}"}}]}`)
	adapter := NewChatAdapter()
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

// TestChatTextPartExtensionsPreserved verifies unknown fields on a text content
// part survive a render.
func TestChatTextPartExtensionsPreserved(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi","x_part":true,"cache_control":{"type":"ephemeral"}}]}]}`)
	adapter := NewChatAdapter()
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

// TestChatToolResultArrayPreserved verifies a multimodal tool result keeps its
// content-part array when the extracted text is unchanged.
func TestChatToolResultArrayPreserved(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"x","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"text","text":"result","x_part":1}]}]}`)
	adapter := NewChatAdapter()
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

// TestChatRenderCoreSummaryInPlace verifies a compressed-section summary stays
// at its conversation position as an inline system message.
func TestChatRenderCoreSummaryInPlace(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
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
	renderedMessages, _ := rendered["messages"].([]any)
	if len(renderedMessages) != 5 {
		t.Fatalf("messages = %d, want 5: %s", len(renderedMessages), out)
	}
	head, _ := renderedMessages[0].(map[string]any)
	if head["role"] != "system" || head["content"] != "sys\n\ndoctrine" {
		t.Fatalf("head system = %#v", head)
	}
	inline, _ := renderedMessages[2].(map[string]any)
	if inline["role"] != "system" {
		t.Fatalf("inline summary role = %#v", inline["role"])
	}
	text, _ := inline["content"].(string)
	if !strings.Contains(text, core.SummaryHeader) {
		t.Fatalf("inline summary = %#v", inline["content"])
	}
}

// TestChatStripCoreRefTagsFromToolContent verifies core citation tags do not
// leak into structured tool content.
func TestChatStripCoreRefTagsFromToolContent(t *testing.T) {
	t.Parallel()
	adapter := NewChatAdapter()
	req := &Request{Protocol: ProtocolOpenAIChat, Model: "m"}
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
	renderedMessages, _ := rendered["messages"].([]any)
	tool := renderedMessages[1].(map[string]any)
	if tool["content"] != "result" {
		t.Fatalf("tool content = %#v", tool["content"])
	}
}
