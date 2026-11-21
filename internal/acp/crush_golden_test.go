package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/crush.ts with node --import tsx (see
// testdata/gen/crush.mts). countTokens is the upstream defaultCountTokens in
// every scenario, which is what the Go tests pass as CountTokens.
type crushGoldenFixture struct {
	Classify []struct {
		Name     string `json:"name"`
		Input    string `json:"input"`
		Expected string `json:"expected"`
	} `json:"classify"`
	CrushJSON []struct {
		Name     string  `json:"name"`
		Input    string  `json:"input"`
		Expected *string `json:"expected"`
	} `json:"crushJson"`
	CrushCode []struct {
		Name     string  `json:"name"`
		Input    string  `json:"input"`
		Expected *string `json:"expected"`
	} `json:"crushCode"`
	CrushLog []struct {
		Name     string  `json:"name"`
		Input    string  `json:"input"`
		Expected *string `json:"expected"`
	} `json:"crushLog"`
	CrushText []struct {
		Name     string       `json:"name"`
		Input    string       `json:"input"`
		Expected *CrushOutput `json:"expected"`
		Options  struct {
			MinReduction *float64   `json:"minReduction"`
			Meta         *CrushMeta `json:"meta"`
			PluginMode   string     `json:"pluginMode"`
		} `json:"options"`
	} `json:"crushText"`
	Evaluate []struct {
		Name  string `json:"name"`
		Input struct {
			Text              string       `json:"text"`
			Absorb            AbsorbConfig `json:"absorb"`
			Crush             CrushConfig  `json:"crush"`
			TokenCount        int          `json:"tokenCount"`
			ModelContextLimit int          `json:"modelContextLimit"`
			Meta              *CrushMeta   `json:"meta"`
		} `json:"input"`
		Expected CrushEvaluation `json:"expected"`
	} `json:"evaluate"`
	Apply []struct {
		Name       string           `json:"name"`
		Messages   []CoreMessage    `json:"messages"`
		Config     fixtureConfig    `json:"config"`
		TokenCount int              `json:"tokenCount"`
		Expected   ApplyCrushResult `json:"expected"`
	} `json:"apply"`
	Plugins struct {
		Builtin         []CrushPluginInfo `json:"builtin"`
		AfterRegister   []CrushPluginInfo `json:"afterRegister"`
		AfterReplace    []CrushPluginInfo `json:"afterReplace"`
		AfterUnregister []CrushPluginInfo `json:"afterUnregister"`
		AfterReset      []CrushPluginInfo `json:"afterReset"`
	} `json:"plugins"`
}

func loadCrushGolden(t *testing.T) crushGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/crush.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture crushGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Classify) == 0 || len(fixture.CrushJSON) == 0 || len(fixture.CrushCode) == 0 ||
		len(fixture.CrushLog) == 0 || len(fixture.CrushText) == 0 || len(fixture.Evaluate) == 0 ||
		len(fixture.Apply) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func requireJSONEqual(t *testing.T, name string, got, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s: marshal got: %v", name, err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("%s: marshal want: %v", name, err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s:\n got %s\nwant %s", name, gotJSON, wantJSON)
	}
}

func TestClassifyCrushTextGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).Classify {
		if got := ClassifyCrushText(test.Input); string(got) != test.Expected {
			t.Fatalf("%s: got %q, want %q", test.Name, got, test.Expected)
		}
	}
}

func TestCrushJSONGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).CrushJSON {
		got := CrushJSON(test.Input)
		if !equalOptionalString(got, test.Expected) {
			t.Fatalf("%s:\n got %v\nwant %v", test.Name, printableOptional(got), printableOptional(test.Expected))
		}
	}
}

func TestCrushCodeGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).CrushCode {
		got := CrushCode(test.Input)
		if !equalOptionalString(got, test.Expected) {
			t.Fatalf("%s:\n got %v\nwant %v", test.Name, printableOptional(got), printableOptional(test.Expected))
		}
	}
}

func TestCrushLogGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).CrushLog {
		got := CrushLog(test.Input)
		if !equalOptionalString(got, test.Expected) {
			t.Fatalf("%s:\n got %v\nwant %v", test.Name, printableOptional(got), printableOptional(test.Expected))
		}
	}
}

func crushPluginsForMode(mode string) []CrushPluginDef {
	switch mode {
	case "identity":
		return []CrushPluginDef{{
			ID:    "identity",
			Kinds: []CrushKind{CrushKindJSON},
			Run: func(text string, _ CrushMeta) *CrushPluginResult {
				return &CrushPluginResult{Text: text}
			},
		}}
	case "thrower+json":
		return []CrushPluginDef{{
			ID:    "thrower",
			Kinds: []CrushKind{CrushKindJSON},
			Run: func(string, CrushMeta) *CrushPluginResult {
				panic("boom")
			},
		}, JSONFoldPlugin}
	case "code-only+json":
		return []CrushPluginDef{{
			ID:    "code-only",
			Kinds: []CrushKind{CrushKindCode},
			Run:   JSONFoldPlugin.Run,
		}, JSONFoldPlugin}
	default:
		return nil
	}
}

func TestCrushTextGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).CrushText {
		options := CrushOptions{
			CountTokens: DefaultCountTokens,
			Plugins:     crushPluginsForMode(test.Options.PluginMode),
		}
		if test.Options.MinReduction != nil {
			value := *test.Options.MinReduction
			options.MinReduction = &value
		}
		if test.Options.Meta != nil {
			options.Meta = *test.Options.Meta
		}
		got := CrushText(test.Input, options)
		requireJSONEqual(t, test.Name, got, test.Expected)
	}
}

func TestEvaluateToolResultGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).Evaluate {
		input := EvaluateCrushInput{
			Text:              test.Input.Text,
			Absorb:            test.Input.Absorb,
			Crush:             test.Input.Crush,
			TokenCount:        test.Input.TokenCount,
			ModelContextLimit: test.Input.ModelContextLimit,
			CountTokens:       DefaultCountTokens,
		}
		if test.Input.Meta != nil {
			input.Meta = *test.Input.Meta
		}
		requireJSONEqual(t, test.Name, EvaluateToolResult(input), test.Expected)
	}
}

func TestApplyCrushToMessagesGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCrushGolden(t).Apply {
		config := test.Config.toConfig()
		got := ApplyCrushToMessages(test.Messages, config, test.TokenCount, DefaultCountTokens)
		requireJSONEqual(t, test.Name, got, test.Expected)
	}
}

func TestCrushPluginRegistryGoldenFromTypeScript(t *testing.T) {
	fixture := loadCrushGolden(t).Plugins
	ResetCrushPlugins()
	if !reflect.DeepEqual(ListCrushPlugins(), fixture.Builtin) {
		t.Fatalf("builtin = %#v, want %#v", ListCrushPlugins(), fixture.Builtin)
	}
	RegisterCrushPlugin(CrushPluginDef{ID: "a-host", Kinds: []CrushKind{CrushKindJSON}})
	RegisterCrushPlugin(CrushPluginDef{ID: "b-host", Kinds: []CrushKind{CrushKindLog}})
	if !reflect.DeepEqual(ListCrushPlugins(), fixture.AfterRegister) {
		t.Fatalf("after register = %#v, want %#v", ListCrushPlugins(), fixture.AfterRegister)
	}
	RegisterCrushPlugin(CrushPluginDef{ID: "json-fold", Kinds: []CrushKind{CrushKindJSON}})
	if !reflect.DeepEqual(ListCrushPlugins(), fixture.AfterReplace) {
		t.Fatalf("after replace = %#v, want %#v", ListCrushPlugins(), fixture.AfterReplace)
	}
	UnregisterCrushPlugin("a-host")
	if !reflect.DeepEqual(ListCrushPlugins(), fixture.AfterUnregister) {
		t.Fatalf("after unregister = %#v, want %#v", ListCrushPlugins(), fixture.AfterUnregister)
	}
	ResetCrushPlugins()
	if !reflect.DeepEqual(ListCrushPlugins(), fixture.AfterReset) {
		t.Fatalf("after reset = %#v, want %#v", ListCrushPlugins(), fixture.AfterReset)
	}
}

func equalOptionalString(got, want *string) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func printableOptional(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}
