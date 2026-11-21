package acp

import "strconv"

// CreateInitialState mirrors createInitialState() in kernel/src/state.ts.
func CreateInitialState() *CompressionState {
	return &CompressionState{
		Blocks:        []*CompressionBlock{},
		MessageRefs:   EmptyRefMap(),
		TokenSnapshot: map[string]int{},
		Nudge: NudgeState{
			Anchors:         map[string]any{},
			LastShownByTier: map[int]float64{},
		},
		Stats:       CompressionStats{},
		Absorbed:    []AbsorbRecord{},
		Rules:       []RuleRecord{},
		NextRuleID:  1,
		NextBlockID: 1,
		NextRunID:   1,
	}
}

// AllocateBlockID mirrors allocateBlockId(): it returns "b<n>" for the raw
// counter and advances the counter to max(1, n)+1. Upstream applies the clamp
// only to the next counter, so a non-positive counter still yields a literal
// "b0"/"b-3" label; that edge is preserved.
func AllocateBlockID(state *CompressionState) string {
	id := state.NextBlockID
	state.NextBlockID = max(1, id) + 1
	return "b" + strconv.Itoa(id)
}

// AllocateRunID mirrors allocateRunId() with the same clamp quirk as
// AllocateBlockID.
func AllocateRunID(state *CompressionState) string {
	id := state.NextRunID
	state.NextRunID = max(1, id) + 1
	return "r" + strconv.Itoa(id)
}

// BlockByID returns the block with the given id, or nil. The returned pointer
// aliases the block stored in state.
func BlockByID(state *CompressionState, blockID string) *CompressionBlock {
	for _, block := range state.Blocks {
		if block.BlockID == blockID {
			return block
		}
	}
	return nil
}

// ActiveBlocks returns the active blocks in state order. The pointers alias
// state.Blocks.
func ActiveBlocks(state *CompressionState) []*CompressionBlock {
	active := make([]*CompressionBlock, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		if block.Active {
			active = append(active, block)
		}
	}
	return active
}

// CoveredMessageIDs is the union of every active block's effective message
// ids.
func CoveredMessageIDs(state *CompressionState) map[string]struct{} {
	covered := make(map[string]struct{})
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			covered[id] = struct{}{}
		}
	}
	return covered
}

// IsLiveCheckpointCarrier mirrors isLiveCheckpointCarrier(): a message that
// renders the visible summary of a still-active block. Takes the
// summaryOfBlockId sidecar rather than a whole message (upstream takes
// Pick<CoreMessage, "summaryOfBlockId">).
func IsLiveCheckpointCarrier(summaryOfBlockID *string, state *CompressionState) bool {
	if summaryOfBlockID == nil {
		return false
	}
	block := BlockByID(state, *summaryOfBlockID)
	return block != nil && block.Active
}

// HighestActiveTier returns the highest tier among active blocks, or 0 when no
// block is active.
func HighestActiveTier(state *CompressionState) int {
	highest := 0
	for _, block := range state.Blocks {
		if block.Active && block.Tier > highest {
			highest = block.Tier
		}
	}
	return highest
}

// AdvanceSurvival increments survivedCount on every active block and marks a
// block "old" once it reaches promotionThreshold. Upstream promotes on
// >= threshold, so a non-positive threshold promotes every active block.
func AdvanceSurvival(state *CompressionState, promotionThreshold int) {
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		block.SurvivedCount++
		if block.SurvivedCount >= promotionThreshold {
			block.Generation = GenerationOld
		}
	}
}
