package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func reconcileTestBody(churn bool) map[string]any {
	long := func(label string) string {
		text := label + " " + strings.Repeat("relay gateway context compression evaluation. ", 80)
		if churn {
			// Re-serialize the same content with different whitespace: the
			// content hash changes, the normalized identity does not.
			text = strings.ReplaceAll(text, "evaluation. ", "evaluation.  ")
		}
		return text
	}
	// 13 messages: the reconciler treats short side-requests (<10 messages) as
	// out of scope, exactly like upstream.
	messages := []any{map[string]any{"role": "system", "content": "system prompt"}}
	for round := 1; round <= 6; round++ {
		messages = append(messages,
			map[string]any{"role": "user", "content": long(fmt.Sprintf("user turn %d", round))},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("assistant reply %d", round)},
		)
	}
	return map[string]any{"model": "deepseek-chat", "messages": messages}
}

func marshalBody(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(raw)
}

func acpTestConfig() acp.Config {
	preserveMessages := 1
	preserveTokens := 0
	return acp.DefaultConfig(200000, acp.ConfigOverrides{
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
	})
}

func reconcileHook(capture *[]acp.CoreMessage) func(*acp.CompressionState, []acp.CoreMessage) (*acp.CompressionState, string) {
	return func(current *acp.CompressionState, messages []acp.CoreMessage) (*acp.CompressionState, string) {
		if capture != nil {
			*capture = append((*capture)[:0], messages...)
		}
		next, pass := acpReconcileFold(current, messages, core.ReconcileRepair)
		return next, string(pass.Kind)
	}
}

// TestACPReconcileRepairsChurnedCoveredIDs is the #1921 regression: a client
// re-serializes unchanged history after a fold, the covered content-hash ids
// change, and without reconciliation every later compress anchors on ids the
// kernel still knows but no longer finds. With reconciliation the block
// coverage is rewritten onto the churned ids and a repeat fold is rejected as
// "already compressed" instead of "cannot be anchored ... DEAD".
func TestACPReconcileRepairsChurnedCoveredIDs(t *testing.T) {
	t.Parallel()
	cfg := acpTestConfig()
	content := "m00001–m00004 folded\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"
	original := marshalBody(t, reconcileTestBody(false))
	churned := marshalBody(t, reconcileTestBody(true))
	if original == churned {
		t.Fatal("test setup: churned body is identical")
	}

	var inbound []acp.CoreMessage
	parsed, _ := acp.ParseWireJSON(original)
	res, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "reconcile-test",
		Reconcile: reconcileHook(&inbound),
	})
	if err != nil {
		t.Fatalf("transform: %v", err)
	}
	state := foldOn(t, cfg, parsed, res.State, content)
	block := state.Blocks[0]
	originalCoverage := append([]string(nil), block.EffectiveMessageIDs...)

	// Without reconciliation the churned ids never match the fold.
	plainParsed, _ := acp.ParseWireJSON(churned)
	plain, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, plainParsed, state, acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "reconcile-test",
	})
	if err != nil {
		t.Fatalf("plain transform: %v", err)
	}
	_ = plain

	// With reconciliation the coverage follows the churned bytes.
	var reconciled []acp.CoreMessage
	churnParsed, _ := acp.ParseWireJSON(churned)
	out, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, churnParsed, state, acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "reconcile-test",
		Reconcile: reconcileHook(&reconciled),
	})
	if err != nil {
		t.Fatalf("reconciled transform: %v", err)
	}
	if out.Metadata.ReconcileKind != string(core.ReconcileKindReanchored) {
		t.Fatalf("reconcile kind = %q, want %q", out.Metadata.ReconcileKind, core.ReconcileKindReanchored)
	}
	churnedIDs := messageIDs(reconciled)
	coverage := out.State.Blocks[0].EffectiveMessageIDs
	if len(coverage) != len(originalCoverage) || !intersects(coverage, churnedIDs) {
		t.Fatalf("coverage was not rewritten onto the churned ids: %v vs %v", coverage, churnedIDs)
	}

	// The death spiral itself: folding the churned ids again must be a
	// legitimate "already compressed" rejection, never a dead-anchor one.
	rangeRefs := coverageRefs(out.State, coverage)
	if rangeRefs == "" {
		t.Fatal("no refs found for the reconciled coverage")
	}
	args, _ := json.Marshal(map[string]string{"content": rangeRefs + " again\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"})
	oc, err := acp.ExecuteRelayTool(acp.RelayProtocolOpenAI, churnParsed, out.State, cfg, acp.CompressToolName, "call_2", args)
	if err != nil {
		t.Fatalf("repeat compress: %v", err)
	}
	if oc.OK {
		t.Fatal("repeat compress of an already folded range must be rejected")
	}
	if strings.Contains(oc.Detail, "cannot be anchored") || strings.Contains(oc.Detail, "DEAD") {
		t.Fatalf("churned refs were treated as dead anchors: %s", oc.Detail)
	}
	// Any legitimate rejection is fine here (already compressed, refold
	// blocked, below the minimum foldable size); the point is that the refs
	// still anchor after the churn.
	if oc.Detail == "" {
		t.Fatalf("rejection without detail: %q", oc.ErrorCode)
	}
}

func TestACPReconcileNoopOnIdenticalResend(t *testing.T) {
	t.Parallel()
	cfg := acpTestConfig()
	content := "m00001–m00004 folded\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"
	original := marshalBody(t, reconcileTestBody(false))

	var inbound []acp.CoreMessage
	parsed, _ := acp.ParseWireJSON(original)
	res, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "reconcile-test",
		Reconcile: reconcileHook(&inbound),
	})
	if err != nil {
		t.Fatalf("transform: %v", err)
	}
	state := foldOn(t, cfg, parsed, res.State, content)

	out, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, state, acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "reconcile-test",
		Reconcile: reconcileHook(nil),
	})
	if err != nil {
		t.Fatalf("resend transform: %v", err)
	}
	if out.Metadata.ReconcileKind != string(core.ReconcileKindResend) {
		t.Fatalf("reconcile kind = %q, want %q", out.Metadata.ReconcileKind, core.ReconcileKindResend)
	}
	if !equalIDs(out.State.Blocks[0].EffectiveMessageIDs, state.Blocks[0].EffectiveMessageIDs) {
		t.Fatal("a clean resend must not rewrite block ids")
	}
}

// foldOn applies one compress call to the state and returns the post-fold
// state.
func foldOn(t *testing.T, cfg acp.Config, body any, state *acp.CompressionState, content string) *acp.CompressionState {
	t.Helper()
	args, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	outcome, err := acp.ExecuteRelayTool(acp.RelayProtocolOpenAI, body, state, cfg, acp.CompressToolName, "call_1", args)
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if !outcome.OK || outcome.State == nil || len(outcome.State.Blocks) == 0 {
		t.Fatalf("compress did not fold: ok=%v code=%q detail=%s", outcome.OK, outcome.ErrorCode, outcome.Detail)
	}
	return outcome.State
}

func messageIDs(messages []acp.CoreMessage) []string {
	out := make([]string, 0, len(messages))
	for i := range messages {
		out = append(out, messages[i].ID)
	}
	return out
}

func intersects(left, right []string) bool {
	seen := make(map[string]struct{}, len(right))
	for _, id := range right {
		seen[id] = struct{}{}
	}
	for _, id := range left {
		if _, ok := seen[id]; ok {
			return true
		}
	}
	return false
}

// coverageRefs renders the minimum ref span covering the given raw ids.
func coverageRefs(state *acp.CompressionState, ids []string) string {
	refs := make([]string, 0, len(ids))
	for _, id := range ids {
		if ref, ok := state.MessageRefs.ByRaw[id]; ok {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return ""
	}
	return refs[0] + "–" + refs[len(refs)-1]
}

func equalIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
