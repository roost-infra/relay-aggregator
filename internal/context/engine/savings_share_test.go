package engine

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

func int64Pointer(value int64) *int64 { return &value }

func TestDefaultSavingsShareBPS(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	if got := cfg.savingsShareBPS(); got != 3000 {
		t.Fatalf("default savings share = %d, want 3000", got)
	}

	// A programmatic config that never touched the field resolves the same
	// default instead of silently charging zero.
	if got := (ContextCompressionConfig{}).savingsShareBPS(); got != DefaultSavingsShareBPS {
		t.Fatalf("zero-value savings share = %d, want %d", got, DefaultSavingsShareBPS)
	}

	// normalize must preserve an explicit zero (a valid policy) and fill nil.
	explicitZero := ContextCompressionConfig{SavingsShareBPS: int64Pointer(0)}.normalize()
	if got := explicitZero.savingsShareBPS(); got != 0 {
		t.Fatalf("explicit zero savings share = %d, want 0", got)
	}
	unset := (ContextCompressionConfig{}).normalize()
	if unset.SavingsShareBPS == nil || *unset.SavingsShareBPS != DefaultSavingsShareBPS {
		t.Fatalf("normalized savings share = %v, want %d", unset.SavingsShareBPS, DefaultSavingsShareBPS)
	}
}

func TestValidateSavingsShareBPS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		value   *int64
		wantErr bool
	}{
		{name: "unset", value: nil},
		{name: "zero", value: int64Pointer(0)},
		{name: "mid", value: int64Pointer(5000)},
		{name: "full", value: int64Pointer(10000)},
		{name: "negative", value: int64Pointer(-1), wantErr: true},
		{name: "above full", value: int64Pointer(10001), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SavingsShareBPS = tc.value
			err := cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("Validate accepted %v, want an error", tc.value)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Validate rejected %v: %v", tc.value, err)
			}
		})
	}
}

// TestSettleCompressionChargeFollowsConfiguredShare pins the documented charge
// examples: billable 1000 input tokens, compressed upstream 400 (600 saved).
// The original estimate carries the 2% buffer, so the default share charges
// 1020 - 30%*600 = 840. A full share is a pure pass-through at the upstream
// meter; 100% and 0% bound the policy.
func TestSettleCompressionChargeFollowsConfiguredShare(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		bps           int64
		wantCharge    int64
		wantUserShare int64
	}{
		{name: "default 30%", bps: 3000, wantCharge: 840, wantUserShare: 180},
		{name: "50%", bps: 5000, wantCharge: 720, wantUserShare: 300},
		{name: "100% floor at upstream", bps: 10000, wantCharge: 400, wantUserShare: 600},
		{name: "0% keeps entire saving", bps: 0, wantCharge: 1020, wantUserShare: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.SavingsShareBPS = int64Pointer(tc.bps)
			eng, _ := testEngine(t, cfg)
			prepared := appliedPrepared(1000, tokenize.SourceTikToken, tokenize.ConfidenceHigh, 1)

			info, err := eng.Settle(context.Background(), prepared, Usage{Input: 400, Output: 50})
			if err != nil {
				t.Fatalf("Settle: %v", err)
			}
			if info.ChargeUsage.Input != tc.wantCharge {
				t.Fatalf("charge input = %d, want %d", info.ChargeUsage.Input, tc.wantCharge)
			}
			if info.UserShareTokens != tc.wantUserShare {
				t.Fatalf("user share tokens = %d, want %d", info.UserShareTokens, tc.wantUserShare)
			}
			if info.SavingsTokens != 600 {
				t.Fatalf("saved tokens = %d, want 600", info.SavingsTokens)
			}
			if info.ChargeUsage.Input < info.UpstreamUsage.Input {
				t.Fatalf("charge %d is below the upstream meter %d", info.ChargeUsage.Input, info.UpstreamUsage.Input)
			}
		})
	}
}

// TestSettleNilSavingsShareUsesDefault verifies New() applies the documented
// default even when a programmatic caller leaves the pointer unset.
func TestSettleNilSavingsShareUsesDefault(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.SavingsShareBPS = nil
	eng, _ := testEngine(t, cfg)
	prepared := appliedPrepared(1000, tokenize.SourceTikToken, tokenize.ConfidenceHigh, 1)

	info, err := eng.Settle(context.Background(), prepared, Usage{Input: 400, Output: 50})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.ChargeUsage.Input != 840 {
		t.Fatalf("charge input = %d, want the 30%% default 840", info.ChargeUsage.Input)
	}
}
