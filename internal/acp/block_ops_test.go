package acp

import (
	"strings"
	"testing"
)

// Ports the model-visible error wordings and state invariants of
// kernel/tests/issue5765-retire-rewrite.test.ts. Exact applied/noop/failed
// sequences are pinned byte-for-byte by testdata/block_ops.json.

func blockOpsState() *CompressionState {
	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{
		withEffectiveIDs(newTestBlock("b1"), "h1", "h2", "h3"),
		withEffectiveIDs(newTestBlock("b2"), "h4"),
		inactiveBlock(newTestBlock("b3")),
	}
	state.Blocks[0].CompressedTokens = 4242
	state.Blocks[0].Summary = "original summary"
	return state
}

func inactiveBlock(block *CompressionBlock) *CompressionBlock {
	block.Active = false
	return block
}

func TestBlockOpsModelReadableErrors(t *testing.T) {
	state := blockOpsState()

	cases := []struct {
		name   string
		result string
		want   string
	}{
		{name: "malformed", result: RetireBlocks(state, []string{"zz"}).Failed[0].Reason, want: "not a valid block id"},
		{name: "unknown", result: RetireBlocks(state, []string{"b99"}).Failed[0].Reason, want: "does not exist"},
		{name: "inactive", result: RestoreBlocks(state, []string{"b3"}).Failed[0].Reason, want: "not active"},
		{name: "blank", result: RewriteBlockSummary(state, "b1", "   ").Reason, want: "non-empty"},
		{name: "identical", result: RewriteBlockSummary(state, "b1", "original summary").Reason, want: "identical"},
	}
	for _, test := range cases {
		if !strings.Contains(test.result, test.want) {
			t.Fatalf("%s: reason = %q, want it to contain %q", test.name, test.result, test.want)
		}
	}
	bad := RetireBlocks(state, []string{"  zz  "})
	if len(bad.Failed) != 1 || bad.Failed[0].ID != "zz" {
		t.Fatalf("failed id must be the trimmed raw ref: %#v", bad.Failed)
	}
}

func TestRetireKeepsCoverageAndIsIdempotent(t *testing.T) {
	state := blockOpsState()
	first := RetireBlocks(state, []string{"b1"})
	if len(first.Applied) != 1 || first.Applied[0] != "b1" {
		t.Fatalf("first retire = %#v", first)
	}
	block := BlockByID(state, "b1")
	if block.Retired == nil || !*block.Retired {
		t.Fatal("block not marked retired")
	}
	if len(block.EffectiveMessageIDs) != 3 || block.CompressedTokens != 4242 || block.Summary != "original summary" {
		t.Fatalf("retire must not touch coverage or summary: %#v", block)
	}
	second := RetireBlocks(state, []string{"b1"})
	if len(second.Noop) != 1 || len(second.Applied) != 0 {
		t.Fatalf("second retire = %#v", second)
	}
	restored := RestoreBlocks(state, []string{"b1"})
	if len(restored.Applied) != 1 {
		t.Fatalf("restore = %#v", restored)
	}
	if block.Retired == nil || *block.Retired {
		t.Fatal("block still marked retired")
	}
}

func TestRewriteKeepsOriginalTokenAccountingAndRollsBackOneStep(t *testing.T) {
	state := blockOpsState()
	result := RewriteBlockSummaryAt(state, "b1", "much shorter text", 1700000000000)
	if !result.OK || result.PrevChars != len("original summary") || result.NewChars != len("much shorter text") {
		t.Fatalf("rewrite receipt = %#v", result)
	}
	block := BlockByID(state, "b1")
	if block.Summary != "much shorter text" {
		t.Fatalf("summary = %q", block.Summary)
	}
	if block.PreviousSummary == nil || *block.PreviousSummary != "original summary" {
		t.Fatalf("previous summary = %#v", block.PreviousSummary)
	}
	if block.RewrittenAt == nil || *block.RewrittenAt != 1700000000000 {
		t.Fatalf("rewrittenAt = %#v", block.RewrittenAt)
	}
	if block.CompressedTokens != 4242 {
		t.Fatalf("compressedTokens = %d, want the original fold input size", block.CompressedTokens)
	}

	RewriteBlockSummaryAt(state, "b1", "third version", 1700000000001)
	if block.PreviousSummary == nil || *block.PreviousSummary != "much shorter text" {
		t.Fatalf("previous summary must overwrite one step deep: %#v", block.PreviousSummary)
	}
}

func TestRetiredButActiveBlockStillRewrites(t *testing.T) {
	state := blockOpsState()
	RetireBlocks(state, []string{"b1"})
	result := RewriteBlockSummaryAt(state, "b1", "rewritten while retired", 1700000000000)
	if !result.OK {
		t.Fatalf("retired blocks stay active and operable: %#v", result)
	}
}
