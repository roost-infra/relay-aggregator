package acp

import "encoding/json"

// SyncResult mirrors SyncResult in kernel/src/sync.ts.
type SyncResult struct {
	State       *CompressionState `json:"state"`
	Deactivated []string          `json:"deactivated"`
}

// blockSeqPresent mirrors blockSeqPresent(): true when any visible message's
// ledgerSeq stamp falls inside a block's exact interval claim. Unbounded blocks
// and unstamped views answer false (the id path decides those), and the -1/-1
// "no claim" sentinel answers false as well — absence of evidence, not a
// positional claim ([0,0] IS a real claim over seq 0).
func blockSeqPresent(block *CompressionBlock, messages []CoreMessage) bool {
	if block.StartSeq == nil || block.EndSeq == nil ||
		*block.StartSeq < 0 || *block.EndSeq < *block.StartSeq {
		return false
	}
	for i := range messages {
		seq := messages[i].LedgerSeq
		if seq != nil && *seq >= *block.StartSeq && *seq <= *block.EndSeq {
			return true
		}
	}
	return false
}

// SyncBlocks mirrors syncBlocks(): reconcile the persisted block set against the
// messages the host actually re-sent this turn.
//
// It deep-clones the input state (upstream's explicit clone so processTurn can
// stamp nudge/stats/messageRefs without leaking into the caller's state),
// prunes the token snapshot to currently-present refs, then decides every
// block's activity:
//
//   - a block consumed by another block's directBlockIds is inactive;
//   - host-expanded (user-decompressed) blocks stay inactive — reactivating
//     re-folds already-restored messages;
//   - retired blocks stay active even with no presence signal (the flag is the
//     only switch; acp_restore clears it);
//   - otherwise the block is active only while a presence signal survives:
//     a base-id match against its effective ids, its rendered summary id in the
//     view, or a visible message's ledgerSeq inside its interval.
//
// Blocks that lose every signal are deactivated and reported, in block order.
func SyncBlocks(messages []CoreMessage, state *CompressionState) SyncResult {
	presentIDs := make(map[string]struct{}, len(messages))
	presentBases := make(map[string]struct{}, len(messages))
	// Sub-id coverage only applies to messages that carry an id. CoreMessage.ID
	// is a required Go string, so id-less host-shaped entries cannot exist here;
	// upstream's typeof guard only protects against them.
	for i := range messages {
		presentIDs[messages[i].ID] = struct{}{}
		presentBases[BaseIDOf(messages[i].ID)] = struct{}{}
	}

	blocks := make([]*CompressionBlock, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		clone := *block
		clone.DirectMessageIDs = append([]string{}, block.DirectMessageIDs...)
		clone.EffectiveMessageIDs = append([]string{}, block.EffectiveMessageIDs...)
		clone.DirectBlockIDs = append([]string{}, block.DirectBlockIDs...)
		blocks = append(blocks, &clone)
	}

	nudge := state.Nudge
	// Upstream shallow-copies the nudge object and only deep-copies anchors; the
	// other nested records stay shared references. A Go struct copy shares the
	// maps the same way.
	if state.Nudge.Anchors != nil {
		anchors := make(map[string]any, len(state.Nudge.Anchors))
		for key, value := range state.Nudge.Anchors {
			anchors[key] = value
		}
		nudge.Anchors = anchors
	} else {
		nudge.Anchors = map[string]any{}
	}

	absorbed := make([]AbsorbRecord, 0, len(state.Absorbed))
	for _, record := range state.Absorbed {
		absorbed = append(absorbed, record)
	}
	rules := make([]RuleRecord, 0, len(state.Rules))
	for _, rule := range state.Rules {
		rules = append(rules, rule)
	}

	result := &CompressionState{
		Blocks:                    blocks,
		MessageRefs:               copyRefMap(state.MessageRefs),
		TokenSnapshot:             copyIntMap(state.TokenSnapshot),
		Nudge:                     nudge,
		Stats:                     state.Stats,
		Absorbed:                  absorbed,
		TerminalStreak:            state.TerminalStreak,
		Rules:                     rules,
		NextRuleID:                state.NextRuleID,
		HiddenOrphanRefs:          copyStringSlice(state.HiddenOrphanRefs),
		SweptOrphanCallIDs:        copyStringSlice(state.SweptOrphanCallIDs),
		PendingOrphanSweepMinRef:  state.PendingOrphanSweepMinRef,
		EmergencyTruncateLatch:    copyLatch(state.EmergencyTruncateLatch),
		RefLedgerAligned:          state.RefLedgerAligned,
		TimestampsHighWaterRefSeq: state.TimestampsHighWaterRefSeq,
		SuppressMintingOnce:       state.SuppressMintingOnce,
		RenderDeferredRefs:        copyStringSlice(state.RenderDeferredRefs),
		ViewLatches:               copyViewLatches(state.ViewLatches),
		ViewLatchConfigDigest:     state.ViewLatchConfigDigest,
		DeadRefs:                  copyStringSlice(state.DeadRefs),
		TSStamps:                  copyInt64Map(state.TSStamps),
		NextBlockID:               state.NextBlockID,
		NextRunID:                 state.NextRunID,
		Fold:                      append(json.RawMessage(nil), state.Fold...),
		Transcript:                append(json.RawMessage(nil), state.Transcript...),
		LastInputTokens:           state.LastInputTokens,
		CacheSamples:              append([]CacheSample(nil), state.CacheSamples...),
		FoldEvents:                append([]FoldEvent(nil), state.FoldEvents...),
		CacheFoldPending:          state.CacheFoldPending,
	}

	// Refs are additive (assignRefs never removes them from messageRefs), so
	// prune the snapshot by currently-present message refs — otherwise it grows
	// unboundedly as messages are compressed/deleted across a long session.
	liveRefs := make(map[string]struct{}, len(messages))
	for i := range messages {
		if ref, ok := result.MessageRefs.ByRaw[messages[i].ID]; ok {
			liveRefs[ref] = struct{}{}
		}
	}
	if len(result.TokenSnapshot) != len(liveRefs) {
		pruned := make(map[string]int, len(liveRefs))
		for ref, count := range result.TokenSnapshot {
			if _, ok := liveRefs[ref]; ok {
				pruned[ref] = count
			}
		}
		result.TokenSnapshot = pruned
	}

	consumedBlockIDs := make(map[string]struct{})
	for _, block := range result.Blocks {
		for _, consumedID := range block.DirectBlockIDs {
			consumedBlockIDs[consumedID] = struct{}{}
		}
	}

	deactivated := make([]string, 0)
	for _, block := range result.Blocks {
		if _, ok := consumedBlockIDs[block.BlockID]; ok {
			block.Active = false
			continue
		}
		// Host-set `expanded` = the user explicitly decompressed this block, so
		// its deactivated state is intentional. Re-activating would re-fold the
		// already-restored messages next turn; a fresh compress of the same range
		// creates a NEW block.
		if block.Expanded != nil && *block.Expanded {
			block.Active = false
			continue
		}
		// #5765 retire: no presence signal survives by design (summary absent
		// from the view AND folded messages pruned), so the still-present check
		// below would deactivate the block every turn and let orphan GC reap the
		// stored content. The retired flag is the only switch.
		if block.Retired != nil && *block.Retired {
			block.Active = true
			continue
		}
		block.Active = true
		stillPresent := false
		for _, id := range block.EffectiveMessageIDs {
			if _, ok := presentBases[BaseIDOf(id)]; ok {
				stillPresent = true
				break
			}
		}
		if !stillPresent {
			_, stillPresent = presentIDs[SummaryMessageID(block.BlockID)]
		}
		// #4316 layer 3: an exact ledger interval is also still present when ANY
		// visible message carries a stamp inside it — the host restored the
		// originals with fresh ids at the same positions.
		if !stillPresent {
			stillPresent = blockSeqPresent(block, messages)
		}
		if !stillPresent {
			block.Active = false
			deactivated = append(deactivated, block.BlockID)
		}
	}

	return SyncResult{State: result, Deactivated: deactivated}
}

func copyRefMap(refs MessageRefMap) MessageRefMap {
	out := MessageRefMap{
		ByRaw: make(map[string]string, len(refs.ByRaw)),
		ByRef: make(map[string]string, len(refs.ByRef)),
	}
	for rawID, ref := range refs.ByRaw {
		out.ByRaw[rawID] = ref
	}
	for ref, rawID := range refs.ByRef {
		out.ByRef[ref] = rawID
	}
	return out
}

func copyIntMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func copyInt64Map(in map[string]int64) map[string]int64 {
	if in == nil {
		return nil
	}
	out := make(map[string]int64, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func copyStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	return append([]string{}, in...)
}

func copyLatch(in []EmergencyTruncateLatchEntry) []EmergencyTruncateLatchEntry {
	if in == nil {
		return nil
	}
	out := make([]EmergencyTruncateLatchEntry, len(in))
	copy(out, in)
	return out
}

func copyViewLatches(in map[string]ViewLatchEntry) map[string]ViewLatchEntry {
	if in == nil {
		return nil
	}
	out := make(map[string]ViewLatchEntry, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
