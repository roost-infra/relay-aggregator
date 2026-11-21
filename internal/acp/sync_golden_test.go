package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/sync.ts with node --import tsx; the fixture records
// the pre-call state, the messages, the exact result and whether the call
// mutated its input.
type syncGoldenFixture struct {
	Cases []struct {
		Name           string           `json:"name"`
		Messages       []CoreMessage    `json:"messages"`
		State          CompressionState `json:"state"`
		Expected       SyncResult       `json:"expected"`
		InputUnchanged bool             `json:"inputUnchanged"`
	} `json:"cases"`
}

func TestSyncBlocksGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/sync.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture syncGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.Cases {
		state := test.State
		original := test.State
		got := SyncBlocks(test.Messages, &state)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: result mismatch\n got: %#v\nwant: %#v", test.Name, got, test.Expected)
		}
		if test.InputUnchanged && !reflect.DeepEqual(state, original) {
			t.Fatalf("%s: input state was mutated", test.Name)
		}
	}
}
