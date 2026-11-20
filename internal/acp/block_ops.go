package acp

import "time"

// BlockOpFailure is one rejected id and its model-readable reason
// (kernel/src/block-ops.ts BlockOpOutcome.failed entry).
type BlockOpFailure struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// BlockOpOutcome is the per-id outcome of a retire/restore operation
// (kernel/src/block-ops.ts BlockOpOutcome).
//
// Applied = state changed; Noop = already in the requested state (idempotent);
// Failed = rejected with a model-readable reason.
type BlockOpOutcome struct {
	Applied []string         `json:"applied"`
	Noop    []string         `json:"noop"`
	Failed  []BlockOpFailure `json:"failed"`
}

func newBlockOpOutcome() BlockOpOutcome {
	return BlockOpOutcome{
		Applied: []string{},
		Noop:    []string{},
		Failed:  []BlockOpFailure{},
	}
}

// RewriteBlockSummaryResult is the result union of rewriteBlockSummary:
// {ok:true, blockId, prevChars, newChars} or {ok:false, id, reason}.
type RewriteBlockSummaryResult struct {
	OK        bool   `json:"ok"`
	BlockID   string `json:"blockId,omitempty"`
	PrevChars int    `json:"prevChars,omitempty"`
	NewChars  int    `json:"newChars,omitempty"`
	ID        string `json:"id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// resolveActiveBlock normalizes a user-supplied block ref ("b5", "005", "5") and
// resolves it to an ACTIVE block. Active-only on purpose: a consumed/inactive
// block's summary is not resident (it was distilled into a parent tier), so
// retiring/restoring/rewriting it would have no visible effect — reject instead
// of faking one. Returns ("", errorText); errorText == "" means resolved.
func resolveActiveBlock(state *CompressionState, raw string) (string, string) {
	normalized := trimJSSpace(raw)
	blockID := ParseBlockIDArg(normalized)
	if blockID == nil {
		return "", `"` + normalized + `" is not a valid block id (expected e.g. b5)`
	}
	block := BlockByID(state, *blockID)
	if block == nil {
		return "", *blockID + " does not exist in this session — run acp_status for the current block list"
	}
	if !block.Active {
		return "", *blockID + " is not active (distilled into a higher tier or deactivated) — only active blocks can be operated on"
	}
	return *blockID, ""
}

// RetireBlocks marks active blocks retired: their summaries leave the resident
// view (prune skips their anchors) while folded messages stay covered and
// decompress/search keep working. Idempotent. It mutates state in place, exactly
// like upstream.
func RetireBlocks(state *CompressionState, rawIDs []string) BlockOpOutcome {
	outcome := newBlockOpOutcome()
	for _, raw := range rawIDs {
		blockID, problem := resolveActiveBlock(state, raw)
		if problem != "" {
			outcome.Failed = append(outcome.Failed, BlockOpFailure{ID: trimJSSpace(raw), Reason: problem})
			continue
		}
		block := BlockByID(state, blockID)
		if block.Retired != nil && *block.Retired {
			outcome.Noop = append(outcome.Noop, block.BlockID)
		} else {
			retired := true
			block.Retired = &retired
			outcome.Applied = append(outcome.Applied, block.BlockID)
		}
	}
	return outcome
}

// RestoreBlocks undoes RetireBlocks: the block's summary re-enters the resident
// view on the next rebuild. Idempotent. It mutates state in place.
func RestoreBlocks(state *CompressionState, rawIDs []string) BlockOpOutcome {
	outcome := newBlockOpOutcome()
	for _, raw := range rawIDs {
		blockID, problem := resolveActiveBlock(state, raw)
		if problem != "" {
			outcome.Failed = append(outcome.Failed, BlockOpFailure{ID: trimJSSpace(raw), Reason: problem})
			continue
		}
		block := BlockByID(state, blockID)
		if block.Retired != nil && *block.Retired {
			retired := false
			block.Retired = &retired
			outcome.Applied = append(outcome.Applied, block.BlockID)
		} else {
			outcome.Noop = append(outcome.Noop, block.BlockID)
		}
	}
	return outcome
}

// RewriteBlockSummary replaces an active block's summary with externally
// supplied text — no re-compression, no regeneration. The previous summary is
// kept one step deep (previousSummary) so the operation is roll-backable; a
// further rewrite overwrites that slot. compressedTokens is untouched (it
// records the original fold's input size, not the summary's). The receipt
// reports the char counts before/after.
//
// It stamps rewrittenAt from the wall clock. Use RewriteBlockSummaryAt for a
// deterministic clock (the golden fixtures pin it).
func RewriteBlockSummary(state *CompressionState, raw string, newSummary string) RewriteBlockSummaryResult {
	return RewriteBlockSummaryAt(state, raw, newSummary, time.Now().UnixMilli())
}

// RewriteBlockSummaryAt is RewriteBlockSummary with an explicit clock
// (epoch milliseconds), mirroring upstream's Date.now() call site.
func RewriteBlockSummaryAt(state *CompressionState, raw string, newSummary string, nowMillis int64) RewriteBlockSummaryResult {
	blockID, problem := resolveActiveBlock(state, raw)
	if problem != "" {
		return RewriteBlockSummaryResult{OK: false, ID: trimJSSpace(raw), Reason: problem}
	}
	block := BlockByID(state, blockID)
	next := trimJSSpace(newSummary)
	if next == "" {
		return RewriteBlockSummaryResult{OK: false, ID: block.BlockID, Reason: "summary must be non-empty text"}
	}
	if next == trimJSSpace(block.Summary) {
		return RewriteBlockSummaryResult{OK: false, ID: block.BlockID, Reason: "new summary is identical to the current one — nothing to do"}
	}
	previous := block.Summary
	block.PreviousSummary = &previous
	block.Summary = next
	block.RewrittenAt = &nowMillis
	return RewriteBlockSummaryResult{
		OK:        true,
		BlockID:   block.BlockID,
		PrevChars: utf16Units(previous),
		NewChars:  utf16Units(next),
	}
}
