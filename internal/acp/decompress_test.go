package acp

import (
	"strings"
	"testing"
)

// Ports the behavioural assertions of kernel/tests/decompress-report.test.ts's
// decompress half. Exact fixture-level results live in
// testdata/decompress.json.

func TestParseBlockIDArgUpstreamCases(t *testing.T) {
	cases := map[string]string{
		"b3":    "b3",
		"3":     "b3",
		"b005":  "b5",
		"b5":    "b5",
		"  B7 ": "b7",
		"005":   "b005",
	}
	for arg, want := range cases {
		got := ParseBlockIDArg(arg)
		if got == nil || *got != want {
			t.Fatalf("ParseBlockIDArg(%q) = %v, want %q", arg, derefString(got), want)
		}
	}
	for _, arg := range []string{"garbage", "b7x", "x7", "b-1", ""} {
		if got := ParseBlockIDArg(arg); got != nil {
			t.Fatalf("ParseBlockIDArg(%q) = %q, want nil", arg, *got)
		}
	}
}

func TestFindBlocksOverlappingMessagesSkipsInactiveAndSorts(t *testing.T) {
	state := &CompressionState{Blocks: []*CompressionBlock{
		withEffectiveIDs(newTestBlock("b10"), "m2"),
		withEffectiveIDs(newTestBlock("b2"), "m2"),
		inactiveBlock(withEffectiveIDs(newTestBlock("b1"), "m2")),
		withEffectiveIDs(newTestBlock("b3"), "m9"),
	}}
	got := FindBlocksOverlappingMessages(state, map[string]struct{}{"m2": {}})
	if len(got) != 2 || got[0].BlockID != "b2" || got[1].BlockID != "b10" {
		t.Fatalf("overlap = %#v", got)
	}
	if empty := FindBlocksOverlappingMessages(state, nil); empty == nil || len(empty) != 0 {
		t.Fatalf("empty id set must return a non-nil empty slice: %#v", empty)
	}
}

func TestFindActiveAncestorWalksNestedLineage(t *testing.T) {
	state := &CompressionState{Blocks: []*CompressionBlock{
		newTestBlock("b1"),
		inactiveBlock(withDirectBlockIDs(newTestBlock("b2"), "b1")),
		withDirectBlockIDs(newTestBlock("b3"), "b2"),
	}}
	if got := FindActiveAncestor(state, "b3"); got == nil || *got != "b1" {
		t.Fatalf("ancestor of b3 = %v, want b1", derefString(got))
	}
	if got := FindActiveAncestor(state, "b2"); got == nil || *got != "b1" {
		t.Fatalf("ancestor of b2 = %v, want b1", derefString(got))
	}
	if got := FindActiveAncestor(state, "b99"); got != nil {
		t.Fatalf("unknown block ancestor = %q, want nil", *got)
	}
}

func TestDeactivateBlockIsImmutableAndDeepCascades(t *testing.T) {
	original := &CompressionState{Blocks: []*CompressionBlock{
		newTestBlock("b1"),
		withDirectBlockIDs(newTestBlock("b2"), "b1"),
		newTestBlock("b3"),
	}}
	updated := DeactivateBlock(original, []string{"b2"}, DeactivateOptions{})
	if updated.Blocks[1].Active || !updated.Blocks[0].Active {
		t.Fatalf("shallow deactivate touched the wrong blocks: %#v", updated.Blocks)
	}
	if !original.Blocks[1].Active {
		t.Fatal("input state was mutated")
	}
	if updated.Blocks[1] == original.Blocks[1] {
		t.Fatal("changed blocks must be new objects")
	}

	deep := DeactivateBlock(original, []string{"b2"}, DeactivateOptions{Deep: true})
	if deep.Blocks[1].Active || deep.Blocks[0].Active {
		t.Fatalf("deep deactivate = %#v", deep.Blocks)
	}
	if !deep.Blocks[2].Active {
		t.Fatal("unrelated block must stay active")
	}
}

func TestBuildRestoredContentPreviewCountsAllRestored(t *testing.T) {
	state := CreateInitialState()
	messages := make([]CoreMessage, 0, 12)
	before := make(map[string]struct{})
	for index := 0; index < 12; index++ {
		id := "m" + itoa(index)
		text := strings.Repeat("z", 300)
		messages = append(messages, CoreMessage{ID: id, Role: RoleUser, ContentType: ContentTypeText, Text: &text})
		before[id] = struct{}{}
	}
	got := BuildRestoredContentPreview(messages, before, state)
	if got.RestoredCount != 12 {
		t.Fatalf("restoredCount = %d, want 12", got.RestoredCount)
	}
	if !strings.Contains(got.Preview, " ") {
		t.Fatalf("preview missing: %q", got.Preview)
	}
	if len(got.Preview) > 2200 {
		t.Fatalf("preview not budgeted: %d chars", len(got.Preview))
	}
}

func TestCollectBlockContentOneTierVersusFull(t *testing.T) {
	state := &CompressionState{Blocks: []*CompressionBlock{
		withDirectBlockIDs(withEffectiveIDs(newTestBlock("b1"), "m1", "m2", "m3"), "b2"),
		withEffectiveIDs(newTestBlock("b2"), "m1", "m2"),
	}}
	state.Blocks[0].Summary = "outer"
	state.Blocks[1].Summary = "inner"
	text1, text2, text3 := "first", "second", "third"
	messages := []CoreMessage{
		{ID: "m1", Role: RoleUser, ContentType: ContentTypeText, Text: &text1},
		{ID: "m2", Role: RoleAssistant, ContentType: ContentTypeText, Text: &text2},
		{ID: "m3", Role: RoleTool, ContentType: ContentTypeToolResult, Text: &text3, ToolName: ptr("bash")},
	}

	oneTier := CollectBlockContent(state, state.Blocks[0], messages, CollectContentOptions{})
	if oneTier.Count != 2 {
		t.Fatalf("one tier count = %d, want nested summary + direct message", oneTier.Count)
	}
	if !strings.Contains(oneTier.Text, SummaryHeader) || !strings.Contains(oneTier.Text, "inner") {
		t.Fatalf("one tier text = %q", oneTier.Text)
	}
	if !strings.Contains(oneTier.Text, "[tool • bash]") {
		t.Fatalf("tool message formatting = %q", oneTier.Text)
	}
	if strings.Contains(oneTier.Text, "first") {
		t.Fatalf("nested messages must stay folded: %q", oneTier.Text)
	}

	full := CollectBlockContent(state, state.Blocks[0], messages, CollectContentOptions{Full: true})
	if full.Count != 3 || !strings.Contains(full.Text, "first") || !strings.Contains(full.Text, "second") {
		t.Fatalf("full content = %#v", full)
	}
	if empty := CollectBlockContent(state, state.Blocks[0], nil, CollectContentOptions{}); empty.Count != 1 {
		t.Fatalf("nested child alone counts as content: %#v", empty)
	}
}

func TestMarkBlockRestoredInlineFlipsOnlyTheFlag(t *testing.T) {
	state := CreateInitialState()
	block := withEffectiveIDs(newTestBlock("b1"), "m1")
	state.Blocks = []*CompressionBlock{block}
	state.MessageRefs.ByRaw["m1"] = "m00005"

	updated, result := MarkBlockRestoredInline(state, "b1")
	if result == nil || !result.Restored || result.BlockID != "b1" {
		t.Fatalf("result = %#v", result)
	}
	if result.RestoredStartRef == nil || *result.RestoredStartRef != "m00005" ||
		result.RestoredEndRef == nil || *result.RestoredEndRef != "m00005" {
		t.Fatalf("refs = %#v", result)
	}
	if !updated.Blocks[0].Active || updated.Blocks[0].RestoredInline == nil || !*updated.Blocks[0].RestoredInline {
		t.Fatalf("block = %#v", updated.Blocks[0])
	}
	if state.Blocks[0].RestoredInline != nil {
		t.Fatal("input state was mutated")
	}

	sameState, missing := MarkBlockRestoredInline(state, "b99")
	if missing != nil || sameState != state {
		t.Fatalf("missing block must return the input state and nil: %#v %#v", sameState, missing)
	}
}

func TestActiveAncestorIDsNearestGenerationFirst(t *testing.T) {
	state := &CompressionState{Blocks: []*CompressionBlock{
		withDirectBlockIDs(newTestBlock("b1"), "b2"),
		withDirectBlockIDs(newTestBlock("b2"), "b3"),
		inactiveBlock(withDirectBlockIDs(newTestBlock("b3"), "b4")),
		newTestBlock("b4"),
	}}
	got := ActiveAncestorIDs(state, "b4")
	want := []string{"b2", "b1"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ancestors = %v, want %v", got, want)
	}
	if none := ActiveAncestorIDs(state, "b1"); none == nil || len(none) != 0 {
		t.Fatalf("no ancestors must be a non-nil empty slice: %#v", none)
	}
}

func withDirectBlockIDs(block *CompressionBlock, ids ...string) *CompressionBlock {
	block.DirectBlockIDs = append([]string{}, ids...)
	return block
}
