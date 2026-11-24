package gateway_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

// TestPreflightSkipsOnLatencyBudget proves the preflight lane stops when the
// configured latency budget is exhausted and records
// compression_skipped_latency (billing V2 plan §7.2).
func TestPreflightSkipsOnLatencyBudget(t *testing.T) {
	cfg := preflightGatewayConfig(13_000)
	cfg.Preflight.LatencyBudget = 30 * time.Millisecond
	var logs bytes.Buffer
	logger := observability.NewLogger(observability.Options{Writer: &logs, MinLevel: observability.LevelDebug})
	h := newHarness(t, harnessOptions{
		contextConfig: cfg,
		logger:        logger,
		mutateConfig: func(c *config.Config) {
			// Disable the net-gain floor: this test isolates the latency budget.
			c.ContextCompression.MinNetGainMinor = 0
		},
	})
	h.upstreams[0].SetDefaultScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "final answer after a slow summary",
		InputTokens:  1000,
		OutputTokens: 10,
	})
	// The summary call is far slower than the preflight budget; the lane must
	// give up, forward the original body and still answer the client.
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:    upstreammock.ModeSuccess,
		Delay:   250 * time.Millisecond,
		Content: "unused summary",
	})

	resp, data := h.postJSON("/v1/chat/completions", preflightChatBody(false), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "final answer after a slow summary") {
		t.Fatalf("client body = %s", data)
	}
	if !strings.Contains(logs.String(), "compression_skipped_latency") {
		t.Fatalf("logs do not record compression_skipped_latency:\n%s", logs.String())
	}
}
