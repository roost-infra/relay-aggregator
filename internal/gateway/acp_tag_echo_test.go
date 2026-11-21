package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

func chatChunk(t *testing.T, delta map[string]any) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": delta}},
	})
	if err != nil {
		t.Fatalf("marshal chunk: %v", err)
	}
	return append([]byte("data: "), payload...)
}

func chunkContent(t *testing.T, line []byte) string {
	t.Helper()
	payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(line)), "data:"))
	var document struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(payload), &document); err != nil {
		t.Fatalf("decode chunk: %v (%s)", err, line)
	}
	if len(document.Choices) == 0 {
		return ""
	}
	return document.Choices[0].Delta.Content
}

// TestACPTagEchoStripsSplitRenderTag proves a render tag echoed across two SSE
// chunks is removed from prose, without touching the surrounding text.
func TestACPTagEchoStripsSplitRenderTag(t *testing.T) {
	t.Parallel()
	filter := newACPTagEchoFilter(upstream.ProtocolChat)
	first := chunkContent(t, filter.line(chatChunk(t, map[string]any{"content": "hello \x3cac"})))
	second := chunkContent(t, filter.line(chatChunk(t, map[string]any{
		"content": "p tokens=\"3\" type=\"text\"\x3em00001\x3c/acp\x3e world",
	})))
	if first != "hello " {
		t.Fatalf("first chunk = %q, want %q", first, "hello ")
	}
	if second != " world" {
		t.Fatalf("second chunk = %q, want %q", second, " world")
	}
}

// TestACPTagEchoKeepsToolArguments is the #1039 invariant: anything the host
// will execute and persist is forwarded byte-exact, even if it contains a
// tag-shaped literal.
func TestACPTagEchoKeepsToolArguments(t *testing.T) {
	t.Parallel()
	filter := newACPTagEchoFilter(upstream.ProtocolChat)
	arguments := `{"cmd":"echo '<acp tokens=\"1\">m1</acp>'" }`
	line := chatChunk(t, map[string]any{
		"tool_calls": []any{map[string]any{
			"index":    0,
			"id":       "call_1",
			"type":     "function",
			"function": map[string]any{"name": "bash", "arguments": arguments},
		}},
	})
	out := filter.line(line)
	if string(out) != string(line) {
		t.Fatalf("tool-only chunk was rewritten:\nbefore=%s\nafter=%s", line, out)
	}
	var decoded struct {
		Choices []struct {
			Delta struct {
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "data:"))
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := decoded.Choices[0].Delta.ToolCalls[0].Function.Arguments; got != arguments {
		t.Fatalf("tool arguments changed: %q", got)
	}
}

// TestACPTagEchoNonStreamingBody strips prose echoes from a complete response
// and leaves the tool-call arguments intact.
func TestACPTagEchoNonStreamingBody(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{
				"role":    "assistant",
				"content": "prefix \x3cacp tokens=\"2\" type=\"text\"\x3em00003\x3c/acp\x3e suffix",
			},
		}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	filter := newACPTagEchoFilter(upstream.ProtocolChat)
	out := filter.body(body)
	if strings.Contains(string(out), "acp tokens") {
		t.Fatalf("echo survived: %s", out)
	}
	if !strings.Contains(string(out), "prefix ") || !strings.Contains(string(out), " suffix") {
		t.Fatalf("prose was damaged: %s", out)
	}
}
