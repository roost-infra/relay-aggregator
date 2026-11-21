package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/config"
)

// TestACPSnapshotRendersTranscriptBytes is the #3756 regression: after a fold
// the server keeps a canonical transcript; when the client re-serializes the
// same history (whitespace churn) the outbound prefix must stay the bytes the
// provider already cached, while fold reconciliation re-keys the coverage onto
// the churned ids so prune still folds.
func TestACPSnapshotRendersTranscriptBytes(t *testing.T) {
	t.Parallel()
	cfg := acpTestConfig()
	acpCfg := config.ACPConfig{Reconcile: "repair", Snapshot: "on"}
	h := &Handler{}

	original := marshalBody(t, reconcileTestBody(false))
	churned := marshalBody(t, reconcileTestBody(true))
	if !strings.Contains(original, "evaluation. relay") || !strings.Contains(churned, "evaluation.  relay") {
		t.Fatal("test setup: churn markers missing")
	}

	var inbound []acp.CoreMessage
	snapshotHook := func(current *acp.CompressionState, messages []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
		inbound = append(inbound[:0], messages...)
		return h.acpSnapshotHook(acpCfg, "req-snapshot", "deepseek-chat")(current, messages)
	}

	parsed, _ := acp.ParseWireJSON(original)
	first, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "snapshot-test",
		Reconcile: reconcileHook(nil),
		Snapshot:  snapshotHook,
	})
	if err != nil {
		t.Fatalf("first transform: %v", err)
	}
	content := "m00001–m00004 folded\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"
	state := foldOn(t, cfg, parsed, first.State, content)
	// Simulate the accepted turn: the client's messages become transcript rows.
	state = acpAppendTranscript(state, inbound)
	if len(state.Transcript) == 0 {
		t.Fatal("transcript was not recorded")
	}

	churnParsed, _ := acp.ParseWireJSON(churned)
	out, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, churnParsed, state, acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "snapshot-test",
		Reconcile: reconcileHook(nil),
		Snapshot:  snapshotHook,
	})
	if err != nil {
		t.Fatalf("churned transform: %v", err)
	}
	if !out.Metadata.SnapshotRendered {
		t.Fatalf("snapshot lane did not render (reason %q)", out.Metadata.SnapshotReason)
	}
	body := out.BodyJSON()
	if strings.Contains(body, "evaluation.  relay") {
		t.Fatal("outbound prefix carries the churned bytes instead of the transcript bytes")
	}
	if !strings.Contains(body, "evaluation. relay") {
		t.Fatal("outbound prefix is missing the transcript bytes")
	}

	// Without the snapshot lane the same turn renders the churned client bytes.
	plain, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, churnParsed, state, acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "snapshot-test",
		Reconcile: reconcileHook(nil),
	})
	if err != nil {
		t.Fatalf("plain transform: %v", err)
	}
	if !strings.Contains(plain.BodyJSON(), "evaluation.  relay") {
		t.Fatal("test setup: the client view was already stable")
	}
}

// TestACPSnapshotShadowKeepsClientView proves the shadow lane computes but never
// rewrites the wire body.
func TestACPSnapshotShadowKeepsClientView(t *testing.T) {
	t.Parallel()
	cfg := acpTestConfig()
	acpCfg := config.ACPConfig{Reconcile: "repair", Snapshot: "shadow"}
	h := &Handler{}

	original := marshalBody(t, reconcileTestBody(false))
	churned := marshalBody(t, reconcileTestBody(true))
	var inbound []acp.CoreMessage
	snapshotHook := func(current *acp.CompressionState, messages []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
		inbound = append(inbound[:0], messages...)
		return h.acpSnapshotHook(acpCfg, "req-shadow", "deepseek-chat")(current, messages)
	}
	parsed, _ := acp.ParseWireJSON(original)
	first, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "snapshot-shadow",
		Reconcile: reconcileHook(nil),
		Snapshot:  snapshotHook,
	})
	if err != nil {
		t.Fatalf("first transform: %v", err)
	}
	content := "m00001–m00004 folded\n用户要求评估 Go relay 网关的上下文压缩上线方案，强调可回滚、可观测、fail-open，并保护 tool-call 参数。"
	state := foldOn(t, cfg, parsed, first.State, content)
	state = acpAppendTranscript(state, inbound)

	churnParsed, _ := acp.ParseWireJSON(churned)
	out, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, churnParsed, state, acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "snapshot-shadow",
		Reconcile: reconcileHook(nil),
		Snapshot:  snapshotHook,
	})
	if err != nil {
		t.Fatalf("shadow transform: %v", err)
	}
	if out.Metadata.SnapshotRendered {
		t.Fatal("shadow lane rendered the view")
	}
	if !strings.Contains(out.BodyJSON(), "evaluation.  relay") {
		t.Fatal("shadow lane changed the wire bytes")
	}
}
