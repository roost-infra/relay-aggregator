package acp

import "math"

// This file ports kernel/src/config.ts: defaultConfig and validateConfig.
// There is no resolveConfig in upstream; the only resolver in this slice is
// resolveCcrConfig (ccr.go). MessageFilters lives in filter.go.
//
// Go has no Partial<T>, so overrides are expressed as an explicit
// ConfigOverrides graph: every pointer/field is absent when nil (slices are
// absent when nil; an empty non-nil slice is an explicit override), mirroring
// a missing property in the TypeScript Partial object. Nested groups use their
// own override structs because defaultConfig merges each group field-by-field
// (`{...base.tiers, ...overrides.tiers}`), not wholesale.

// TierConfigOverrides is Partial<TierConfig> for DefaultConfig.
type TierConfigOverrides struct {
	Enabled      *bool
	Tier2Trigger *int
	Tier3Trigger *int
}

// NudgeConfigOverrides is Partial<NudgeConfig> for DefaultConfig.
type NudgeConfigOverrides struct {
	MaxContextLimitPct            *float64
	MinContextLimitPct            *float64
	Frequency                     *int
	IterationThreshold            *int
	Force                         *NudgeForce
	GrowthRatio                   *float64
	GrowthFloor                   *float64
	GrowthCap                     *float64
	MinGrowthFloor                *float64
	MinGrowthRatio                *float64
	EmergencyThresholdPct         *float64
	Tier2GrowthMultiplier         *float64
	TierGrowthTokens              *TierGrowthTokens
	MinPressureBenefitTokens      *float64
	RequireUsageSampleForPressure *bool
	MaxEstimateHoldRounds         *int
}

// TruncateConfigOverrides is Partial<TruncateConfig> for DefaultConfig.
type TruncateConfigOverrides struct {
	Threshold           *float64
	TerminalEscapeAfter *int
}

// CompressValidationConfigOverrides is Partial<CompressValidationConfig>.
type CompressValidationConfigOverrides struct {
	MinCompressRange *int
	MaxSummaryLength *int
	MinSummaryLength *int
}

// AbsorbConfigOverrides is Partial<AbsorbConfig> for DefaultConfig.
type AbsorbConfigOverrides struct {
	Enabled             *bool
	ToolName            *string
	MinToolTokens       *int
	ContextThresholdPct *float64
	ExcludeTools        []string
	MediaOnly           *bool
}

// CrushConfigOverrides is Partial<CrushConfig> for DefaultConfig.
type CrushConfigOverrides struct {
	Enabled      *bool
	MinReduction *float64
	Strategies   map[string]CrushStrategyOverride
}

// CcrConfigOverrides is Partial<CcrConfig> for DefaultConfig.
type CcrConfigOverrides struct {
	Enabled              *bool
	ToolName             *string
	MinToolTokens        *int
	ExcludeTools         []string
	MaxHeadChars         *int
	RetrieveInlineTokens *int
}

// ConfigOverrides is Partial<Config> for DefaultConfig. Nil means "not
// supplied". For the nested groups defaultConfig merges fields (see above);
// Rules/BlockOps/MessageFilters replace the whole value, matching the
// top-level spread upstream.
type ConfigOverrides struct {
	Tiers                    *TierConfigOverrides
	Nudge                    *NudgeConfigOverrides
	PromotionThreshold       *int
	Truncate                 *TruncateConfigOverrides
	Compress                 *CompressValidationConfigOverrides
	ProtectedTools           []string
	IsToolProtected          func(toolName string, toolInputText *string) bool
	IsCompressTool           func(toolName string) bool
	IsMessageProtected       func(msg CoreMessage) bool
	MessagePathOf            func(msg CoreMessage) *string
	ProtectedLatestTools     []string
	NeverPreserveRecentTools []string
	PreserveRecentTools      []string
	PreserveRecentMessages   *int
	PreserveRecentTokens     *int
	ModelContextLimit        *int
	Absorb                   *AbsorbConfigOverrides
	BlockOps                 *BlockOpsConfig
	Rules                    *RulesConfig
	Crush                    *CrushConfigOverrides
	Ccr                      *CcrConfigOverrides
	MessageFilters           *MessageFiltersConfig
}

func boolPtr(value bool) *bool { return &value }

func intPtr(value int) *int { return &value }

func stringPtr(value string) *string { return &value }

// DefaultConfig mirrors defaultConfig() from kernel/src/config.ts. The base
// literal reproduces every default exactly; nested override groups are merged
// field-by-field, and a nil group keeps the base value (the same pointer, like
// upstream's `: base.absorb` branch).
func DefaultConfig(modelContextLimit int, overrides ConfigOverrides) Config {
	base := Config{
		Tiers: TierConfig{
			Enabled:      true,
			Tier2Trigger: 1000,
			Tier3Trigger: 2000,
		},
		Nudge: NudgeConfig{
			MaxContextLimitPct:            0.75,
			MinContextLimitPct:            0.45,
			Frequency:                     5,
			IterationThreshold:            15,
			Force:                         NudgeForceSoft,
			GrowthRatio:                   0.05,
			GrowthFloor:                   50000,
			GrowthCap:                     50000,
			MinGrowthFloor:                20000,
			MinGrowthRatio:                0.45,
			EmergencyThresholdPct:         0.95,
			Tier2GrowthMultiplier:         1.5,
			RequireUsageSampleForPressure: boolPtr(true),
			MaxEstimateHoldRounds:         intPtr(2),
		},
		PromotionThreshold: 5,
		Truncate: TruncateConfig{
			Threshold:           0.95,
			TerminalEscapeAfter: intPtr(3),
		},
		Compress: CompressValidationConfig{
			MinCompressRange: 5000,
			MaxSummaryLength: 20000,
			MinSummaryLength: 50,
		},
		ProtectedTools:         []string{},
		ProtectedLatestTools:   []string{},
		PreserveRecentMessages: 3,
		PreserveRecentTokens:   5000,
		ModelContextLimit:      modelContextLimit,
		// #3058 owner-tuned preserveRecentMessages: 3.
		Absorb: &AbsorbConfig{
			Enabled:             false,
			ToolName:            "absorb",
			MinToolTokens:       4000,
			ContextThresholdPct: 0,
			ExcludeTools:        []string{},
		},
		Crush: &CrushConfig{
			Enabled:      false,
			MinReduction: 0.1,
		},
		Ccr: &CcrConfig{
			Enabled:       false,
			ToolName:      "acp_retrieve",
			MinToolTokens: 4000,
			ExcludeTools:  []string{},
			MaxHeadChars:  96,
		},
	}

	result := base
	if overrides.Tiers != nil {
		result.Tiers = mergeTierConfig(base.Tiers, *overrides.Tiers)
	}
	if overrides.Nudge != nil {
		result.Nudge = mergeNudgeConfig(base.Nudge, *overrides.Nudge)
	}
	if overrides.PromotionThreshold != nil {
		result.PromotionThreshold = *overrides.PromotionThreshold
	}
	if overrides.Truncate != nil {
		result.Truncate = mergeTruncateConfig(base.Truncate, *overrides.Truncate)
	}
	if overrides.Compress != nil {
		result.Compress = mergeCompressValidationConfig(base.Compress, *overrides.Compress)
	}
	if overrides.ProtectedTools != nil {
		result.ProtectedTools = overrides.ProtectedTools
	}
	if overrides.IsToolProtected != nil {
		result.IsToolProtected = overrides.IsToolProtected
	}
	if overrides.IsCompressTool != nil {
		result.IsCompressTool = overrides.IsCompressTool
	}
	if overrides.IsMessageProtected != nil {
		result.IsMessageProtected = overrides.IsMessageProtected
	}
	if overrides.MessagePathOf != nil {
		result.MessagePathOf = overrides.MessagePathOf
	}
	if overrides.ProtectedLatestTools != nil {
		result.ProtectedLatestTools = overrides.ProtectedLatestTools
	}
	if overrides.NeverPreserveRecentTools != nil {
		result.NeverPreserveRecentTools = overrides.NeverPreserveRecentTools
	}
	if overrides.PreserveRecentTools != nil {
		result.PreserveRecentTools = overrides.PreserveRecentTools
	}
	if overrides.PreserveRecentMessages != nil {
		result.PreserveRecentMessages = *overrides.PreserveRecentMessages
	}
	if overrides.PreserveRecentTokens != nil {
		result.PreserveRecentTokens = *overrides.PreserveRecentTokens
	}
	if overrides.ModelContextLimit != nil {
		result.ModelContextLimit = *overrides.ModelContextLimit
	}
	if overrides.Absorb != nil {
		result.Absorb = mergeAbsorbConfig(base.Absorb, *overrides.Absorb)
	}
	if overrides.BlockOps != nil {
		result.BlockOps = overrides.BlockOps
	}
	if overrides.Rules != nil {
		result.Rules = overrides.Rules
	}
	if overrides.Crush != nil {
		result.Crush = mergeCrushConfig(base.Crush, *overrides.Crush)
	}
	if overrides.Ccr != nil {
		result.Ccr = mergeCcrConfig(base.Ccr, *overrides.Ccr)
	}
	if overrides.MessageFilters != nil {
		result.MessageFilters = overrides.MessageFilters
	}
	return result
}

func mergeTierConfig(base TierConfig, overrides TierConfigOverrides) TierConfig {
	if overrides.Enabled != nil {
		base.Enabled = *overrides.Enabled
	}
	if overrides.Tier2Trigger != nil {
		base.Tier2Trigger = *overrides.Tier2Trigger
	}
	if overrides.Tier3Trigger != nil {
		base.Tier3Trigger = *overrides.Tier3Trigger
	}
	return base
}

func mergeNudgeConfig(base NudgeConfig, overrides NudgeConfigOverrides) NudgeConfig {
	if overrides.MaxContextLimitPct != nil {
		base.MaxContextLimitPct = *overrides.MaxContextLimitPct
	}
	if overrides.MinContextLimitPct != nil {
		base.MinContextLimitPct = *overrides.MinContextLimitPct
	}
	if overrides.Frequency != nil {
		base.Frequency = *overrides.Frequency
	}
	if overrides.IterationThreshold != nil {
		base.IterationThreshold = *overrides.IterationThreshold
	}
	if overrides.Force != nil {
		base.Force = *overrides.Force
	}
	if overrides.GrowthRatio != nil {
		base.GrowthRatio = *overrides.GrowthRatio
	}
	if overrides.GrowthFloor != nil {
		base.GrowthFloor = *overrides.GrowthFloor
	}
	if overrides.GrowthCap != nil {
		base.GrowthCap = *overrides.GrowthCap
	}
	if overrides.MinGrowthFloor != nil {
		base.MinGrowthFloor = *overrides.MinGrowthFloor
	}
	if overrides.MinGrowthRatio != nil {
		base.MinGrowthRatio = *overrides.MinGrowthRatio
	}
	if overrides.EmergencyThresholdPct != nil {
		base.EmergencyThresholdPct = *overrides.EmergencyThresholdPct
	}
	if overrides.Tier2GrowthMultiplier != nil {
		base.Tier2GrowthMultiplier = *overrides.Tier2GrowthMultiplier
	}
	if overrides.TierGrowthTokens != nil {
		base.TierGrowthTokens = overrides.TierGrowthTokens
	}
	if overrides.MinPressureBenefitTokens != nil {
		base.MinPressureBenefitTokens = overrides.MinPressureBenefitTokens
	}
	if overrides.RequireUsageSampleForPressure != nil {
		base.RequireUsageSampleForPressure = boolPtr(*overrides.RequireUsageSampleForPressure)
	}
	if overrides.MaxEstimateHoldRounds != nil {
		base.MaxEstimateHoldRounds = intPtr(*overrides.MaxEstimateHoldRounds)
	}
	return base
}

func mergeTruncateConfig(base TruncateConfig, overrides TruncateConfigOverrides) TruncateConfig {
	if overrides.Threshold != nil {
		base.Threshold = *overrides.Threshold
	}
	if overrides.TerminalEscapeAfter != nil {
		base.TerminalEscapeAfter = intPtr(*overrides.TerminalEscapeAfter)
	}
	return base
}

func mergeCompressValidationConfig(base CompressValidationConfig, overrides CompressValidationConfigOverrides) CompressValidationConfig {
	if overrides.MinCompressRange != nil {
		base.MinCompressRange = *overrides.MinCompressRange
	}
	if overrides.MaxSummaryLength != nil {
		base.MaxSummaryLength = *overrides.MaxSummaryLength
	}
	if overrides.MinSummaryLength != nil {
		base.MinSummaryLength = *overrides.MinSummaryLength
	}
	return base
}

func mergeAbsorbConfig(base *AbsorbConfig, overrides AbsorbConfigOverrides) *AbsorbConfig {
	merged := *base
	if overrides.Enabled != nil {
		merged.Enabled = *overrides.Enabled
	}
	if overrides.ToolName != nil {
		merged.ToolName = *overrides.ToolName
	}
	if overrides.MinToolTokens != nil {
		merged.MinToolTokens = *overrides.MinToolTokens
	}
	if overrides.ContextThresholdPct != nil {
		merged.ContextThresholdPct = *overrides.ContextThresholdPct
	}
	if overrides.ExcludeTools != nil {
		merged.ExcludeTools = overrides.ExcludeTools
	}
	if overrides.MediaOnly != nil {
		merged.MediaOnly = boolPtr(*overrides.MediaOnly)
	}
	return &merged
}

func mergeCrushConfig(base *CrushConfig, overrides CrushConfigOverrides) *CrushConfig {
	merged := *base
	if overrides.Enabled != nil {
		merged.Enabled = *overrides.Enabled
	}
	if overrides.MinReduction != nil {
		merged.MinReduction = *overrides.MinReduction
	}
	if overrides.Strategies != nil {
		merged.Strategies = overrides.Strategies
	}
	return &merged
}

func mergeCcrConfig(base *CcrConfig, overrides CcrConfigOverrides) *CcrConfig {
	merged := *base
	if overrides.Enabled != nil {
		merged.Enabled = *overrides.Enabled
	}
	if overrides.ToolName != nil {
		merged.ToolName = *overrides.ToolName
	}
	if overrides.MinToolTokens != nil {
		merged.MinToolTokens = *overrides.MinToolTokens
	}
	if overrides.ExcludeTools != nil {
		merged.ExcludeTools = overrides.ExcludeTools
	}
	if overrides.MaxHeadChars != nil {
		merged.MaxHeadChars = *overrides.MaxHeadChars
	}
	if overrides.RetrieveInlineTokens != nil {
		merged.RetrieveInlineTokens = intPtr(*overrides.RetrieveInlineTokens)
	}
	return &merged
}

func isFiniteNumber(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// ValidateConfig mirrors validateConfig() from kernel/src/config.ts and
// returns the same error strings in the same check order. Checks whose
// TypeScript precondition is unrepresentable in Go are documented inline and
// cannot fire: every int is finite/integral, and every []string holds only
// strings.
func ValidateConfig(config Config) []string {
	errors := make([]string, 0)
	if config.ModelContextLimit <= 0 {
		errors = append(errors, "modelContextLimit must be a positive number")
	}
	if config.Nudge.MinContextLimitPct > config.Nudge.MaxContextLimitPct {
		errors = append(errors, "nudge.minContextLimitPct must not exceed nudge.maxContextLimitPct")
	}
	if config.Nudge.MaxContextLimitPct > config.Nudge.EmergencyThresholdPct {
		errors = append(errors, "nudge.maxContextLimitPct must not exceed nudge.emergencyThresholdPct")
	}
	if config.Nudge.MinPressureBenefitTokens != nil &&
		(!isFiniteNumber(*config.Nudge.MinPressureBenefitTokens) || *config.Nudge.MinPressureBenefitTokens < 0) {
		errors = append(errors, "nudge.minPressureBenefitTokens must be finite and >= 0")
	}
	if config.PromotionThreshold < 1 {
		errors = append(errors, "promotionThreshold must be >= 1")
	}
	if config.Truncate.Threshold <= 0 || config.Truncate.Threshold > 1 {
		errors = append(errors, "truncate.threshold must be in (0, 1]")
	}
	if config.Truncate.TerminalEscapeAfter != nil && *config.Truncate.TerminalEscapeAfter < 0 {
		errors = append(errors, "truncate.terminalEscapeAfter must be an integer >= 0")
	}
	for _, tier := range []int{config.Tiers.Tier2Trigger, config.Tiers.Tier3Trigger} {
		if tier < 1 {
			errors = append(errors, "tier triggers must be >= 1")
		}
	}
	if config.Tiers.Tier3Trigger <= config.Tiers.Tier2Trigger {
		errors = append(errors, "tiers.tier3Trigger must be greater than tiers.tier2Trigger")
	}
	if config.Nudge.TierGrowthTokens != nil {
		// Object.entries order for the literal {t1,t2,t3} is t1→t2→t3.
		tiers := []struct {
			name  string
			value *float64
		}{
			{"t1", config.Nudge.TierGrowthTokens.T1},
			{"t2", config.Nudge.TierGrowthTokens.T2},
			{"t3", config.Nudge.TierGrowthTokens.T3},
		}
		for _, tier := range tiers {
			if tier.value == nil {
				continue
			}
			if !isFiniteNumber(*tier.value) || *tier.value < 1 {
				errors = append(errors, "nudge.tierGrowthTokens."+tier.name+" must be a positive number")
			}
		}
	}
	// neverPreserveRecentTools / preserveRecentTools: upstream's "must be a
	// string array" check cannot fail for a Go []string, so it is omitted.
	if config.Absorb != nil {
		if config.Absorb.Enabled && config.Absorb.ToolName == "" {
			errors = append(errors, "absorb.toolName must be a non-empty string when enabled")
		}
		if config.Absorb.MinToolTokens < 0 {
			errors = append(errors, "absorb.minToolTokens must be >= 0")
		}
		if config.Absorb.ContextThresholdPct < 0 || config.Absorb.ContextThresholdPct > 1 {
			errors = append(errors, "absorb.contextThresholdPct must be in [0, 1]")
		}
	}
	if config.Rules != nil {
		if config.Rules.MaxRules != nil && *config.Rules.MaxRules < 1 {
			errors = append(errors, "rules.maxRules must be >= 1")
		}
		if config.Rules.MaxRuleChars != nil && *config.Rules.MaxRuleChars < 1 {
			errors = append(errors, "rules.maxRuleChars must be >= 1")
		}
	}
	if config.Crush != nil {
		if !isFiniteNumber(config.Crush.MinReduction) ||
			config.Crush.MinReduction <= 0 || config.Crush.MinReduction > 1 {
			errors = append(errors, "crush.minReduction must be in (0, 1]")
		}
		// crush.strategies: upstream's "must be an object", ".enabled must be
		// a boolean" and ".excludeTools must be a string array" checks cannot
		// fail against CrushStrategyOverride; no error is representable.
	}
	if config.Ccr != nil {
		if config.Ccr.Enabled && config.Ccr.ToolName == "" {
			errors = append(errors, "ccr.toolName must be a non-empty string when enabled")
		}
		if config.Ccr.MinToolTokens < 0 {
			errors = append(errors, "ccr.minToolTokens must be >= 0")
		}
		if config.Ccr.MaxHeadChars < 0 {
			errors = append(errors, "ccr.maxHeadChars must be >= 0")
		}
	}
	return errors
}
