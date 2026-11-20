package acp

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultConfigMatchesUpstreamDefaults(t *testing.T) {
	config := DefaultConfig(100000, ConfigOverrides{})

	if config.Tiers != (TierConfig{Enabled: true, Tier2Trigger: 1000, Tier3Trigger: 2000}) {
		t.Fatalf("tiers = %+v", config.Tiers)
	}
	if config.Nudge.MaxContextLimitPct != 0.75 ||
		config.Nudge.MinContextLimitPct != 0.45 ||
		config.Nudge.Frequency != 5 ||
		config.Nudge.IterationThreshold != 15 ||
		config.Nudge.Force != NudgeForceSoft ||
		config.Nudge.GrowthRatio != 0.05 ||
		config.Nudge.GrowthFloor != 50000 ||
		config.Nudge.GrowthCap != 50000 ||
		config.Nudge.MinGrowthFloor != 20000 ||
		config.Nudge.MinGrowthRatio != 0.45 ||
		config.Nudge.EmergencyThresholdPct != 0.95 ||
		config.Nudge.Tier2GrowthMultiplier != 1.5 {
		t.Fatalf("nudge defaults = %+v", config.Nudge)
	}
	if config.Nudge.TierGrowthTokens != nil || config.Nudge.MinPressureBenefitTokens != nil {
		t.Fatalf("optional nudge fields should be unset: %+v", config.Nudge)
	}
	if config.Nudge.RequireUsageSampleForPressure == nil || !*config.Nudge.RequireUsageSampleForPressure {
		t.Fatal("requireUsageSampleForPressure should default true")
	}
	if config.Nudge.MaxEstimateHoldRounds == nil || *config.Nudge.MaxEstimateHoldRounds != 2 {
		t.Fatal("maxEstimateHoldRounds should default 2")
	}
	if config.PromotionThreshold != 5 {
		t.Fatalf("promotionThreshold = %d", config.PromotionThreshold)
	}
	if config.Truncate.Threshold != 0.95 || config.Truncate.TerminalEscapeAfter == nil || *config.Truncate.TerminalEscapeAfter != 3 {
		t.Fatalf("truncate defaults = %+v", config.Truncate)
	}
	if config.Compress != (CompressValidationConfig{MinCompressRange: 5000, MaxSummaryLength: 20000, MinSummaryLength: 50}) {
		t.Fatalf("compress defaults = %+v", config.Compress)
	}
	if len(config.ProtectedTools) != 0 || len(config.ProtectedLatestTools) != 0 {
		t.Fatal("protected tool lists should start empty")
	}
	if config.PreserveRecentMessages != 3 || config.PreserveRecentTokens != 5000 {
		t.Fatalf("preserve defaults = %d/%d", config.PreserveRecentMessages, config.PreserveRecentTokens)
	}
	if config.ModelContextLimit != 100000 {
		t.Fatalf("modelContextLimit = %d", config.ModelContextLimit)
	}
	if config.NeverPreserveRecentTools != nil || config.PreserveRecentTools != nil {
		t.Fatal("recent-tool overrides should be absent")
	}
	if config.Absorb == nil || config.Absorb.Enabled || config.Absorb.ToolName != "absorb" ||
		config.Absorb.MinToolTokens != 4000 || config.Absorb.ContextThresholdPct != 0 ||
		config.Absorb.ExcludeTools == nil || len(config.Absorb.ExcludeTools) != 0 || config.Absorb.MediaOnly != nil {
		t.Fatalf("absorb defaults = %+v", config.Absorb)
	}
	if config.Crush == nil || config.Crush.Enabled || config.Crush.MinReduction != 0.1 || config.Crush.Strategies != nil {
		t.Fatalf("crush defaults = %+v", config.Crush)
	}
	if config.Ccr == nil || config.Ccr.Enabled || config.Ccr.ToolName != "acp_retrieve" ||
		config.Ccr.MinToolTokens != 4000 || config.Ccr.ExcludeTools == nil ||
		len(config.Ccr.ExcludeTools) != 0 || config.Ccr.MaxHeadChars != 96 ||
		config.Ccr.RetrieveInlineTokens != nil {
		t.Fatalf("ccr defaults = %+v", config.Ccr)
	}
	if config.BlockOps != nil || config.Rules != nil || config.MessageFilters != nil {
		t.Fatal("opt-in groups should be absent by default")
	}
	if errors := ValidateConfig(config); len(errors) != 0 {
		t.Fatalf("default config should validate, got %v", errors)
	}
}

func TestDefaultConfigMergesNestedOverrides(t *testing.T) {
	config := DefaultConfig(200000, ConfigOverrides{
		Tiers:                &TierConfigOverrides{Enabled: ptr(false), Tier2Trigger: ptr(7)},
		Nudge:                &NudgeConfigOverrides{GrowthFloor: ptr(1234.0), MaxEstimateHoldRounds: ptr(0)},
		PromotionThreshold:   ptr(9),
		Truncate:             &TruncateConfigOverrides{Threshold: ptr(1.0)},
		Compress:             &CompressValidationConfigOverrides{MinSummaryLength: ptr(5)},
		ProtectedTools:       []string{"durable/*"},
		PreserveRecentTokens: ptr(42),
		ModelContextLimit:    ptr(123456),
		Absorb: &AbsorbConfigOverrides{
			Enabled:             ptr(true),
			ToolName:            ptr("acp_absorb"),
			MinToolTokens:       ptr(0),
			ContextThresholdPct: ptr(1.0),
		},
		Crush: &CrushConfigOverrides{Enabled: ptr(true)},
		Ccr: &CcrConfigOverrides{
			Enabled:       ptr(true),
			MinToolTokens: ptr(100),
		},
	})
	if config.Tiers.Tier2Trigger != 7 || config.Tiers.Tier3Trigger != 2000 || config.Tiers.Enabled {
		t.Fatalf("tiers merge = %+v", config.Tiers)
	}
	if config.Nudge.GrowthFloor != 1234 || config.Nudge.MaxEstimateHoldRounds == nil || *config.Nudge.MaxEstimateHoldRounds != 0 {
		t.Fatalf("nudge merge = %+v", config.Nudge)
	}
	if config.Nudge.MaxContextLimitPct != 0.75 || config.Nudge.RequireUsageSampleForPressure == nil {
		t.Fatal("nudge defaults must survive partial override")
	}
	if config.PromotionThreshold != 9 || config.Truncate.Threshold != 1 ||
		config.Compress.MinSummaryLength != 5 || config.Compress.MinCompressRange != 5000 {
		t.Fatal("scalar or compress merge failed")
	}
	if !reflect.DeepEqual(config.ProtectedTools, []string{"durable/*"}) || config.PreserveRecentMessages != 3 {
		t.Fatal("top-level slice/scalar merge failed")
	}
	if config.ModelContextLimit != 123456 || config.PreserveRecentTokens != 42 {
		t.Fatalf("model/token overrides = %d/%d", config.ModelContextLimit, config.PreserveRecentTokens)
	}
	if config.Absorb.ToolName != "acp_absorb" || !config.Absorb.Enabled ||
		config.Absorb.MinToolTokens != 0 || config.Absorb.ContextThresholdPct != 1 ||
		config.Absorb.ExcludeTools == nil {
		t.Fatalf("absorb merge = %+v", config.Absorb)
	}
	if config.Crush.Enabled != true || config.Crush.MinReduction != 0.1 {
		t.Fatalf("crush merge = %+v", config.Crush)
	}
	if !config.Ccr.Enabled || config.Ccr.MinToolTokens != 100 ||
		config.Ccr.ToolName != "acp_retrieve" || config.Ccr.MaxHeadChars != 96 {
		t.Fatalf("ccr merge = %+v", config.Ccr)
	}
}

func TestDefaultConfigKeepsBaseGroupPointersWhenNotOverridden(t *testing.T) {
	config := DefaultConfig(100000, ConfigOverrides{})
	if config.Absorb == nil || config.Crush == nil || config.Ccr == nil {
		t.Fatal("base groups must be present")
	}
	// Explicit zero/false overrides must win over the defaults.
	overridden := DefaultConfig(100000, ConfigOverrides{
		Absorb: &AbsorbConfigOverrides{Enabled: ptr(false), MinToolTokens: ptr(0), ContextThresholdPct: ptr(0.0)},
		Ccr:    &CcrConfigOverrides{MaxHeadChars: ptr(0), ExcludeTools: []string{}},
	})
	if overridden.Absorb.MinToolTokens != 0 || overridden.Absorb.Enabled {
		t.Fatal("explicit zero/false absorb overrides must apply")
	}
	if overridden.Ccr.MaxHeadChars != 0 || overridden.Ccr.ExcludeTools == nil {
		t.Fatal("explicit zero/empty ccr overrides must apply")
	}
}

func TestDefaultConfigOptionalPointerOverrides(t *testing.T) {
	config := DefaultConfig(100000, ConfigOverrides{
		Nudge: &NudgeConfigOverrides{
			MinPressureBenefitTokens:      ptr(0.0),
			RequireUsageSampleForPressure: ptr(false),
			MaxEstimateHoldRounds:         ptr(-1),
			TierGrowthTokens:              &TierGrowthTokens{T1: ptr(1.0)},
		},
		Truncate: &TruncateConfigOverrides{TerminalEscapeAfter: ptr(0)},
		Absorb:   &AbsorbConfigOverrides{MediaOnly: ptr(false)},
		Ccr:      &CcrConfigOverrides{RetrieveInlineTokens: ptr(0)},
	})
	if config.Nudge.MinPressureBenefitTokens == nil || *config.Nudge.MinPressureBenefitTokens != 0 {
		t.Fatal("minPressureBenefitTokens override failed")
	}
	if config.Nudge.RequireUsageSampleForPressure == nil || *config.Nudge.RequireUsageSampleForPressure {
		t.Fatal("requireUsageSampleForPressure=false override failed")
	}
	if config.Nudge.MaxEstimateHoldRounds == nil || *config.Nudge.MaxEstimateHoldRounds != -1 {
		t.Fatal("maxEstimateHoldRounds override failed")
	}
	if config.Nudge.TierGrowthTokens == nil || config.Nudge.TierGrowthTokens.T1 == nil || *config.Nudge.TierGrowthTokens.T1 != 1 {
		t.Fatal("tierGrowthTokens override failed")
	}
	if config.Truncate.TerminalEscapeAfter == nil || *config.Truncate.TerminalEscapeAfter != 0 {
		t.Fatal("terminalEscapeAfter=0 override failed")
	}
	if config.Absorb.MediaOnly == nil || *config.Absorb.MediaOnly {
		t.Fatal("mediaOnly=false override failed")
	}
	if config.Ccr.RetrieveInlineTokens == nil || *config.Ccr.RetrieveInlineTokens != 0 {
		t.Fatal("retrieveInlineTokens=0 override failed")
	}
}

func TestValidateConfigErrorStrings(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   []string
	}{
		{
			name:   "model context limit",
			mutate: func(c *Config) { c.ModelContextLimit = 0 },
			want:   []string{"modelContextLimit must be a positive number"},
		},
		{
			name: "min above max",
			mutate: func(c *Config) {
				c.Nudge.MinContextLimitPct = 0.9
				c.Nudge.MaxContextLimitPct = 0.8
			},
			want: []string{"nudge.minContextLimitPct must not exceed nudge.maxContextLimitPct"},
		},
		{
			name: "max above emergency",
			mutate: func(c *Config) {
				c.Nudge.MaxContextLimitPct = 0.99
				c.Nudge.EmergencyThresholdPct = 0.95
			},
			want: []string{"nudge.maxContextLimitPct must not exceed nudge.emergencyThresholdPct"},
		},
		{
			name:   "negative pressure benefit",
			mutate: func(c *Config) { c.Nudge.MinPressureBenefitTokens = ptr(-1.0) },
			want:   []string{"nudge.minPressureBenefitTokens must be finite and >= 0"},
		},
		{
			name:   "non-finite pressure benefit",
			mutate: func(c *Config) { c.Nudge.MinPressureBenefitTokens = ptr(math.NaN()) },
			want:   []string{"nudge.minPressureBenefitTokens must be finite and >= 0"},
		},
		{
			name:   "promotion threshold",
			mutate: func(c *Config) { c.PromotionThreshold = 0 },
			want:   []string{"promotionThreshold must be >= 1"},
		},
		{
			name:   "truncate threshold zero",
			mutate: func(c *Config) { c.Truncate.Threshold = 0 },
			want:   []string{"truncate.threshold must be in (0, 1]"},
		},
		{
			name:   "truncate threshold above one",
			mutate: func(c *Config) { c.Truncate.Threshold = 1.01 },
			want:   []string{"truncate.threshold must be in (0, 1]"},
		},
		{
			name:   "negative terminal escape",
			mutate: func(c *Config) { c.Truncate.TerminalEscapeAfter = ptr(-1) },
			want:   []string{"truncate.terminalEscapeAfter must be an integer >= 0"},
		},
		{
			name:   "tier trigger below one",
			mutate: func(c *Config) { c.Tiers.Tier2Trigger = 0 },
			want:   []string{"tier triggers must be >= 1"},
		},
		{
			name:   "tier ordering",
			mutate: func(c *Config) { c.Tiers.Tier3Trigger = c.Tiers.Tier2Trigger },
			want:   []string{"tiers.tier3Trigger must be greater than tiers.tier2Trigger"},
		},
		{
			name: "tier growth entries",
			mutate: func(c *Config) {
				c.Nudge.TierGrowthTokens = &TierGrowthTokens{T1: ptr(0.0), T2: ptr(math.Inf(1)), T3: ptr(2.0)}
			},
			want: []string{
				"nudge.tierGrowthTokens.t1 must be a positive number",
				"nudge.tierGrowthTokens.t2 must be a positive number",
			},
		},
		{
			name: "absorb enabled without name",
			mutate: func(c *Config) {
				c.Absorb.Enabled = true
				c.Absorb.ToolName = ""
			},
			want: []string{"absorb.toolName must be a non-empty string when enabled"},
		},
		{
			name:   "absorb negative min",
			mutate: func(c *Config) { c.Absorb.MinToolTokens = -1 },
			want:   []string{"absorb.minToolTokens must be >= 0"},
		},
		{
			name:   "absorb threshold pct",
			mutate: func(c *Config) { c.Absorb.ContextThresholdPct = 1.5 },
			want:   []string{"absorb.contextThresholdPct must be in [0, 1]"},
		},
		{
			name:   "rules max rules",
			mutate: func(c *Config) { c.Rules = &RulesConfig{MaxRules: ptr(0)} },
			want:   []string{"rules.maxRules must be >= 1"},
		},
		{
			name:   "rules max chars",
			mutate: func(c *Config) { c.Rules = &RulesConfig{MaxRuleChars: ptr(0)} },
			want:   []string{"rules.maxRuleChars must be >= 1"},
		},
		{
			name:   "crush min reduction zero",
			mutate: func(c *Config) { c.Crush.MinReduction = 0 },
			want:   []string{"crush.minReduction must be in (0, 1]"},
		},
		{
			name:   "crush min reduction above one",
			mutate: func(c *Config) { c.Crush.MinReduction = 1.2 },
			want:   []string{"crush.minReduction must be in (0, 1]"},
		},
		{
			name: "ccr enabled without name",
			mutate: func(c *Config) {
				c.Ccr.Enabled = true
				c.Ccr.ToolName = ""
			},
			want: []string{"ccr.toolName must be a non-empty string when enabled"},
		},
		{
			name:   "ccr negative min tokens",
			mutate: func(c *Config) { c.Ccr.MinToolTokens = -1 },
			want:   []string{"ccr.minToolTokens must be >= 0"},
		},
		{
			name:   "ccr negative head chars",
			mutate: func(c *Config) { c.Ccr.MaxHeadChars = -1 },
			want:   []string{"ccr.maxHeadChars must be >= 0"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := DefaultConfig(100000, ConfigOverrides{})
			test.mutate(&config)
			got := ValidateConfig(config)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("ValidateConfig() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestValidateConfigAccumulatesInUpstreamOrder(t *testing.T) {
	config := DefaultConfig(-5, ConfigOverrides{
		PromotionThreshold: ptr(0),
		Truncate:           &TruncateConfigOverrides{Threshold: ptr(2.0)},
		Tiers:              &TierConfigOverrides{Tier2Trigger: ptr(0), Tier3Trigger: ptr(1)},
	})
	config.Nudge.MinContextLimitPct = 0.9
	config.Nudge.MaxContextLimitPct = 0.8
	got := ValidateConfig(config)
	want := []string{
		"modelContextLimit must be a positive number",
		"nudge.minContextLimitPct must not exceed nudge.maxContextLimitPct",
		"promotionThreshold must be >= 1",
		"truncate.threshold must be in (0, 1]",
		"tier triggers must be >= 1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ValidateConfig() = %v, want %v", got, want)
	}
}

func TestValidateConfigAllowsBoundaryValues(t *testing.T) {
	config := DefaultConfig(100000, ConfigOverrides{
		Truncate:           &TruncateConfigOverrides{Threshold: ptr(1.0), TerminalEscapeAfter: ptr(0)},
		PromotionThreshold: ptr(1),
		Absorb:             &AbsorbConfigOverrides{ContextThresholdPct: ptr(0.0)},
		Rules:              &RulesConfig{MaxRules: ptr(1), MaxRuleChars: ptr(1)},
		Ccr:                &CcrConfigOverrides{MaxHeadChars: ptr(0), MinToolTokens: ptr(0)},
	})
	if errors := ValidateConfig(config); len(errors) != 0 {
		t.Fatalf("boundary values should validate, got %v", errors)
	}
	if len(strings.Join(ValidateConfig(DefaultConfig(1, ConfigOverrides{})), ",")) != 0 {
		t.Fatal("single-character context limit should validate")
	}
}
