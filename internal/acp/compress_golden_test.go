package acp

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
)

type fixtureTierConfig struct {
	Enabled      bool `json:"enabled"`
	Tier2Trigger int  `json:"tier2Trigger"`
	Tier3Trigger int  `json:"tier3Trigger"`
}

type fixtureTierGrowthTokens struct {
	T1 *float64 `json:"t1"`
	T2 *float64 `json:"t2"`
	T3 *float64 `json:"t3"`
}

type fixtureNudgeConfig struct {
	MaxContextLimitPct            float64                  `json:"maxContextLimitPct"`
	MinContextLimitPct            float64                  `json:"minContextLimitPct"`
	Frequency                     int                      `json:"frequency"`
	IterationThreshold            int                      `json:"iterationThreshold"`
	Force                         string                   `json:"force"`
	GrowthRatio                   float64                  `json:"growthRatio"`
	GrowthFloor                   float64                  `json:"growthFloor"`
	GrowthCap                     float64                  `json:"growthCap"`
	MinGrowthFloor                float64                  `json:"minGrowthFloor"`
	MinGrowthRatio                float64                  `json:"minGrowthRatio"`
	EmergencyThresholdPct         float64                  `json:"emergencyThresholdPct"`
	Tier2GrowthMultiplier         float64                  `json:"tier2GrowthMultiplier"`
	TierGrowthTokens              *fixtureTierGrowthTokens `json:"tierGrowthTokens"`
	MinPressureBenefitTokens      *float64                 `json:"minPressureBenefitTokens"`
	RequireUsageSampleForPressure *bool                    `json:"requireUsageSampleForPressure"`
	MaxEstimateHoldRounds         *int                     `json:"maxEstimateHoldRounds"`
}

type fixtureConfig struct {
	Tiers                  fixtureTierConfig        `json:"tiers"`
	Nudge                  fixtureNudgeConfig       `json:"nudge"`
	PromotionThreshold     int                      `json:"promotionThreshold"`
	Truncate               TruncateConfig           `json:"truncate"`
	Compress               CompressValidationConfig `json:"compress"`
	ProtectedTools         []string                 `json:"protectedTools"`
	ProtectedLatestTools   []string                 `json:"protectedLatestTools"`
	PreserveRecentMessages int                      `json:"preserveRecentMessages"`
	PreserveRecentTokens   int                      `json:"preserveRecentTokens"`
	ModelContextLimit      int                      `json:"modelContextLimit"`
	Absorb                 *AbsorbConfig            `json:"absorb"`
	Rules                  *RulesConfig             `json:"rules"`
	Crush                  *CrushConfig             `json:"crush"`
	Ccr                    *CcrConfig               `json:"ccr"`
}

func (f fixtureConfig) toConfig() Config {
	config := Config{
		Tiers: TierConfig{
			Enabled:      f.Tiers.Enabled,
			Tier2Trigger: f.Tiers.Tier2Trigger,
			Tier3Trigger: f.Tiers.Tier3Trigger,
		},
		Nudge: NudgeConfig{
			MaxContextLimitPct:            f.Nudge.MaxContextLimitPct,
			MinContextLimitPct:            f.Nudge.MinContextLimitPct,
			Frequency:                     f.Nudge.Frequency,
			IterationThreshold:            f.Nudge.IterationThreshold,
			Force:                         NudgeForce(f.Nudge.Force),
			GrowthRatio:                   f.Nudge.GrowthRatio,
			GrowthFloor:                   f.Nudge.GrowthFloor,
			GrowthCap:                     f.Nudge.GrowthCap,
			MinGrowthFloor:                f.Nudge.MinGrowthFloor,
			MinGrowthRatio:                f.Nudge.MinGrowthRatio,
			EmergencyThresholdPct:         f.Nudge.EmergencyThresholdPct,
			Tier2GrowthMultiplier:         f.Nudge.Tier2GrowthMultiplier,
			MinPressureBenefitTokens:      f.Nudge.MinPressureBenefitTokens,
			RequireUsageSampleForPressure: f.Nudge.RequireUsageSampleForPressure,
			MaxEstimateHoldRounds:         f.Nudge.MaxEstimateHoldRounds,
		},
		PromotionThreshold:     f.PromotionThreshold,
		Truncate:               f.Truncate,
		Compress:               f.Compress,
		ProtectedTools:         f.ProtectedTools,
		ProtectedLatestTools:   f.ProtectedLatestTools,
		PreserveRecentMessages: f.PreserveRecentMessages,
		PreserveRecentTokens:   f.PreserveRecentTokens,
		ModelContextLimit:      f.ModelContextLimit,
		Absorb:                 f.Absorb,
		Rules:                  f.Rules,
		Crush:                  f.Crush,
		Ccr:                    f.Ccr,
	}
	if f.Nudge.TierGrowthTokens != nil {
		config.Nudge.TierGrowthTokens = &TierGrowthTokens{
			T1: f.Nudge.TierGrowthTokens.T1,
			T2: f.Nudge.TierGrowthTokens.T2,
			T3: f.Nudge.TierGrowthTokens.T3,
		}
	}
	return config
}

type fixtureStep struct {
	Kind             string                  `json:"kind"`
	Messages         []CoreMessage           `json:"messages"`
	AddBlocks        []*CompressionBlock     `json:"addBlocks"`
	TokenCount       int                     `json:"tokenCount"`
	TokenCountSource *string                 `json:"tokenCountSource"`
	RenderTags       *string                 `json:"renderTags"`
	Ranges           []ApplyCompressionRange `json:"ranges"`
	Expected         json.RawMessage         `json:"expected"`
}

type fixtureScenario struct {
	Name   string        `json:"name"`
	Config fixtureConfig `json:"config"`
	Steps  []fixtureStep `json:"steps"`
}

type promptFixture struct {
	CompressPhilosophy string `json:"compressPhilosophy"`
	HowToCompressRules string `json:"howToCompressRules"`
	Tier2DistillRules  string `json:"tier2DistillRules"`
	Tier3CondenseRules string `json:"tier3CondenseRules"`
}

type processTurnFixture struct {
	Now     int64 `json:"now"`
	Prompts struct {
		Defaults          promptFixture `json:"defaults"`
		LanguagePreserved promptFixture `json:"languagePreserved"`
	} `json:"prompts"`
	Scenarios []fixtureScenario `json:"scenarios"`
}

func decodeGeneric(t *testing.T, raw []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode fixture JSON: %v", err)
	}
	return value
}

func marshalGeneric(t *testing.T, value any) any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal Go value: %v", err)
	}
	return decodeGeneric(t, encoded)
}

func TestProcessTurnGoldenFixtureFromTypeScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/process_turn.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture processTurnFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	defaultPromptsWant := fixture.Prompts.Defaults
	if DefaultPrompts.CompressPhilosophy != defaultPromptsWant.CompressPhilosophy ||
		DefaultPrompts.HowToCompressRules != defaultPromptsWant.HowToCompressRules ||
		DefaultPrompts.Tier2DistillRules != defaultPromptsWant.Tier2DistillRules ||
		DefaultPrompts.Tier3CondenseRules != defaultPromptsWant.Tier3CondenseRules {
		t.Fatalf("DefaultPrompts do not match the upstream prompt constitution")
	}
	preserved, err := ResolvePrompts(nil, ResolvePromptsOptions{LanguagePreservation: true})
	if err != nil {
		t.Fatalf("ResolvePrompts: %v", err)
	}
	preservedWant := fixture.Prompts.LanguagePreserved
	if preserved.CompressPhilosophy != preservedWant.CompressPhilosophy ||
		preserved.HowToCompressRules != preservedWant.HowToCompressRules ||
		preserved.Tier2DistillRules != preservedWant.Tier2DistillRules ||
		preserved.Tier3CondenseRules != preservedWant.Tier3CondenseRules {
		t.Fatalf("language-preserved prompts do not match upstream")
	}
	for _, scenario := range fixture.Scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			config := scenario.Config.toConfig()
			core := CreateCore(Ports{Now: func() int64 { return fixture.Now }})
			state := CreateInitialState()
			var messages []CoreMessage
			var contentStore *MessageContentStore
			for index, step := range scenario.Steps {
				switch step.Kind {
				case "mutate":
					state = cloneState(state)
					state.Blocks = append(state.Blocks, step.AddBlocks...)
				case "processTurn":
					source := ""
					if step.TokenCountSource != nil {
						source = *step.TokenCountSource
					}
					strategy := RenderStrategy("")
					if step.RenderTags != nil {
						strategy = RenderStrategy(*step.RenderTags)
					}
					stepMessages := messages
					if step.Messages != nil {
						stepMessages = step.Messages
					}
					result := core.ProcessTurn(ProcessTurnInput{
						Messages:         stepMessages,
						State:            state,
						Config:           config,
						TokenCount:       step.TokenCount,
						TokenCountSource: source,
						RenderTags:       strategy,
						ContentStore:     contentStore,
					})
					messages = result.Messages
					state = result.State
					contentStore = result.ContentStore
					var expected struct {
						Messages          json.RawMessage `json:"messages"`
						State             json.RawMessage `json:"state"`
						Nudge             json.RawMessage `json:"nudge"`
						RenderedNudge     json.RawMessage `json:"renderedNudge"`
						TerminalEscape    json.RawMessage `json:"terminalEscape"`
						TruncationSkipped json.RawMessage `json:"truncationSkipped"`
					}
					if err := json.Unmarshal(step.Expected, &expected); err != nil {
						t.Fatalf("step %d expected: %v", index, err)
					}
					var renderedNudge any
					if result.Nudge != nil {
						plain := RenderNudgeText(result.Nudge, nil, NudgePromptSections{}, "")
						anthropic := RenderNudgeText(result.Nudge, nil, NudgePromptSections{}, NudgeProtocolAnthropic)
						renderedNudge = map[string]any{
							"plain":          map[string]any{"voice": string(plain.Voice), "text": plain.Text},
							"anthropic":      map[string]any{"voice": string(anthropic.Voice), "text": anthropic.Text},
							"emergencyVoice": renderedNudgeVoice(result.Nudge),
						}
					}
					got := map[string]any{
						"messages":          marshalGeneric(t, result.Messages),
						"renderedNudge":     renderedNudge,
						"state":             marshalGeneric(t, result.State),
						"nudge":             marshalGeneric(t, result.Nudge),
						"terminalEscape":    marshalGeneric(t, result.TerminalEscape),
						"truncationSkipped": nullableString(result.TruncationSkipped),
					}
					want := map[string]any{
						"messages":          decodeGeneric(t, expected.Messages),
						"state":             decodeGeneric(t, expected.State),
						"nudge":             decodeGeneric(t, expected.Nudge),
						"renderedNudge":     decodeGeneric(t, expected.RenderedNudge),
						"terminalEscape":    decodeGeneric(t, expected.TerminalEscape),
						"truncationSkipped": decodeGeneric(t, expected.TruncationSkipped),
					}
					if !reflect.DeepEqual(got, want) {
						gotJSON, _ := json.MarshalIndent(got, "", "  ")
						wantJSON, _ := json.MarshalIndent(want, "", "  ")
						t.Fatalf("step %d processTurn mismatch\n--- got ---\n%s\n--- want ---\n%s", index, gotJSON, wantJSON)
					}
				case "applyCompression":
					result := core.ApplyCompression(ApplyCompressionInput{
						Ranges:   step.Ranges,
						Messages: messages,
						State:    state,
						Config:   config,
					})
					state = result.State
					got := marshalGeneric(t, result)
					want := decodeGeneric(t, step.Expected)
					if !reflect.DeepEqual(got, want) {
						gotJSON, _ := json.MarshalIndent(got, "", "  ")
						wantJSON, _ := json.MarshalIndent(want, "", "  ")
						t.Fatalf("step %d applyCompression mismatch\n--- got ---\n%s\n--- want ---\n%s", index, gotJSON, wantJSON)
					}
				default:
					t.Fatalf("step %d: unsupported kind %q", index, step.Kind)
				}
			}
		})
	}
}

func renderedNudgeVoice(decision *NudgeDecision) string {
	return string(RenderNudgeText(decision, nil, NudgePromptSections{}, "").Voice)
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

var _ = fmt.Sprintf
