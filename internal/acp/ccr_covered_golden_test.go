package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/ccr.ts storeCoveredOriginals with node --import
// tsx; countTokens is the upstream UTF-16 ceil(length/4) used by the fixture.
type storeCoveredGoldenFixture struct {
	Cases []struct {
		Name     string              `json:"name"`
		Messages []CoreMessage       `json:"messages"`
		State    CompressionState    `json:"state"`
		Store    MessageContentStore `json:"store"`
		BlockIDs []string            `json:"blockIds"`
		Result   MessageContentStore `json:"result"`
	} `json:"cases"`
}

func TestStoreCoveredOriginalsGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/store_covered.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture storeCoveredGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	countTokens := func(text string) int { return (utf16Units(text) + 3) / 4 }
	for _, test := range fixture.Cases {
		state := test.State
		store := test.Store
		got := StoreCoveredOriginals(&store, test.Messages, &state, test.BlockIDs, countTokens)
		if !reflect.DeepEqual(*got, test.Result) {
			t.Fatalf("%s: store = %+v, want %+v", test.Name, *got, test.Result)
		}
	}
}
