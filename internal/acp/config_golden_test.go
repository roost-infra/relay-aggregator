package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/config.ts with node --import tsx. encoding/json's
// case-insensitive field matching lets the TypeScript camelCase shape decode
// directly into Config / ConfigOverrides.
type configGoldenFixture struct {
	Merges []struct {
		Name      string          `json:"name"`
		Limit     int             `json:"limit"`
		Overrides ConfigOverrides `json:"overrides"`
		Config    Config          `json:"config"`
	} `json:"merges"`
	Validation []struct {
		Name   string   `json:"name"`
		Config Config   `json:"config"`
		Errors []string `json:"errors"`
	} `json:"validation"`
}

func TestConfigGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture configGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Merges) == 0 || len(fixture.Validation) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.Merges {
		got := DefaultConfig(test.Limit, test.Overrides)
		if !reflect.DeepEqual(got, test.Config) {
			t.Fatalf("%s: DefaultConfig = %+v, want %+v", test.Name, got, test.Config)
		}
	}
	for _, test := range fixture.Validation {
		got := ValidateConfig(test.Config)
		if len(got) == 0 {
			got = nil
		}
		want := test.Errors
		if len(want) == 0 {
			want = nil
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: ValidateConfig = %v, want %v", test.Name, got, want)
		}
	}
}
