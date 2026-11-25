package cacheid

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

func identityBody(t *testing.T, model, system string, tools []any, messages []any) []byte {
	t.Helper()
	root := map[string]any{
		"model":    model,
		"system":   system,
		"messages": messages,
	}
	if tools != nil {
		root["tools"] = tools
	}
	body, err := json.Marshal(root)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return body
}

func resolveIdentity(t *testing.T, resolver *SessionResolver, protocol core.Protocol, body []byte) string {
	t.Helper()
	id, err := resolver.Resolve(context.Background(), session.ChainScope{OrgID: "org-1", APIKeyHash: "key-1"}, protocol, body)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return id
}

func conversation(n int) []any {
	messages := make([]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{"role": role, "content": "turn " + string(rune('a'+i))})
	}
	return messages
}

func TestSessionResolverTable(t *testing.T) {
	type scenario struct {
		name       string
		first      []byte
		second     []byte
		wantSameID bool
	}
	toolsA := []any{map[string]any{"name": "lookup", "description": "a"}}
	toolsB := []any{map[string]any{"name": "other", "description": "b"}}
	base := conversation(4)
	systemA := identityBody(t, "model-a", "env A", toolsA, base)
	systemB := identityBody(t, "model-b", "env B rotated per turn", toolsB, base)
	appended := identityBody(t, "model-b", "env C", toolsA, append(append([]any{}, base...), map[string]any{"role": "user", "content": "turn e"}))
	edited := identityBody(t, "model-a", "env A", toolsA, []any{
		map[string]any{"role": "user", "content": "edited head"},
		base[1], base[2], base[3],
	})
	truncated := identityBody(t, "model-a", "env A", toolsA, base[:2])

	cases := []scenario{
		{name: "exact replay", first: systemA, second: systemA, wantSameID: true},
		{name: "model and environment rotate", first: systemA, second: systemB, wantSameID: true},
		{name: "append continues the session", first: systemA, second: appended, wantSameID: true},
		{name: "edited head mints a new session", first: systemA, second: edited, wantSameID: false},
		{name: "truncated replay is not a prefix match", first: systemA, second: truncated, wantSameID: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewSessionResolver(nil, time.Hour)
			firstID := resolveIdentity(t, resolver, core.ProtocolAnthropic, tc.first)
			if firstID == "" {
				t.Fatal("first resolve returned an empty session id")
			}
			secondID := resolveIdentity(t, resolver, core.ProtocolAnthropic, tc.second)
			if secondID == "" {
				t.Fatal("second resolve returned an empty session id")
			}
			if same := secondID == firstID; same != tc.wantSameID {
				t.Fatalf("same=%v, want %v (%q vs %q)", same, tc.wantSameID, secondID, firstID)
			}
		})
	}
}

func TestSessionResolverCrossProtocol(t *testing.T) {
	resolver := NewSessionResolver(nil, time.Hour)
	messages := conversation(4)
	chat, err := json.Marshal(map[string]any{
		"model":    "model-a",
		"messages": append([]any{map[string]any{"role": "system", "content": "env"}}, messages...),
	})
	if err != nil {
		t.Fatal(err)
	}
	anthropic := identityBody(t, "model-b", "a different environment", nil, messages)
	first := resolveIdentity(t, resolver, core.ProtocolOpenAIChat, chat)
	second := resolveIdentity(t, resolver, core.ProtocolAnthropic, anthropic)
	if first == "" || second == "" || first != second {
		t.Fatalf("cross-protocol ids differ: %q vs %q", first, second)
	}
}

func TestSessionResolverRequiresUserTurn(t *testing.T) {
	resolver := NewSessionResolver(nil, time.Hour)
	body := identityBody(t, "model-a", "env", nil, []any{
		map[string]any{"role": "assistant", "content": "only assistant"},
	})
	if id := resolveIdentity(t, resolver, core.ProtocolAnthropic, body); id != "" {
		t.Fatalf("assistant-only request resolved to %q, want empty", id)
	}
}
