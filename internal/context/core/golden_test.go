package core

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestGoldenStateFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/state_golden.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var state State
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if state.SessionID != "golden-session" {
		t.Fatalf("session=%q", state.SessionID)
	}
	if len(state.Blocks) != 2 || state.Blocks[0].BlockID != "b1" || state.Blocks[1].Tier != 2 {
		t.Fatalf("blocks=%+v", state.Blocks)
	}
	if state.Refs.ByRaw["u1"] != "m00001" {
		t.Fatalf("refs=%+v", state.Refs)
	}
	if state.Nudge.Anchors["apply:m00001..m00002"] != "b1" {
		t.Fatalf("anchors=%+v", state.Nudge.Anchors)
	}
	if state.NextBlockID != 3 || state.SchemaVersion != SchemaVersion {
		t.Fatalf("next=%d schema=%d", state.NextBlockID, state.SchemaVersion)
	}
	// Parse/marshal must be lossless for the fixture.
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	var again State
	if err := json.Unmarshal(encoded, &again); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	if !reflect.DeepEqual(state, again) {
		t.Fatalf("fixture round trip changed state")
	}
	// The fixture is directly usable by the read-side APIs.
	block, refs, err := New().Decompress("b1", state)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if block.Summary == "" || len(refs) != 2 {
		t.Fatalf("block=%+v refs=%v", block, refs)
	}
	report := New().Status(state, 150, testConfig())
	if report.Composition["summary"] != 40 || report.Composition["system"] != 10 {
		t.Fatalf("composition=%+v", report.Composition)
	}
	if len(report.ActiveBlocks) != 1 || len(report.CompressibleRanges) != 1 {
		t.Fatalf("status=%+v", report)
	}
	if hits := New().Search("postgres", state, nil); len(hits) == 0 {
		t.Fatal("search missed the golden block")
	}
}
