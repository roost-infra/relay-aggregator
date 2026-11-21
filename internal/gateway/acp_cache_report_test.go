package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

func upstreamUsage(input, cached int64) upstream.TokenUsage {
	return upstream.TokenUsage{Input: input, CacheRead: cached}
}

func newBufferLogger(buffer *bytes.Buffer) observability.Logger {
	return observability.NewLogger(observability.Options{Writer: buffer, MinLevel: observability.LevelDebug})
}

// TestACPCacheToolReturnsUpstreamReport proves the acp_cache tool renders the
// ported cache report (hit attribution + per-fold PAID BACK) from the session
// ledger, without mutating the state.
func TestACPCacheToolReturnsUpstreamReport(t *testing.T) {
	t.Parallel()
	state := acp.CreateInitialState()
	sigma := 800
	state.CacheSamples = []acp.CacheSample{
		{At: 1000, Input: 10000, Cached: 9000},
		{At: 2000, Input: 6000, Cached: 0},
		{At: 3000, Input: 9000, Cached: 8000},
	}
	state.FoldEvents = []acp.FoldEvent{{At: 1500, TokensCompressed: 4000, SummaryTokens: &sigma}}
	h := &Handler{acp: &acpRuntime{cfg: config.ACPConfig{Enabled: true}}}
	turn := &acpTurn{protocol: acp.RelayProtocolOpenAI, state: state, model: "deepseek-chat", requestID: "req-report"}

	result := h.executeACPTool(context.Background(), turn, wire.ToolCall{ID: "call_cache", Name: acpCacheToolName})
	var decoded struct {
		OK     bool   `json:"ok"`
		Report string `json:"report"`
	}
	if err := json.Unmarshal(result, &decoded); err != nil {
		t.Fatalf("decode result: %v (%s)", err, result)
	}
	if !decoded.OK {
		t.Fatalf("report tool failed: %s", result)
	}
	for _, want := range []string{"GRAND LEDGER", "FOLD ECONOMICS", "PAID BACK", "n*="} {
		if !strings.Contains(decoded.Report, want) {
			t.Fatalf("report missing %q:\n%s", want, decoded.Report)
		}
	}
	if len(state.FoldEvents) != 1 || len(state.CacheSamples) != 3 {
		t.Fatal("report tool mutated the ledger")
	}
}

// TestACPCacheEconomicsLogEmitted proves the per-fold P&L line is logged once
// folds exist, with content-free counters.
func TestACPCacheEconomicsLogEmitted(t *testing.T) {
	t.Parallel()
	var buffer bytes.Buffer
	h := &Handler{deps: Deps{Logger: newBufferLogger(&buffer)}, acp: &acpRuntime{cfg: config.ACPConfig{Enabled: true}}}
	turn := &acpTurn{requestID: "req-econ", model: "deepseek-chat", state: acp.CreateInitialState()}
	record := func(input, cached int64) {
		h.recordACPCacheSample(turn, loopResult{Success: &attemptSuccess{
			UsagePresent: true,
			Usage:        upstreamUsage(input, cached),
		}})
	}
	record(10000, 9000)
	sigma := 800
	turn.state.FoldEvents = append(turn.state.FoldEvents, acp.FoldEvent{At: 2, TokensCompressed: 4000, SummaryTokens: &sigma})
	record(6000, 0)
	h.logACPCacheEconomics(turn, loopResult{Success: &attemptSuccess{UsagePresent: true, Usage: upstreamUsage(6000, 0)}})

	output := buffer.String()
	if !strings.Contains(output, `"msg":"acp cache economics"`) {
		t.Fatalf("missing economics log:\n%s", output)
	}
	if !strings.Contains(output, `"acp_fold_count":1`) {
		t.Fatalf("economics log missing fold count:\n%s", output)
	}
}
