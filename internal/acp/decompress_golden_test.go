package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/decompress.ts with node --import tsx.
type decompressGoldenFixture struct {
	ParseBlockIDArgs []struct {
		Arg    string  `json:"arg"`
		Result *string `json:"result"`
	} `json:"parseBlockIdArgs"`
	OverlapCases []struct {
		Name       string           `json:"name"`
		State      CompressionState `json:"state"`
		MessageIDs []string         `json:"messageIds"`
		Expected   []string         `json:"expected"`
	} `json:"overlapCases"`
	AncestorCases []struct {
		Name     string           `json:"name"`
		State    CompressionState `json:"state"`
		BlockID  string           `json:"blockId"`
		Expected *string          `json:"expected"`
	} `json:"ancestorCases"`
	DeactivateCases []struct {
		Name           string           `json:"name"`
		State          CompressionState `json:"state"`
		BlockIDs       []string         `json:"blockIds"`
		Deep           bool             `json:"deep"`
		ExpectedState  CompressionState `json:"expectedState"`
		InputUnchanged bool             `json:"inputUnchanged"`
	} `json:"deactivateCases"`
	PreviewCases []struct {
		Name                   string                `json:"name"`
		Messages               []CoreMessage         `json:"messages"`
		BeforeActiveMessageIDs []string              `json:"beforeActiveMessageIds"`
		State                  CompressionState      `json:"state"`
		Expected               RestoredPreviewResult `json:"expected"`
	} `json:"previewCases"`
	CollectCases []struct {
		Name     string                 `json:"name"`
		State    CompressionState       `json:"state"`
		BlockID  string                 `json:"blockId"`
		Messages []CoreMessage          `json:"messages"`
		Full     bool                   `json:"full"`
		Expected CollectedContentResult `json:"expected"`
	} `json:"collectCases"`
	InlineCases []struct {
		Name     string           `json:"name"`
		State    CompressionState `json:"state"`
		BlockID  string           `json:"blockId"`
		Expected struct {
			State  CompressionState     `json:"state"`
			Result *InlineRestoreResult `json:"result"`
		} `json:"expected"`
	} `json:"inlineCases"`
	ActiveAncestorCases []struct {
		Name     string           `json:"name"`
		State    CompressionState `json:"state"`
		BlockID  string           `json:"blockId"`
		Expected []string         `json:"expected"`
	} `json:"activeAncestorCases"`
}

func loadDecompressGolden(t *testing.T) decompressGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/decompress.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture decompressGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func TestParseBlockIDArgGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).ParseBlockIDArgs {
		got := ParseBlockIDArg(test.Arg)
		if !reflect.DeepEqual(got, test.Result) {
			t.Fatalf("ParseBlockIDArg(%q) = %v, want %v", test.Arg, derefString(got), derefString(test.Result))
		}
	}
}

func TestFindBlocksOverlappingMessagesGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).OverlapCases {
		state := test.State
		ids := make(map[string]struct{}, len(test.MessageIDs))
		for _, id := range test.MessageIDs {
			ids[id] = struct{}{}
		}
		matched := FindBlocksOverlappingMessages(&state, ids)
		got := make([]string, 0, len(matched))
		for _, block := range matched {
			got = append(got, block.BlockID)
		}
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: blocks = %v, want %v", test.Name, got, test.Expected)
		}
	}
}

func TestFindActiveAncestorGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).AncestorCases {
		state := test.State
		got := FindActiveAncestor(&state, test.BlockID)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: ancestor = %v, want %v", test.Name, derefString(got), derefString(test.Expected))
		}
	}
}

func TestDeactivateBlockGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).DeactivateCases {
		state := test.State
		original := test.State
		updated := DeactivateBlock(&state, test.BlockIDs, DeactivateOptions{Deep: test.Deep})
		if !reflect.DeepEqual(*updated, test.ExpectedState) {
			t.Fatalf("%s: state = %#v, want %#v", test.Name, *updated, test.ExpectedState)
		}
		if test.InputUnchanged && !reflect.DeepEqual(state, original) {
			t.Fatalf("%s: input state was mutated", test.Name)
		}
	}
}

func TestBuildRestoredContentPreviewGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).PreviewCases {
		state := test.State
		before := make(map[string]struct{}, len(test.BeforeActiveMessageIDs))
		for _, id := range test.BeforeActiveMessageIDs {
			before[id] = struct{}{}
		}
		got := BuildRestoredContentPreview(test.Messages, before, &state)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: preview = %#v, want %#v", test.Name, got, test.Expected)
		}
	}
}

func TestCollectBlockContentGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).CollectCases {
		state := test.State
		block := BlockByID(&state, test.BlockID)
		if block == nil {
			t.Fatalf("%s: fixture block %s missing", test.Name, test.BlockID)
		}
		got := CollectBlockContent(&state, block, test.Messages, CollectContentOptions{Full: test.Full})
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: content = %#v, want %#v", test.Name, got, test.Expected)
		}
	}
}

func TestMarkBlockRestoredInlineGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).InlineCases {
		state := test.State
		gotState, gotResult := MarkBlockRestoredInline(&state, test.BlockID)
		if !reflect.DeepEqual(*gotState, test.Expected.State) {
			t.Fatalf("%s: state = %#v, want %#v", test.Name, *gotState, test.Expected.State)
		}
		if !reflect.DeepEqual(gotResult, test.Expected.Result) {
			t.Fatalf("%s: result = %#v, want %#v", test.Name, gotResult, test.Expected.Result)
		}
	}
}

func TestActiveAncestorIDsGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadDecompressGolden(t).ActiveAncestorCases {
		state := test.State
		got := ActiveAncestorIDs(&state, test.BlockID)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: ancestors = %v, want %v", test.Name, got, test.Expected)
		}
	}
}

func derefString(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}
