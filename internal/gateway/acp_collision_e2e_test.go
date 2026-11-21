package gateway_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
)

// TestACPClientCompressCollisionForwarded proves a client that declares its own
// `compress` tool keeps it: the model's compress call is forwarded untouched and
// the relay never folds. Only the names the relay actually injected are owned.
func TestACPClientCompressCollisionForwarded(t *testing.T) {
	t.Parallel()
	const session = "client-compress-1"
	store := newACPSpyStore()
	h := newHarness(t, harnessOptions{
		mutateConfig: enableACP(false, acpNudgeOverrides()),
		acpStore:     store,
	})
	seedACPNudgeStateWithUsage(t, store, session, 5500)
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		InputTokens:  6000,
		OutputTokens: 40,
		ToolCalls: []upstreammock.ToolCall{{
			ID:        "call_client_compress",
			Name:      "compress",
			Arguments: `{"content":"client-owned compress call"}`,
		}},
	})

	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages": []map[string]string{
			{"role": "user", "content": "opening"},
			{"role": "user", "content": strings.Repeat("client collision ", 200)},
			{"role": "assistant", "content": "ack-1"},
			{"role": "user", "content": "follow-up two"},
			{"role": "assistant", "content": "ack-2"},
			{"role": "user", "content": "follow-up three"},
		},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "compress",
				"description": "client-owned compression",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}},
	}
	raw, _ := json.Marshal(payload)
	response, body := h.chat(string(raw), map[string]string{"X-Roost-Session": session})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "call_client_compress") {
		t.Fatalf("client-owned compress call was not forwarded: %s", body)
	}
	if h.upstreams[0].RequestCount() != 1 {
		t.Fatalf("relay issued a follow-up for a client-owned call: %d", h.upstreams[0].RequestCount())
	}
	state := store.lastState
	if len(state.Blocks) != 0 {
		t.Fatal("relay folded a client-owned compress call")
	}
}
