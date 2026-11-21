package core

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// SummaryHeader prefixes every rendered block summary.
	SummaryHeader = "[Compressed conversation section]"
	// summaryIDPrefix is reserved for kernel-rendered summary carriers.
	summaryIDPrefix = "acp_summary_"
	// emergencySummaryID is the synthetic carrier used by emergency folds.
	emergencySummaryID = "acp_summary_emergency"

	// RefFloorRawID is the synthetic byRaw key pinning a session's ref
	// high-water mark (billion-context REF_FLOOR_RAW_ID). Refs are never
	// reused within a session, so a reset/rebase must not hand freed numbers
	// to new content; the kernel's cursor (highestUsedIndex+1) reads this pin.
	// It is never a real message id, so it can never match an incoming message.
	RefFloorRawID = "acp:ref-floor"

	// schemaVersion 3 adds the trigger/economics fields to State.Nudge
	// (compression baseline, turn epoch, idle/cooldown counters, decision
	// ladder, self-heal latch and the last cache-read measurement). Every field
	// is additive and omitempty, so a v2 blob decodes losslessly.
	schemaVersion = 3
)

// SchemaVersion is the newest core.State JSON schema this build writes. It is
// bumped whenever persisted state gains fields a previous build would drop.
const SchemaVersion = schemaVersion

func ensureState(state *State) {
	if state.Refs.ByRaw == nil {
		state.Refs.ByRaw = make(map[string]string)
	}
	if state.Refs.ByRef == nil {
		state.Refs.ByRef = make(map[string]string)
	}
	// Repair the reverse index from the authoritative forward map. Dead refs
	// (reverse entries with no forward owner) are deliberately preserved.
	for key, ref := range state.Refs.ByRaw {
		if !IsMessageRef(ref) {
			continue
		}
		if _, exists := state.Refs.ByRef[ref]; !exists {
			state.Refs.ByRef[ref] = key
		}
	}
	if state.Nudge.Anchors == nil {
		state.Nudge.Anchors = make(map[string]string)
	}
	nextBlock := nextNumericBlockID(state.Blocks)
	if state.NextBlockID < nextBlock {
		state.NextBlockID = nextBlock
	}
	nextRun := nextNumericRunID(state.Blocks)
	if state.NextRunID < nextRun {
		state.NextRunID = nextRun
	}
	if state.SchemaVersion == 0 {
		state.SchemaVersion = schemaVersion
	}
}

func nextNumericBlockID(blocks []Block) int {
	highest := 0
	for _, b := range blocks {
		n, ok := blockRefIndex(b.BlockID)
		if ok && n > highest {
			highest = n
		}
	}
	return highest + 1
}

func nextNumericRunID(blocks []Block) int {
	highest := 0
	for _, b := range blocks {
		id := strings.TrimSpace(b.RunID)
		if len(id) < 2 || id[0] != 'r' {
			continue
		}
		n, err := strconv.Atoi(id[1:])
		if err == nil && n > highest {
			highest = n
		}
	}
	return highest + 1
}

// cloneState deep-copies every mutable part of the state so callers can rely
// on ProcessTurn/ApplyCompression never aliasing their input.
func cloneState(in State) State {
	out := in
	out.Blocks = make([]Block, len(in.Blocks))
	for i, b := range in.Blocks {
		out.Blocks[i] = cloneBlock(b)
	}
	if in.Usage != nil {
		usage := *in.Usage
		out.Usage = &usage
	}
	if in.SystemAnchors != nil {
		out.SystemAnchors = make(map[string]SystemAnchor, len(in.SystemAnchors))
		for surface, anchor := range in.SystemAnchors {
			anchor.Notes = append([]string(nil), anchor.Notes...)
			out.SystemAnchors[surface] = anchor
		}
	}
	out.CacheMarks = append([]string(nil), in.CacheMarks...)
	out.Refs.ByRaw = make(map[string]string, len(in.Refs.ByRaw))
	for k, v := range in.Refs.ByRaw {
		out.Refs.ByRaw[k] = v
	}
	out.Refs.ByRef = make(map[string]string, len(in.Refs.ByRef))
	for k, v := range in.Refs.ByRef {
		out.Refs.ByRef[k] = v
	}
	out.Nudge = in.Nudge
	out.Nudge.Anchors = make(map[string]string, len(in.Nudge.Anchors))
	for k, v := range in.Nudge.Anchors {
		out.Nudge.Anchors[k] = v
	}
	if in.LastComposition != nil {
		out.LastComposition = make(map[string]int64, len(in.LastComposition))
		for k, v := range in.LastComposition {
			out.LastComposition[k] = v
		}
	}
	if in.LastRanges != nil {
		out.LastRanges = append([]RangeStat(nil), in.LastRanges...)
	}
	if in.Transcript != nil {
		transcript := *in.Transcript
		transcript.Messages = cloneMessages(in.Transcript.Messages)
		out.Transcript = &transcript
	}
	out.Lineage.Order = append([]string(nil), in.Lineage.Order...)
	out.Lineage.Positions = append([]string(nil), in.Lineage.Positions...)
	out.Lineage.Drift.EpisodeOrder = append([]string(nil), in.Lineage.Drift.EpisodeOrder...)
	if in.Lineage.Coverage != nil {
		out.Lineage.Coverage = make(map[string]BlockCoverage, len(in.Lineage.Coverage))
		for id, coverage := range in.Lineage.Coverage {
			out.Lineage.Coverage[id] = coverage
		}
	}
	if in.Lineage.ExpectedRebase != nil {
		out.Lineage.ExpectedRebase = make(map[string]string, len(in.Lineage.ExpectedRebase))
		for id, reason := range in.Lineage.ExpectedRebase {
			out.Lineage.ExpectedRebase[id] = reason
		}
	}
	if in.Lineage.OrphanStreak != nil {
		out.Lineage.OrphanStreak = make(map[string]int, len(in.Lineage.OrphanStreak))
		for id, streak := range in.Lineage.OrphanStreak {
			out.Lineage.OrphanStreak[id] = streak
		}
	}
	if in.Lineage.LastReconcile != nil {
		summary := *in.Lineage.LastReconcile
		out.Lineage.LastReconcile = &summary
	}
	if in.Lineage.LastRewrite != nil {
		detection := *in.Lineage.LastRewrite
		out.Lineage.LastRewrite = &detection
	}
	if in.Compaction != nil {
		boundary := *in.Compaction
		boundary.ArchivedBlocks = append([]string(nil), in.Compaction.ArchivedBlocks...)
		out.Compaction = &boundary
	}
	if in.NativeCompaction != nil {
		boundary := *in.NativeCompaction
		boundary.ArchivedBlocks = append([]string(nil), in.NativeCompaction.ArchivedBlocks...)
		out.NativeCompaction = &boundary
	}
	if in.PreCompactionArchive != nil {
		out.PreCompactionArchive = make(map[string]ArchiveEntry, len(in.PreCompactionArchive))
		for id, entry := range in.PreCompactionArchive {
			out.PreCompactionArchive[id] = entry
		}
	}
	out.DeadRefs = append([]string(nil), in.DeadRefs...)
	return out
}

func cloneBlock(in Block) Block {
	out := in
	out.DirectMessageIDs = append([]string(nil), in.DirectMessageIDs...)
	out.EffectiveMessageIDs = append([]string(nil), in.EffectiveMessageIDs...)
	out.DirectBlockIDs = append([]string(nil), in.DirectBlockIDs...)
	return out
}

func cloneMessages(in []Message) []Message {
	out := make([]Message, len(in))
	for i, m := range in {
		out[i] = m
		if m.Meta != nil {
			out[i].Meta = make(map[string]string, len(m.Meta))
			for k, v := range m.Meta {
				out[i].Meta[k] = v
			}
		}
	}
	return out
}

func blockByID(state State, blockID string) (*Block, bool) {
	blockID = strings.ToLower(strings.TrimSpace(blockID))
	for i := range state.Blocks {
		if strings.EqualFold(state.Blocks[i].BlockID, blockID) {
			return &state.Blocks[i], true
		}
	}
	return nil, false
}

func activeBlocks(state State) []Block {
	out := make([]Block, 0, len(state.Blocks))
	for _, b := range state.Blocks {
		if b.Active {
			out = append(out, cloneBlock(b))
		}
	}
	return out
}

// coveredMessageKeys is the union of every active block's effective coverage.
func coveredMessageKeys(state State) map[string]string {
	covered := make(map[string]string)
	for _, b := range state.Blocks {
		if !b.Active {
			continue
		}
		for _, key := range b.EffectiveMessageIDs {
			if _, exists := covered[key]; !exists {
				covered[key] = b.BlockID
			}
		}
	}
	return covered
}

// CoveredRealHistoryIDs ports coveredRealHistoryIds (#2627): the REAL-history
// coverage set — every active block's effective ids, deduped. It is the single
// caliber every drift consumer uses (fold coverage, local-compaction gap
// detection, reconciliation's covered set).
func CoveredRealHistoryIDs(state State) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// recoveryCandidateIDs ports recoveryCandidateIds (#4050): coverage of retained
// folds that are inactive only because the last view skipped their span. That
// lineage is recoverable, not dead, so the claim ladder may re-key it; expanded
// (host-decompressed) blocks are excluded because the host restored them on
// purpose.
func recoveryCandidateIDs(state State) []string {
	consumed := make(map[string]bool)
	for _, block := range state.Blocks {
		for _, child := range block.DirectBlockIDs {
			consumed[child] = true
		}
	}
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, block := range state.Blocks {
		if block.Active || block.Expanded || consumed[block.BlockID] {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// activeBlockIDs snapshots the currently active block ids, so a caller can
// compare them with the post-turn state and archive what a compaction boundary
// deactivated (billion-context activeBefore).
func activeBlockIDs(state State) []string {
	out := make([]string, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		if block.Active {
			out = append(out, block.BlockID)
		}
	}
	return out
}

// ActiveBlockIDs is the exported snapshot of active block ids.
func ActiveBlockIDs(state State) []string { return activeBlockIDs(state) }

// knownRawKeys returns the durable raw keys the ref map already knows
// (excluding the synthetic ref-floor pin). It is the pre-turn evidence
// detectUnannouncedHistoryRewrite compares the incoming ids against.
func knownRawKeys(state State) []string {
	out := make([]string, 0, len(state.Refs.ByRaw))
	for key := range state.Refs.ByRaw {
		if key == RefFloorRawID {
			continue
		}
		out = append(out, key)
	}
	return out
}

// KnownRawKeys is the exported view of knownRawKeys.
func KnownRawKeys(state State) []string { return knownRawKeys(state) }

// highestRefIndex is the highest ref number the session has ever allocated,
// including the floor pin. Exported for rebase/archive bookkeeping.
func highestRefIndex(state State) int { return highestUsedIndex(state.Refs) }

// reserveRefsThrough ports reserveRefsThrough: raise the session's ref floor to
// at least index (no-op when the map already reaches that high).
func reserveRefsThrough(state *State, index int) bool {
	if index <= highestUsedIndex(state.Refs) {
		return false
	}
	ref, err := IndexToRef(index)
	if err != nil {
		return false
	}
	state.Refs.ByRaw[RefFloorRawID] = ref
	return true
}

// ReserveRefsThrough is the exported form used by the engine/tests.
func ReserveRefsThrough(state *State, index int) bool { return reserveRefsThrough(state, index) }

func allocateBlockID(state *State) string {
	nextBlock := nextNumericBlockID(state.Blocks)
	if state.NextBlockID < nextBlock {
		state.NextBlockID = nextBlock
	}
	id := fmt.Sprintf("b%d", state.NextBlockID)
	state.NextBlockID++
	return id
}

func allocateRunID(state *State) string {
	nextRun := nextNumericRunID(state.Blocks)
	if state.NextRunID < nextRun {
		state.NextRunID = nextRun
	}
	id := fmt.Sprintf("r%d", state.NextRunID)
	state.NextRunID++
	return id
}

func numericBlockID(id string) int {
	n, _ := blockRefIndex(id)
	return n
}

// sortBlocksByID orders blocks by their numeric suffix (stable for malformed
// ids, which sort last lexicographically).
func sortBlocksByID(blocks []Block) {
	sort.SliceStable(blocks, func(i, j int) bool {
		a, b := numericBlockID(blocks[i].BlockID), numericBlockID(blocks[j].BlockID)
		aValid, bValid := a > 0, b > 0
		if aValid != bValid {
			return aValid
		}
		if aValid && a != b {
			return a < b
		}
		return blocks[i].BlockID < blocks[j].BlockID
	})
}

// advanceSurvival increments the survival count of active blocks and promotes
// young blocks to old once they reach the configured threshold.
func advanceSurvival(state *State, threshold int) {
	if threshold < 1 {
		threshold = 1
	}
	for i := range state.Blocks {
		b := &state.Blocks[i]
		if !b.Active {
			continue
		}
		b.SurvivedCount++
		if b.Generation == "" {
			b.Generation = "young"
		}
		if b.SurvivedCount >= threshold {
			b.Generation = "old"
		}
	}
}

func nowUnix() int64 { return time.Now().Unix() }

// EnsureUsage returns the state's cross-turn usage meter, allocating it on
// first use. The kernel never interprets the values; they are written by the
// engine from upstream usage reports and read back on the next turn.
func (s *State) EnsureUsage() *UsageMeter {
	if s.Usage == nil {
		s.Usage = &UsageMeter{}
	}
	return s.Usage
}

// AnchorFor returns the sticky system anchor for a wire surface. The boolean is
// false when no anchor has been captured yet.
func (s *State) AnchorFor(surface string) (SystemAnchor, bool) {
	anchor, ok := s.SystemAnchors[surface]
	if !ok {
		return SystemAnchor{}, false
	}
	anchor.Notes = append([]string(nil), anchor.Notes...)
	return anchor, true
}

// SetAnchorFor stores the sticky system anchor for a wire surface.
func (s *State) SetAnchorFor(surface string, anchor SystemAnchor) {
	if s.SystemAnchors == nil {
		s.SystemAnchors = make(map[string]SystemAnchor, 1)
	}
	anchor.Notes = append([]string(nil), anchor.Notes...)
	s.SystemAnchors[surface] = anchor
}
