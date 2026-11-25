package cacheid

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decodeJSONMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return decoded
}

func cacheControlOf(t *testing.T, value any) string {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	marker, ok := object[cacheControlKey].(map[string]any)
	if !ok {
		return ""
	}
	kind, _ := marker["type"].(string)
	return kind
}

func anthropicRequest(t *testing.T, root map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(root)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return body
}

func TestInjectAnthropicCacheControlAddsThreeBreakpoints(t *testing.T) {
	body := anthropicRequest(t, map[string]any{
		"model":      "claude-test",
		"max_tokens": 256,
		"system":     "be terse",
		"tools": []any{
			map[string]any{"name": "lookup", "description": "look a fact up", "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "fetch", "description": "fetch a page", "input_schema": map[string]any{"type": "object"}},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "first question"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "secret", "signature": "sig-abc"},
				map[string]any{"type": "text", "text": "first answer"},
			}},
			map[string]any{"role": "user", "content": "second question"},
		},
	})
	out, changed, err := InjectAnthropicCacheControl(body)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	if !changed {
		t.Fatal("injection reported no change")
	}
	if strings.Contains(string(out), "cache_control") == false {
		t.Fatal("output lacks cache_control")
	}
	root := decodeJSONMap(t, out)
	if kind := cacheControlOf(t, root["system"].([]any)[0]); kind != "ephemeral" {
		t.Fatalf("system marker = %q", kind)
	}
	tools := root["tools"].([]any)
	if kind := cacheControlOf(t, tools[len(tools)-1]); kind != "ephemeral" {
		t.Fatalf("tools marker = %q", kind)
	}
	if kind := cacheControlOf(t, tools[0]); kind != "" {
		t.Fatalf("first tool unexpectedly marked: %q", kind)
	}
	messages := root["messages"].([]any)
	last := messages[len(messages)-1].(map[string]any)
	content := last["content"].([]any)
	if kind := cacheControlOf(t, content[len(content)-1]); kind != "ephemeral" {
		t.Fatalf("last message marker = %q", kind)
	}
	// Existing thinking signature must be byte-for-byte intact.
	assistant := messages[1].(map[string]any)
	thinking := assistant["content"].([]any)[0].(map[string]any)
	if thinking["signature"] != "sig-abc" || thinking["thinking"] != "secret" {
		t.Fatalf("thinking block changed: %+v", thinking)
	}
	if cacheControlOf(t, thinking) != "" {
		t.Fatal("thinking block was marked")
	}
}

func TestInjectAnthropicCacheControlNeverTouchesExistingMarkers(t *testing.T) {
	body := []byte(`{
		"model":"claude-test",
		"max_tokens":256,
		"system":[{"type":"text","text":"env","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":"hello"}]
	}`)
	out, changed, err := InjectAnthropicCacheControl(body)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	if changed {
		t.Fatal("injection changed a body that already carried cache_control")
	}
	if !reflect.DeepEqual(out, body) {
		t.Fatalf("body changed byte-for-byte:\n%s\n%s", out, body)
	}
}

func TestInjectAnthropicCacheControlSkipsNonCacheableTail(t *testing.T) {
	body := anthropicRequest(t, map[string]any{
		"model":      "claude-test",
		"max_tokens": 256,
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "secret", "signature": "sig-abc"},
			}},
		},
	})
	out, changed, err := InjectAnthropicCacheControl(body)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	if changed {
		t.Fatalf("injected into a thinking-only tail: %s", out)
	}
	if !strings.Contains(string(out), "sig-abc") {
		t.Fatal("signature lost")
	}
}

func TestInjectAnthropicCacheControlContentShapes(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		changed bool
	}{
		{
			name:    "system string and string content",
			body:    []byte(`{"model":"m","max_tokens":1,"system":"env","messages":[{"role":"user","content":"hi"}]}`),
			changed: true,
		},
		{
			name:    "tool_result tail",
			body:    []byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`),
			changed: true,
		},
		{
			name:    "empty content",
			body:    []byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":""}]}`),
			changed: false,
		},
		{
			name:    "malformed",
			body:    []byte(`{"model":`),
			changed: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := InjectAnthropicCacheControl(tc.body)
			if tc.name == "malformed" {
				if err == nil {
					t.Fatal("malformed body did not error")
				}
				return
			}
			if err != nil {
				t.Fatalf("inject: %v", err)
			}
			if changed != tc.changed {
				t.Fatalf("changed=%v, want %v (%s)", changed, tc.changed, out)
			}
			if !changed && !reflect.DeepEqual(out, tc.body) {
				t.Fatalf("unchanged body was rewritten:\n%s\n%s", out, tc.body)
			}
			if changed && cacheControlOf(t, decodeJSONMap(t, out)["messages"].([]any)[0].(map[string]any)["content"].([]any)[0]) != "ephemeral" {
				t.Fatalf("last message not marked: %s", out)
			}
		})
	}
}
