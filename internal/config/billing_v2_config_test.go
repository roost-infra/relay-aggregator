package config

import (
	"strings"
	"testing"
	"time"
)

// TestBillingV2PriceBookConfigFields proves the generated configuration shape
// parses: retail fields stay authoritative, the optional CNY cost columns are
// pointers (absent means "cost = retail"), and pricing_mode retail demands the
// multiplier to be absent.
func TestBillingV2PriceBookConfigFields(t *testing.T) {
	// The minimal document has a multiplier model; switch it to retail and add
	// the cost columns to its upstream.
	document := strings.Replace(minimalValidYAML, `    pricing_mode: multiplier
    downstream_multiplier_bps: 12000`, `    pricing_mode: retail`, 1)
	document = strings.Replace(document, `        input_minor_per_million: 1000000
`, `        input_minor_per_million: 1000000
        cost_input_minor_per_million: 500000
        cost_cache_read_minor_per_million: 0
`, 1)
	document = strings.Replace(document, `billing:
  minor_unit_scale: 1000`, `billing:
  price_version: "2026-11-25.1"
  minor_unit_scale: 1000`, 1)

	cfg, err := Parse([]byte(document))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Billing.PriceVersion != "2026-11-25.1" {
		t.Fatalf("billing.price_version = %q", cfg.Billing.PriceVersion)
	}
	up := cfg.Upstreams[0].Models[0]
	if up.CostInputMinorPerMillion == nil || *up.CostInputMinorPerMillion != 500_000 {
		t.Fatalf("cost_input = %v", up.CostInputMinorPerMillion)
	}
	if up.CostCacheReadMinorPerMillion == nil || *up.CostCacheReadMinorPerMillion != 0 {
		t.Fatalf("explicit zero cost_read must stay 0, got %v", up.CostCacheReadMinorPerMillion)
	}
	if up.CostOutputMinorPerMillion != nil {
		t.Fatalf("missing cost_output must stay nil (defaults to retail), got %v", up.CostOutputMinorPerMillion)
	}
	if cfg.Models[0].PricingMode != PricingModeRetail {
		t.Fatalf("pricing_mode = %q", cfg.Models[0].PricingMode)
	}
}

// TestBillingV2DefaultKnobs pins the new defaults: the launch share (25%), the
// net-gain floor (1 credit) and the preflight latency budget (3s).
func TestBillingV2DefaultKnobs(t *testing.T) {
	cfg, err := Parse(exampleConfigBytes(t))
	if err != nil {
		t.Fatalf("Parse example: %v", err)
	}
	cc := cfg.ContextCompression
	if cc.SavingsShareBPS != 2500 {
		t.Fatalf("savings_share_bps = %d, want 2500", cc.SavingsShareBPS)
	}
	if cc.MinNetGainMinor != 1000 {
		t.Fatalf("min_net_gain_minor = %d, want 1000", cc.MinNetGainMinor)
	}
	if cc.Preflight.LatencyBudget != 3*time.Second {
		t.Fatalf("preflight.latency_budget = %s, want 3s", cc.Preflight.LatencyBudget)
	}
}

// TestBillingV2ConfigValidation pins the new validation rules.
func TestBillingV2ConfigValidation(t *testing.T) {
	base := strings.Replace(minimalValidYAML, `    pricing_mode: multiplier
    downstream_multiplier_bps: 12000`, `    pricing_mode: retail`, 1)
	if _, err := Parse([]byte(base)); err != nil {
		t.Fatalf("retail mode without multiplier rejected: %v", err)
	}
	withMultiplier := strings.Replace(base, `pricing_mode: retail`, `pricing_mode: retail
    downstream_multiplier_bps: 12000`, 1)
	if _, err := Parse([]byte(withMultiplier)); err == nil {
		t.Fatal("retail mode with downstream_multiplier_bps accepted")
	}
	negativeCost := strings.Replace(base, `        input_minor_per_million: 1000000
`, `        input_minor_per_million: 1000000
        cost_input_minor_per_million: -1
`, 1)
	if _, err := Parse([]byte(negativeCost)); err == nil {
		t.Fatal("negative cost accepted")
	}
}
