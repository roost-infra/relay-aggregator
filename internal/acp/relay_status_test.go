package acp_test

import (
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

// TestACPStatusIsGatewayOwned guards the ownership leak: the relay injects
// acp_status into the upstream tool surface (wire.CompressionToolDefs) and the
// kernel prompts tell the model to call it, but the gateway ownership check only
// listed the three kernel tools. A model call to acp_status was therefore
// classified as client-owned and forwarded to the downstream client, which never
// declared that tool.
func TestACPStatusIsGatewayOwned(t *testing.T) {
	if !acp.IsGatewayTool(acp.ACPStatusToolName) {
		t.Fatalf("%q must be gateway-owned: it is advertised in the injected tool surface, so a call must never be forwarded downstream", acp.ACPStatusToolName)
	}
	found := false
	for _, name := range acp.GatewayToolNames() {
		if name == acp.ACPStatusToolName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("GatewayToolNames must list %q, got %v", acp.ACPStatusToolName, acp.GatewayToolNames())
	}
}

// TestExecuteRelayStatusRendersReport covers the execution path: before this
// fix ExecuteRelayTool returned unknown_tool for acp_status, so owning the tool
// would have answered the model with an error instead of a report.
func TestExecuteRelayStatusRendersReport(t *testing.T) {
	body := mustParseBody(t, `{
	  "model":"m",
	  "messages":[
	    {"role":"user","content":"opening question"},
	    {"role":"assistant","content":"opening answer"}
	  ]
	}`)
	options := fixedOptions()
	state := acp.CreateInitialState()
	outcome, err := acp.ExecuteRelayTool(
		acp.RelayProtocolOpenAI,
		body,
		state,
		options.Config,
		acp.ACPStatusToolName,
		"call_status",
		[]byte(`{"scope":"uncompressed"}`),
	)
	if err != nil {
		t.Fatalf("acp_status returned an error: %v", err)
	}
	if !outcome.OK {
		t.Fatalf("acp_status must succeed, got error code %q detail %q", outcome.ErrorCode, outcome.Detail)
	}
	if strings.TrimSpace(outcome.ModelText) == "" {
		t.Fatal("acp_status must render a report for the model")
	}
	// A status call must never mutate the compression ledger.
	if len(state.Blocks) != 0 {
		t.Fatalf("acp_status must not create blocks, got %d", len(state.Blocks))
	}
}

// TestExecuteRelayStatusToleratesMissingArguments keeps the tool usable when the
// model calls it without arguments (the common case: it just wants live refs).
func TestExecuteRelayStatusToleratesMissingArguments(t *testing.T) {
	body := mustParseBody(t, `{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	options := fixedOptions()
	outcome, err := acp.ExecuteRelayTool(
		acp.RelayProtocolOpenAI,
		body,
		acp.CreateInitialState(),
		options.Config,
		acp.ACPStatusToolName,
		"call_status",
		nil,
	)
	if err != nil {
		t.Fatalf("acp_status returned an error: %v", err)
	}
	if !outcome.OK {
		t.Fatalf("acp_status must succeed without arguments, got %q", outcome.ErrorCode)
	}
}
