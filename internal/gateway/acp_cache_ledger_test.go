package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// TestACPCacheLedgerCreditsFoldAcrossSamples proves a fold's re-pay is
// attributed to the samples that actually pay it (the fold round and the next
// warm-up round), not dumped into the TTL/unknown bucket. This is the upstream
// cache-report contract (missed = newContent + compRepay + ttlRepay).
func TestACPCacheLedgerCreditsFoldAcrossSamples(t *testing.T) {
	t.Parallel()
	var buffer bytes.Buffer
	logger := observability.NewLogger(observability.Options{Writer: &buffer, MinLevel: observability.LevelDebug})
	h := &Handler{deps: Deps{Logger: logger}}
	turn := &acpTurn{requestID: "req-ledger", model: "deepseek-chat", state: acp.CreateInitialState()}

	record := func(input, cached int64) {
		h.recordACPCacheSample(turn, loopResult{Success: &attemptSuccess{
			UsagePresent: true,
			Usage:        upstream.TokenUsage{Input: input, CacheRead: cached},
		}})
	}
	record(10000, 9000) // warm session

	// A fold now invalidates the prefix. The fold round itself and the next
	// round both pay the re-read; the event must be credited to both.
	foldAt := time.Now().UnixMilli()
	turn.state.FoldEvents = append(turn.state.FoldEvents, acp.FoldEvent{At: foldAt, TokensCompressed: 4000})
	record(6000, 0)
	record(9000, 0)

	samples := turn.state.CacheSamples
	if len(samples) != 3 || len(turn.state.FoldEvents) != 1 {
		t.Fatalf("ledger = %d samples / %d folds, want 3 / 1", len(samples), len(turn.state.FoldEvents))
	}
	var rows []struct {
		Msg      string  `json:"msg"`
		New      int64   `json:"acp_new_content"`
		Repay    int64   `json:"acp_compress_repay"`
		TTL      int64   `json:"acp_ttl_repay"`
		Credited int64   `json:"acp_folds_credited"`
		Hit      float64 `json:"acp_cache_hit_percent"`
	}
	for _, line := range strings.Split(strings.TrimSpace(buffer.String()), "\n") {
		var row struct {
			Msg      string  `json:"msg"`
			New      int64   `json:"acp_new_content"`
			Repay    int64   `json:"acp_compress_repay"`
			TTL      int64   `json:"acp_ttl_repay"`
			Credited int64   `json:"acp_folds_credited"`
			Hit      float64 `json:"acp_cache_hit_percent"`
		}
		if json.Unmarshal([]byte(line), &row) != nil || row.Msg != "acp usage" {
			continue
		}
		rows = append(rows, row)
	}
	if len(rows) != 3 {
		t.Fatalf("usage rows = %d, want 3", len(rows))
	}
	if rows[1].Repay <= 0 || rows[1].Credited == 0 {
		t.Fatalf("fold round did not credit the fold: %+v", rows[1])
	}
	if rows[2].Repay <= 0 || rows[2].Credited == 0 {
		t.Fatalf("the round after the fold paid the re-read but was not credited: %+v", rows[2])
	}
	if rows[2].TTL != 0 {
		t.Fatalf("re-pay leaked into the TTL bucket: %+v", rows[2])
	}
}
