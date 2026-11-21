package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/surface-config.ts (testdata/gen/surface_config.mts).
// Fixture values decode to map[string]any / []any, which is what the Go
// helpers accept.
type surfaceConfigGoldenFixture struct {
	Clone []struct {
		Name      string            `json:"name"`
		Schema    json.RawMessage   `json:"schema"`
		Overrides map[string]string `json:"overrides"`
		Expected  json.RawMessage   `json:"expected"`
	} `json:"clone"`
	Tools []struct {
		Name      string          `json:"name"`
		Tools     []any           `json:"tools"`
		Overrides json.RawMessage `json:"overrides"`
		Expected  json.RawMessage `json:"expected"`
	} `json:"tools"`
}

func loadSurfaceConfigGolden(t *testing.T) surfaceConfigGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/surface_config.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture surfaceConfigGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Clone) == 0 || len(fixture.Tools) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestCloneWithDescriptionsGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadSurfaceConfigGolden(t).Clone {
		schema := decodeJSON(t, test.Schema)
		got := jsonOf(t, CloneWithDescriptions(schema, test.Overrides))
		want := decodeJSON(t, test.Expected)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", test.Name, got, want)
		}
	}
}

func TestApplyACPToolOverridesGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadSurfaceConfigGolden(t).Tools {
		var overrides *ToolPrompts
		if len(test.Overrides) > 0 && string(test.Overrides) != "null" {
			var decoded map[string]struct {
				Description       *string           `json:"description"`
				ParamDescriptions map[string]string `json:"paramDescriptions"`
			}
			if err := json.Unmarshal(test.Overrides, &decoded); err != nil {
				t.Fatalf("%s: decode overrides: %v", test.Name, err)
			}
			converted := make(ToolPrompts, len(decoded))
			for name, override := range decoded {
				converted[name] = ToolPromptOverride{
					Description:       override.Description,
					ParamDescriptions: override.ParamDescriptions,
				}
			}
			overrides = &converted
		}
		got := jsonOf(t, ApplyACPToolOverrides(test.Tools, overrides))
		want := decodeJSON(t, test.Expected)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", test.Name, got, want)
		}
	}
}
