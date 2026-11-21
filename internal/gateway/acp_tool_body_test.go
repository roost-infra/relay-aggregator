package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// TestACPCompressExecutesOnPreNudgeBody guards the upstream contract that a
// compress call is applied to the host's original messages, not to the rendered
// wire body. The nudge note is prepended to the latest user message, so
// decoding the nudged body mints a fresh content-addressed id for that message
// and a range ending on it can no longer be anchored (the client-resent-history
// death spiral). The tool body must stay free of prompt decoration.
func TestACPCompressExecutesOnPreNudgeBody(t *testing.T) {
	t.Parallel()

	long := func(label string) string {
		return label + " " + strings.Repeat("relay gateway context compression evaluation. ", 60)
	}
	body := map[string]any{
		"model": "deepseek-chat",
		"messages": []any{
			map[string]any{"role": "system", "content": "system prompt"},
			map[string]any{"role": "user", "content": long("first user turn")},
			map[string]any{"role": "assistant", "content": "first assistant reply"},
			map[string]any{"role": "user", "content": long("second user turn")},
			map[string]any{"role": "assistant", "content": "second assistant reply"},
			map[string]any{"role": "user", "content": long("third user turn")},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	parsed, ok := acp.ParseWireJSON(string(raw))
	if !ok {
		t.Fatal("body is not parseable")
	}
	preserveMessages := 1
	preserveTokens := 0
	overrides := acp.ConfigOverrides{PreserveRecentMessages: &preserveMessages, PreserveRecentTokens: &preserveTokens}
	cfg := acp.DefaultConfig(200000, overrides)

	res, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "nudge-tool-body",
	})
	if err != nil {
		t.Fatalf("transform: %v", err)
	}
	if len(res.State.MessageRefs.ByRef) < 5 {
		t.Fatalf("refs = %d, want 5", len(res.State.MessageRefs.ByRef))
	}

	clean := []byte(res.BodyJSON())
	note := strings.Repeat("NUDGE-NOTE ", 200)
	nudged, ok, err := injectACPNudge(acp.RelayProtocolOpenAI, clean, note)
	if err != nil || !ok {
		t.Fatalf("nudge injection ok=%v err=%v", ok, err)
	}
	// The wire body carries the note; the tool body must not.
	if !strings.Contains(string(nudged), "NUDGE-NOTE") {
		t.Fatal("test setup: nudged body has no note")
	}
	if strings.Contains(string(clean), "NUDGE-NOTE") {
		t.Fatal("test setup: clean body already has the note")
	}

	args, err := json.Marshal(map[string]string{
		"content": "m00001–m00005 folded\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。",
	})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	h := &Handler{}
	turn := &acpTurn{
		protocol:  acp.RelayProtocolOpenAI,
		requestID: "req-nudge-tool-body",
		model:     "deepseek-chat",
		state:     res.State,
		config:    cfg,
		original:  raw,
		toolBody:  clean,
		body:      nudged,
		version:   1,
	}
	content := h.executeACPTool(context.Background(), turn, wire.ToolCall{ID: "call_compress_1", Name: acp.CompressToolName, Arguments: string(args)})
	if len(turn.state.Blocks) == 0 {
		detail := string(content)
		if len(detail) > 300 {
			detail = detail[:300]
		}
		t.Fatalf("compress produced no block; tool returned %q", detail)
	}
	if turn.compacted == nil {
		t.Fatal("compacted body was not recorded")
	}
	if strings.Contains(string(turn.compacted), "NUDGE-NOTE") {
		t.Fatal("compacted follow-up still carries the nudge note")
	}
}
