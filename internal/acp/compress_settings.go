package acp

import (
	"encoding/json"
	"math"
	"strconv"
)

// This file ports the proxy compression-settings layer from the
// billion-context checkout:
//
//	src/compress-settings.ts  resolveContextLimitValue / mergeCompress /
//	                          resolveCompress / compress prompts / pack
//	                          surface / hasCompressSettings /
//	                          resolveAbsorbSettings / applyCompressSettings /
//	                          resolveRequestConfig
//	src/config.ts (the read subset)  ProviderRoutes / ProviderRoute /
//	                          ModelEntry / CompressSettings / findRoute /
//	                          resolveModelEntryOnRoute / canonicalModelKey
//
// The host-side config-file parser (src/config.ts parse/validate, loadConfigFile,
// agentProviderRecipes, paths.ts, logger.ts) is not ported: every function here
// takes the already-parsed settings. Optional TypeScript fields become Go
// pointers so "absent" (leave the shallower value alone) stays distinct from
// an explicit zero/false, which is exactly the deepest-defined-wins contract.
// Whole-array replace fields use nil-vs-empty slices for the same reason.
//
// The two nested config families that upstream merges sub-field-wise
// (prompts / absorb / blockOps / ccr / search / reasoning / reasoningGuard /
// outputSteering / priceProfile / tierNudgeTokens) each get a partial Go
// struct with pointer fields; the merge is by sub-field, never whole-object.

// NumberOrString mirrors the `number | string` config fields
// (modelContextLimit, outputHeadroomMaxPct, maxContextLimit,
// emergencyThresholdPercent, absorb.contextThresholdPct): an absolute value or
// a percentage string such as "70%".
type NumberOrString struct {
	Number *float64
	Text   *string
}

// NumOrStr builds a NumberOrString from a numeric value.
func NumOrStr(value float64) *NumberOrString {
	return &NumberOrString{Number: &value}
}

// StrOrStr builds a NumberOrString from a string value.
func StringOrStr(value string) *NumberOrString {
	return &NumberOrString{Text: &value}
}

// UnmarshalJSON accepts either a JSON number or a JSON string. JSON null is
// "absent" (nil), matching the TypeScript `undefined`-vs-number distinction.
func (value *NumberOrString) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*value = NumberOrString{}
		return nil
	}
	var number float64
	if err := json.Unmarshal(data, &number); err == nil {
		*value = NumberOrString{Number: &number}
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	*value = NumberOrString{Text: &text}
	return nil
}

// MarshalJSON emits the underlying number or string.
func (value NumberOrString) MarshalJSON() ([]byte, error) {
	if value.Number != nil {
		return json.Marshal(value.Number)
	}
	if value.Text != nil {
		return json.Marshal(value.Text)
	}
	return []byte("null"), nil
}

// IsNumber reports whether the value is an absolute number.
func (value NumberOrString) IsNumber() bool { return value.Number != nil }

// Float returns the numeric form when present.
func (value NumberOrString) Float() (float64, bool) {
	if value.Number != nil {
		return *value.Number, true
	}
	return 0, false
}

// TierNudgeTokensSetting is the partial `compress.tierNudgeTokens`.
type TierNudgeTokensSetting struct {
	T1 *float64
	T2 *float64
	T3 *float64
}

// AbsorbSettings is the partial `compress.absorb`.
type AbsorbSettings struct {
	Enabled             *bool
	ToolName            *string
	MinToolTokens       *float64
	ContextThresholdPct *NumberOrString
	ExcludeTools        []string
	MediaOnly           *bool
}

// BlockOpsSettings is the partial `compress.blockOps`.
type BlockOpsSettings struct {
	Enabled *bool
}

// CcrSettings is the partial `compress.ccr`.
type CcrSettings struct {
	Enabled       *bool
	ToolName      *string
	MinToolTokens *float64
	ExcludeTools  []string
	MaxHeadChars  *float64
}

// SearchSettings is the partial `compress.search`.
type SearchSettings struct {
	PlanAware *bool
}

// ReasoningSettings is the partial `compress.reasoning`.
type ReasoningSettings struct {
	Drop      *bool
	Threshold *float64
	Tail      *bool
}

// ReasoningGuardSettings is the partial `compress.reasoningGuard`.
type ReasoningGuardSettings struct {
	Enabled     *bool
	MaxContinue *float64
	MaxTierN    *float64
	MarkerText  *string
	Base        *float64
	Offset      *float64
	DebugLog    *bool
}

// OutputSteeringSettings is the partial `compress.outputSteering`.
type OutputSteeringSettings struct {
	Enabled        *bool
	VerbosityLevel *float64
	EffortRouting  *bool
}

// PriceProfileSettings is the partial `compress.priceProfile`.
type PriceProfileSettings struct {
	W *float64
	R *float64
	Q *float64
}

// CompressSettings mirrors src/config.ts CompressSettings. Every field is
// optional at every level of the global -> provider -> model cascade.
type CompressSettings struct {
	// ExternalSummary is the host-owned chain value. The chain parser and
	// reference expansion live in external-summary-settings.ts, which this
	// port does not include (see the parity notes in doc.go). It is carried
	// through merge/apply unchanged so a host can expand it at resolve time.
	ExternalSummary               any
	ModelContextLimit             *NumberOrString
	OutputHeadroomMaxPct          *NumberOrString
	MaxContextLimit               *NumberOrString
	EmergencyThresholdPercent     *NumberOrString
	NudgeGrowthTokens             *float64
	MinPressureBenefitTokens      *float64
	RequireUsageSampleForPressure *bool
	MaxEstimateHoldRounds         *float64
	TierNudgeTokens               *TierNudgeTokensSetting
	NudgeModelDecided             *bool
	NudgeDecisionMaxTokens        *float64
	RequireNudge                  *bool
	RequireRecommendation         *bool
	PreserveRecentMessages        *int
	PreserveRecentTokens          *int
	MinCompressRangeChars         *int
	MinCompressRange              *int
	MaxSummaryLength              *int
	MinSummaryLength              *int
	Tiers                         *bool
	ProtectedLatestTools          []string
	ProtectedTools                []string
	NeverPreserveRecentTools      []string
	PreserveRecentTools           []string
	// Prompts holds only the string-valued overrides: the kernel's
	// resolvePrompts silently drops non-string fields, so the map is the
	// exact observable input. nil means "no override at any level".
	Prompts                map[string]string
	AcknowledgePromptsRisk *bool
	VisibilityMarkers      *bool
	MessageTimestamps      *bool
	StreamSummary          *bool
	Reasoning              *ReasoningSettings
	ReasoningGuard         *ReasoningGuardSettings
	OutputSteering         *OutputSteeringSettings
	PriceProfile           *PriceProfileSettings
	Reconcile              *string
	PromptPack             *string
	Absorb                 *AbsorbSettings
	BlockOps               *BlockOpsSettings
	Ccr                    *CcrSettings
	Search                 *SearchSettings
	Rules                  *bool
}

// ModelEntry mirrors the per-model declaration read by this slice.
type ModelEntry struct {
	Context  *float64
	Output   *float64
	Compress *CompressSettings
}

// ProviderRoute mirrors the route fields this slice reads.
type ProviderRoute struct {
	Models   map[string]ModelEntry
	Compress *CompressSettings
}

// ProviderRoutes mirrors ProviderRoutes: key = upstream URL prefix.
type ProviderRoutes map[string]ProviderRoute

// NamedProviderModel mirrors the per-model knobs of a named recipe.
type NamedProviderModel struct {
	ContextWindow *int
	OutputTokens  *int
	Stream        *bool
}

// NamedProviderRecipe mirrors the read subset of NamedProviderRecipe.
type NamedProviderRecipe struct {
	BaseURL       string
	API           string
	APIKeyEnv     *string
	CredentialRef *string
	Models        map[string]NamedProviderModel
}

// ResolvedModelEntry mirrors ResolvedModelEntry.
type ResolvedModelEntry struct {
	Entry            *ModelEntry
	DeclaredName     *string
	ViaNormalization bool
}

// ResolveContextLimitValue mirrors resolveContextLimitValue:
//   - number <= 0 / non-finite falls through;
//   - "70%" is that fraction of nativeLimit;
//   - any other string is parsed as a number;
//   - absent/unusable falls back to nativeLimit.
//
// Always returns an int >= 1.
func ResolveContextLimitValue(raw *NumberOrString, nativeLimit int) int {
	if raw != nil {
		if raw.Number != nil {
			number := *raw.Number
			if isFiniteFloat(number) && number > 0 {
				return max(1, int(jsFloor(number)))
			}
		}
		if raw.Text != nil {
			text := trimJSSpace(*raw.Text)
			if percent, ok := parsePercentString(text); ok {
				return max(1, int(jsFloor(float64(nativeLimit)*percent/100)))
			}
			if number, ok := parseJSNumber(text); ok && isFiniteFloat(number) && number > 0 {
				return int(jsFloor(number))
			}
		}
	}
	return max(1, int(jsFloor(float64(nativeLimit))))
}

// parsePercentString mirrors /^(\d+(?:\.\d+)?)\s*%$/. It returns the percent
// value (not the ratio).
func parsePercentString(text string) (float64, bool) {
	trimmed := trimJSSpace(text)
	if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '%' {
		return 0, false
	}
	digits := trimmed[:len(trimmed)-1]
	// Allow trailing/leading whitespace between the number and '%' but no
	// other characters.
	digits = trimJSSpace(digits)
	if digits == "" {
		return 0, false
	}
	dot := -1
	for i := 0; i < len(digits); i++ {
		char := digits[i]
		if char == '.' {
			if dot >= 0 {
				return 0, false
			}
			dot = i
			continue
		}
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	number, ok := parseJSNumber(digits)
	if !ok {
		return 0, false
	}
	return number, true
}

// pickStack is the deepest-defined-wins primitive used by MergeCompress: it
// returns the last non-nil value in global -> provider -> model order.
func pickPtr[T any](levels ...*T) *T {
	for i := len(levels) - 1; i >= 0; i-- {
		if levels[i] != nil {
			return levels[i]
		}
	}
	return nil
}

// pickDepth returns the deepest non-nil level.
func pickArray(levels ...[]string) []string {
	for i := len(levels) - 1; i >= 0; i-- {
		if levels[i] != nil {
			return levels[i]
		}
	}
	return nil
}

// MergeCompress mirrors mergeCompress: per-field deepest-wins across the three
// levels. Nested objects merge SUB-field-wise; a deeper level never replaces a
// shallower object wholesale.
func MergeCompress(global, provider, model *CompressSettings) CompressSettings {
	levels := []*CompressSettings{global, provider, model}
	pickBool := func(selector func(*CompressSettings) *bool) *bool {
		var out *bool
		for _, level := range levels {
			if level != nil {
				if value := selector(level); value != nil {
					out = value
				}
			}
		}
		return out
	}
	pickFloat := func(selector func(*CompressSettings) *float64) *float64 {
		var out *float64
		for _, level := range levels {
			if level != nil {
				if value := selector(level); value != nil {
					out = value
				}
			}
		}
		return out
	}
	pickInt := func(selector func(*CompressSettings) *int) *int {
		var out *int
		for _, level := range levels {
			if level != nil {
				if value := selector(level); value != nil {
					out = value
				}
			}
		}
		return out
	}
	pickString := func(selector func(*CompressSettings) *string) *string {
		var out *string
		for _, level := range levels {
			if level != nil {
				if value := selector(level); value != nil {
					out = value
				}
			}
		}
		return out
	}
	pickNumOrStr := func(selector func(*CompressSettings) *NumberOrString) *NumberOrString {
		var out *NumberOrString
		for _, level := range levels {
			if level != nil {
				if value := selector(level); value != nil {
					out = value
				}
			}
		}
		return out
	}

	// prompts: sub-field-wise Object.assign in level order (a deeper level's
	// defined key wins; keys stay in first-insertion order upstream, which is
	// unobservable through the resolved Prompts value).
	var prompts map[string]string
	for _, level := range levels {
		if level == nil || level.Prompts == nil {
			continue
		}
		if prompts == nil {
			prompts = map[string]string{}
		}
		for key, value := range level.Prompts {
			prompts[key] = value
		}
	}

	tierLevels := func(selector func(*CompressSettings) *TierNudgeTokensSetting) *TierNudgeTokensSetting {
		var out *TierNudgeTokensSetting
		for _, level := range levels {
			if level == nil {
				continue
			}
			value := selector(level)
			if value == nil {
				continue
			}
			if out == nil {
				out = &TierNudgeTokensSetting{}
			}
			if value.T1 != nil {
				out.T1 = value.T1
			}
			if value.T2 != nil {
				out.T2 = value.T2
			}
			if value.T3 != nil {
				out.T3 = value.T3
			}
		}
		return out
	}

	rangeOf := func(level *CompressSettings) *int {
		if level == nil {
			return nil
		}
		if level.MinCompressRangeChars != nil {
			return level.MinCompressRangeChars
		}
		return level.MinCompressRange
	}

	merged := CompressSettings{
		ModelContextLimit:             pickNumOrStr(func(s *CompressSettings) *NumberOrString { return s.ModelContextLimit }),
		OutputHeadroomMaxPct:          pickNumOrStr(func(s *CompressSettings) *NumberOrString { return s.OutputHeadroomMaxPct }),
		MaxContextLimit:               pickNumOrStr(func(s *CompressSettings) *NumberOrString { return s.MaxContextLimit }),
		EmergencyThresholdPercent:     pickNumOrStr(func(s *CompressSettings) *NumberOrString { return s.EmergencyThresholdPercent }),
		NudgeGrowthTokens:             pickFloat(func(s *CompressSettings) *float64 { return s.NudgeGrowthTokens }),
		MinPressureBenefitTokens:      pickFloat(func(s *CompressSettings) *float64 { return s.MinPressureBenefitTokens }),
		RequireUsageSampleForPressure: pickBool(func(s *CompressSettings) *bool { return s.RequireUsageSampleForPressure }),
		MaxEstimateHoldRounds:         pickFloat(func(s *CompressSettings) *float64 { return s.MaxEstimateHoldRounds }),
		TierNudgeTokens:               tierLevels(func(s *CompressSettings) *TierNudgeTokensSetting { return s.TierNudgeTokens }),
		NudgeModelDecided:             pickBool(func(s *CompressSettings) *bool { return s.NudgeModelDecided }),
		NudgeDecisionMaxTokens:        pickFloat(func(s *CompressSettings) *float64 { return s.NudgeDecisionMaxTokens }),
		RequireNudge:                  pickBool(func(s *CompressSettings) *bool { return s.RequireNudge }),
		RequireRecommendation:         pickBool(func(s *CompressSettings) *bool { return s.RequireRecommendation }),
		PreserveRecentMessages:        pickInt(func(s *CompressSettings) *int { return s.PreserveRecentMessages }),
		PreserveRecentTokens:          pickInt(func(s *CompressSettings) *int { return s.PreserveRecentTokens }),
		// The deprecated alias resolves per LEVEL first (new name wins at the
		// same level), then the deepest defined level wins.
		MinCompressRangeChars:    pickInt(rangeOf),
		MaxSummaryLength:         pickInt(func(s *CompressSettings) *int { return s.MaxSummaryLength }),
		MinSummaryLength:         pickInt(func(s *CompressSettings) *int { return s.MinSummaryLength }),
		Tiers:                    pickBool(func(s *CompressSettings) *bool { return s.Tiers }),
		ProtectedLatestTools:     pickArray(levelSlice(global, func(s *CompressSettings) []string { return s.ProtectedLatestTools }), levelSlice(provider, func(s *CompressSettings) []string { return s.ProtectedLatestTools }), levelSlice(model, func(s *CompressSettings) []string { return s.ProtectedLatestTools })),
		ProtectedTools:           pickArray(levelSlice(global, func(s *CompressSettings) []string { return s.ProtectedTools }), levelSlice(provider, func(s *CompressSettings) []string { return s.ProtectedTools }), levelSlice(model, func(s *CompressSettings) []string { return s.ProtectedTools })),
		NeverPreserveRecentTools: pickArray(levelSlice(global, func(s *CompressSettings) []string { return s.NeverPreserveRecentTools }), levelSlice(provider, func(s *CompressSettings) []string { return s.NeverPreserveRecentTools }), levelSlice(model, func(s *CompressSettings) []string { return s.NeverPreserveRecentTools })),
		PreserveRecentTools:      pickArray(levelSlice(global, func(s *CompressSettings) []string { return s.PreserveRecentTools }), levelSlice(provider, func(s *CompressSettings) []string { return s.PreserveRecentTools }), levelSlice(model, func(s *CompressSettings) []string { return s.PreserveRecentTools })),
		Prompts:                  prompts,
		AcknowledgePromptsRisk:   pickBool(func(s *CompressSettings) *bool { return s.AcknowledgePromptsRisk }),
		VisibilityMarkers:        pickBool(func(s *CompressSettings) *bool { return s.VisibilityMarkers }),
		MessageTimestamps:        pickBool(func(s *CompressSettings) *bool { return s.MessageTimestamps }),
		StreamSummary:            pickBool(func(s *CompressSettings) *bool { return s.StreamSummary }),
		Reasoning:                mergeReasoning(levels),
		ReasoningGuard:           mergeReasoningGuard(levels),
		OutputSteering:           mergeOutputSteering(levels),
		PriceProfile:             mergePriceProfile(levels),
		Reconcile:                pickString(func(s *CompressSettings) *string { return s.Reconcile }),
		PromptPack:               pickString(func(s *CompressSettings) *string { return s.PromptPack }),
		Absorb:                   mergeAbsorb(levels),
		BlockOps:                 mergeBlockOps(levels),
		Ccr:                      mergeCcr(levels),
		Search:                   mergeSearch(levels),
		Rules:                    pickBool(func(s *CompressSettings) *bool { return s.Rules }),
		ExternalSummary:          mergeExternalSummary(levels),
	}
	return merged
}

func levelSlice(level *CompressSettings, selector func(*CompressSettings) []string) []string {
	if level == nil {
		return nil
	}
	return selector(level)
}

func mergeExternalSummary(levels []*CompressSettings) any {
	var out any
	for _, level := range levels {
		if level != nil && level.ExternalSummary != nil {
			out = level.ExternalSummary
		}
	}
	return out
}

func mergeReasoning(levels []*CompressSettings) *ReasoningSettings {
	var out *ReasoningSettings
	for _, level := range levels {
		if level == nil || level.Reasoning == nil {
			continue
		}
		if out == nil {
			out = &ReasoningSettings{}
		}
		if level.Reasoning.Drop != nil {
			out.Drop = level.Reasoning.Drop
		}
		if level.Reasoning.Threshold != nil {
			out.Threshold = level.Reasoning.Threshold
		}
		if level.Reasoning.Tail != nil {
			out.Tail = level.Reasoning.Tail
		}
	}
	return out
}

func mergeReasoningGuard(levels []*CompressSettings) *ReasoningGuardSettings {
	var out *ReasoningGuardSettings
	for _, level := range levels {
		if level == nil || level.ReasoningGuard == nil {
			continue
		}
		if out == nil {
			out = &ReasoningGuardSettings{}
		}
		value := level.ReasoningGuard
		if value.Enabled != nil {
			out.Enabled = value.Enabled
		}
		if value.MaxContinue != nil {
			out.MaxContinue = value.MaxContinue
		}
		if value.MaxTierN != nil {
			out.MaxTierN = value.MaxTierN
		}
		if value.MarkerText != nil {
			out.MarkerText = value.MarkerText
		}
		if value.Base != nil {
			out.Base = value.Base
		}
		if value.Offset != nil {
			out.Offset = value.Offset
		}
		if value.DebugLog != nil {
			out.DebugLog = value.DebugLog
		}
	}
	return out
}

func mergeOutputSteering(levels []*CompressSettings) *OutputSteeringSettings {
	var out *OutputSteeringSettings
	for _, level := range levels {
		if level == nil || level.OutputSteering == nil {
			continue
		}
		if out == nil {
			out = &OutputSteeringSettings{}
		}
		value := level.OutputSteering
		if value.Enabled != nil {
			out.Enabled = value.Enabled
		}
		if value.VerbosityLevel != nil {
			out.VerbosityLevel = value.VerbosityLevel
		}
		if value.EffortRouting != nil {
			out.EffortRouting = value.EffortRouting
		}
	}
	return out
}

func mergePriceProfile(levels []*CompressSettings) *PriceProfileSettings {
	var out *PriceProfileSettings
	for _, level := range levels {
		if level == nil || level.PriceProfile == nil {
			continue
		}
		if out == nil {
			out = &PriceProfileSettings{}
		}
		value := level.PriceProfile
		if value.W != nil {
			out.W = value.W
		}
		if value.R != nil {
			out.R = value.R
		}
		if value.Q != nil {
			out.Q = value.Q
		}
	}
	return out
}

func mergeAbsorb(levels []*CompressSettings) *AbsorbSettings {
	var out *AbsorbSettings
	for _, level := range levels {
		if level == nil || level.Absorb == nil {
			continue
		}
		if out == nil {
			out = &AbsorbSettings{}
		}
		value := level.Absorb
		if value.Enabled != nil {
			out.Enabled = value.Enabled
		}
		if value.ToolName != nil {
			out.ToolName = value.ToolName
		}
		if value.MinToolTokens != nil {
			out.MinToolTokens = value.MinToolTokens
		}
		if value.ContextThresholdPct != nil {
			out.ContextThresholdPct = value.ContextThresholdPct
		}
		if value.ExcludeTools != nil {
			out.ExcludeTools = value.ExcludeTools
		}
		if value.MediaOnly != nil {
			out.MediaOnly = value.MediaOnly
		}
	}
	return out
}

func mergeBlockOps(levels []*CompressSettings) *BlockOpsSettings {
	var out *BlockOpsSettings
	for _, level := range levels {
		if level == nil || level.BlockOps == nil {
			continue
		}
		if out == nil {
			out = &BlockOpsSettings{}
		}
		if level.BlockOps.Enabled != nil {
			out.Enabled = level.BlockOps.Enabled
		}
	}
	return out
}

func mergeCcr(levels []*CompressSettings) *CcrSettings {
	var out *CcrSettings
	for _, level := range levels {
		if level == nil || level.Ccr == nil {
			continue
		}
		if out == nil {
			out = &CcrSettings{}
		}
		value := level.Ccr
		if value.Enabled != nil {
			out.Enabled = value.Enabled
		}
		if value.ToolName != nil {
			out.ToolName = value.ToolName
		}
		if value.MinToolTokens != nil {
			out.MinToolTokens = value.MinToolTokens
		}
		if value.ExcludeTools != nil {
			out.ExcludeTools = value.ExcludeTools
		}
		if value.MaxHeadChars != nil {
			out.MaxHeadChars = value.MaxHeadChars
		}
	}
	return out
}

func mergeSearch(levels []*CompressSettings) *SearchSettings {
	var out *SearchSettings
	for _, level := range levels {
		if level == nil || level.Search == nil {
			continue
		}
		if out == nil {
			out = &SearchSettings{}
		}
		if level.Search.PlanAware != nil {
			out.PlanAware = level.Search.PlanAware
		}
	}
	return out
}

// FindRouteKey mirrors findRouteKey: longest URL-prefix match with a path
// boundary (upstreamUrl == key or upstreamUrl starts with key + "/").
func FindRouteKey(routes ProviderRoutes, upstreamURL *string) *string {
	if upstreamURL == nil || *upstreamURL == "" {
		return nil
	}
	best := ""
	for key := range routes {
		if *upstreamURL == key || (len(*upstreamURL) > len(key) && (*upstreamURL)[:len(key)+1] == key+"/") {
			if len(key) > len(best) {
				best = key
			}
		}
	}
	if best == "" {
		return nil
	}
	return &best
}

// FindRoute mirrors findRoute.
func FindRoute(routes ProviderRoutes, upstreamURL *string) *ProviderRoute {
	key := FindRouteKey(routes, upstreamURL)
	if key == nil {
		return nil
	}
	route, ok := routes[*key]
	if !ok {
		return nil
	}
	return &route
}

// CanonicalModelKey mirrors canonicalModelKey: '/', '.', '_' interchangeable,
// case-insensitive.
func CanonicalModelKey(name string) string {
	out := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		char := name[i]
		if char == '/' || char == '.' || char == '_' {
			char = '-'
		}
		if char >= 'A' && char <= 'Z' {
			char += 'a' - 'A'
		}
		out = append(out, char)
	}
	return string(out)
}

// ResolveModelEntryOnModels mirrors resolveModelEntryOnModels: exact match
// first, then a guarded canonical-key fallback that gives up when two declared
// names share the canonical key.
func ResolveModelEntryOnModels(models map[string]ModelEntry, model *string) ResolvedModelEntry {
	if model == nil || *model == "" || models == nil {
		return ResolvedModelEntry{}
	}
	if exact, ok := models[*model]; ok {
		entry := exact
		return ResolvedModelEntry{Entry: &entry}
	}
	canon := CanonicalModelKey(*model)
	if canon == "" {
		return ResolvedModelEntry{}
	}
	hit := ""
	for name := range models {
		if CanonicalModelKey(name) == canon {
			if hit != "" {
				return ResolvedModelEntry{}
			}
			hit = name
		}
	}
	if hit == "" {
		return ResolvedModelEntry{}
	}
	entry := models[hit]
	declared := hit
	return ResolvedModelEntry{Entry: &entry, DeclaredName: &declared, ViaNormalization: true}
}

// ResolveModelEntryOnRoute mirrors resolveModelEntryOnRoute.
func ResolveModelEntryOnRoute(route *ProviderRoute, model *string) ResolvedModelEntry {
	if route == nil {
		return ResolvedModelEntry{}
	}
	return ResolveModelEntryOnModels(route.Models, model)
}

// ResolveCompress mirrors resolveCompress: global -> provider (longest
// URL-prefix) -> model.
func ResolveCompress(routes ProviderRoutes, upstreamURL *string, model *string, global *CompressSettings) CompressSettings {
	route := FindRoute(routes, upstreamURL)
	var routeCompress *CompressSettings
	if route != nil {
		routeCompress = route.Compress
	}
	var modelCompress *CompressSettings
	if entry := ResolveModelEntryOnRoute(route, model).Entry; entry != nil {
		modelCompress = entry.Compress
	}
	return MergeCompress(global, routeCompress, modelCompress)
}

// warnedPromptsRisk is the process-wide one-time warning latch.
var warnedPromptsRisk bool

// ResolveCompressPrompts mirrors resolveCompressPrompts. `prompts` overrides
// only apply when acknowledgePromptsRisk is exactly true; otherwise the kernel
// defaults are returned and a warning is logged once. A partial override is
// merged over the defaults with the kernel's own rule that only string values
// take effect (the Go map already encodes that).
func ResolveCompressPrompts(settings CompressSettings, log LogFunc) Prompts {
	if settings.Prompts == nil {
		return DefaultPrompts
	}
	if settings.AcknowledgePromptsRisk == nil || !*settings.AcknowledgePromptsRisk {
		if !warnedPromptsRisk {
			warnedPromptsRisk = true
			if log != nil {
				log("warn", "[compress] prompts override IGNORED: acknowledgePromptsRisk !== true. Set it to true to acknowledge the summary-quality risk.")
			}
		}
		return DefaultPrompts
	}
	merged := DefaultPrompts
	if value, ok := settings.Prompts["compressPhilosophy"]; ok {
		merged.CompressPhilosophy = value
	}
	if value, ok := settings.Prompts["howToCompressRules"]; ok {
		merged.HowToCompressRules = value
	}
	if value, ok := settings.Prompts["tier2DistillRules"]; ok {
		merged.Tier2DistillRules = value
	}
	if value, ok := settings.Prompts["tier3CondenseRules"]; ok {
		merged.Tier3CondenseRules = value
	}
	return merged
}

// warnedUnknownPack mirrors the one-time-per-name warning set.
var warnedUnknownPack = map[string]struct{}{}

// SurfaceResolution mirrors SurfaceResolution.
type SurfaceResolution struct {
	Surface     PackSurface
	PackName    string
	PackVersion *string
}

// PackDirs mirrors the optional { projectDir, userDirs } pack directories.
type PackDirs struct {
	ProjectDir *string
	UserDirs   []string
}

// newPackResolver mirrors packResolver. The host-shipped pack source
// (chat-pack.ts shippedPacksSource) is not ported: its packs are registered by
// a host through ExtraPackSources.
func newPackResolver(dirs *PackDirs) *PackResolver {
	projectDir := ""
	userDirs := []string(nil)
	if dirs != nil {
		if dirs.ProjectDir != nil {
			projectDir = *dirs.ProjectDir
		}
		userDirs = dirs.UserDirs
	}
	sources := []PackSource{CreateDirPackSource("project", projectDir)}
	for _, dir := range userDirs {
		sources = append(sources, CreateDirPackSource("user", dir))
	}
	sources = append(sources, ExtraPackSources...)
	sources = append(sources, BuiltinSource)
	return CreatePackResolver(sources)
}

// ExtraPackSources are host-shipped pack sources inserted between the user
// directories and the kernel builtin registry (#5319 ordering).
var ExtraPackSources []PackSource

// ResolveCompressSurfaceDetailed mirrors resolveCompressSurfaceDetailed.
func ResolveCompressSurfaceDetailed(settings CompressSettings, dirs *PackDirs, log LogFunc) SurfaceResolution {
	name := ""
	if settings.PromptPack != nil {
		name = *settings.PromptPack
	}
	if name == "" || name == "default" || !IsValidPackName(name) {
		return SurfaceResolution{Surface: PackSurface{}, PackName: "default"}
	}
	resolver := newPackResolver(dirs)
	pack := resolver.Resolve(name)
	if pack == nil {
		if _, warned := warnedUnknownPack[name]; !warned {
			warnedUnknownPack[name] = struct{}{}
			if log != nil {
				log("warn", "[compress] promptPack \""+name+"\" not found (project/user/builtin); using default surface")
			}
		}
		return SurfaceResolution{Surface: PackSurface{}, PackName: "default"}
	}
	return SurfaceResolution{Surface: pack.Surface, PackName: name, PackVersion: pack.Version}
}

// ListResolvedPacks mirrors listResolvedPacks.
func ListResolvedPacks(dirs *PackDirs) []Pack {
	return newPackResolver(dirs).ListPacks()
}

// ResolveCompressSurface mirrors resolveCompressSurface.
func ResolveCompressSurface(settings CompressSettings, dirs *PackDirs, log LogFunc) PackSurface {
	return ResolveCompressSurfaceDetailed(settings, dirs, log).Surface
}

// HasCompressSettings mirrors hasCompressSettings: at least one configured
// field at some level.
func HasCompressSettings(settings CompressSettings) bool {
	return settings.ExternalSummary != nil ||
		settings.ModelContextLimit != nil ||
		settings.OutputHeadroomMaxPct != nil ||
		settings.MaxContextLimit != nil ||
		settings.EmergencyThresholdPercent != nil ||
		settings.NudgeGrowthTokens != nil ||
		settings.MinPressureBenefitTokens != nil ||
		settings.RequireUsageSampleForPressure != nil ||
		settings.MaxEstimateHoldRounds != nil ||
		settings.TierNudgeTokens != nil ||
		settings.NudgeModelDecided != nil ||
		settings.NudgeDecisionMaxTokens != nil ||
		settings.RequireNudge != nil ||
		settings.RequireRecommendation != nil ||
		settings.PreserveRecentMessages != nil ||
		settings.PreserveRecentTokens != nil ||
		settings.MinCompressRangeChars != nil ||
		settings.MinCompressRange != nil ||
		settings.MaxSummaryLength != nil ||
		settings.MinSummaryLength != nil ||
		settings.Tiers != nil ||
		settings.ProtectedLatestTools != nil ||
		settings.ProtectedTools != nil ||
		settings.NeverPreserveRecentTools != nil ||
		settings.PreserveRecentTools != nil ||
		settings.Prompts != nil ||
		settings.AcknowledgePromptsRisk != nil ||
		settings.VisibilityMarkers != nil ||
		settings.MessageTimestamps != nil ||
		settings.StreamSummary != nil ||
		settings.Reasoning != nil ||
		settings.ReasoningGuard != nil ||
		settings.OutputSteering != nil ||
		settings.PriceProfile != nil ||
		settings.Reconcile != nil ||
		settings.PromptPack != nil ||
		settings.Absorb != nil ||
		settings.BlockOps != nil ||
		settings.Ccr != nil ||
		settings.Search != nil ||
		settings.Rules != nil
}

// ResolvedKernelConfig is the resolved Config plus the host-owned
// externalSummary field, mirroring
// `Config & { preserveRecentTools?: string[]; externalSummary?: ... }`.
// preserveRecentTools already exists on the Go Config, so only the host field
// is added here.
type ResolvedKernelConfig struct {
	Config
	ExternalSummary any
}

// ResolveAbsorbSettings mirrors resolveAbsorbSettings: unset fields inherit
// DEFAULT_ABSORB_CONFIG; mediaOnly defaults to true (the #3402 policy).
func ResolveAbsorbSettings(settings *AbsorbSettings) *AbsorbConfig {
	if settings == nil {
		return nil
	}
	defaults := DefaultAbsorbConfig
	resolved := AbsorbConfig{
		Enabled:             settings.Enabled != nil && *settings.Enabled,
		ToolName:            defaults.ToolName,
		MinToolTokens:       defaults.MinToolTokens,
		ContextThresholdPct: defaults.ContextThresholdPct,
		ExcludeTools:        append([]string{}, defaults.ExcludeTools...),
	}
	mediaOnly := true
	resolved.MediaOnly = &mediaOnly
	if settings.ToolName != nil {
		resolved.ToolName = *settings.ToolName
	}
	if settings.MinToolTokens != nil {
		resolved.MinToolTokens = int(*settings.MinToolTokens)
	}
	if settings.ContextThresholdPct != nil {
		resolved.ContextThresholdPct = ParsePercentValue(*settings.ContextThresholdPct)
	}
	if settings.ExcludeTools != nil {
		resolved.ExcludeTools = append([]string{}, settings.ExcludeTools...)
	}
	if settings.MediaOnly != nil {
		value := *settings.MediaOnly
		resolved.MediaOnly = &value
	}
	return &resolved
}

// ParsePercentValue mirrors parsePercent: a number is used as-is; a string
// ending in "%" is divided by 100; any other string is Number()'d.
func ParsePercentValue(value NumberOrString) float64 {
	if value.Number != nil {
		return *value.Number
	}
	if value.Text == nil {
		return 0
	}
	text := trimJSSpace(*value.Text)
	if len(text) > 0 && text[len(text)-1] == '%' {
		number, ok := parseJSNumber(trimJSSpace(text[:len(text)-1]))
		if !ok {
			return math.NaN()
		}
		return number / 100
	}
	number, ok := parseJSNumber(text)
	if !ok {
		return math.NaN()
	}
	return number
}

// ApplyCompressSettings mirrors applyCompressSettings: apply the merged
// settings onto `base`, returning a NEW Config. `limit` is always written to
// modelContextLimit. Unset fields inherit the base value untouched; absorb /
// blockOps / ccr / rules are only attached when configured (CCR is opt-in on
// every lane).
func ApplyCompressSettings(base Config, limit int, settings CompressSettings, recipes map[string]NamedProviderRecipe) ResolvedKernelConfig {
	return ApplyCompressSettingsKeepingExternal(base, limit, settings, recipes, nil)
}

// ApplyCompressSettingsKeepingExternal is ApplyCompressSettings with the base
// tier's host-owned externalSummary carried through: upstream's
// `s.externalSummary !== undefined ? expanded : base.externalSummary`. Go's
// Config has no such field, so a caller that re-applies settings over an
// already-resolved config passes the prior value explicitly.
func ApplyCompressSettingsKeepingExternal(base Config, limit int, settings CompressSettings, recipes map[string]NamedProviderRecipe, baseExternalSummary any) ResolvedKernelConfig {
	nudge := base.Nudge
	truncate := base.Truncate
	if settings.MaxContextLimit != nil {
		nudge.MaxContextLimitPct = ParsePercentValue(*settings.MaxContextLimit)
	}
	if settings.EmergencyThresholdPercent != nil {
		pct := ParsePercentValue(*settings.EmergencyThresholdPercent)
		nudge.EmergencyThresholdPct = pct
		truncate.Threshold = pct
	}
	if settings.NudgeGrowthTokens != nil && *settings.NudgeGrowthTokens > 0 {
		nudge.GrowthFloor = *settings.NudgeGrowthTokens
		nudge.GrowthCap = *settings.NudgeGrowthTokens
	}
	if settings.MinPressureBenefitTokens != nil {
		nudge.MinPressureBenefitTokens = settings.MinPressureBenefitTokens
	}
	if settings.RequireUsageSampleForPressure != nil {
		nudge.RequireUsageSampleForPressure = settings.RequireUsageSampleForPressure
	}
	if settings.MaxEstimateHoldRounds != nil && isFiniteFloat(*settings.MaxEstimateHoldRounds) {
		rounds := int(jsFloor(*settings.MaxEstimateHoldRounds))
		nudge.MaxEstimateHoldRounds = &rounds
	}
	if settings.TierNudgeTokens != nil {
		tier := TierGrowthTokens{}
		if settings.TierNudgeTokens.T1 != nil {
			tier.T1 = settings.TierNudgeTokens.T1
		}
		if settings.TierNudgeTokens.T2 != nil {
			tier.T2 = settings.TierNudgeTokens.T2
		}
		if settings.TierNudgeTokens.T3 != nil {
			tier.T3 = settings.TierNudgeTokens.T3
		}
		if tier.T1 != nil || tier.T2 != nil || tier.T3 != nil {
			nudge.TierGrowthTokens = &tier
		}
	}
	tiers := base.Tiers
	if settings.Tiers != nil {
		tiers.Enabled = *settings.Tiers
	}
	absorb := base.Absorb
	if resolved := ResolveAbsorbSettings(settings.Absorb); resolved != nil {
		absorb = resolved
	}
	ccr := base.Ccr
	if settings.Ccr != nil {
		defaults := DefaultCcrConfig
		resolved := defaults
		resolved.Enabled = settings.Ccr.Enabled != nil && *settings.Ccr.Enabled
		if settings.Ccr.ToolName != nil {
			resolved.ToolName = *settings.Ccr.ToolName
		}
		if settings.Ccr.MinToolTokens != nil {
			resolved.MinToolTokens = int(*settings.Ccr.MinToolTokens)
		}
		if settings.Ccr.ExcludeTools != nil {
			resolved.ExcludeTools = append([]string{}, settings.Ccr.ExcludeTools...)
		} else {
			resolved.ExcludeTools = append([]string{}, defaults.ExcludeTools...)
		}
		if settings.Ccr.MaxHeadChars != nil {
			resolved.MaxHeadChars = int(*settings.Ccr.MaxHeadChars)
		}
		ccr = &resolved
	}
	preserveRecentMessages := base.PreserveRecentMessages
	if settings.PreserveRecentMessages != nil {
		preserveRecentMessages = *settings.PreserveRecentMessages
	}
	preserveRecentTokens := base.PreserveRecentTokens
	if settings.PreserveRecentTokens != nil {
		preserveRecentTokens = *settings.PreserveRecentTokens
	}
	minCompressRange := base.Compress.MinCompressRange
	if settings.MinCompressRangeChars != nil {
		minCompressRange = *settings.MinCompressRangeChars
	} else if settings.MinCompressRange != nil {
		minCompressRange = *settings.MinCompressRange
	}
	maxSummaryLength := base.Compress.MaxSummaryLength
	if settings.MaxSummaryLength != nil {
		maxSummaryLength = *settings.MaxSummaryLength
	}
	minSummaryLength := base.Compress.MinSummaryLength
	if settings.MinSummaryLength != nil {
		minSummaryLength = *settings.MinSummaryLength
	}
	protectedLatestTools := base.ProtectedLatestTools
	if settings.ProtectedLatestTools != nil {
		protectedLatestTools = append([]string{}, settings.ProtectedLatestTools...)
	}
	protectedTools := base.ProtectedTools
	if settings.ProtectedTools != nil {
		protectedTools = append([]string{}, settings.ProtectedTools...)
	}
	neverPreserve := base.NeverPreserveRecentTools
	if settings.NeverPreserveRecentTools != nil {
		neverPreserve = append([]string{}, settings.NeverPreserveRecentTools...)
	}
	preserveRecentTools := base.PreserveRecentTools
	if settings.PreserveRecentTools != nil {
		preserveRecentTools = append([]string{}, settings.PreserveRecentTools...)
	}
	externalSummary := baseExternalSummary
	if settings.ExternalSummary != nil {
		// Upstream expands provider/model references here. The chain parser is
		// out of scope for this port (see doc.go); the host-provided value is
		// carried through verbatim.
		externalSummary = settings.ExternalSummary
	}
	resolved := ResolvedKernelConfig{
		Config: Config{
			Tiers:                    tiers,
			Nudge:                    nudge,
			PromotionThreshold:       base.PromotionThreshold,
			Truncate:                 truncate,
			Compress:                 CompressValidationConfig{MinCompressRange: minCompressRange, MaxSummaryLength: maxSummaryLength, MinSummaryLength: minSummaryLength},
			ProtectedTools:           protectedTools,
			IsToolProtected:          base.IsToolProtected,
			IsCompressTool:           base.IsCompressTool,
			IsMessageProtected:       base.IsMessageProtected,
			MessagePathOf:            base.MessagePathOf,
			ProtectedLatestTools:     protectedLatestTools,
			NeverPreserveRecentTools: neverPreserve,
			PreserveRecentTools:      preserveRecentTools,
			PreserveRecentMessages:   preserveRecentMessages,
			PreserveRecentTokens:     preserveRecentTokens,
			ModelContextLimit:        limit,
			Absorb:                   absorb,
			BlockOps:                 base.BlockOps,
			Rules:                    base.Rules,
			Crush:                    base.Crush,
			Ccr:                      ccr,
			MessageFilters:           base.MessageFilters,
		},
		ExternalSummary: externalSummary,
	}
	if settings.BlockOps != nil {
		resolved.BlockOps = &BlockOpsConfig{Enabled: settings.BlockOps.Enabled != nil && *settings.BlockOps.Enabled}
	}
	if settings.Rules != nil {
		enabled := *settings.Rules
		resolved.Rules = &RulesConfig{Enabled: &enabled}
	}
	return resolved
}

// ResolveRequestConfig mirrors resolveRequestConfig: the pure half of the
// per-request config pipeline. Returns `base` wrapped unchanged when nothing is
// configured and the limit is unchanged (CCR is opt-in, so an unset ccr never
// forces a fresh config).
func ResolveRequestConfig(base Config, routes ProviderRoutes, embeddedURL *string, model string, native *int, globalCompress *CompressSettings, namedProviders map[string]NamedProviderRecipe) ResolvedKernelConfig {
	compress := ResolveCompress(routes, embeddedURL, &model, globalCompress)
	nativeLimit := base.ModelContextLimit
	if native != nil {
		nativeLimit = *native
	}
	limit := ResolveContextLimitValue(compress.ModelContextLimit, nativeLimit)
	if !HasCompressSettings(compress) && limit == base.ModelContextLimit {
		return ResolvedKernelConfig{Config: base}
	}
	return ApplyCompressSettings(base, limit, compress, namedProviders)
}

// ---------------------------------------------------------------------------
// Small JS-semantics helpers shared by the ported proxy layer.

// jsFloor mirrors Math.floor for finite values (Go's math.Floor agrees for
// floats; int conversion truncates toward zero, so negative fractions need
// the floor path).
func jsFloor(value float64) float64 {
	if value >= 0 {
		return float64(int64(value))
	}
	truncated := float64(int64(value))
	if truncated == value {
		return truncated
	}
	return truncated - 1
}

// parseJSNumber mirrors Number(text) for the config grammar: optional
// surrounding whitespace, digits, sign, decimal point and exponent; the empty
// string is 0. Returns false for syntax JS would turn into NaN.
func parseJSNumber(text string) (float64, bool) {
	trimmed := trimJSSpace(text)
	if trimmed == "" {
		return 0, true
	}
	index := 0
	if trimmed[index] == '+' || trimmed[index] == '-' {
		index++
	}
	digits := 0
	for index < len(trimmed) && trimmed[index] >= '0' && trimmed[index] <= '9' {
		index++
		digits++
	}
	if index < len(trimmed) && trimmed[index] == '.' {
		index++
		for index < len(trimmed) && trimmed[index] >= '0' && trimmed[index] <= '9' {
			index++
			digits++
		}
	}
	if digits == 0 {
		if trimJSSpace(trimmed) == "Infinity" || trimJSSpace(trimmed) == "+Infinity" {
			return math.Inf(1), true
		}
		if trimJSSpace(trimmed) == "-Infinity" {
			return math.Inf(-1), true
		}
		return 0, false
	}
	if index < len(trimmed) && (trimmed[index] == 'e' || trimmed[index] == 'E') {
		index++
		if index < len(trimmed) && (trimmed[index] == '+' || trimmed[index] == '-') {
			index++
		}
		expDigits := 0
		for index < len(trimmed) && trimmed[index] >= '0' && trimmed[index] <= '9' {
			index++
			expDigits++
		}
		if expDigits == 0 {
			return 0, false
		}
	}
	if index != len(trimmed) {
		return 0, false
	}
	number, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return 0, false
	}
	return number, true
}
