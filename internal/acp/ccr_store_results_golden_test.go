package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/ccr.ts storeLargeResults with node --import tsx.
// The fixture generator used upstream countTokens(text)=ceil(text.length/4);
// text.length counts UTF-16 code units, so the Go helper must too (the fixture
// includes the 📦/· placeholder glyphs).
type storeLargeResultsGoldenFixture struct {
	Cases []struct {
		Name     string                  `json:"name"`
		Messages []CoreMessage           `json:"messages"`
		State    CompressionState        `json:"state"`
		Store    MessageContentStore     `json:"store"`
		Config   Config                  `json:"config"`
		Result   StoreLargeResultsResult `json:"result"`
	} `json:"cases"`
}

func TestStoreLargeResultsGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/store_large_results.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture storeLargeResultsGoldenFixture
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
		got := StoreLargeResults(StoreLargeResultsInput{
			Messages:    test.Messages,
			State:       &state,
			Store:       &store,
			Config:      test.Config,
			CountTokens: countTokens,
		})
		if !reflect.DeepEqual(got, test.Result) {
			t.Fatalf("%s: StoreLargeResults = storedCount %d / refs %v, want storedCount %d / refs %v",
				test.Name, got.StoredCount, refKeys(got.Store), test.Result.StoredCount, refKeys(test.Result.Store))
		}
	}
}

func refKeys(store *MessageContentStore) []string {
	keys := make([]string, 0, len(store.ByRef))
	for key := range store.ByRef {
		keys = append(keys, key)
	}
	return keys
}
