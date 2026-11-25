package cacheid

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func prefixBody(t *testing.T, mutate func(map[string]any)) []byte {
	t.Helper()
	root := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 256,
		"system":     "environment A",
		"tools": []any{
			map[string]any{"name": "lookup", "description": "look up a fact", "input_schema": map[string]any{"type": "object"}},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "message zero"},
			map[string]any{"role": "assistant", "content": "message one"},
			map[string]any{"role": "user", "content": "message two"},
			map[string]any{"role": "assistant", "content": "message three"},
			map[string]any{"role": "user", "content": "message four"},
		},
	}
	if mutate != nil {
		mutate(root)
	}
	body, err := json.Marshal(root)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return body
}

func mustPrefixKey(t *testing.T, protocol core.Protocol, body []byte, model string, max int) string {
	t.Helper()
	key, err := PrefixKey(protocol, body, model, max)
	if err != nil {
		t.Fatalf("PrefixKey: %v", err)
	}
	return key
}

func TestPrefixKeyIsStableAndPrefixScoped(t *testing.T) {
	base := prefixBody(t, nil)
	baseKey := mustPrefixKey(t, core.ProtocolAnthropic, base, "placeholder-chat", 3)

	// Different JSON object order and a different cache_control placement are
	// transport-level differences: the logical prefix is identical.
	reordered := []byte(`{
		"messages": [
			{"content": "message zero", "role": "user"},
			{"content": "message one", "role": "assistant"},
			{"content": "message two", "role": "user"}
		],
		"tools": [{"input_schema": {"type": "object"}, "description": "look up a fact", "name": "lookup"}],
		"system": "environment A",
		"max_tokens": 256,
		"model": "placeholder-chat"
	}`)
	if got := mustPrefixKey(t, core.ProtocolAnthropic, reordered, "placeholder-chat", 3); got != baseKey {
		t.Fatalf("reordered body key = %s, want %s", got, baseKey)
	}

	cases := []struct {
		name   string
		mutate func(map[string]any)
		same   bool
	}{
		{
			name: "cache_control hint is ignored",
			mutate: func(root map[string]any) {
				// A cache hint is transport metadata: the canonical projection
				// drops it wherever it appears.
				root["cache_control"] = map[string]any{"type": "ephemeral"}
			},
			same: true,
		},
		{
			name: "wire shape is part of the exact prefix",
			mutate: func(root map[string]any) {
				messages := root["messages"].([]any)
				messages[0] = map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": "message zero"},
				}}
			},
			same: false,
		},
		{
			name: "message beyond the window is ignored",
			mutate: func(root map[string]any) {
				messages := root["messages"].([]any)
				messages[4] = map[string]any{"role": "user", "content": "a different tail"}
			},
			same: true,
		},
		{
			name: "leading message changed",
			mutate: func(root map[string]any) {
				messages := root["messages"].([]any)
				messages[0] = map[string]any{"role": "user", "content": "edited head"}
			},
			same: false,
		},
		{
			name: "system changed",
			mutate: func(root map[string]any) {
				root["system"] = "environment B"
			},
			same: false,
		},
		{
			name: "tools changed",
			mutate: func(root map[string]any) {
				root["tools"] = []any{map[string]any{"name": "lookup", "description": "a different tool"}}
			},
			same: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := mustPrefixKey(t, core.ProtocolAnthropic, prefixBody(t, tc.mutate), "placeholder-chat", 3)
			if same := key == baseKey; same != tc.same {
				t.Fatalf("same=%v, want %v (%s vs %s)", same, tc.same, key, baseKey)
			}
		})
	}

	// The public model, not the provider alias, owns the cache identity.
	if got := mustPrefixKey(t, core.ProtocolAnthropic, base, "another-model", 3); got == baseKey {
		t.Fatal("different downstream model produced the same cache prefix key")
	}
}

func TestPrefixKeyDistinguishesDistinctPrefixes(t *testing.T) {
	first := mustPrefixKey(t, core.ProtocolAnthropic, prefixBody(t, nil), "placeholder-chat", DefaultPrefixMessages)
	second := mustPrefixKey(t, core.ProtocolAnthropic, prefixBody(t, func(root map[string]any) {
		root["messages"].([]any)[0] = map[string]any{"role": "user", "content": "a different conversation"}
	}), "placeholder-chat", DefaultPrefixMessages)
	if first == second {
		t.Fatal("different prompts produced the same cache prefix key")
	}
	if len(first) != 64 {
		t.Fatalf("key length = %d, want 64 hex chars (%q)", len(first), first)
	}
	if strings.ContainsAny(first, "ghijklmnopqrstuvwxyz") {
		t.Fatalf("key is not lower-case hex: %q", first)
	}
}

func TestPrefixKeyChatAndResponses(t *testing.T) {
	chat, err := json.Marshal(map[string]any{
		"model": "placeholder-chat",
		"messages": []any{
			map[string]any{"role": "system", "content": "env"},
			map[string]any{"role": "user", "content": "hello"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if key, err := PrefixKey(core.ProtocolOpenAIChat, chat, "placeholder-chat", 8); err != nil || key == "" {
		t.Fatalf("chat PrefixKey = %q, %v", key, err)
	}

	responses, err := json.Marshal(map[string]any{
		"model":        "placeholder-chat",
		"instructions": "env",
		"input":        "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	if key, err := PrefixKey(core.ProtocolOpenAIResponses, responses, "placeholder-chat", 8); err != nil || key == "" {
		t.Fatalf("responses PrefixKey = %q, %v", key, err)
	}
}

func TestPrefixKeyRejectsMalformedBodies(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"empty", nil},
		{"not json", []byte("not json")},
		{"not object", []byte(`[1,2,3]`)},
		{"no model", []byte(`{"messages":[{"role":"user","content":"hi"}]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if key, err := PrefixKey(core.ProtocolAnthropic, tc.body, "", 8); err == nil || key != "" {
				t.Fatalf("PrefixKey = %q, %v; want error", key, err)
			}
		})
	}
}
