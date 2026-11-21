package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/rules.ts (testdata/gen/rules.mts). Each scenario
// replays mutating calls against a decoded state; the fixture pins the result
// and the post-step state.
type rulesGoldenFixture struct {
	RuleToolName      string     `json:"ruleToolName"`
	DefaultRuleLimits RuleLimits `json:"defaultRuleLimits"`
	RulesUsagePrompt  string     `json:"rulesUsagePrompt"`
	ResolveLimits     []struct {
		Name     string         `json:"name"`
		Config   *fixtureConfig `json:"config"`
		Expected RuleLimits     `json:"expected"`
	} `json:"resolveLimits"`
	Cases []struct {
		Name  string           `json:"name"`
		State CompressionState `json:"state"`
		Steps []struct {
			Kind   string  `json:"kind"`
			Text   *string `json:"text"`
			ID     *string `json:"id"`
			Limits *struct {
				MaxRules     *int `json:"maxRules"`
				MaxRuleChars *int `json:"maxRuleChars"`
			} `json:"limits"`
			Expected   json.RawMessage `json:"expected"`
			StateAfter json.RawMessage `json:"stateAfter"`
		} `json:"steps"`
	} `json:"cases"`
}

func loadRulesGolden(t *testing.T) rulesGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/rules.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture rulesGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 || len(fixture.ResolveLimits) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestRulesConstantsGoldenFromTypeScript(t *testing.T) {
	fixture := loadRulesGolden(t)
	if RuleToolName != fixture.RuleToolName {
		t.Fatalf("RuleToolName = %q, want %q", RuleToolName, fixture.RuleToolName)
	}
	if !reflect.DeepEqual(DefaultRuleLimits, fixture.DefaultRuleLimits) {
		t.Fatalf("DefaultRuleLimits = %#v, want %#v", DefaultRuleLimits, fixture.DefaultRuleLimits)
	}
	if RulesUsagePrompt != fixture.RulesUsagePrompt {
		t.Fatal("RulesUsagePrompt differs from upstream")
	}
}

func TestResolveRuleLimitsGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadRulesGolden(t).ResolveLimits {
		var config *Config
		if test.Config != nil {
			value := test.Config.toConfig()
			config = &value
		}
		if got := ResolveRuleLimits(config); !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: got %#v, want %#v", test.Name, got, test.Expected)
		}
	}
}

func TestRuleLifecycleGoldenFromTypeScript(t *testing.T) {
	for _, scenario := range loadRulesGolden(t).Cases {
		state := scenario.State
		for index, step := range scenario.Steps {
			var got any
			switch step.Kind {
			case "add":
				text := ""
				if step.Text != nil {
					text = *step.Text
				}
				var limits *RuleLimitOverrides
				if step.Limits != nil {
					limits = &RuleLimitOverrides{MaxRules: step.Limits.MaxRules, MaxRuleChars: step.Limits.MaxRuleChars}
				}
				got = AddRule(&state, text, limits)
			case "remove":
				id := ""
				if step.ID != nil {
					id = *step.ID
				}
				got = RemoveRule(&state, id)
			case "clear":
				got = ClearRules(&state)
			case "allocate":
				got = AllocateRuleID(&state)
			case "list":
				got = ListRules(&state)
			case "formatPrompt":
				got = FormatRulesForPrompt(&state)
			case "formatList":
				got = FormatRulesList(ListRules(&state))
			default:
				t.Fatalf("%s step %d: unknown kind %q", scenario.Name, index, step.Kind)
			}
			requireJSONEqual(t, scenario.Name+" step "+step.Kind, got, json.RawMessage(step.Expected))
			var wantState CompressionState
			if err := json.Unmarshal(step.StateAfter, &wantState); err != nil {
				t.Fatalf("%s step %d: decode state: %v", scenario.Name, index, err)
			}
			if !reflect.DeepEqual(state, wantState) {
				t.Fatalf("%s step %d (%s): state = %#v, want %#v", scenario.Name, index, step.Kind, state, wantState)
			}
		}
	}
}
