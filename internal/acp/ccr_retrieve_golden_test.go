package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/ccr.ts applyRetrieve with node --import tsx.
type applyRetrieveGoldenFixture struct {
	Cases []struct {
		Name   string              `json:"name"`
		Store  MessageContentStore `json:"store"`
		Input  ApplyRetrieveInput  `json:"input"`
		Result ApplyRetrieveResult `json:"result"`
	} `json:"cases"`
}

func TestApplyRetrieveGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/apply_retrieve.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture applyRetrieveGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.Cases {
		store := test.Store
		input := test.Input
		input.Store = &store
		got := ApplyRetrieve(input)
		if !reflect.DeepEqual(got, test.Result) {
			t.Fatalf("%s: ApplyRetrieve = %+v, want %+v", test.Name, got, test.Result)
		}
	}
}
