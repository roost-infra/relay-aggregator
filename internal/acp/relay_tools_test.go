package acp_test

import (
	"context"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

func TestExecuteRelayCompressDropsCoveredText(t *testing.T) {
	sentinel := "SENTINEL_RAW_" + strings.Repeat("x", 6000)
	body := mustParseBody(t, `{
	  "model":"m",
	  "messages":[
	    {"role":"user","content":"opening"},
	    {"role":"user","content":"`+sentinel+`"},
	    {"role":"assistant","content":"ack-1"},
	    {"role":"user","content":"follow-up two"},
	    {"role":"assistant","content":"ack-2"},
	    {"role":"user","content":"follow-up three"}
	  ]
	}`)
	preserveMessages := 1
	preserveTokens := 0
	options := fixedOptions()
	options.Config = acp.DefaultConfig(200000, acp.ConfigOverrides{
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
	})
	prepared, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, body, acp.CreateInitialState(), options)
	if err != nil {
		t.Fatal(err)
	}
	args := []byte(`{"content":"m00002-m00002 consumed\nfolded summary of the consumed range for the relay compaction test case."}`)
	outcome, err := acp.ExecuteRelayTool(acp.RelayProtocolOpenAI, prepared.Body, prepared.State, options.Config, "compress", "call_cmp", args)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.OK {
		t.Fatalf("compress failed: %s %s", outcome.ErrorCode, outcome.Detail)
	}
	rendered := acp.StringifyWireJSON(outcome.Body)
	if strings.Contains(rendered, "SENTINEL_RAW_") {
		for _, block := range outcome.State.Blocks {
			t.Logf("block %s active %v ids %v summary %q", block.BlockID, block.Active, block.EffectiveMessageIDs, block.Summary)
		}
		t.Fatalf("rendered body still has the sentinel (%d blocks)", outcome.Blocks)
	}
	if !strings.Contains(rendered, "folded summary") {
		t.Fatal("rendered body is missing the summary")
	}
}
