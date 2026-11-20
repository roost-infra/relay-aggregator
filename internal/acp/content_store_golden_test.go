package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/content-store.ts with node --import tsx.
type contentStoreGoldenFixture struct {
	HashCases []struct {
		Text string `json:"text"`
		Hash string `json:"hash"`
	} `json:"hashCases"`
	StoreSteps []struct {
		Name   string              `json:"name"`
		Before MessageContentStore `json:"before"`
		Spec   StoreSpec           `json:"spec"`
		After  MessageContentStore `json:"after"`
		Same   bool                `json:"same"`
	} `json:"storeSteps"`
	FinalStats   ContentStoreStats `json:"finalStats"`
	RestampCases []struct {
		Name   string              `json:"name"`
		Before MessageContentStore `json:"before"`
		ByRaw  map[string]string   `json:"byRaw"`
		After  MessageContentStore `json:"after"`
		Same   bool                `json:"same"`
	} `json:"restampCases"`
}

func TestContentStoreGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/content_store.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture contentStoreGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.HashCases) == 0 || len(fixture.StoreSteps) == 0 || len(fixture.RestampCases) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.HashCases {
		if got := HashContent(test.Text); got != test.Hash {
			t.Fatalf("HashContent(%q) = %s, want %s", test.Text, got, test.Hash)
		}
	}
	var final *MessageContentStore
	for _, test := range fixture.StoreSteps {
		before := test.Before
		got := StoreOriginal(&before, test.Spec)
		if !reflect.DeepEqual(*got, test.After) {
			t.Fatalf("%s: store = %+v, want %+v", test.Name, *got, test.After)
		}
		if test.Same && got != &before {
			t.Fatalf("%s: expected the input store pointer back", test.Name)
		}
		final = got
	}
	if stats := ComputeContentStoreStats(final); stats != fixture.FinalStats {
		t.Fatalf("stats = %+v, want %+v", stats, fixture.FinalStats)
	}
	for _, test := range fixture.RestampCases {
		before := test.Before
		got := RestampContentStore(&before, test.ByRaw)
		if !reflect.DeepEqual(*got, test.After) {
			t.Fatalf("%s: restamp = %+v, want %+v", test.Name, *got, test.After)
		}
		if test.Same != (got == &before) {
			t.Fatalf("%s: identity = %v, want %v", test.Name, got == &before, test.Same)
		}
	}
}
