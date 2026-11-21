package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// TestACPCompressRejectedCallIsMemoized proves an identical failed compress is
// answered from the memo instead of being re-executed: after the first failure
// the turn is switched to a state where the same range WOULD fold, and the
// second call must still return the original rejection without creating a block.
func TestACPCompressRejectedCallIsMemoized(t *testing.T) {
	t.Parallel()
	cfg := acpTestConfig()
	preserveMessages := 1
	preserveTokens := 0
	smallCfg := acp.DefaultConfig(200000, acp.ConfigOverrides{
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
	})

	// Small body: m00003–m00004 sits in the protected tail.
	small := map[string]any{"model": "deepseek-chat", "messages": []any{
		map[string]any{"role": "system", "content": "system prompt"},
		map[string]any{"role": "user", "content": strings.Repeat("first turn ", 100)},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": strings.Repeat("second turn ", 100)},
		map[string]any{"role": "assistant", "content": "reply"},
	}}
	smallRaw := marshalBody(t, small)
	smallParsed, _ := acp.ParseWireJSON(smallRaw)
	smallRes, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, smallParsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: smallCfg, SessionID: "budget-dedupe",
	})
	if err != nil {
		t.Fatalf("small transform: %v", err)
	}

	// Big body: the same refs are foldable.
	big := map[string]any{"model": "deepseek-chat", "messages": []any{
		map[string]any{"role": "system", "content": "system prompt"},
	}}
	for round := 1; round <= 6; round++ {
		big["messages"] = append(big["messages"].([]any),
			map[string]any{"role": "user", "content": strings.Repeat(fmt.Sprintf("big turn %d ", round), 200)},
			map[string]any{"role": "assistant", "content": "reply"},
		)
	}
	bigRaw := marshalBody(t, big)
	bigParsed, _ := acp.ParseWireJSON(bigRaw)
	bigRes, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, bigParsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "budget-dedupe",
	})
	if err != nil {
		t.Fatalf("big transform: %v", err)
	}

	args, _ := json.Marshal(map[string]string{"content": "m00003–m00004 dedupe\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"})
	h := &Handler{}
	turn := &acpTurn{
		protocol: acp.RelayProtocolOpenAI, requestID: "req-dedupe", model: "deepseek-chat",
		state: smallRes.State, config: smallCfg, toolBody: []byte(smallRaw), body: []byte(smallRaw),
		maxFolds: 2, failedFolds: map[string][]byte{},
	}
	first := h.executeACPTool(context.Background(), turn, wireCall(args))
	if !strings.Contains(string(first), `"ok":false`) {
		t.Fatalf("first call should fail: %s", first)
	}
	if len(turn.failedFolds) != 1 {
		t.Fatalf("failed call was not memoized: %v", turn.failedFolds)
	}

	turn.state = bigRes.State
	turn.config = cfg
	turn.toolBody = []byte(bigRaw)
	second := h.executeACPTool(context.Background(), turn, wireCall(args))
	if string(second) != string(first) {
		t.Fatalf("memoized rejection changed:\nfirst=%s\nsecond=%s", first, second)
	}
	if len(turn.state.Blocks) != 0 {
		t.Fatal("memoized rejection still executed the call and created a block")
	}
}

func TestACPFoldBudgetStopsAdvertisingCompress(t *testing.T) {
	t.Parallel()
	turn := &acpTurn{toolsOn: true, maxFolds: 1, folds: 0, injectedTools: map[string]bool{
		acp.CompressToolName: true, acp.DecompressToolName: true, acp.SearchContextToolName: true,
	}}
	if !toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("compress must be owned while the fold budget remains")
	}
	turn.folds = 1
	if toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("compress must stop being owned once the fold budget is spent")
	}
	// maxFolds=0 is read as one fold: advertised initially, gone after it.
	turn.maxFolds = 0
	turn.folds = 0
	if !toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("the first fold must be owned even when re-advertising is off")
	}
	turn.folds = 1
	if toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("compress must not be owned after the single allowed fold")
	}
}

// TestACPRefreshFoldBuildsServerView checks the round-2 body is rebuilt through
// the turn pipeline (reconcile + snapshot + process), not forwarded as the raw
// apply output: it carries the summary, keeps rendered ref tags, and no longer
// contains the folded original.
func TestACPRefreshFoldBuildsServerView(t *testing.T) {
	t.Parallel()
	cfg := acpTestConfig()
	original := marshalBody(t, reconcileTestBody(false))
	parsed, _ := acp.ParseWireJSON(original)
	res, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "refresh-fold",
		Reconcile: reconcileHook(nil),
	})
	if err != nil {
		t.Fatalf("transform: %v", err)
	}
	content := "m00001–m00004 folded\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"
	state := foldOn(t, cfg, parsed, res.State, content)

	h := &Handler{acp: &acpRuntime{cfg: config.ACPConfig{
		Enabled: true, Reconcile: "repair", Snapshot: "on", MaxFolds: 2,
	}}}
	turn := &acpTurn{
		protocol: acp.RelayProtocolOpenAI, requestID: "req-refresh", model: "deepseek-chat",
		state: state, config: cfg, original: []byte(original),
		key: acpstore.SessionKey{SessionID: "refresh-fold"},
	}
	refreshed, ok := h.refreshACPFolded(context.Background(), turn)
	if !ok {
		t.Fatal("refresh failed")
	}
	body := string(refreshed)
	if !strings.Contains(body, "Compressed conversation section") {
		t.Fatal("refreshed body is missing the fold summary")
	}
	if strings.Contains(body, "user turn 2") {
		t.Fatal("refreshed body still carries the folded original")
	}
	if !strings.Contains(body, "\x3cacp ") {
		t.Fatal("refreshed body has no rendered ref tags")
	}
}

func wireCall(args []byte) wire.ToolCall {
	return wire.ToolCall{ID: "call_budget", Name: acp.CompressToolName, Arguments: string(args)}
}

// TestACPToolOwnershipRespectsClientCollision proves a client-declared tool
// keeps ownership even when its name matches a gateway tool: the relay must
// forward the model's call instead of executing it (client tool wins).
func TestACPToolOwnershipRespectsClientCollision(t *testing.T) {
	t.Parallel()
	turn := &acpTurn{toolsOn: true, maxFolds: 2, injectedTools: map[string]bool{"decompress": true}}
	if toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("compress must not be gateway-owned when the client declared it")
	}
	if !toolCallOwned(nil, turn, acp.DecompressToolName) {
		t.Fatal("an injected ACP tool must stay gateway-owned")
	}
	turn.injectedTools[acp.CompressToolName] = true
	if !toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("compress must be owned after it was injected")
	}
	turn.dropTools(map[string]bool{acp.CompressToolName: true})
	if toolCallOwned(nil, turn, acp.CompressToolName) {
		t.Fatal("a withdrawn tool must not stay gateway-owned")
	}
}
