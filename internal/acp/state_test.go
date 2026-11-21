package acp

import "testing"

func TestCreateInitialState(t *testing.T) {
	state := CreateInitialState()
	if state.Blocks == nil || len(state.Blocks) != 0 {
		t.Fatalf("Blocks = %#v, want empty non-nil", state.Blocks)
	}
	if state.MessageRefs.ByRaw == nil || state.MessageRefs.ByRef == nil {
		t.Fatalf("MessageRefs maps must be non-nil: %#v", state.MessageRefs)
	}
	if state.TokenSnapshot == nil {
		t.Fatal("TokenSnapshot must be non-nil")
	}
	if state.Nudge.Anchors == nil || state.Nudge.LastShownByTier == nil {
		t.Fatalf("Nudge maps must be non-nil: %#v", state.Nudge)
	}
	if state.NextBlockID != 1 || state.NextRunID != 1 || state.NextRuleID != 1 {
		t.Fatalf("next counters = %d/%d/%d, want 1/1/1", state.NextBlockID, state.NextRunID, state.NextRuleID)
	}
	if state.Stats.TokensCompressed != 0 || state.Stats.CompressionCount != 0 {
		t.Fatalf("stats = %#v, want zero", state.Stats)
	}
	if state.Nudge.LastPerMessageNudgeTokens != 0 || state.Nudge.BaselineTokens != 0 {
		t.Fatalf("nudge baselines = %#v, want zero", state.Nudge)
	}
}

func TestAllocateBlockIDAndRunID(t *testing.T) {
	state := CreateInitialState()
	if got := AllocateBlockID(state); got != "b1" {
		t.Fatalf("first block id = %q, want b1", got)
	}
	if got := AllocateBlockID(state); got != "b2" {
		t.Fatalf("second block id = %q, want b2", got)
	}
	if state.NextBlockID != 3 {
		t.Fatalf("NextBlockID = %d, want 3", state.NextBlockID)
	}
	if got := AllocateRunID(state); got != "r1" {
		t.Fatalf("first run id = %q, want r1", got)
	}
	if got := AllocateRunID(state); got != "r2" {
		t.Fatalf("second run id = %q, want r2", got)
	}
	if state.NextRunID != 3 {
		t.Fatalf("NextRunID = %d, want 3", state.NextRunID)
	}
}

// Upstream clamps only the NEXT counter (Math.max(1, id) + 1), so a
// non-positive counter still labels the object with the raw value.
func TestAllocateBlockIDClampEdge(t *testing.T) {
	state := CreateInitialState()
	state.NextBlockID = 0
	if got := AllocateBlockID(state); got != "b0" {
		t.Fatalf("id from counter 0 = %q, want b0", got)
	}
	if state.NextBlockID != 2 {
		t.Fatalf("NextBlockID = %d, want 2", state.NextBlockID)
	}

	state.NextBlockID = -3
	if got := AllocateBlockID(state); got != "b-3" {
		t.Fatalf("id from counter -3 = %q, want b-3", got)
	}
	if state.NextBlockID != 2 {
		t.Fatalf("NextBlockID = %d, want 2", state.NextBlockID)
	}
}

func TestBlockByIDAndActiveBlocks(t *testing.T) {
	state := CreateInitialState()
	inactive := newTestBlock("b2")
	inactive.Active = false
	state.Blocks = append(state.Blocks, newTestBlock("b1"), inactive, newTestBlock("b3"))

	if got := BlockByID(state, "b3"); got == nil || got.BlockID != "b3" {
		t.Fatalf("BlockByID(b3) = %#v", got)
	}
	if got := BlockByID(state, "b9"); got != nil {
		t.Fatalf("BlockByID(b9) = %#v, want nil", got)
	}
	active := ActiveBlocks(state)
	if len(active) != 2 || active[0].BlockID != "b1" || active[1].BlockID != "b3" {
		t.Fatalf("ActiveBlocks = %v", active)
	}
	// Returned pointers alias state.
	active[0].SurvivedCount = 7
	if state.Blocks[0].SurvivedCount != 7 {
		t.Fatal("ActiveBlocks must return pointers into state.Blocks")
	}
}

func TestCoveredMessageIDs(t *testing.T) {
	state := CreateInitialState()
	first := newTestBlock("b1")
	first.EffectiveMessageIDs = []string{"m1", "m2"}
	inactive := newTestBlock("b2")
	inactive.Active = false
	inactive.EffectiveMessageIDs = []string{"m3"}
	third := newTestBlock("b3")
	third.EffectiveMessageIDs = []string{"m2", "m4"}
	state.Blocks = append(state.Blocks, first, inactive, third)

	covered := CoveredMessageIDs(state)
	if len(covered) != 3 {
		t.Fatalf("covered = %v, want {m1,m2,m4}", covered)
	}
	for _, id := range []string{"m1", "m2", "m4"} {
		if _, ok := covered[id]; !ok {
			t.Fatalf("covered missing %q: %v", id, covered)
		}
	}
	if _, ok := covered["m3"]; ok {
		t.Fatal("inactive block must not contribute coverage")
	}
}

func TestHighestActiveTier(t *testing.T) {
	state := CreateInitialState()
	if got := HighestActiveTier(state); got != 0 {
		t.Fatalf("empty state tier = %d, want 0", got)
	}
	first := newTestBlock("b1")
	second := newTestBlock("b2")
	second.Tier = Tier2
	second.Active = false
	third := newTestBlock("b3")
	third.Tier = Tier3
	state.Blocks = append(state.Blocks, first, second, third)
	if got := HighestActiveTier(state); got != Tier3 {
		t.Fatalf("highest active tier = %d, want 3", got)
	}
}

func TestAdvanceSurvival(t *testing.T) {
	state := CreateInitialState()
	first := newTestBlock("b1")
	first.SurvivedCount = 4
	inactive := newTestBlock("b2")
	inactive.SurvivedCount = 1
	inactive.Active = false
	state.Blocks = append(state.Blocks, first, inactive)

	AdvanceSurvival(state, 5)
	if first.SurvivedCount != 5 || first.Generation != GenerationOld {
		t.Fatalf("active block = %d/%s, want 5/old", first.SurvivedCount, first.Generation)
	}
	if inactive.SurvivedCount != 1 || inactive.Generation != GenerationYoung {
		t.Fatalf("inactive block changed: %d/%s", inactive.SurvivedCount, inactive.Generation)
	}

	// Non-positive thresholds promote every active block on the first pass.
	state.Blocks = append(state.Blocks[:0], newTestBlock("b4"))
	AdvanceSurvival(state, 0)
	if state.Blocks[0].Generation != GenerationOld {
		t.Fatal("threshold 0 must promote active blocks")
	}
}

func TestIsLiveCheckpointCarrier(t *testing.T) {
	state := CreateInitialState()
	active := newTestBlock("b1")
	inactive := newTestBlock("b2")
	inactive.Active = false
	state.Blocks = append(state.Blocks, active, inactive)

	if !IsLiveCheckpointCarrier(ptr("b1"), state) {
		t.Fatal("active block carrier must be live")
	}
	if IsLiveCheckpointCarrier(ptr("b2"), state) {
		t.Fatal("inactive block carrier must not be live")
	}
	if IsLiveCheckpointCarrier(ptr("b9"), state) {
		t.Fatal("unknown block carrier must not be live")
	}
	if IsLiveCheckpointCarrier(nil, state) {
		t.Fatal("nil carrier must not be live")
	}
}
