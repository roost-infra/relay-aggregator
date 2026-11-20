package acp

import "strconv"

// This file ports kernel/src/refold.ts: the refold-in-place verdict extracted
// from compress.ts so recommend can consult the same definition apply throws by.

// RefoldDecision mirrors the RefoldDecision union. Kind is "refold" or
// "blocked"; Reasons is populated for "blocked".
type RefoldDecision struct {
	Kind    string
	Blocks  []*CompressionBlock
	Reasons []string
}

// RequestedRefoldSpan mirrors requestedRefoldSpan. The bool reports null.
func RequestedRefoldSpan(state *CompressionState, startRef, endRef string) (int, int, bool) {
	nums := make([]int, 0, 4)
	for _, ref := range []string{startRef, endRef} {
		parsed := ParseBoundary(ref)
		if parsed == nil {
			return 0, 0, false
		}
		if parsed.Kind == BoundaryKindMessage {
			nums = append(nums, parsed.NumericID)
			continue
		}
		block := BlockByID(state, "b"+strconv.Itoa(parsed.NumericID))
		if block == nil {
			return 0, 0, false
		}
		span := ResolveBlockSpan(block, state.MessageRefs.ByRaw)
		if span == nil {
			return 0, 0, false
		}
		lo := ParseBoundary(span.StartRef)
		hi := ParseBoundary(span.EndRef)
		if lo == nil || hi == nil {
			return 0, 0, false
		}
		nums = append(nums, lo.NumericID, hi.NumericID)
	}
	lo, hi := nums[0], nums[0]
	for _, num := range nums[1:] {
		if num < lo {
			lo = num
		}
		if num > hi {
			hi = num
		}
	}
	return lo, hi, true
}

// EvaluateRefold mirrors evaluateRefold.
func EvaluateRefold(state *CompressionState, startRef, endRef string) RefoldDecision {
	lo, hi, ok := RequestedRefoldSpan(state, startRef, endRef)
	if !ok {
		return RefoldDecision{Kind: "blocked"}
	}
	reasons := make([]string, 0)
	blocks := make([]*CompressionBlock, 0)
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		resolved := ResolveBlockSpan(block, state.MessageRefs.ByRaw)
		if resolved == nil {
			reasons = append(reasons, "partially covered "+block.BlockID)
			continue
		}
		startParsed := ParseBoundary(resolved.StartRef)
		endParsed := ParseBoundary(resolved.EndRef)
		if startParsed == nil || endParsed == nil {
			continue
		}
		ownLo := startParsed.NumericID
		ownHi := endParsed.NumericID
		if ownHi < lo || ownLo > hi {
			continue
		}
		if block.RestoredInline == nil || !*block.RestoredInline {
			reasons = append(reasons, "blocked by "+block.BlockID+" (not restored)")
			continue
		}
		if ownLo < lo || ownHi > hi {
			reasons = append(reasons, "partially covered "+block.BlockID)
			continue
		}
		blocked := false
		for _, ancestorID := range ActiveAncestorIDs(state, block.BlockID) {
			ancestor := BlockByID(state, ancestorID)
			if ancestor == nil || ancestor.RestoredInline == nil || !*ancestor.RestoredInline {
				reasons = append(reasons, "blocked by "+ancestorID+" (not restored)")
				blocked = true
			}
		}
		if blocked {
			continue
		}
		blocks = append(blocks, block)
	}
	unique := make([]string, 0, len(reasons))
	seen := make(map[string]struct{}, len(reasons))
	for _, reason := range reasons {
		if _, exists := seen[reason]; exists {
			continue
		}
		seen[reason] = struct{}{}
		unique = append(unique, reason)
	}
	if len(unique) > 0 {
		return RefoldDecision{Kind: "blocked", Reasons: unique}
	}
	if len(blocks) > 0 {
		return RefoldDecision{Kind: "refold", Blocks: blocks}
	}
	return RefoldDecision{Kind: "blocked"}
}
