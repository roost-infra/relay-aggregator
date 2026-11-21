package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

type parseFixtureCase struct {
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"input"`
	CallID *string         `json:"callId"`
	Result json.RawMessage `json:"result"`
}

type legacyFixtureCase struct {
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	CallID   *string         `json:"callId"`
	Warnings []string        `json:"warnings"`
	Result   json.RawMessage `json:"result"`
}

type placementFixture struct {
	Existing string `json:"existing"`
	Block    string `json:"block"`
}

func decodeInputOrdered(t *testing.T, raw []byte) any {
	t.Helper()
	value, ok := parseJSJSON(string(raw))
	if !ok {
		t.Fatalf("decode fixture input: %s", string(raw))
	}
	return value
}

func TestParseCompressInputGoldenFromTypeScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_tools.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture struct {
		Parse  []parseFixtureCase  `json:"parse"`
		Legacy []legacyFixtureCase `json:"legacy"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	for _, testCase := range fixture.Parse {
		t.Run("parse/"+testCase.Name, func(t *testing.T) {
			result := ParseCompressArgs(decodeInputOrdered(t, testCase.Input), testCase.CallID)
			got := marshalGeneric(t, result)
			want := decodeGeneric(t, testCase.Result)
			if !reflect.DeepEqual(got, want) {
				gotJSON, _ := json.MarshalIndent(got, "", "  ")
				wantJSON, _ := json.MarshalIndent(want, "", "  ")
				t.Fatalf("mismatch\n--- got ---\n%s\n--- want ---\n%s", gotJSON, wantJSON)
			}
		})
	}
	for _, testCase := range fixture.Legacy {
		t.Run("legacy/"+testCase.Name, func(t *testing.T) {
			warnings := make([]string, 0)
			result := ParseCompressInput(decodeInputOrdered(t, testCase.Input), testCase.CallID, func(message string) {
				warnings = append(warnings, message)
			})
			gotResult := marshalGeneric(t, result)
			wantResult := decodeGeneric(t, testCase.Result)
			if !reflect.DeepEqual(gotResult, wantResult) {
				gotJSON, _ := json.MarshalIndent(gotResult, "", "  ")
				wantJSON, _ := json.MarshalIndent(wantResult, "", "  ")
				t.Fatalf("result mismatch\n--- got ---\n%s\n--- want ---\n%s", gotJSON, wantJSON)
			}
			if len(warnings) != len(testCase.Warnings) {
				t.Fatalf("warnings = %v, want %v", warnings, testCase.Warnings)
			}
			for i := range warnings {
				if warnings[i] != testCase.Warnings[i] {
					t.Fatalf("warning %d = %q, want %q", i, warnings[i], testCase.Warnings[i])
				}
			}
		})
	}
}

func TestCompressToolsPromptsGoldenFromTypeScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_tools.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture struct {
		Prompts struct {
			Function         string `json:"function"`
			Text             string `json:"text"`
			Hybrid           string `json:"hybrid"`
			Overridden       string `json:"overridden"`
			BlockOpsFunction string `json:"blockOpsFunction"`
			BlockOpsHybrid   string `json:"blockOpsHybrid"`
		} `json:"prompts"`
		ToolSchemas struct {
			Parameters json.RawMessage `json:"parameters"`
			Tool       json.RawMessage `json:"tool"`
		} `json:"toolSchemas"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if got := BuildCompressSystemPrompt(nil, nil); got != fixture.Prompts.Function {
		t.Fatalf("function prompt mismatch\n--- got ---\n%s\n--- want ---\n%s", got, fixture.Prompts.Function)
	}
	if got := BuildCompressTextSystemPrompt(nil, nil); got != fixture.Prompts.Text {
		t.Fatalf("text prompt mismatch\n--- got ---\n%s\n--- want ---\n%s", got, fixture.Prompts.Text)
	}
	if got := BuildCompressHybridSystemPrompt(nil, nil); got != fixture.Prompts.Hybrid {
		t.Fatalf("hybrid prompt mismatch\n--- got ---\n%s\n--- want ---\n%s", got, fixture.Prompts.Hybrid)
	}
	override := CompressPromptSections{
		"tools":              {Present: true, Text: "CUSTOM TOOLS"},
		"summariesInContext": {Present: true, Null: true},
		"textTools":          {Present: true, Text: "CUSTOM TEXT TOOLS"},
	}
	if got := BuildCompressSystemPrompt(nil, override); got != fixture.Prompts.Overridden {
		t.Fatalf("overridden prompt mismatch\n--- got ---\n%s\n--- want ---\n%s", got, fixture.Prompts.Overridden)
	}
	if got := BuildBlockOpsSystemPrompt("function"); got != fixture.Prompts.BlockOpsFunction {
		t.Fatalf("block ops function prompt mismatch")
	}
	if got := BuildBlockOpsSystemPrompt("hybrid"); got != fixture.Prompts.BlockOpsHybrid {
		t.Fatalf("block ops hybrid prompt mismatch")
	}
	if !reflect.DeepEqual(marshalGeneric(t, CompressParameters), decodeGeneric(t, fixture.ToolSchemas.Parameters)) {
		t.Fatalf("COMPRESS_PARAMETERS mismatch")
	}
	if !reflect.DeepEqual(marshalGeneric(t, CompressTool), decodeGeneric(t, fixture.ToolSchemas.Tool)) {
		t.Fatalf("COMPRESS_TOOL mismatch")
	}
}

func TestOutputSteeringGoldenFromTypeScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_tools.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture struct {
		Steering struct {
			Classify []struct {
				Messages []StructuralMessage `json:"messages"`
				Expected TurnKind            `json:"expected"`
			} `json:"classify"`
			Steering []struct {
				Level    int     `json:"level"`
				Expected *string `json:"expected"`
			} `json:"steering"`
			Placements []struct {
				Existing string          `json:"existing"`
				Block    string          `json:"block"`
				Result   json.RawMessage `json:"result"`
			} `json:"placements"`
			Effort []struct {
				Current any             `json:"current"`
				Floor   string          `json:"floor"`
				Result  json.RawMessage `json:"result"`
			} `json:"effort"`
			Verbosity []struct {
				Present bool            `json:"present"`
				Value   any             `json:"value"`
				Result  json.RawMessage `json:"result"`
			} `json:"verbosity"`
			Configs []struct {
				Value  any             `json:"value"`
				Result json.RawMessage `json:"result"`
			} `json:"configs"`
			Decisions []struct {
				Config   OutputSteeringConfig `json:"config"`
				Messages []StructuralMessage  `json:"messages"`
				Result   json.RawMessage      `json:"result"`
			} `json:"decisions"`
		} `json:"steering"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	for _, testCase := range fixture.Steering.Classify {
		if got := ClassifyTurn(testCase.Messages); got != testCase.Expected {
			t.Fatalf("classifyTurn = %q, want %q (messages %+v)", got, testCase.Expected, testCase.Messages)
		}
	}
	for _, testCase := range fixture.Steering.Steering {
		got, ok := RenderSteeringBlock(testCase.Level, "")
		if testCase.Expected == nil {
			if ok {
				t.Fatalf("renderSteeringBlock(%d) = %q, want null", testCase.Level, got)
			}
			continue
		}
		if !ok || got != *testCase.Expected {
			t.Fatalf("renderSteeringBlock(%d) = (%q,%v), want %q", testCase.Level, got, ok, *testCase.Expected)
		}
	}
	for _, testCase := range fixture.Steering.Placements {
		got := marshalGeneric(t, ApplySteeringToPrompt(testCase.Existing, testCase.Block, ""))
		want := decodeGeneric(t, testCase.Result)
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.MarshalIndent(got, "", "  ")
			wantJSON, _ := json.MarshalIndent(want, "", "  ")
			t.Fatalf("placement mismatch\n--- got ---\n%s\n--- want ---\n%s", gotJSON, wantJSON)
		}
	}
	for _, testCase := range fixture.Steering.Effort {
		current := testCase.Current
		if number, ok := current.(float64); ok {
			current = int(number)
		}
		value, ok := ClampEffortToFloor(current, testCase.Floor)
		var got any
		if ok {
			got = value
		}
		want := decodeGeneric(t, testCase.Result)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("clampEffortToFloor(%v) = %v, want %v", testCase.Current, got, want)
		}
	}
	for _, testCase := range fixture.Steering.Verbosity {
		level, warning := ResolveVerbosityLevel(testCase.Value)
		gotValue := map[string]any{"level": level}
		if warning != nil {
			gotValue["warning"] = *warning
		}
		got := marshalGeneric(t, gotValue)
		want := decodeGeneric(t, testCase.Result)
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.MarshalIndent(got, "", "  ")
			wantJSON, _ := json.MarshalIndent(want, "", "  ")
			t.Fatalf("resolveVerbosityLevel(%v) mismatch\n--- got ---\n%s\n--- want ---\n%s", testCase.Value, gotJSON, wantJSON)
		}
	}
	for _, testCase := range fixture.Steering.Configs {
		config, warnings := ResolveOutputSteeringConfig(testCase.Value)
		got := marshalGeneric(t, map[string]any{
			"config":   config,
			"warnings": warnings,
		})
		want := decodeGeneric(t, testCase.Result)
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.MarshalIndent(got, "", "  ")
			wantJSON, _ := json.MarshalIndent(want, "", "  ")
			t.Fatalf("resolveOutputSteeringConfig(%v) mismatch\n--- got ---\n%s\n--- want ---\n%s", testCase.Value, gotJSON, wantJSON)
		}
	}
	for _, testCase := range fixture.Steering.Decisions {
		got := marshalGeneric(t, DecideOutputSteering(testCase.Messages, testCase.Config))
		want := decodeGeneric(t, testCase.Result)
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.MarshalIndent(got, "", "  ")
			wantJSON, _ := json.MarshalIndent(want, "", "  ")
			t.Fatalf("decideOutputSteering mismatch\n--- got ---\n%s\n--- want ---\n%s", gotJSON, wantJSON)
		}
	}
}

func TestRenderNudgeTextGoldenFromTypeScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_tools.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture struct {
		NudgeText []struct {
			Name     string        `json:"name"`
			Decision NudgeDecision `json:"decision"`
			Variants []struct {
				Label  string `json:"label"`
				Result struct {
					Voice string `json:"voice"`
					Text  string `json:"text"`
				} `json:"result"`
			} `json:"variants"`
		} `json:"nudgeText"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	custom := NudgePromptSections{
		EfficiencyNote:  stringPtr("EFFICIENCY HEAD"),
		EmergencyHeader: stringPtr("EMERGENCY HEAD"),
		T2Guidance:      stringPtr("G2 GUIDANCE"),
		T3Guidance:      stringPtr("G3 GUIDANCE"),
	}
	for _, testCase := range fixture.NudgeText {
		decision := testCase.Decision
		for _, variant := range testCase.Variants {
			var rendered RenderedNudge
			switch variant.Label {
			case "plain":
				rendered = RenderNudgeText(&decision, nil, NudgePromptSections{}, "")
			case "anthropic":
				rendered = RenderNudgeText(&decision, nil, NudgePromptSections{}, NudgeProtocolAnthropic)
			case "customSections":
				rendered = RenderNudgeText(&decision, nil, custom, "")
			default:
				t.Fatalf("%s: unknown variant %q", testCase.Name, variant.Label)
			}
			if string(rendered.Voice) != variant.Result.Voice || rendered.Text != variant.Result.Text {
				gotJSON, _ := json.MarshalIndent(map[string]any{"voice": rendered.Voice, "text": rendered.Text}, "", "  ")
				wantJSON, _ := json.MarshalIndent(variant.Result, "", "  ")
				t.Fatalf("%s/%s mismatch\n--- got ---\n%s\n--- want ---\n%s", testCase.Name, variant.Label, gotJSON, wantJSON)
			}
		}
	}
}
