package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from the billion-context proxy with node --import tsx
// (testdata/gen/compress_settings.mts). The resolved kernel Config carries no
// camelCase JSON tags in this port, so the fixture ships an explicit view of
// the fields applyCompressSettings maps.

type compressViewFixture struct {
	ModelContextLimit *float64 `json:"modelContextLimit"`
	Nudge             struct {
		MaxContextLimitPct            *float64 `json:"maxContextLimitPct"`
		EmergencyThresholdPct         *float64 `json:"emergencyThresholdPct"`
		GrowthFloor                   *float64 `json:"growthFloor"`
		GrowthCap                     *float64 `json:"growthCap"`
		MinPressureBenefitTokens      *float64 `json:"minPressureBenefitTokens"`
		RequireUsageSampleForPressure *bool    `json:"requireUsageSampleForPressure"`
		MaxEstimateHoldRounds         *int     `json:"maxEstimateHoldRounds"`
		TierGrowthTokens              *struct {
			T1 *float64 `json:"t1"`
			T2 *float64 `json:"t2"`
			T3 *float64 `json:"t3"`
		} `json:"tierGrowthTokens"`
	} `json:"nudge"`
	Truncate struct {
		Threshold *float64 `json:"threshold"`
	} `json:"truncate"`
	Compress struct {
		MinCompressRange *int `json:"minCompressRange"`
		MaxSummaryLength *int `json:"maxSummaryLength"`
		MinSummaryLength *int `json:"minSummaryLength"`
	} `json:"compress"`
	Tiers struct {
		Enabled *bool `json:"enabled"`
	} `json:"tiers"`
	PreserveRecentMessages   *int               `json:"preserveRecentMessages"`
	PreserveRecentTokens     *int               `json:"preserveRecentTokens"`
	ProtectedTools           *[]string          `json:"protectedTools"`
	ProtectedLatestTools     *[]string          `json:"protectedLatestTools"`
	NeverPreserveRecentTools *[]string          `json:"neverPreserveRecentTools"`
	PreserveRecentTools      *[]string          `json:"preserveRecentTools"`
	Absorb                   *absorbViewFixture `json:"absorb"`
	Ccr                      *ccrViewFixture    `json:"ccr"`
	BlockOps                 *struct {
		Enabled *bool `json:"enabled"`
	} `json:"blockOps"`
	Rules *struct {
		Enabled *bool `json:"enabled"`
	} `json:"rules"`
}

type absorbViewFixture struct {
	Enabled             *bool     `json:"enabled"`
	ToolName            *string   `json:"toolName"`
	MinToolTokens       *int      `json:"minToolTokens"`
	ContextThresholdPct *float64  `json:"contextThresholdPct"`
	ExcludeTools        *[]string `json:"excludeTools"`
	MediaOnly           *bool     `json:"mediaOnly"`
}

type ccrViewFixture struct {
	Enabled       *bool     `json:"enabled"`
	ToolName      *string   `json:"toolName"`
	MinToolTokens *int      `json:"minToolTokens"`
	ExcludeTools  *[]string `json:"excludeTools"`
	MaxHeadChars  *int      `json:"maxHeadChars"`
}

func viewOfResolved(config ResolvedKernelConfig) compressViewFixture {
	view := compressViewFixture{}
	view.ModelContextLimit = floatPtr(float64(config.ModelContextLimit))
	nudge := config.Nudge
	view.Nudge.MaxContextLimitPct = floatPtr(nudge.MaxContextLimitPct)
	view.Nudge.EmergencyThresholdPct = floatPtr(nudge.EmergencyThresholdPct)
	view.Nudge.GrowthFloor = floatPtr(nudge.GrowthFloor)
	view.Nudge.GrowthCap = floatPtr(nudge.GrowthCap)
	view.Nudge.MinPressureBenefitTokens = nudge.MinPressureBenefitTokens
	view.Nudge.RequireUsageSampleForPressure = nudge.RequireUsageSampleForPressure
	view.Nudge.MaxEstimateHoldRounds = nudge.MaxEstimateHoldRounds
	if nudge.TierGrowthTokens != nil {
		view.Nudge.TierGrowthTokens = &struct {
			T1 *float64 `json:"t1"`
			T2 *float64 `json:"t2"`
			T3 *float64 `json:"t3"`
		}{T1: nudge.TierGrowthTokens.T1, T2: nudge.TierGrowthTokens.T2, T3: nudge.TierGrowthTokens.T3}
	}
	view.Truncate.Threshold = floatPtr(config.Truncate.Threshold)
	view.Compress.MinCompressRange = intPtrValue(config.Compress.MinCompressRange)
	view.Compress.MaxSummaryLength = intPtrValue(config.Compress.MaxSummaryLength)
	view.Compress.MinSummaryLength = intPtrValue(config.Compress.MinSummaryLength)
	view.Tiers.Enabled = boolPtrValue(config.Tiers.Enabled)
	view.PreserveRecentMessages = intPtrValue(config.PreserveRecentMessages)
	view.PreserveRecentTokens = intPtrValue(config.PreserveRecentTokens)
	view.ProtectedTools = stringSlicePtr(config.ProtectedTools)
	view.ProtectedLatestTools = stringSlicePtr(config.ProtectedLatestTools)
	view.NeverPreserveRecentTools = stringSlicePtr(config.NeverPreserveRecentTools)
	view.PreserveRecentTools = stringSlicePtr(config.PreserveRecentTools)
	if config.Absorb != nil {
		view.Absorb = &absorbViewFixture{
			Enabled:             boolPtrValue(config.Absorb.Enabled),
			ToolName:            stringPtrValue(config.Absorb.ToolName),
			MinToolTokens:       intPtrValue(config.Absorb.MinToolTokens),
			ContextThresholdPct: floatPtr(config.Absorb.ContextThresholdPct),
			ExcludeTools:        stringSlicePtr(config.Absorb.ExcludeTools),
			MediaOnly:           config.Absorb.MediaOnly,
		}
	}
	if config.Ccr != nil {
		view.Ccr = &ccrViewFixture{
			Enabled:       boolPtrValue(config.Ccr.Enabled),
			ToolName:      stringPtrValue(config.Ccr.ToolName),
			MinToolTokens: intPtrValue(config.Ccr.MinToolTokens),
			ExcludeTools:  stringSlicePtr(config.Ccr.ExcludeTools),
			MaxHeadChars:  intPtrValue(config.Ccr.MaxHeadChars),
		}
	}
	if config.BlockOps != nil {
		view.BlockOps = &struct {
			Enabled *bool `json:"enabled"`
		}{Enabled: boolPtrValue(config.BlockOps.Enabled)}
	}
	if config.Rules != nil {
		view.Rules = &struct {
			Enabled *bool `json:"enabled"`
		}{Enabled: config.Rules.Enabled}
	}
	return view
}

func floatPtr(value float64) *float64 { return &value }
func intPtrValue(value int) *int      { return &value }
func boolPtrValue(value bool) *bool   { return &value }
func stringPtrValue(value string) *string {
	return &value
}
func stringSlicePtr(values []string) *[]string {
	if values == nil {
		return nil
	}
	copied := append([]string{}, values...)
	return &copied
}

func numberOrStringOf(raw any) *NumberOrString {
	switch typed := raw.(type) {
	case nil:
		return nil
	case float64:
		return NumOrStr(typed)
	case string:
		return StringOrStr(typed)
	}
	return nil
}

func TestCompressSettingsGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/compress_settings.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ContextLimits []struct {
			Name     string `json:"name"`
			Raw      any    `json:"raw"`
			Native   int    `json:"native"`
			Expected int    `json:"expected"`
		} `json:"contextLimits"`
		Merges []struct {
			Name        string            `json:"name"`
			Global      *CompressSettings `json:"global"`
			Provider    *CompressSettings `json:"provider"`
			Model       *CompressSettings `json:"model"`
			Merged      CompressSettings  `json:"merged"`
			HasSettings bool              `json:"hasSettings"`
		} `json:"merges"`
		CompressResolution []struct {
			Name     string            `json:"name"`
			Routes   ProviderRoutes    `json:"routes"`
			URL      string            `json:"url"`
			Model    string            `json:"model"`
			Global   *CompressSettings `json:"global"`
			Resolved CompressSettings  `json:"resolved"`
		} `json:"compressResolution"`
		ApplyCases []struct {
			Name     string              `json:"name"`
			Limit    int                 `json:"limit"`
			Settings CompressSettings    `json:"settings"`
			View     compressViewFixture `json:"view"`
			Prompts  *struct {
				CompressPhilosophy string `json:"compressPhilosophy"`
				HowToCompressRules string `json:"howToCompressRules"`
				Tier2DistillRules  string `json:"tier2DistillRules"`
				Tier3CondenseRules string `json:"tier3CondenseRules"`
			} `json:"prompts"`
		} `json:"applyCases"`
		RequestConfigs []struct {
			Name   string              `json:"name"`
			Routes ProviderRoutes      `json:"routes"`
			URL    string              `json:"url"`
			Model  string              `json:"model"`
			Native *int                `json:"native"`
			Global *CompressSettings   `json:"global"`
			View   compressViewFixture `json:"view"`
		} `json:"requestConfigs"`
		AbsorbResolution []struct {
			Name     string          `json:"name"`
			Settings *AbsorbSettings `json:"settings"`
			Resolved *AbsorbConfig   `json:"resolved"`
		} `json:"absorbResolution"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}

	for _, test := range fixture.ContextLimits {
		got := ResolveContextLimitValue(numberOrStringOf(test.Raw), test.Native)
		if got != test.Expected {
			t.Fatalf("%s: ResolveContextLimitValue = %d, want %d", test.Name, got, test.Expected)
		}
	}

	for _, test := range fixture.Merges {
		got := MergeCompress(test.Global, test.Provider, test.Model)
		if !reflect.DeepEqual(got, test.Merged) {
			t.Fatalf("%s: MergeCompress = %+v, want %+v", test.Name, got, test.Merged)
		}
		if has := HasCompressSettings(got); has != test.HasSettings {
			t.Fatalf("%s: HasCompressSettings = %v, want %v", test.Name, has, test.HasSettings)
		}
	}

	for _, test := range fixture.CompressResolution {
		url := test.URL
		model := test.Model
		got := ResolveCompress(test.Routes, &url, &model, test.Global)
		if !reflect.DeepEqual(got, test.Resolved) {
			t.Fatalf("%s: ResolveCompress = %+v, want %+v", test.Name, got, test.Resolved)
		}
	}

	for _, test := range fixture.ApplyCases {
		base := DefaultConfig(100000, ConfigOverrides{})
		got := ApplyCompressSettings(base, test.Limit, test.Settings, nil)
		if view := viewOfResolved(got); !reflect.DeepEqual(view, test.View) {
			t.Fatalf("%s: config view = %+v, want %+v", test.Name, view, test.View)
		}
		if test.Prompts != nil {
			prompts := ResolveCompressPrompts(test.Settings, nil)
			if prompts.CompressPhilosophy != test.Prompts.CompressPhilosophy ||
				prompts.HowToCompressRules != test.Prompts.HowToCompressRules ||
				prompts.Tier2DistillRules != test.Prompts.Tier2DistillRules ||
				prompts.Tier3CondenseRules != test.Prompts.Tier3CondenseRules {
				t.Fatalf("%s: ResolveCompressPrompts = %+v, want %+v", test.Name, prompts, *test.Prompts)
			}
		}
	}

	for _, test := range fixture.RequestConfigs {
		base := DefaultConfig(100000, ConfigOverrides{})
		url := test.URL
		got := ResolveRequestConfig(base, test.Routes, &url, test.Model, test.Native, test.Global, nil)
		if view := viewOfResolved(got); !reflect.DeepEqual(view, test.View) {
			t.Fatalf("%s: ResolveRequestConfig view = %+v, want %+v", test.Name, view, test.View)
		}
	}

	for _, test := range fixture.AbsorbResolution {
		got := ResolveAbsorbSettings(test.Settings)
		if !reflect.DeepEqual(got, test.Resolved) {
			t.Fatalf("%s: ResolveAbsorbSettings = %+v, want %+v", test.Name, got, test.Resolved)
		}
	}
}

func TestResolveCompressPromptsRequiresAck(t *testing.T) {
	warnedPromptsRisk = false
	settings := CompressSettings{Prompts: map[string]string{"compressPhilosophy": "x"}}
	got := ResolveCompressPrompts(settings, nil)
	if !reflect.DeepEqual(got, DefaultPrompts) {
		t.Fatal("unacknowledged prompts must resolve to the kernel defaults")
	}
	ack := true
	settings.AcknowledgePromptsRisk = &ack
	got = ResolveCompressPrompts(settings, nil)
	if got.CompressPhilosophy != "x" {
		t.Fatalf("acknowledged override not applied: %+v", got)
	}
}
