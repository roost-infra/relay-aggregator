package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// TestSettleV2PayloadShape pins the billing V2 contract §3 settle payload: the
// v2 identity/price fields, the contract token usage object, the compression
// basis, tool charges and the transitional amount_minor are all present, while
// the legacy statistics object moves to the additive usage_stats field.
func TestSettleV2PayloadShape(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode settle body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled","amount_minor":165283,"amount_credits":166,"policy_version":"2026-11-25.1","settings_version":"2026-11-25.1"}`)
	})
	client := mustPlatformClient(t, cfg)
	started := time.Date(2026, 11, 25, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))

	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-v2",
		SettlementID:   "stl_1",
		IdempotencyKey: "settle:req-v2",
		ReservationID:  "res-1",
		AmountMinor:    165_283,
		Currency:       "CREDIT",
		UsageStatus:    "known",
		ToolCharges: []ToolCharge{{
			Tool: "search", Unit: "call", Quantity: 1, AmountMinor: 7, Status: "succeeded",
		}},
		Usage: &UsageStats{Model: "claude-sonnet-5.5", Requests: 1, InputTokens: 150_000, OutputTokens: 2_000},
		V2: &usage.SettleV2{
			Model:        "claude-sonnet-5.5",
			UpstreamID:   "fyt",
			StartedAt:    started,
			PriceVersion: "2026-11-25.1",
			Usage:        usage.SettleUsage{Input: 150_000, Output: 2_000},
			Basis: &usage.CompressionBasis{
				Mode:              "original",
				BeforeInputTokens: 150_000,
				AfterInputTokens:  90_000,
				SummaryCostMinor:  20,
				CacheLossMinor:    0,
			},
		},
	})
	requireNoError(t, err, "Settle v2")

	if body["amount_minor"] != float64(165_283) {
		t.Fatalf("amount_minor = %v, want the transitional comparison amount", body["amount_minor"])
	}
	if body["model"] != "claude-sonnet-5.5" || body["upstream_id"] != "fyt" {
		t.Fatalf("model/upstream = %v/%v", body["model"], body["upstream_id"])
	}
	if body["price_version"] != "2026-11-25.1" {
		t.Fatalf("price_version = %v", body["price_version"])
	}
	if body["started_at"] != "2026-11-25T02:00:00Z" {
		t.Fatalf("started_at = %v, want the RFC3339 UTC instant", body["started_at"])
	}
	usageWire, ok := body["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage = %T, want the contract token object", body["usage"])
	}
	for key, want := range map[string]float64{"input": 150_000, "output": 2_000, "cache_read": 0, "cache_write": 0} {
		if usageWire[key] != want {
			t.Fatalf("usage.%s = %v, want %v (body %+v)", key, usageWire[key], want, body)
		}
	}
	basis, ok := body["basis"].(map[string]any)
	if !ok {
		t.Fatalf("basis = %T, want an object", body["basis"])
	}
	for key, want := range map[string]any{
		"mode": "original", "before_input_tokens": float64(150_000), "after_input_tokens": float64(90_000),
		"summary_cost_minor": float64(20), "cache_loss_minor": float64(0),
	} {
		if basis[key] != want {
			t.Fatalf("basis.%s = %v, want %v", key, basis[key], want)
		}
	}
	stats, ok := body["usage_stats"].(map[string]any)
	if !ok {
		t.Fatalf("usage_stats = %T, want the legacy statistics object", body["usage_stats"])
	}
	if stats["model"] != "claude-sonnet-5.5" || stats["input_tokens"] != float64(150_000) {
		t.Fatalf("usage_stats = %+v", stats)
	}
	charges, ok := body["tool_charges"].([]any)
	if !ok || len(charges) != 1 {
		t.Fatalf("tool_charges = %v", body["tool_charges"])
	}
}

// TestLegacySettleKeepsUsageStatsInUsage proves the pre-v2 wire shape is
// unchanged when no SettleV2 payload is attached.
func TestLegacySettleKeepsUsageStatsInUsage(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode settle body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled"}`)
	})
	client := mustPlatformClient(t, cfg)
	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-legacy",
		IdempotencyKey: "settle:req-legacy",
		ReservationID:  "res-legacy",
		AmountMinor:    2_400,
		Currency:       "CREDIT",
		Usage:          &UsageStats{Model: "placeholder-chat", Requests: 1, InputTokens: 1000, OutputTokens: 500},
	})
	requireNoError(t, err, "legacy Settle")
	stats, ok := body["usage"].(map[string]any)
	if !ok || stats["model"] != "placeholder-chat" {
		t.Fatalf("legacy usage = %+v, want the statistics object", body["usage"])
	}
	if _, ok := body["usage_stats"]; ok {
		t.Fatalf("legacy payload must not carry usage_stats: %+v", body)
	}
	if _, ok := body["basis"]; ok {
		t.Fatalf("legacy payload must not carry basis: %+v", body)
	}
}

// TestSettleMismatch409IsTerminal pins the §3/§8 409 handling: both mismatch
// codes are recognised, get their own metric label and are mapped to their own
// reconciliation kind so the outbox never re-forwards them.
func TestSettleMismatch409IsTerminal(t *testing.T) {
	for _, code := range []string{CodeAmountMismatch, CodePriceVersionMismatch} {
		code := code
		t.Run(code, func(t *testing.T) {
			_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, http.StatusConflict, `{"error":{"code":"`+code+`","message":"mismatch"}}`)
			})
			metrics := &fakeMetrics{}
			client, err := NewPlatformClient(cfg, WithPlatformMetrics(metrics))
			if err != nil {
				t.Fatalf("NewPlatformClient: %v", err)
			}
			_, err = client.Settle(context.Background(), SettleRequest{
				RequestID:      "req-mismatch",
				IdempotencyKey: "settle:req-mismatch",
				ReservationID:  "res-mismatch",
				AmountMinor:    165_283,
				Currency:       "CREDIT",
			})
			if err == nil {
				t.Fatal("Settle = nil error, want the terminal 409")
			}
			perr, ok := asPlatformError(err)
			if !ok || perr.Kind != PlatformKindConflict || perr.Code != code {
				t.Fatalf("error = %+v, want conflict/%s", err, code)
			}
			terminal, kind := terminalOutboxFailure(err)
			if !terminal {
				t.Fatalf("terminalOutboxFailure(%s) = retryable, want terminal", code)
			}
			wantKind := usage.ReconcileAmountMismatch
			if code == CodePriceVersionMismatch {
				wantKind = usage.ReconcilePriceVersionMismatch
			}
			if kind != wantKind {
				t.Fatalf("reconciliation kind = %q, want %q", kind, wantKind)
			}
			metrics.mu.Lock()
			defer metrics.mu.Unlock()
			if len(metrics.calls) != 1 || metrics.calls[0].Op != opSettle || metrics.calls[0].Result != code {
				t.Fatalf("metrics calls = %+v, want settle/%s", metrics.calls, code)
			}
		})
	}
}
