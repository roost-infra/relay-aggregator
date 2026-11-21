package billing

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

func exampleUsageStats() *UsageStats {
	cost := int64(1616)
	return &UsageStats{
		Model:             "deepseek-v4-pro",
		Requests:          1,
		InputTokens:       33404,
		OutputTokens:      256,
		CacheReadTokens:   8192,
		CacheWriteTokens:  0,
		UpstreamCostMinor: &cost,
	}
}

func TestUsageStatsJSONShape(t *testing.T) {
	stats := &UsageStats{
		Model:           "deepseek-v4-pro",
		Requests:        1,
		InputTokens:     33404,
		OutputTokens:    256,
		CacheReadTokens: 8192,
	}
	encoded, err := json.Marshal(stats)
	if err != nil {
		t.Fatalf("marshal usage stats: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal usage stats: %v", err)
	}
	for key, want := range map[string]any{
		"model":              "deepseek-v4-pro",
		"requests":           float64(1),
		"input_tokens":       float64(33404),
		"output_tokens":      float64(256),
		"cache_read_tokens":  float64(8192),
		"cache_write_tokens": float64(0),
	} {
		if got := decoded[key]; got != want {
			t.Errorf("usage.%s = %v, want %v", key, got, want)
		}
	}
	if _, ok := decoded["upstream_cost_minor"]; ok {
		t.Fatalf("unknown upstream cost must be omitted: %s", encoded)
	}

	zero := int64(0)
	stats.UpstreamCostMinor = &zero
	encoded, err = json.Marshal(stats)
	if err != nil {
		t.Fatalf("marshal usage stats with zero cost: %v", err)
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal usage stats with zero cost: %v", err)
	}
	if got, ok := decoded["upstream_cost_minor"]; !ok || got != float64(0) {
		t.Fatalf("known zero upstream cost = %v (present=%v), want 0", got, ok)
	}
}

func TestSettlePersistsUsageStatsOnOutbox(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UsageStats = exampleUsageStats()
	if _, err := svc.Settle(context.Background(), plan); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	outbox := mustOutbox(t, store, "settle:req-1")
	if !reflect.DeepEqual(outbox.Usage, exampleUsageStats()) {
		t.Fatalf("outbox usage = %+v, want %+v", outbox.Usage, exampleUsageStats())
	}
	// Usage stats never change the settlement amount.
	if outbox.AmountMinor == nil || *outbox.AmountMinor != 2400 {
		t.Fatalf("outbox amount = %v, want 2400", outbox.AmountMinor)
	}

	var sent SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		sent = req
		return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
	}
	if _, err := svc.ProcessOutbox(context.Background(), 10); err != nil {
		t.Fatalf("ProcessOutbox: %v", err)
	}
	if !reflect.DeepEqual(sent.Usage, exampleUsageStats()) {
		t.Fatalf("platform usage = %+v, want %+v", sent.Usage, exampleUsageStats())
	}
}

func TestSettleTrimsUsageModel(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UsageStats = &UsageStats{
		Model:       "  deepseek-v4-pro  ",
		Requests:    1,
		InputTokens: 10,
	}
	if _, err := svc.Settle(context.Background(), plan); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.Usage == nil || outbox.Usage.Model != "deepseek-v4-pro" {
		t.Fatalf("outbox usage model = %+v, want trimmed deepseek-v4-pro", outbox.Usage)
	}
}

func TestSettleOmitsAbsentOrZeroUsageStats(t *testing.T) {
	tests := []struct {
		name  string
		stats *UsageStats
	}{
		{name: "absent", stats: nil},
		{name: "zero value", stats: &UsageStats{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClock, store := testClockAndStore()
			platform := newFakePlatform()
			svc := newTestService(t, store, platform, fakeClock)
			seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
				r.ReservationID = "res-req-1"
			})

			plan := exampleSettlePlan("req-1")
			plan.UsageStats = tc.stats
			if _, err := svc.Settle(context.Background(), plan); err != nil {
				t.Fatalf("Settle: %v", err)
			}
			if outbox := mustOutbox(t, store, "settle:req-1"); outbox.Usage != nil {
				t.Fatalf("outbox usage = %+v, want nil (omitted)", outbox.Usage)
			}

			var sent SettleRequest
			platform.settleFn = func(req SettleRequest) (OperationResult, error) {
				sent = req
				return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
			}
			if _, err := svc.ProcessOutbox(context.Background(), 10); err != nil {
				t.Fatalf("ProcessOutbox: %v", err)
			}
			if sent.Usage != nil {
				t.Fatalf("platform usage = %+v, want nil (omitted)", sent.Usage)
			}
		})
	}
}

func TestSettleRejectsInvalidUsageStats(t *testing.T) {
	longModel := strings.Repeat("m", usage.MaxUsageModelLength+1)
	negative := int64(-1)
	tests := []struct {
		name  string
		stats *UsageStats
	}{
		{
			name:  "missing model",
			stats: &UsageStats{Requests: 1, InputTokens: 10},
		},
		{
			name:  "model too long",
			stats: &UsageStats{Model: longModel, Requests: 1, InputTokens: 10},
		},
		{
			name:  "zero requests",
			stats: &UsageStats{Model: "deepseek-v4-pro", InputTokens: 10},
		},
		{
			name:  "negative input tokens",
			stats: &UsageStats{Model: "deepseek-v4-pro", Requests: 1, InputTokens: -1},
		},
		{
			name:  "negative output tokens",
			stats: &UsageStats{Model: "deepseek-v4-pro", Requests: 1, OutputTokens: -1},
		},
		{
			name:  "negative cache read tokens",
			stats: &UsageStats{Model: "deepseek-v4-pro", Requests: 1, CacheReadTokens: -1},
		},
		{
			name:  "negative cache write tokens",
			stats: &UsageStats{Model: "deepseek-v4-pro", Requests: 1, CacheWriteTokens: -1},
		},
		{
			name:  "negative upstream cost",
			stats: &UsageStats{Model: "deepseek-v4-pro", Requests: 1, UpstreamCostMinor: &negative},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClock, store := testClockAndStore()
			platform := newFakePlatform()
			svc := newTestService(t, store, platform, fakeClock)
			seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
				r.ReservationID = "res-req-1"
			})

			plan := exampleSettlePlan("req-1")
			plan.UsageStats = tc.stats
			_, err := svc.Settle(context.Background(), plan)
			if !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("Settle error = %v, want ErrInvalidPlan", err)
			}
			if len(store.Settlements()) != 0 {
				t.Fatal("an invalid usage object was settled")
			}
			if _, ok := store.OutboxItem("settle:req-1"); ok {
				t.Fatal("an invalid usage object wrote an outbox row")
			}
			if got := mustRequest(t, store, "req-1").State; got != usage.RequestAttemptInProgress {
				t.Fatalf("request state changed to %s", got)
			}
		})
	}
}

func TestSettleAcceptsModelAtLengthLimit(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UsageStats = &UsageStats{
		Model:    strings.Repeat("m", usage.MaxUsageModelLength),
		Requests: 1,
	}
	if _, err := svc.Settle(context.Background(), plan); err != nil {
		t.Fatalf("Settle with a model at the limit: %v", err)
	}
	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.Usage == nil || len(outbox.Usage.Model) != usage.MaxUsageModelLength {
		t.Fatalf("outbox usage = %+v", outbox.Usage)
	}
}

func TestOutboxRetryReplaysUsageStats(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	calls := 0
	var sent SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		calls++
		if calls == 1 {
			return OperationResult{}, &PlatformError{Kind: PlatformKindUnavailable, HTTPStatus: 503, Retryable: true}
		}
		sent = req
		return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
	}
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UsageStats = exampleUsageStats()
	if _, err := svc.Settle(context.Background(), plan); err != nil {
		t.Fatalf("Settle: %v", err)
	}

	if _, err := svc.ProcessOutbox(context.Background(), 10); err != nil {
		t.Fatalf("first ProcessOutbox: %v", err)
	}
	item := mustOutbox(t, store, "settle:req-1")
	if item.State != usage.OutboxStatePending {
		t.Fatalf("outbox state = %s, want pending", item.State)
	}
	if !reflect.DeepEqual(item.Usage, exampleUsageStats()) {
		t.Fatalf("pending outbox usage = %+v, want %+v", item.Usage, exampleUsageStats())
	}

	// The retry backoff schedules the row in the future; move the fake clock
	// past it so the second drain sees the same pending row.
	fakeClock.Advance(200 * time.Millisecond)
	if _, err := svc.ProcessOutbox(context.Background(), 10); err != nil {
		t.Fatalf("second ProcessOutbox: %v", err)
	}
	if !reflect.DeepEqual(sent.Usage, exampleUsageStats()) {
		t.Fatalf("retried platform usage = %+v, want %+v", sent.Usage, exampleUsageStats())
	}
	if got := mustOutbox(t, store, "settle:req-1").State; got != usage.OutboxStateAcked {
		t.Fatalf("outbox state = %s, want acked", got)
	}
}

func TestSettleKeepsCompressionAndToolChargesWithUsageStats(t *testing.T) {
	fakeClock, store := testClockAndStore()
	platform := newFakePlatform()
	svc := newTestService(t, store, platform, fakeClock)
	seedRequest(t, store, "req-1", usage.RequestAttemptInProgress, func(r *usage.Request) {
		r.ReservationID = "res-req-1"
	})

	plan := exampleSettlePlan("req-1")
	plan.UsageStats = exampleUsageStats()
	plan.ToolCharges = testToolCharges()
	plan.Compression = &CompressionAccounting{
		Applied:               true,
		OriginalInputTokens:   1000,
		CompressedInputTokens: 400,
		SavedTokens:           600,
		UserShareTokens:       180,
	}
	if _, err := svc.Settle(context.Background(), plan); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	outbox := mustOutbox(t, store, "settle:req-1")
	if outbox.Compression == nil || !outbox.Compression.Applied {
		t.Fatalf("compression = %+v, want applied", outbox.Compression)
	}
	if len(outbox.ToolCharges) != 2 {
		t.Fatalf("tool charges = %d, want 2", len(outbox.ToolCharges))
	}
	if !reflect.DeepEqual(outbox.Usage, exampleUsageStats()) {
		t.Fatalf("usage = %+v", outbox.Usage)
	}

	var sent SettleRequest
	platform.settleFn = func(req SettleRequest) (OperationResult, error) {
		sent = req
		return OperationResult{Found: true, Operation: "settle", Status: "settled", AmountMinor: req.AmountMinor}, nil
	}
	if _, err := svc.ProcessOutbox(context.Background(), 10); err != nil {
		t.Fatalf("ProcessOutbox: %v", err)
	}
	if sent.Compression == nil || sent.Compression.Applied != true {
		t.Fatalf("sent compression = %+v", sent.Compression)
	}
	if len(sent.ToolCharges) != 2 {
		t.Fatalf("sent tool charges = %d, want 2", len(sent.ToolCharges))
	}
	if !reflect.DeepEqual(sent.Usage, exampleUsageStats()) {
		t.Fatalf("sent usage = %+v", sent.Usage)
	}
}

func TestNormalizeUsageStatsSessionID(t *testing.T) {
	t.Parallel()
	base := func(session string) *UsageStats {
		model := "deepseek-v4-pro"
		return &UsageStats{Model: model, SessionID: session, Requests: 1, InputTokens: 1}
	}
	if got, err := normalizeUsageStats(base("  sess-1  ")); err != nil || got.SessionID != "sess-1" {
		t.Fatalf("session trim: got=%+v err=%v", got, err)
	}
	if _, err := normalizeUsageStats(base(strings.Repeat("s", usage.MaxUsageSessionLength+1))); err == nil {
		t.Fatal("over-long session id was accepted")
	}
}
