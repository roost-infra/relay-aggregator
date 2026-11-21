package acp

import "testing"

// Ports the behavioural assertions of kernel/tests/sync-config.test.ts and the
// retire/deactivation trap of kernel/tests/issue5765-retire-rewrite.test.ts.
// Exact clone/result shapes are pinned by testdata/sync.json.

func syncTestMessage(id string, ledgerSeq *int) CoreMessage {
	text := id
	return CoreMessage{ID: id, Role: RoleUser, ContentType: ContentTypeText, Text: &text, LedgerSeq: ledgerSeq}
}

func TestSyncBlocksDeactivatedOrderAndState(t *testing.T) {
	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{
		withEffectiveIDs(newTestBlock("b1"), "gone1", "gone2"),
		withEffectiveIDs(newTestBlock("b2"), "kept", "also-gone"),
		withEffectiveIDs(newTestBlock("b3"), "gone3"),
	}
	result := SyncBlocks([]CoreMessage{syncTestMessage("kept", nil)}, state)
	want := []string{"b1", "b3"}
	if len(result.Deactivated) != len(want) {
		t.Fatalf("deactivated = %v, want %v", result.Deactivated, want)
	}
	for index := range want {
		if result.Deactivated[index] != want[index] {
			t.Fatalf("deactivated = %v, want %v", result.Deactivated, want)
		}
	}
	if !result.State.Blocks[1].Active {
		t.Fatal("b2 must stay active")
	}
	if state.Blocks[0].Active != true {
		t.Fatal("input state was mutated")
	}
}

// Retired blocks carry no presence signal by design; sync must keep them active
// so orphan GC cannot reap their stored content. The control proves the guard is
// load-bearing, not a no-op predicate.
func TestSyncBlocksRetiredBlockSurvivesStrippedView(t *testing.T) {
	stripped := []CoreMessage{syncTestMessage("h4", nil)}

	retired := CreateInitialState()
	retiredBlock := withEffectiveIDs(newTestBlock("b1"), "h1", "h2", "h3")
	retiredBlock.Retired = ptr(true)
	retired.Blocks = []*CompressionBlock{retiredBlock}
	got := SyncBlocks(stripped, retired)
	if len(got.Deactivated) != 0 || !got.State.Blocks[0].Active {
		t.Fatalf("retired block deactivated: %#v", got)
	}

	control := CreateInitialState()
	control.Blocks = []*CompressionBlock{withEffectiveIDs(newTestBlock("b1"), "h1", "h2", "h3")}
	controlResult := SyncBlocks(stripped, control)
	if len(controlResult.Deactivated) != 1 || controlResult.Deactivated[0] != "b1" {
		t.Fatalf("control block must deactivate: %#v", controlResult)
	}
}

func TestSyncBlocksExpandedBlockNeverReactivates(t *testing.T) {
	state := CreateInitialState()
	expanded := withEffectiveIDs(newTestBlock("b1"), "a", "b")
	expanded.Active = false
	expanded.Expanded = ptr(true)
	state.Blocks = []*CompressionBlock{expanded}
	result := SyncBlocks([]CoreMessage{syncTestMessage("a", nil), syncTestMessage("b", nil)}, state)
	if result.State.Blocks[0].Active {
		t.Fatal("expanded block must stay deactivated")
	}
	if len(result.Deactivated) != 0 {
		t.Fatalf("expanded block must not be reported as orphaned: %v", result.Deactivated)
	}
}

func TestSyncBlocksLedgerSeqPresence(t *testing.T) {
	seq := func(value int) *int { return &value }
	state := CreateInitialState()
	interval := withEffectiveIDs(newTestBlock("b1"), "gone")
	interval.StartSeq = seq(4)
	interval.EndSeq = seq(6)
	state.Blocks = []*CompressionBlock{interval}
	result := SyncBlocks([]CoreMessage{syncTestMessage("fresh", seq(5))}, state)
	if !result.State.Blocks[0].Active || len(result.Deactivated) != 0 {
		t.Fatalf("seq coverage lost: %#v", result)
	}

	sentinel := CreateInitialState()
	unbounded := withEffectiveIDs(newTestBlock("b1"), "gone")
	unbounded.StartSeq = seq(-1)
	unbounded.EndSeq = seq(-1)
	sentinel.Blocks = []*CompressionBlock{unbounded}
	sentinelResult := SyncBlocks([]CoreMessage{syncTestMessage("fresh", seq(3))}, sentinel)
	if len(sentinelResult.Deactivated) != 1 {
		t.Fatalf("-1/-1 sentinel must not claim seq 3: %#v", sentinelResult)
	}

	origin := CreateInitialState()
	zero := withEffectiveIDs(newTestBlock("b1"), "gone")
	zero.StartSeq = seq(0)
	zero.EndSeq = seq(0)
	origin.Blocks = []*CompressionBlock{zero}
	originResult := SyncBlocks([]CoreMessage{syncTestMessage("fresh", seq(0))}, origin)
	if len(originResult.Deactivated) != 0 {
		t.Fatalf("[0,0] is a real claim over seq 0: %#v", originResult)
	}
}

func withEffectiveIDs(block *CompressionBlock, ids ...string) *CompressionBlock {
	block.EffectiveMessageIDs = append([]string{}, ids...)
	return block
}
