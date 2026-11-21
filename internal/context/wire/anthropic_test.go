package wire

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// anthropicMessagesByRole returns parsed messages filtered by role.
func anthropicMessagesByRole(messages []core.Message, role string) []core.Message {
	var out []core.Message
	for _, msg := range messages {
		if msg.Role == role {
			out = append(out, msg)
		}
	}
	return out
}

// firstMessageOfType returns the first message with the given content type.
func firstMessageOfType(t *testing.T, messages []core.Message, contentType string) core.Message {
	t.Helper()
	for _, msg := range messages {
		if msg.ContentType == contentType {
			return msg
		}
	}
	t.Fatalf("no message of type %q in %+v", contentType, messages)
	return core.Message{}
}

// TestAnthropicParseRequestFullFixture parses a request that exercises every
// modeled block type.
func TestAnthropicParseRequestFullFixture(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := readFixture(t, "anthropic_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if req.Protocol != ProtocolAnthropic {
		t.Fatalf("Protocol = %q", req.Protocol)
	}
	if req.Model != "claude-opus-5-5" {
		t.Fatalf("Model = %q", req.Model)
	}
	if req.MaxTokens != 1024 {
		t.Fatalf("MaxTokens = %d", req.MaxTokens)
	}
	if !req.Stream {
		t.Fatalf("Stream = false")
	}
	if want := "You are helpful.\n\nSecond system block."; req.System != want {
		t.Fatalf("System = %q, want %q", req.System, want)
	}
	if len(req.Messages) != 8 {
		t.Fatalf("len(Messages) = %d, want 8: %+v", len(req.Messages), req.Messages)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "lookup" {
		t.Fatalf("Tools = %+v", req.Tools)
	}
	if req.Tools[0].Schema == nil {
		t.Fatalf("lookup schema is nil")
	}

	// User string content.
	user := req.Messages[0]
	if user.Role != "user" || user.ContentType != "text" || user.Text != "hello" {
		t.Fatalf("message 0 = %+v", user)
	}
	if user.Meta[MetaContentString] != "true" {
		t.Fatalf("message 0 content_string = %q", user.Meta[MetaContentString])
	}

	// Assistant thinking/text/tool_use.
	thinking := firstMessageOfType(t, req.Messages, "reasoning")
	if thinking.Text != "hmm" || thinking.Role != "assistant" {
		t.Fatalf("thinking = %+v", thinking)
	}
	if !strings.Contains(thinking.Meta[MetaRawBlock], `"signature"`) || !strings.Contains(thinking.Meta[MetaRawBlock], `sig-1`) {
		t.Fatalf("thinking raw block lost signature: %s", thinking.Meta[MetaRawBlock])
	}
	toolCall := firstMessageOfType(t, req.Messages, "tool-call")
	if toolCall.ToolName != "lookup" || toolCall.ToolCallID != "toolu_1" {
		t.Fatalf("tool call = %+v", toolCall)
	}
	if toolCall.Text != `{"q":"x"}` {
		t.Fatalf("tool call arguments = %q", toolCall.Text)
	}

	// Tool result with nested image and cache_control.
	toolResult := firstMessageOfType(t, req.Messages, "tool-result")
	if toolResult.ToolCallID != "toolu_1" || toolResult.Text != "result text" {
		t.Fatalf("tool result = %+v", toolResult)
	}
	if !strings.Contains(toolResult.Meta[MetaRawBlock], `"cache_control"`) {
		t.Fatalf("tool result lost cache_control: %s", toolResult.Meta[MetaRawBlock])
	}
	if !strings.Contains(toolResult.Meta[MetaRawBlock], `"image"`) {
		t.Fatalf("tool result lost nested image: %s", toolResult.Meta[MetaRawBlock])
	}

	// Image block.
	image := firstMessageOfType(t, req.Messages, "image")
	if image.Text != "https://example.com/a.png" {
		t.Fatalf("image text = %q", image.Text)
	}
	if !strings.Contains(image.Meta[MetaRawBlock], `"cache_control"`) {
		t.Fatalf("image lost cache_control: %s", image.Meta[MetaRawBlock])
	}

	// Message/block indices must be stable for rendering.
	if got := req.Messages[1].Meta[MetaMsgIndex]; got != "1" {
		t.Fatalf("thinking msg_index = %q", got)
	}
	if got := req.Messages[1].Meta[MetaBlockIndex]; got != "0" {
		t.Fatalf("thinking block_index = %q", got)
	}
	if got := req.Messages[2].Meta[MetaBlockIndex]; got != "1" {
		t.Fatalf("text block_index = %q", got)
	}
}

// TestAnthropicParseRequestVariants covers string/array content and unknown
// blocks with table cases.
func TestAnthropicParseRequestVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		body       string
		wantSystem string
		wantMsgs   int
		check      func(t *testing.T, req *Request)
	}{
		{
			name:     "minimal string content",
			body:     `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.Stream {
					t.Fatalf("stream should default false")
				}
				if req.Messages[0].Text != "hi" {
					t.Fatalf("text = %q", req.Messages[0].Text)
				}
			},
		},
		{
			name:       "system string",
			body:       `{"model":"m","system":"sys","messages":[{"role":"user","content":"hi"}]}`,
			wantSystem: "sys",
			wantMsgs:   1,
		},
		{
			name:       "system text array",
			body:       `{"model":"m","system":[{"type":"text","text":"a"},{"type":"text","text":"b"},{"type":"image","source":{"type":"url","url":"x"}}],"messages":[{"role":"user","content":"hi"}]}`,
			wantSystem: "a\n\nb",
			wantMsgs:   1,
		},
		{
			name:     "empty block array",
			body:     `{"model":"m","messages":[{"role":"user","content":[]}]}`,
			wantMsgs: 0,
		},
		{
			name:     "unknown block preserved",
			body:     `{"model":"m","messages":[{"role":"user","content":[{"type":"vendor_thing","payload":{"a":1},"cache_control":{"type":"ephemeral"}}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				msg := req.Messages[0]
				if msg.ContentType != "text" || msg.Text != "" {
					t.Fatalf("unknown block = %+v", msg)
				}
				if !strings.Contains(msg.Meta[MetaRawBlock], "vendor_thing") {
					t.Fatalf("unknown block raw = %q", msg.Meta[MetaRawBlock])
				}
			},
		},
		{
			name:     "tool result string content",
			body:     `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"plain","is_error":true}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				msg := req.Messages[0]
				if msg.Text != "plain" || msg.Meta[MetaIsError] != "true" {
					t.Fatalf("tool result = %+v", msg)
				}
			},
		},
		{
			name:     "redacted thinking",
			body:     `{"model":"m","messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				msg := req.Messages[0]
				if msg.ContentType != "reasoning" || msg.Text != "" {
					t.Fatalf("redacted thinking = %+v", msg)
				}
				if !strings.Contains(msg.Meta[MetaRawBlock], "opaque") {
					t.Fatalf("redacted raw = %q", msg.Meta[MetaRawBlock])
				}
			},
		},
		{
			name:     "document block",
			body:     `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"QQ=="}}]}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.Messages[0].Meta[MetaRawBlock] == "" {
					t.Fatalf("document raw lost")
				}
			},
		},
		{
			name:     "max tokens and stream",
			body:     `{"model":"m","max_tokens":2048,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if req.MaxTokens != 2048 || !req.Stream {
					t.Fatalf("max=%d stream=%v", req.MaxTokens, req.Stream)
				}
			},
		},
		{
			name:     "tool choice preserved in original only",
			body:     `{"model":"m","tool_choice":{"type":"tool","name":"compress"},"messages":[{"role":"user","content":"hi"}]}`,
			wantMsgs: 1,
			check: func(t *testing.T, req *Request) {
				if !bytes.Contains(req.Original, []byte(`"tool_choice"`)) {
					t.Fatalf("original lost tool_choice")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := NewAnthropicAdapter().ParseRequest([]byte(tc.body))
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

// TestAnthropicParseRequestErrors covers malformed request shapes.
func TestAnthropicParseRequestErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"array root", `[]`},
		{"invalid json", `{"messages":`},
		{"null root", `null`},
		{"messages wrong type", `{"model":"m","messages":{}}`},
		{"message wrong type", `{"model":"m","messages":["x"]}`},
		{"message missing role", `{"model":"m","messages":[{"content":"hi"}]}`},
		{"message missing content", `{"model":"m","messages":[{"role":"user"}]}`},
		{"content null", `{"model":"m","messages":[{"role":"user","content":null}]}`},
		{"content number", `{"model":"m","messages":[{"role":"user","content":5}]}`},
		{"content block not object", `{"model":"m","messages":[{"role":"user","content":[5]}]}`},
		{"system number", `{"model":"m","system":5,"messages":[{"role":"user","content":"hi"}]}`},
		{"system block not object", `{"model":"m","system":[5],"messages":[{"role":"user","content":"hi"}]}`},
		{"tool schema wrong type", `{"model":"m","tools":[{"name":"x","input_schema":5}],"messages":[{"role":"user","content":"hi"}]}`},
		{"tool not object", `{"model":"m","tools":[5],"messages":[{"role":"user","content":"hi"}]}`},
		{"max tokens string", `{"model":"m","max_tokens":"10","messages":[{"role":"user","content":"hi"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewAnthropicAdapter().ParseRequest([]byte(tc.body)); err == nil {
				t.Fatalf("ParseRequest(%q) = nil error", tc.body)
			} else if !errors.Is(err, ErrMalformedRequest) {
				t.Fatalf("ParseRequest(%q) error = %v, want ErrMalformedRequest", tc.body, err)
			}
		})
	}
}

// TestAnthropicRenderRoundTripFullFixture verifies every field, known or
// unknown, survives a parse/render cycle with unchanged messages.
func TestAnthropicRenderRoundTripFullFixture(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := readFixture(t, "anthropic_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	assertJSONEqual(t, out, body)

	// Spot-check the fields the task calls out explicitly.
	rendered := decodeObject(t, out)
	for _, field := range []string{"temperature", "top_p", "top_k", "stop_sequences", "metadata", "thinking", "tool_choice", "anthropic_beta", "x_vendor_extension"} {
		if _, ok := rendered[field]; !ok {
			t.Fatalf("rendered body lost %q: %s", field, out)
		}
	}
	if rendered["max_tokens"] != float64(1024) || rendered["stream"] != true {
		t.Fatalf("max_tokens/stream changed: %s", out)
	}
	system, ok := rendered["system"].([]any)
	if !ok || len(system) != 2 {
		t.Fatalf("system shape changed: %#v", rendered["system"])
	}
	firstSystem, _ := system[0].(map[string]any)
	if _, ok := firstSystem["cache_control"]; !ok {
		t.Fatalf("system cache_control lost: %#v", firstSystem)
	}
	tools, ok := rendered["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools changed: %#v", rendered["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	if _, ok := tool["cache_control"]; !ok {
		t.Fatalf("tool cache_control lost: %#v", tool)
	}
	if tool["type"] != "custom" {
		t.Fatalf("tool type changed: %#v", tool)
	}
}

// TestAnthropicRenderStringContentRoundTrip verifies a bare string content
// stays a string when it is the only block.
func TestAnthropicRenderStringContentRoundTrip(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","system":"sys","max_tokens":32,"temperature":0.5,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`)
	adapter := NewAnthropicAdapter()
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
	messages, _ := rendered["messages"].([]any)
	for i, entry := range messages {
		obj, _ := entry.(map[string]any)
		if _, ok := obj["content"].(string); !ok {
			t.Fatalf("message %d content is not a string: %#v", i, obj["content"])
		}
	}
}

// TestAnthropicRenderSystemAppend verifies doctrine/nudge append preserves the
// original system shape and cache_control.
func TestAnthropicRenderSystemAppend(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()

	t.Run("string system becomes string", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","system":"base","messages":[{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine", NudgeText: "nudge"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		want := "base\n\ndoctrine"
		if rendered["system"] != want {
			t.Fatalf("system = %q, want %q", rendered["system"], want)
		}
		messages, _ := rendered["messages"].([]any)
		last, _ := messages[len(messages)-1].(map[string]any)
		if last["role"] != "user" || last["content"] != "nudge" {
			t.Fatalf("nudge message = %#v", last)
		}
	})

	t.Run("array system gains a block", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","system":[{"type":"text","text":"base","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine", NudgeText: "nudge"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		system, _ := rendered["system"].([]any)
		if len(system) != 2 {
			t.Fatalf("system blocks = %d, want 2", len(system))
		}
		first, _ := system[0].(map[string]any)
		if _, ok := first["cache_control"]; !ok {
			t.Fatalf("original cache_control lost")
		}
		last, _ := system[1].(map[string]any)
		if last["type"] != "text" || last["text"] != "doctrine" {
			t.Fatalf("appended block = %#v, want text doctrine", last)
		}
		messages, _ := rendered["messages"].([]any)
		nudge, _ := messages[len(messages)-1].(map[string]any)
		if nudge["role"] != "user" || nudge["content"] != "nudge" {
			t.Fatalf("nudge message = %#v", nudge)
		}
	})

	t.Run("no system creates one", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{NudgeText: "only nudge"})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		rendered := decodeObject(t, out)
		if _, ok := rendered["system"]; ok {
			t.Fatalf("nudge must not become the system prompt: %#v", rendered["system"])
		}
		messages, _ := rendered["messages"].([]any)
		last, _ := messages[len(messages)-1].(map[string]any)
		if last["role"] != "user" || last["content"] != "only nudge" {
			t.Fatalf("nudge message = %#v", last)
		}
	})

	t.Run("no append leaves original", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"m","system":"base","messages":[{"role":"user","content":"hi"}]}`)
		req, err := adapter.ParseRequest(body)
		if err != nil {
			t.Fatalf("ParseRequest: %v", err)
		}
		out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
		if err != nil {
			t.Fatalf("RenderRequest: %v", err)
		}
		assertJSONEqual(t, out, body)
	})
}

// TestAnthropicRenderToolInjection verifies compression tools are appended and
// original tool fields survive.
func TestAnthropicRenderToolInjection(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := readFixture(t, "anthropic_request_full.json")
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
	names := make([]string, 0, len(renderedTools))
	for _, entry := range renderedTools {
		obj, _ := entry.(map[string]any)
		name, _ := obj["name"].(string)
		names = append(names, name)
		if name == "lookup" {
			if _, ok := obj["cache_control"]; !ok {
				t.Fatalf("original tool cache_control lost: %#v", obj)
			}
			if obj["type"] != "custom" {
				t.Fatalf("original tool type lost: %#v", obj["type"])
			}
			if _, ok := obj["input_schema"]; !ok {
				t.Fatalf("original tool input_schema lost: %#v", obj)
			}
		}
	}
	wantNames := []string{"lookup", ToolCompress, ToolDecompress, ToolSearchContext, ToolACPStatus}
	if !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("tool names = %v, want %v", names, wantNames)
	}

	// The injected compress schema must be Anthropic-shaped.
	compress := renderedTools[1].(map[string]any)
	if compress["name"] != ToolCompress || compress["input_schema"] == nil {
		t.Fatalf("compress tool = %#v", compress)
	}
}

// TestAnthropicRenderPrunedAndSyntheticMessages verifies pruning plus a
// synthetic summary render into a coherent message list.
func TestAnthropicRenderPrunedAndSyntheticMessages(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"},{"role":"assistant","content":"four"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	messages := []core.Message{
		{Role: "user", ContentType: "text", Text: "one"},
		{Role: "assistant", ContentType: "text", Text: "two"},
		{Role: "user", ContentType: "text", Text: "[Compressed conversation section]\nsummary"},
		req.Messages[3],
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	renderedMessages, _ := rendered["messages"].([]any)
	if len(renderedMessages) != 4 {
		t.Fatalf("messages = %d, want 4: %s", len(renderedMessages), out)
	}
	textAt := func(index int) string {
		msg := renderedMessages[index].(map[string]any)
		switch content := msg["content"].(type) {
		case string:
			return content
		case []any:
			block := content[0].(map[string]any)
			text, _ := block["text"].(string)
			return text
		default:
			return ""
		}
	}
	if textAt(2) != "[Compressed conversation section]\nsummary" {
		t.Fatalf("summary text = %q", textAt(2))
	}
	if textAt(3) != "four" {
		t.Fatalf("last text = %q", textAt(3))
	}
}

// TestAnthropicRenderToolResult verifies RenderToolResult and the rendered
// tool_result block.
func TestAnthropicRenderToolResult(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	req, err := adapter.ParseRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}]}]}`))
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	call := ToolCall{ID: "toolu_1", Name: "lookup", Arguments: `{"q":"x"}`}
	extended, err := adapter.RenderToolResult(call, []byte(`{"ok":true}`), req.Messages)
	if err != nil {
		t.Fatalf("RenderToolResult: %v", err)
	}
	if len(extended) != len(req.Messages)+1 {
		t.Fatalf("len(messages) = %d, want %d", len(extended), len(req.Messages)+1)
	}
	last := extended[len(extended)-1]
	if last.Role != "user" || last.ContentType != "tool-result" || last.ToolCallID != "toolu_1" {
		t.Fatalf("last = %+v", last)
	}
	if last.Text != `{"ok":true}` {
		t.Fatalf("result text = %q", last.Text)
	}

	out, err := adapter.RenderRequest(req, extended, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages, _ := rendered["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("rendered messages = %d, want 2", len(messages))
	}
	second, _ := messages[1].(map[string]any)
	if second["role"] != "user" {
		t.Fatalf("tool result role = %#v", second["role"])
	}
	content, _ := second["content"].([]any)
	block, _ := content[0].(map[string]any)
	if block["type"] != "tool_result" || block["tool_use_id"] != "toolu_1" || block["content"] != `{"ok":true}` {
		t.Fatalf("tool_result block = %#v", block)
	}

	// Re-parsing the rendered request must recover the tool result.
	reparsed, err := adapter.ParseRequest(out)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	result := firstMessageOfType(t, reparsed.Messages, "tool-result")
	if result.ToolCallID != "toolu_1" || result.Text != `{"ok":true}` {
		t.Fatalf("reparsed tool result = %+v", result)
	}

	if _, err := adapter.RenderToolResult(ToolCall{Name: "x"}, nil, nil); !errors.Is(err, ErrEmptyToolCallID) {
		t.Fatalf("empty id error = %v", err)
	}
}

// TestAnthropicRenderReasoningAndImage verifies retained raw thinking and image
// blocks are replayed and editable fields are applied.
func TestAnthropicRenderReasoningAndImage(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := readFixture(t, "anthropic_request_full.json")
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	// Edit the thinking text; signature and image source must survive.
	messages := append([]core.Message(nil), req.Messages...)
	for i, msg := range messages {
		if msg.ContentType == "reasoning" {
			messages[i].Text = "edited thinking"
		}
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messagesOut, _ := rendered["messages"].([]any)
	assistant, _ := messagesOut[1].(map[string]any)
	content, _ := assistant["content"].([]any)
	thinking, _ := content[0].(map[string]any)
	if thinking["type"] != "thinking" || thinking["thinking"] != "edited thinking" {
		t.Fatalf("thinking block = %#v", thinking)
	}
	if thinking["signature"] != "sig-1" {
		t.Fatalf("signature lost: %#v", thinking)
	}
	imageMsg, _ := messagesOut[3].(map[string]any)
	imageContent, _ := imageMsg["content"].([]any)
	image, _ := imageContent[0].(map[string]any)
	source, _ := image["source"].(map[string]any)
	if source["type"] != "url" || source["url"] != "https://example.com/a.png" {
		t.Fatalf("image source changed: %#v", source)
	}
	if image["cache_control"] == nil {
		t.Fatalf("image cache_control lost: %#v", image)
	}
}

// TestAnthropicRenderUnknownBlockReplay verifies opaque blocks are byte-shape
// preserved.
func TestAnthropicRenderUnknownBlockReplay(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"vendor_thing","payload":{"a":1},"cache_control":{"type":"ephemeral"}}]}]}`)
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

// TestAnthropicRenderSyntheticValues verifies a Request built without Original
// still renders the known fields.
func TestAnthropicRenderSyntheticValues(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	req := &Request{
		Protocol:  ProtocolAnthropic,
		Model:     "synthetic-model",
		MaxTokens: 77,
		Stream:    true,
		Messages:  []core.Message{{Role: "user", ContentType: "text", Text: "hi"}},
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{SystemAppend: "doctrine"})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if rendered["model"] != "synthetic-model" || rendered["max_tokens"] != float64(77) || rendered["stream"] != true {
		t.Fatalf("synthetic fields = %#v", rendered)
	}
	if rendered["system"] != "doctrine" {
		t.Fatalf("synthetic system = %#v", rendered["system"])
	}
}

// TestAnthropicRenderGolden verifies stable byte output for the smallest
// request. encoding/json sorts map keys, so this golden is deterministic.
func TestAnthropicRenderGolden(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	want := `{"max_tokens":10,"messages":[{"content":"hi","role":"user"}],"model":"m","stream":true}`
	if string(out) != want {
		t.Fatalf("golden mismatch\n got: %s\nwant: %s", out, want)
	}
}

// TestAnthropicParseResponse covers non-stream usage and tool_use extraction.
func TestAnthropicParseResponse(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()

	t.Run("fyt text response", func(t *testing.T) {
		t.Parallel()
		body := readFixture(t, "anthropic_response_fyt.json")
		usage, tools, err := adapter.ParseResponse(body)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		if usage == nil {
			t.Fatalf("usage = nil")
		}
		want := Usage{Input: 31, Output: 30, CacheRead: 0, CacheWrite: 0}
		if *usage != want {
			t.Fatalf("usage = %+v, want %+v", *usage, want)
		}
		if len(tools) != 0 {
			t.Fatalf("tools = %+v, want none", tools)
		}
	})

	t.Run("cache usage and tool use", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"type":"message","content":[{"type":"text","text":"calling"},{"type":"tool_use","id":"toolu_9","name":"compress","input":{"ranges":[{"startRef":"m1","endRef":"m2","summary":"s"}]}},{"type":"thinking","thinking":"t"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`)
		usage, tools, err := adapter.ParseResponse(body)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		want := Usage{Input: 10, Output: 5, CacheRead: 3, CacheWrite: 2}
		if usage == nil || *usage != want {
			t.Fatalf("usage = %+v, want %+v", usage, want)
		}
		if len(tools) != 1 {
			t.Fatalf("tools = %+v", tools)
		}
		call := tools[0]
		if call.ID != "toolu_9" || call.Name != "compress" || call.Index != 1 {
			t.Fatalf("call = %+v", call)
		}
		if !strings.Contains(call.Arguments, `"ranges"`) {
			t.Fatalf("arguments = %q", call.Arguments)
		}
		input, err := call.Input()
		if err != nil {
			t.Fatalf("call.Input: %v", err)
		}
		if _, ok := input["ranges"]; !ok {
			t.Fatalf("input = %#v", input)
		}
	})

	t.Run("empty and malformed", func(t *testing.T) {
		t.Parallel()
		if usage, tools, err := adapter.ParseResponse(nil); err == nil || usage != nil || tools != nil {
			t.Fatalf("nil body = %+v %+v %v", usage, tools, err)
		}
		if _, _, err := adapter.ParseResponse([]byte(`{`)); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("malformed error = %v", err)
		}
		if _, _, err := adapter.ParseResponse([]byte(`{"content":[5]}`)); !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("bad content error = %v", err)
		}
	})

	t.Run("upstream error", func(t *testing.T) {
		t.Parallel()
		_, _, err := adapter.ParseResponse([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
		if !errors.Is(err, ErrUpstreamError) || !strings.Contains(err.Error(), "Overloaded") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("no usage", func(t *testing.T) {
		t.Parallel()
		usage, tools, err := adapter.ParseResponse([]byte(`{"content":[{"type":"text","text":"x"}]}`))
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		if usage != nil || len(tools) != 0 {
			t.Fatalf("usage=%+v tools=%+v", usage, tools)
		}
	})
}

// TestAnthropicParseStreamRealFixture consumes the real FYT stream.
func TestAnthropicParseStreamRealFixture(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	acc := NewStreamAcc(ProtocolAnthropic)
	stream := readFixture(t, "anthropic_stream_fyt.sse")
	usageDeltas, toolDeltas := feedSSE(t, adapter, acc, stream)

	if !acc.Done {
		t.Fatalf("Done = false")
	}
	if acc.ResponseID == "" {
		t.Fatalf("ResponseID is empty")
	}
	if acc.StopReason != "max_tokens" {
		t.Fatalf("StopReason = %q", acc.StopReason)
	}
	if len(toolDeltas) != 0 || len(acc.ToolCalls()) != 0 {
		t.Fatalf("unexpected tool calls: %+v %+v", toolDeltas, acc.ToolCalls())
	}
	if !strings.Contains(acc.Reasoning(), "simple greeting") {
		t.Fatalf("reasoning = %q", acc.Reasoning())
	}
	if acc.Text() != "" {
		t.Fatalf("text = %q, want empty", acc.Text())
	}
	usage := acc.Usage()
	if usage.Input != 31 || usage.Output != 20 || usage.CacheRead != 0 || usage.CacheWrite != 0 {
		t.Fatalf("usage = %+v", usage)
	}
	if !acc.HasUsage() {
		t.Fatalf("HasUsage = false")
	}
	start, seen := acc.AnthropicStartUsage()
	if !seen || start.Input != 4 {
		t.Fatalf("start usage = %+v seen=%v", start, seen)
	}
	if len(usageDeltas) < 2 {
		t.Fatalf("usage deltas = %+v", usageDeltas)
	}
	if !usageDeltas[len(usageDeltas)-1].HasInput {
		t.Fatalf("final usage delta lacks input: %+v", usageDeltas[len(usageDeltas)-1])
	}
}

// TestAnthropicParseStreamToolUse verifies split input_json_delta
// accumulation.
func TestAnthropicParseStreamToolUse(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	acc := NewStreamAcc(ProtocolAnthropic)
	stream := []byte(`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":7}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"compress","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"ranges\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"[{\"startRef\":\"m1\","}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"endRef\":\"m2\",\"summary\":\"s\"}]}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":12},"delta":{"stop_reason":"tool_use"}}

event: message_stop
data: {"type":"message_stop"}
`)
	usageDeltas, toolDeltas := feedSSE(t, adapter, acc, stream)

	if !acc.Done {
		t.Fatalf("Done = false")
	}
	if acc.Text() != "Hello" {
		t.Fatalf("Text = %q", acc.Text())
	}
	if acc.StopReason != "tool_use" {
		t.Fatalf("StopReason = %q", acc.StopReason)
	}
	usage := acc.Usage()
	if usage.Input != 100 || usage.Output != 12 || usage.CacheRead != 7 {
		t.Fatalf("usage = %+v", usage)
	}
	if len(usageDeltas) != 2 {
		t.Fatalf("usage deltas = %+v", usageDeltas)
	}
	calls := acc.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("ToolCalls = %+v", calls)
	}
	call := calls[0]
	if call.ID != "toolu_1" || call.Name != "compress" || call.Index != 1 {
		t.Fatalf("call = %+v", call)
	}
	expected := `{"ranges":[{"startRef":"m1","endRef":"m2","summary":"s"}]}`
	if call.Arguments != expected {
		t.Fatalf("arguments = %q, want %q", call.Arguments, expected)
	}
	if input, err := call.Input(); err != nil || input["ranges"] == nil {
		t.Fatalf("call.Input = %#v, %v", input, err)
	}
	finished := acc.FinishedToolCalls()
	if len(finished) != 1 {
		t.Fatalf("FinishedToolCalls = %+v", finished)
	}

	// Deltas: one name event, three argument fragments, one done event.
	var nameSeen, doneSeen bool
	var args strings.Builder
	for _, delta := range toolDeltas {
		if delta.Name == "compress" && delta.ID == "toolu_1" {
			nameSeen = true
		}
		if delta.Done {
			doneSeen = true
		}
		args.WriteString(delta.ArgumentsDelta)
	}
	if !nameSeen || !doneSeen {
		t.Fatalf("deltas missing name/done: %+v", toolDeltas)
	}
	if args.String() != expected {
		t.Fatalf("delta args = %q, want %q", args.String(), expected)
	}
}

// TestAnthropicStreamUsageFallback verifies message_delta without input keeps
// message_start input, while an explicit input wins.
func TestAnthropicStreamUsageFallback(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	cases := []struct {
		name     string
		stream   string
		want     Usage
		wantDone bool
	}{
		{
			name: "delta without input",
			stream: `data: {"type":"message_start","message":{"usage":{"input_tokens":123,"cache_read_input_tokens":5,"cache_creation_input_tokens":2,"output_tokens":0}}}
data: {"type":"message_delta","usage":{"output_tokens":9}}
data: {"type":"message_stop"}
`,
			want:     Usage{Input: 123, Output: 9, CacheRead: 5, CacheWrite: 2},
			wantDone: true,
		},
		{
			name: "delta input wins",
			stream: `data: {"type":"message_start","message":{"usage":{"input_tokens":4,"output_tokens":0}}}
data: {"type":"message_delta","usage":{"input_tokens":31,"output_tokens":20}}
data: {"type":"message_stop"}
`,
			want:     Usage{Input: 31, Output: 20},
			wantDone: true,
		},
		{
			name: "delta explicit zero wins",
			stream: `data: {"type":"message_start","message":{"usage":{"input_tokens":4,"output_tokens":0}}}
data: {"type":"message_delta","usage":{"input_tokens":0,"output_tokens":20}}
data: {"type":"message_stop"}
`,
			want:     Usage{Input: 0, Output: 20},
			wantDone: true,
		},
		{
			name:     "no usage",
			stream:   `data: {"type":"message_stop"}`,
			want:     Usage{},
			wantDone: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acc := NewStreamAcc(ProtocolAnthropic)
			feedSSE(t, adapter, acc, []byte(tc.stream))
			if acc.Usage() != tc.want {
				t.Fatalf("usage = %+v, want %+v", acc.Usage(), tc.want)
			}
			if acc.Done != tc.wantDone {
				t.Fatalf("Done = %v, want %v", acc.Done, tc.wantDone)
			}
		})
	}
}

// TestAnthropicStreamErrors covers malformed and error SSE payloads.
func TestAnthropicStreamErrors(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	cases := []struct {
		name string
		line string
		want error
	}{
		{"malformed json", `data: {"type":`, ErrMalformedStream},
		{"error event", `data: {"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, ErrUpstreamError},
		{"error event no body", `data: {"type":"error"}`, ErrUpstreamError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acc := NewStreamAcc(ProtocolAnthropic)
			if _, _, err := adapter.ParseStreamLine([]byte(tc.line), acc); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestAnthropicStreamLineHandling verifies comments, blank lines, event
// fallback and [DONE] tolerance.
func TestAnthropicStreamLineHandling(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	acc := NewStreamAcc(ProtocolAnthropic)
	lines := []string{
		`event: message_start`,
		`data: {"message":{"usage":{"input_tokens":1}}}`,
		``,
		`: keep-alive comment`,
		`event: content_block_delta`,
		`data: {"index":0,"delta":{"type":"text_delta","text":"x"}}`,
		`id: 42`,
		`data: [DONE]`,
	}
	for _, line := range lines {
		if _, _, err := adapter.ParseStreamLine([]byte(line), acc); err != nil {
			t.Fatalf("ParseStreamLine(%q): %v", line, err)
		}
	}
	if acc.Usage().Input != 1 {
		t.Fatalf("fallback event type failed, usage = %+v", acc.Usage())
	}
	if acc.Text() != "x" {
		t.Fatalf("text = %q", acc.Text())
	}
	if !acc.Done {
		t.Fatalf("[DONE] did not mark Done")
	}
}

// TestAnthropicStreamCRLF verifies CRLF fixture lines parse.
func TestAnthropicStreamCRLF(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	acc := NewStreamAcc(ProtocolAnthropic)
	feedSSE(t, adapter, acc, []byte("event: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"crlf\"}}\r\n\r\n"))
	if acc.Text() != "crlf" {
		t.Fatalf("text = %q", acc.Text())
	}
}

// TestAnthropicToolCallDeltaStart verifies content_block_start emits the tool
// name before arguments arrive.
func TestAnthropicToolCallDeltaStart(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	acc := NewStreamAcc(ProtocolAnthropic)
	_, deltas, err := adapter.ParseStreamLine([]byte(`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_x","name":"decompress","input":{}}}`), acc)
	if err != nil {
		t.Fatalf("ParseStreamLine: %v", err)
	}
	if len(deltas) != 1 || deltas[0].Name != "decompress" || deltas[0].ID != "toolu_x" || deltas[0].Index != 3 {
		t.Fatalf("deltas = %+v", deltas)
	}
}

// TestAnthropicRenderEmptyToolResult verifies an empty result stays empty
// rather than being rewritten to "{}".
func TestAnthropicRenderEmptyToolResult(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	extended, err := adapter.RenderToolResult(ToolCall{ID: "t1", Name: "x"}, nil, nil)
	if err != nil {
		t.Fatalf("RenderToolResult: %v", err)
	}
	if len(extended) != 1 || extended[0].Text != "" {
		t.Fatalf("extended = %+v", extended)
	}
	out, err := adapter.RenderRequest(&Request{Protocol: ProtocolAnthropic, Model: "m"}, extended, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages, _ := rendered["messages"].([]any)
	block := messages[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if block["content"] != "" {
		t.Fatalf("tool_result content = %#v, want empty", block["content"])
	}
}

// TestAnthropicRenderCoreSummaryInPlace verifies a core-rendered compressed
// section keeps its conversation position instead of being hoisted into the
// system prompt.
func TestAnthropicRenderCoreSummaryInPlace(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"sys","messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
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
	messages := []core.Message{req.Messages[0], summary, req.Messages[2]}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{SystemAppend: "doctrine"})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if rendered["system"] != "sys\n\ndoctrine" {
		t.Fatalf("system = %#v, want sys+doctrine only", rendered["system"])
	}
	renderedMessages, _ := rendered["messages"].([]any)
	if len(renderedMessages) != 3 {
		t.Fatalf("messages = %d, want 3: %s", len(renderedMessages), out)
	}
	middle, _ := renderedMessages[1].(map[string]any)
	if middle["role"] != "user" {
		t.Fatalf("summary role = %#v, want user", middle["role"])
	}
	blocks, _ := middle["content"].([]any)
	block, _ := blocks[0].(map[string]any)
	text, _ := block["text"].(string)
	if !strings.Contains(text, core.SummaryHeader) || !strings.Contains(text, "summary body") {
		t.Fatalf("summary text = %q", text)
	}
}

// TestAnthropicStripCoreRefTagsFromToolContent verifies core citation tags do
// not leak into structured tool result or image content.
func TestAnthropicStripCoreRefTagsFromToolContent(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	req := &Request{Protocol: ProtocolAnthropic, Model: "m"}
	messages := []core.Message{
		{
			Role:        "assistant",
			ContentType: "tool-call",
			Text:        `{"q":"x"}`,
			ToolName:    "lookup",
			ToolCallID:  "t1",
		},
		{
			Role:        "user",
			ContentType: "tool-result",
			Text:        "[ref=m00002] result text",
			ToolCallID:  "t1",
			Meta:        map[string]string{MetaOriginalText: "result text"},
		},
		{
			Role:        "user",
			ContentType: "image",
			Text:        "[ref=m00003] https://example.com/a.png",
		},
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
	blocks := renderedMessages[1].(map[string]any)["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("user blocks = %d, want 2: %s", len(blocks), out)
	}
	resultContent := blocks[0].(map[string]any)
	if resultContent["content"] != "result text" {
		t.Fatalf("tool_result content = %#v", resultContent["content"])
	}
	imageContent := blocks[1].(map[string]any)
	source, _ := imageContent["source"].(map[string]any)
	if source["url"] != "https://example.com/a.png" {
		t.Fatalf("image url = %#v", source["url"])
	}
}

// TestAnthropicRenderInvalidToolArguments verifies a malformed synthetic tool
// call still renders so the engine can return a tool error to the model.
func TestAnthropicRenderInvalidToolArguments(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	req := &Request{Protocol: ProtocolAnthropic, Model: "m"}
	messages := []core.Message{
		{Role: "assistant", ContentType: "tool-call", Text: "not-json", ToolName: "compress", ToolCallID: "t1"},
	}
	out, err := adapter.RenderRequest(req, messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	block := rendered["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	input, ok := block["input"].(map[string]any)
	if !ok || len(input) != 0 {
		t.Fatalf("input = %#v, want empty object", block["input"])
	}
}
