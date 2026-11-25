package gateway_test

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

// TestPreflightSkipsOnLatencyBudget proves the preflight lane stops when the
// configured latency budget is exhausted and records
// compression_skipped_latency (billing V2 plan §7.2).
func TestPreflightSkipsOnLatencyBudget(t *testing.T) {
	cfg := preflightGatewayConfig(13_000)
	cfg.Preflight.LatencyBudget = 30 * time.Millisecond

	// The harness routes both the preflight summary call and the main request
	// through the same upstream. Scripting them through the mock's scenario
	// queue makes the result depend on which request reaches the queue first:
	// when the 30ms budget expires before the summary request is dispatched,
	// the slow scenario is left for the main request and the client sees
	// "unused summary" instead of the main completion. Dispatch on the
	// host-owned preflight marker instead: the slow path is always the summary
	// call, and the main call always answers immediately.
	mainUpstream := upstreammock.New(upstreammock.Options{
		Model: "placeholder-chat",
		DefaultScenario: upstreammock.Scenario{
			Mode:         upstreammock.ModeSuccess,
			Content:      "final answer after a slow summary",
			InputTokens:  1000,
			OutputTokens: 10,
		},
	})
	mainHandler := mainUpstream.Handler()
	upstreamHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if !strings.Contains(string(raw), engine.PreflightMarker) {
			mainHandler.ServeHTTP(w, r)
			return
		}
		// The preflight round context is bounded by the latency budget; hold the
		// summary call until that deadline cancels it. The fallback timeout only
		// keeps a leaked handler from outliving the test.
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})

	var logs bytes.Buffer
	logger := observability.NewLogger(observability.Options{Writer: &logs, MinLevel: observability.LevelDebug})
	h := newHarness(t, harnessOptions{
		contextConfig:   cfg,
		logger:          logger,
		upstreamHandler: upstreamHandler,
		mutateConfig: func(c *config.Config) {
			// Disable the net-gain floor: this test isolates the latency budget.
			c.ContextCompression.MinNetGainMinor = 0
		},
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
