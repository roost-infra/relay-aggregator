package core

import "sort"

// Snapshot render (billion-context src/server/snapshot-render.ts, #3756).
//
// Doctrine: the (session, transcript) pair IS the conversation; the client's
// resent history is an alignment observation. Concretely:
//
//   - prefix authority: transcript rows (fold-time ids). Once a row exists, the
//     outbound bytes for it never change — a client re-mint or a codec upgrade
//     cannot move the prefix the provider cached.
//   - tail authority: the client's live messages — everything the client sent
//     that the transcript has not chained (this turn's fresh user message, the
//     previous reply before it is re-observed) rides the client's own bytes.
//   - alignment: a contiguous backward chain from the client's end against the
//     transcript view (id fast path, then the canonical identity signature, so
//     an upgrade turn where every id is re-minted still chains by content).
//   - client head edits (checkpoints, deletions, truncation) never resurrect or
//     duplicate rows: the prefix renders what the server has, the chain's first
//     unmatched client message starts the tail, and anything below the chain is
//     dropped (server-authoritative head).
//   - covered rows never render: each active block's summary is synthesized at a
//     deterministic position past its covered region (the kernel's prune turns
//     the anchor into the real summary bytes), so coverage is enforced by the
//     engine rather than by id matching alone.
//
// Inactive (no active blocks / empty or unchainable transcript / a block that
// cannot be positioned) ⇒ the client view is returned unchanged — the legacy
// path, never a guess.

const (
	// maxChainWalk is the client-tail walk budget. Full-resend histories are
	// bounded by the wire; beyond this the lane degrades rather than scanning
	// unbounded tails.
	maxChainWalk = 8192
	// minSeamRun is the number of consecutive chain matches a seam requires. A
	// single signature hit proves nothing ("continue"/"yes" repeated later in
	// the conversation would otherwise chain against the old copy and silently
	// truncate everything between them).
	minSeamRun = 2
)

// SnapshotView is the result of one snapshot render.
type SnapshotView struct {
	// Messages is the merged view (prefix rows + summary anchors + client tail).
	Messages []Message
	// TailStart is the first index of the client tail in the view domain.
	TailStart int
	// Rendered reports whether the view replaced the client messages.
	Rendered bool
	// Reason names the degrade cause when Rendered is false.
	Reason string
	// PrefixRows and CoveredRows are observability counters.
	PrefixRows  int
	CoveredRows int
	// LostTail counts client messages that neither ride the prefix, the tail,
	// nor the fold's coverage. A non-zero value is the mechanical signal that
	// the view would silently drop live client content (a mid-history edit or a
	// re-serialization the chain could not attribute), so the engine degrades to
	// the client view instead of guessing (billion-context #4241's lost-tail
	// class).
	LostTail int
}

// SnapshotView merges the persisted transcript with the client's live messages
// (billion-context buildView + assembleView).
func BuildSnapshotView(client []Message, state State) SnapshotView {
	blocks := activeBlocks(state)
	if len(blocks) == 0 {
		return SnapshotView{Reason: "no-active-blocks", Messages: client}
	}
	if state.Transcript == nil || len(state.Transcript.Messages) == 0 {
		return SnapshotView{Reason: "transcript-empty", Messages: client}
	}
	rows := state.Transcript.Messages

	type blockSeed struct {
		blockID string
		seqs    []int
		maxSeq  int
	}
	seeds := make([]blockSeed, 0, len(blocks))
	covered := make(map[int]bool)
	for _, block := range blocks {
		wanted := make(map[string]bool, len(block.EffectiveMessageIDs))
		for _, id := range block.EffectiveMessageIDs {
			wanted[id] = true
		}
		seqs := make([]int, 0, len(wanted))
		maxSeq := -1
		for i := range rows {
			if wanted[transcriptRowKey(rows[i])] {
				seqs = append(seqs, i)
				if i > maxSeq {
					maxSeq = i
				}
			}
		}
		if len(seqs) == 0 {
			// No fold-time id resolves against the view: the block cannot be
			// positioned, and rendering it would put the summary above raw
			// history the engine can no longer suppress. Degrade to the legacy
			// path.
			return SnapshotView{Reason: "block-unanchored", Messages: client}
		}
		for _, seq := range seqs {
			covered[seq] = true
		}
		seeds = append(seeds, blockSeed{blockID: block.BlockID, seqs: seqs, maxSeq: maxSeq})
	}

	// Backward chain: from the client's end, match view rows (id fast path, then
	// identity signature). Covered rows take no signature binds — they never
	// render, so binding onto one buys nothing and can erase a genuinely new
	// message that merely shares its bytes.
	byID := make(map[string]int, len(rows))
	for i := range rows {
		byID[transcriptRowKey(rows[i])] = i
	}
	bySig := make(map[string][]int)
	for i := len(rows) - 1; i >= 0; i-- {
		if covered[i] {
			continue
		}
		sig := IdentitySig(rows[i])
		bySig[sig] = append(bySig[sig], i)
	}

	joinRow := -1
	clientJoin := len(client)
	started := false
	run := 0
	gapped := false
	cursor := len(rows)
	for k := len(client) - 1; k >= 0 && len(client)-1-k < maxChainWalk; k-- {
		message := client[k]
		hit := -1
		if idx, ok := byID[messageKey(message)]; ok && idx < cursor {
			hit = idx
		} else {
			for _, idx := range bySig[IdentitySig(message)] {
				if idx < cursor {
					hit = idx
					break
				}
			}
		}
		if hit < 0 {
			if started {
				if gapped {
					break
				}
				gapped = true
				continue
			}
			continue
		}
		gapped = false
		if !started {
			started = true
			clientJoin = k + 1
			joinRow = hit
		}
		run++
		cursor = hit
	}
	if !started {
		return SnapshotView{Reason: "chain-not-started", Messages: client}
	}
	if run < minSeamRun {
		return SnapshotView{Reason: "seam-too-short", Messages: client}
	}

	prefixRows := joinRow + 1

	anchors := make([]snapshotAnchor, 0, len(seeds))
	for _, seed := range seeds {
		at := prefixRows
		for i := 0; i < prefixRows; i++ {
			if i > seed.maxSeq {
				at = i
				break
			}
		}
		block, ok := blockByID(state, seed.blockID)
		if !ok {
			continue
		}
		anchors = append(anchors, snapshotAnchor{at: at, block: *block})
	}
	sortAnchors(anchors)

	merged := make([]Message, 0, prefixRows+len(anchors)+len(client)-clientJoin)
	anchorIndex := 0
	coveredRows := 0
	for i := 0; i < prefixRows; i++ {
		for anchorIndex < len(anchors) && anchors[anchorIndex].at == i {
			merged = append(merged, summaryAnchorMessage(anchors[anchorIndex].block))
			anchorIndex++
		}
		if covered[i] {
			coveredRows++
			continue
		}
		merged = append(merged, rows[i])
	}
	for anchorIndex < len(anchors) {
		merged = append(merged, summaryAnchorMessage(anchors[anchorIndex].block))
		anchorIndex++
	}
	tail := client[clientJoin:]
	merged = append(merged, tail...)

	lostTail := countLostTail(client, merged, state)

	return SnapshotView{
		Messages:    merged,
		TailStart:   len(merged) - len(tail),
		Rendered:    true,
		PrefixRows:  prefixRows,
		CoveredRows: coveredRows,
		LostTail:    lostTail,
	}
}

// countLostTail ports the mechanical lost-tail class (#4241/classifyShadow): a
// client message that is neither covered by a block, nor present in the view by
// id, nor present by canonical identity signature is a message the render would
// silently swallow.
func countLostTail(client []Message, view []Message, state State) int {
	coveredIDs := make(map[string]bool)
	for _, id := range CoveredRealHistoryIDs(state) {
		coveredIDs[id] = true
	}
	viewNorms := make(map[string]int, len(view))
	viewNormByID := make(map[string]string, len(view))
	for _, message := range view {
		key := messageKey(message)
		if IsSummaryMessageID(key) {
			continue
		}
		norm := NormalizedIdentity(message)
		viewNormByID[key] = norm
		viewNorms[norm]++
	}
	// A message the transcript still holds is not lost content either: the
	// server's copy either renders in the prefix or is suppressed behind a
	// summary anchor. Its id may simply have churned (server-authoritative
	// prefix).
	if state.Transcript != nil {
		for _, row := range state.Transcript.Messages {
			viewNorms[NormalizedIdentity(row)]++
		}
	}
	lost := 0
	for _, message := range client {
		if coveredIDs[messageKey(message)] {
			continue
		}
		if viewNormByID[messageKey(message)] == NormalizedIdentity(message) {
			continue
		}
		// The comparator is the NORMALIZED identity, not the raw signature: a
		// formatting-only re-serialization of a message the server already holds
		// is not lost content — the prefix renders the server's copy of it. A
		// real edit changes the normalized identity and stays a lost tail.
		if viewNorms[NormalizedIdentity(message)] > 0 {
			continue
		}
		lost++
	}
	return lost
}

// summaryAnchorMessage is the synthetic carrier inserted past a block's covered
// region. Its text is empty on purpose: prune's renderSummaryMessage rebuilds
// the exact summary bytes (header + topic + body) at that position, so the
// rendered prefix is a pure function of the block, not of this view.
func summaryAnchorMessage(block Block) Message {
	return Message{
		RawID:       SummaryMessageID(block.BlockID),
		Role:        "system",
		ContentType: "text",
	}
}

// snapshotAnchor is the synthesized position of one block summary in the view.
type snapshotAnchor struct {
	at    int
	block Block
}

// sortAnchors orders anchors by insertion position, ties by numeric block id so
// the order is stable across turns.
func sortAnchors(anchors []snapshotAnchor) {
	sort.SliceStable(anchors, func(i, j int) bool {
		if anchors[i].at != anchors[j].at {
			return anchors[i].at < anchors[j].at
		}
		return numericBlockID(anchors[i].block.BlockID) < numericBlockID(anchors[j].block.BlockID)
	})
}
