package wire

import (
	"encoding/json"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// TestAnthropicRenderAnchoredSystemKeepsClientBytes verifies the #1085 anchor
// contract: an anchored render forwards the client's own system value (shape,
// text and cache_control) and never appends the doctrine.
func TestAnthropicRenderAnchoredSystemKeepsClientBytes(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","max_tokens":32,"system":[{"type":"text","text":"head A"},{"type":"text","text":"head B","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		SystemAppend: "doctrine that must not enter the anchored system",
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	original := decodeObject(t, body)
	assertJSONEqual(t, mustJSON(t, rendered["system"]), mustJSON(t, original["system"]))
	if got := SystemTextValue(rendered["system"]); got != "head A\n\nhead B" {
		t.Fatalf("system text = %q", got)
	}
}

// TestAnthropicRenderStampsSystemCacheControl is the string→block conversion of
// stampAnthropicSystemCacheControl: deterministic, stable and semantically
// identical.
func TestAnthropicRenderStampsSystemCacheControl(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"client head","messages":[{"role":"user","content":"hi"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	blocks, ok := rendered["system"].([]any)
	if !ok || len(blocks) != 1 {
		t.Fatalf("system = %#v, want one block", rendered["system"])
	}
	block, _ := blocks[0].(map[string]any)
	if block["type"] != "text" || block["text"] != "client head" {
		t.Fatalf("system block = %#v", block)
	}
	cc, ok := block["cache_control"].(map[string]any)
	if !ok || cc["type"] != "ephemeral" {
		t.Fatalf("system cache_control = %#v", block["cache_control"])
	}

	// Stable across turns: the same inputs render byte-identically.
	outAgain, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest again: %v", err)
	}
	assertJSONEqual(t, outAgain, out)
}

// TestAnthropicRenderClientSystemCacheControlWins verifies that a client
// breakpoint on the system head is never replaced by ours.
func TestAnthropicRenderClientSystemCacheControlWins(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":[{"type":"text","text":"head","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hi"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	blocks, _ := rendered["system"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("system = %#v", rendered["system"])
	}
	block, _ := blocks[0].(map[string]any)
	cc, _ := block["cache_control"].(map[string]any)
	if cc["ttl"] != "1h" {
		t.Fatalf("client cache_control replaced: %#v", block["cache_control"])
	}
}

// TestAnthropicRenderCacheMarksLandOnNamedMessage verifies the #1637 marks:
// only the named stable message carries a breakpoint, and the ephemeral
// system-note / nudge tails never do.
func TestAnthropicRenderCacheMarksLandOnNamedMessage(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"head","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	// Mark the second stable message.
	marks := map[string]bool{}
	for i, msg := range req.Messages {
		if i == 1 {
			marks[core.MessageKey(msg)] = true
		}
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		SystemNotes:  []string{"[System context update] note"},
		NudgeText:    "nudge text",
		CacheMarks:   marks,
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages, _ := rendered["messages"].([]any)
	if len(messages) != 5 {
		t.Fatalf("messages = %d, want 3 stable + note + nudge: %#v", len(messages), messages)
	}
	marked := 0
	for i, entry := range messages {
		msg, _ := entry.(map[string]any)
		for _, block := range messageBlocks(msg) {
			if block["cache_control"] != nil {
				marked++
				if i != 1 {
					t.Fatalf("cache_control on message %d (%#v), want only message 1", i, msg)
				}
			}
		}
	}
	if marked != 1 {
		t.Fatalf("marked blocks = %d, want 1", marked)
	}
	// The two trailing tails are plain user text and carry no breakpoint.
	for i := 3; i < 5; i++ {
		msg, _ := messages[i].(map[string]any)
		if msg["role"] != "user" {
			t.Fatalf("tail %d role = %v", i, msg["role"])
		}
		if _, has := msg["cache_control"]; has {
			t.Fatalf("tail %d carries cache_control: %#v", i, msg)
		}
	}
}

// TestAnthropicRenderPreservesClientMessageCacheControl verifies that a
// client-supplied breakpoint on a message survives the render untouched.
func TestAnthropicRenderPreservesClientMessageCacheControl(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"head","messages":[{"role":"user","content":[{"type":"text","text":"one","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":"two"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages, _ := rendered["messages"].([]any)
	first, _ := messages[0].(map[string]any)
	blocks := messageBlocks(first)
	if len(blocks) != 1 || blocks[0]["cache_control"] == nil {
		t.Fatalf("client message cache_control lost: %#v", first)
	}
}

// TestAnthropicGlobalScopeDetection covers the #2648 passthrough trigger.
func TestAnthropicGlobalScopeDetection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"global scope", `{"model":"m","system":[{"type":"text","text":"h","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[]}`, true},
		{"ephemeral scope", `{"model":"m","system":[{"type":"text","text":"h","cache_control":{"type":"ephemeral"}}],"messages":[]}`, false},
		{"string system", `{"model":"m","system":"h","messages":[]}`, false},
		{"no system", `{"model":"m","messages":[]}`, false},
		{"malformed", `not json`, false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := AnthropicSystemGlobalScope([]byte(tc.body)); got != tc.want {
				t.Fatalf("AnthropicSystemGlobalScope = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAnthropicToolsCarryCacheControl covers the WC-010 combined-budget check.
func TestAnthropicToolsCarryCacheControl(t *testing.T) {
	t.Parallel()
	withMark := []byte(`{"model":"m","tools":[{"name":"x","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],"messages":[]}`)
	without := []byte(`{"model":"m","tools":[{"name":"x","input_schema":{"type":"object"}}],"messages":[]}`)
	if !AnthropicToolsCarryCacheControl(withMark) {
		t.Fatal("tools cache_control not detected")
	}
	if AnthropicToolsCarryCacheControl(without) {
		t.Fatal("false positive on tools without cache_control")
	}
}

// messageBlocks returns the content blocks of a rendered wire message.
func messageBlocks(message map[string]any) []map[string]any {
	switch content := message["content"].(type) {
	case []any:
		out := make([]map[string]any, 0, len(content))
		for _, entry := range content {
			if block, ok := entry.(map[string]any); ok {
				out = append(out, block)
			}
		}
		return out
	case string:
		return []map[string]any{{"type": "text", "text": content}}
	default:
		return nil
	}
}

// mustJSON marshals v without HTML escaping; it is a test-only convenience.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}
