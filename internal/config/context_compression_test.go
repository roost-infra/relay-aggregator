package config

import (
	"os"
	"strings"
	"testing"
)

func exampleConfigBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../configs/aggregator.example.yaml")
	if err != nil {
		t.Fatalf("read example config: %v", err)
	}
	return data
}

func withoutCompressionSection(t *testing.T) []byte {
	t.Helper()
	data := string(exampleConfigBytes(t))
	idx := strings.LastIndex(data, "\ncontext_compression:")
	if idx < 0 {
		t.Fatal("example config has no context_compression section")
	}
	return []byte(data[:idx])
}

func TestContextCompressionAbsentSectionIsDisabled(t *testing.T) {
	cfg, err := Parse(withoutCompressionSection(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := DefaultContextCompressionConfig()
	if cfg.ContextCompression.Enabled {
		t.Fatal("compression enabled by default")
	}
	if cfg.ContextCompression.Shadow != want.Shadow ||
		cfg.ContextCompression.MinInputTokens != want.MinInputTokens ||
		cfg.ContextCompression.ContextWindow != want.ContextWindow ||
		cfg.ContextCompression.BillingMode != want.BillingMode ||
		cfg.ContextCompression.SessionHeader != want.SessionHeader ||
		cfg.ContextCompression.StoreTTL != want.StoreTTL ||
		cfg.ContextCompression.MaxRounds != want.MaxRounds {
		t.Fatalf("defaults not applied: %+v", cfg.ContextCompression)
	}
}

func TestContextCompressionDefaultsWhenEnabled(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	cc := cfg.ContextCompression
	if !cc.Enabled || !cc.Shadow {
		t.Fatalf("enabled=%v shadow=%v, want true/true", cc.Enabled, cc.Shadow)
	}
	if cc.MinInputTokens != 0 || cc.ContextWindow != 200000 {
		t.Fatalf("thresholds = %d/%d", cc.MinInputTokens, cc.ContextWindow)
	}
	// The billion-context trigger ladder defaults.
	if cc.MaxContextLimitPct != 0.75 || cc.EmergencyThresholdPct != 0.95 || cc.MinContextLimitPct != 0.45 {
		t.Fatalf("bands = %v/%v/%v", cc.MaxContextLimitPct, cc.EmergencyThresholdPct, cc.MinContextLimitPct)
	}
	if cc.GrowthFloorTokens != 50000 || cc.GrowthCapTokens != 50000 || cc.GrowthRatio != 0.05 {
		t.Fatalf("growth step = %d/%d/%v", cc.GrowthFloorTokens, cc.GrowthCapTokens, cc.GrowthRatio)
	}
	if cc.MinGrowthFloorTokens != 20000 || cc.GrowthEffectiveFloor != 0.45 {
		t.Fatalf("effective floor = %d/%v", cc.MinGrowthFloorTokens, cc.GrowthEffectiveFloor)
	}
	if cc.MinPressureBenefitTokens != 0 || cc.MinCompressRangeChars != 5000 {
		t.Fatalf("benefit/chars = %d/%d", cc.MinPressureBenefitTokens, cc.MinCompressRangeChars)
	}
	if cc.BillingMode != ContextCompressionBillingOriginal {
		t.Fatalf("billing mode = %q", cc.BillingMode)
	}
	if cc.SavingsShareBPS != 2500 {
		t.Fatalf("savings share = %d, want the 2500 default", cc.SavingsShareBPS)
	}
	if cc.SessionHeader != "X-Roost-Session" || cc.StoreTTL == 0 || cc.MaxRounds != 2 {
		t.Fatalf("defaults = %+v", cc)
	}
}

func TestContextCompressionSavingsShareDefaultsAndOverrides(t *testing.T) {
	// The canonical key is context_compression.savings_share_bps. It defaults
	// to 2500 (billing V2 contract settings compression.user_share_bps) when the
	// section (or the key) is omitted.
	cfg, err := Parse(exampleConfigBytes(t))
	if err != nil {
		t.Fatalf("Parse example: %v", err)
	}
	if got := cfg.ContextCompression.SavingsShareBPS; got != 2500 {
		t.Fatalf("example savings share = %d, want 2500", got)
	}

	cfg, err = Parse(withoutCompressionSection(t))
	if err != nil {
		t.Fatalf("Parse without section: %v", err)
	}
	if got := cfg.ContextCompression.SavingsShareBPS; got != DefaultCompressionSavingsShareBPS {
		t.Fatalf("absent-section savings share = %d, want %d", got, DefaultCompressionSavingsShareBPS)
	}

	for _, tc := range []struct {
		name string
		body string
		want int64
	}{
		{name: "override", body: "  savings_share_bps: 5000\n", want: 5000},
		{name: "explicit zero", body: "  savings_share_bps: 0\n", want: 0},
		{name: "full pass-through", body: "  savings_share_bps: 10000\n", want: 10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
` + tc.body
			cfg, err := Parse([]byte(body))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := cfg.ContextCompression.SavingsShareBPS; got != tc.want {
				t.Fatalf("savings share = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFillFloorPctRemainsABackwardsCompatibleAlias(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  fill_floor_pct: 0.3
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := cfg.ContextCompression.MinContextLimitPct; got != 0.3 {
		t.Fatalf("min_context_limit_pct = %v, want the fill_floor_pct alias 0.3", got)
	}

	// The new key wins when both are present.
	body = string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  fill_floor_pct: 0.3
  min_context_limit_pct: 0.5
`
	cfg, err = Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := cfg.ContextCompression.MinContextLimitPct; got != 0.5 {
		t.Fatalf("min_context_limit_pct = %v, want the explicit 0.5", got)
	}
}

func TestContextCompressionValidation(t *testing.T) {
	base := func() *Config {
		cfg, err := Parse(withoutCompressionSection(t))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		defaults := DefaultContextCompressionConfig()
		defaults.Enabled = true
		defaults.Shadow = false
		cfg.ContextCompression = defaults
		return cfg
	}

	cases := []struct {
		name   string
		mutate func(*ContextCompressionConfig)
		want   string
	}{
		{"billing mode", func(c *ContextCompressionConfig) { c.BillingMode = "both" }, "billing_mode"},
		{"canary", func(c *ContextCompressionConfig) { c.CanaryPct = 101 }, "canary_pct"},
		{"secret ref", func(c *ContextCompressionConfig) { c.PostgresSecretRef = "postgres://x" }, "postgres_secret_ref"},
		{"rounds", func(c *ContextCompressionConfig) { c.MaxRounds = 0 }, "max_rounds"},
		{"session header", func(c *ContextCompressionConfig) { c.SessionHeader = " " }, "session_header"},
		{"duplicate model", func(c *ContextCompressionConfig) { c.Models = []string{"m", "m"} }, "duplicate model"},
		{"decision attempts", func(c *ContextCompressionConfig) { c.NudgeDecision.MaxAttempts = 11 }, "nudge_decision.max_attempts"},
		{"decision tokens", func(c *ContextCompressionConfig) { c.NudgeDecision.MaxTokens = 5000 }, "nudge_decision.max_tokens"},
		{"decision fallback", func(c *ContextCompressionConfig) { c.NudgeDecision.Fallback = "ladder" }, "nudge_decision.fallback"},
		{"negative min input", func(c *ContextCompressionConfig) { c.MinInputTokens = -1 }, "min_input_tokens"},
		{"min band above max", func(c *ContextCompressionConfig) {
			c.MinContextLimitPct = 0.9
			c.MaxContextLimitPct = 0.8
		}, "min_context_limit_pct"},
		{"max band above emergency", func(c *ContextCompressionConfig) { c.MaxContextLimitPct = 0.99 }, "max_context_limit_pct"},
		{"negative pressure benefit", func(c *ContextCompressionConfig) { c.MinPressureBenefitTokens = -1 }, "min_pressure_benefit_tokens"},
		{"negative min range chars", func(c *ContextCompressionConfig) { c.MinCompressRangeChars = -1 }, "min_compress_range_chars"},
		{"growth ratio above one", func(c *ContextCompressionConfig) { c.GrowthRatio = 2 }, "growth_ratio"},
		{"negative growth cap", func(c *ContextCompressionConfig) { c.GrowthCapTokens = -1 }, "growth_cap_tokens"},
		{"negative savings share", func(c *ContextCompressionConfig) { c.SavingsShareBPS = -1 }, "savings_share_bps"},
		{"savings share above full", func(c *ContextCompressionConfig) { c.SavingsShareBPS = 10001 }, "savings_share_bps"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg.ContextCompression)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestNudgeDecisionDefaultsAndPartialSection(t *testing.T) {
	// An absent section keeps the documented enabled defaults.
	cfg, err := Parse(exampleConfigBytes(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	nd := cfg.ContextCompression.NudgeDecision
	if !nd.Enabled || nd.MaxAttempts != 1 || nd.MaxTokens != 64 || nd.Fallback != "none" {
		t.Fatalf("nudge decision defaults = %+v", nd)
	}
	if nd.Timeout <= 0 {
		t.Fatalf("nudge decision timeout = %s", nd.Timeout)
	}

	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  nudge_decision:
    max_tokens: 32
`
	cfg, err = Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse partial: %v", err)
	}
	nd = cfg.ContextCompression.NudgeDecision
	if !nd.Enabled || nd.MaxTokens != 32 || nd.MaxAttempts != 1 || nd.Fallback != "none" {
		t.Fatalf("partial nudge decision = %+v", nd)
	}
}
