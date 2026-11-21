package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/block-ops.ts with node --import tsx. Date.now is
// pinned to 1700000000000 in the generator, which is the clock value the fixture
// carries for rewriteBlockSummary; the Go tests call RewriteBlockSummaryAt with
// that same value.
type blockOpsGoldenFixture struct {
	RetireCases []struct {
		Name       string           `json:"name"`
		State      CompressionState `json:"state"`
		IDs        []string         `json:"ids"`
		Expected   BlockOpOutcome   `json:"expected"`
		StateAfter CompressionState `json:"stateAfter"`
	} `json:"retireCases"`
	RestoreCases []struct {
		Name       string           `json:"name"`
		State      CompressionState `json:"state"`
		IDs        []string         `json:"ids"`
		Expected   BlockOpOutcome   `json:"expected"`
		StateAfter CompressionState `json:"stateAfter"`
	} `json:"restoreCases"`
	RewriteCases []struct {
		Name       string                    `json:"name"`
		State      CompressionState          `json:"state"`
		Raw        string                    `json:"raw"`
		NewSummary string                    `json:"newSummary"`
		NowMillis  int64                     `json:"nowMillis"`
		Expected   RewriteBlockSummaryResult `json:"expected"`
		StateAfter CompressionState          `json:"stateAfter"`
	} `json:"rewriteCases"`
}

func loadBlockOpsGolden(t *testing.T) blockOpsGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/block_ops.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture blockOpsGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.RetireCases) == 0 || len(fixture.RestoreCases) == 0 || len(fixture.RewriteCases) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestRetireBlocksGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadBlockOpsGolden(t).RetireCases {
		state := test.State
		got := RetireBlocks(&state, test.IDs)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: outcome = %#v, want %#v", test.Name, got, test.Expected)
		}
		if !reflect.DeepEqual(state, test.StateAfter) {
			t.Fatalf("%s: state = %#v, want %#v", test.Name, state, test.StateAfter)
		}
	}
}

func TestRestoreBlocksGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadBlockOpsGolden(t).RestoreCases {
		state := test.State
		got := RestoreBlocks(&state, test.IDs)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: outcome = %#v, want %#v", test.Name, got, test.Expected)
		}
		if !reflect.DeepEqual(state, test.StateAfter) {
			t.Fatalf("%s: state = %#v, want %#v", test.Name, state, test.StateAfter)
		}
	}
}

func TestRewriteBlockSummaryGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadBlockOpsGolden(t).RewriteCases {
		state := test.State
		got := RewriteBlockSummaryAt(&state, test.Raw, test.NewSummary, test.NowMillis)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: result = %#v, want %#v", test.Name, got, test.Expected)
		}
		if !reflect.DeepEqual(state, test.StateAfter) {
			t.Fatalf("%s: state = %#v, want %#v", test.Name, state, test.StateAfter)
		}
	}
}
