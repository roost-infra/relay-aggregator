package acp

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// mRefPattern is the block-map display test (kernel/src/block-map.ts M_REF):
// a stored block spec is trusted only when both endpoints look like message
// refs. This is deliberately looser than refToIndex — it is a shape test, not a
// range test.
var mRefPattern = regexp.MustCompile(`^m\d+$`)

var firstNumberPattern = regexp.MustCompile(`\d+`)

func refNum(ref string) int {
	match := firstNumberPattern.FindString(ref)
	if match == "" {
		return 0
	}
	value, err := strconv.Atoi(match)
	if err != nil {
		return 0
	}
	return value
}

// ResolveBlockSpan mirrors resolveBlockSpan(): prefer the stored startRef/
// endRef (canonicalized to ascending labels), falling back to the min/max ref
// of effectiveMessageIDs for blocks persisted before those fields existed.
// Stored block-boundary specs (startId "bN") are stored verbatim on
// tier-distilled blocks and must not render as spans; a nil result means
// nothing resolves.
func ResolveBlockSpan(block *CompressionBlock, byRaw map[string]string) *ResolvedSpan {
	if block.StartRef != nil && *block.StartRef != "" &&
		block.EndRef != nil && *block.EndRef != "" &&
		mRefPattern.MatchString(*block.StartRef) && mRefPattern.MatchString(*block.EndRef) {
		startRef, endRef := OrderedRefPair(*block.StartRef, *block.EndRef)
		return &ResolvedSpan{StartRef: startRef, EndRef: endRef}
	}
	refs := make([]string, 0, len(block.EffectiveMessageIDs))
	for _, id := range block.EffectiveMessageIDs {
		ref, ok := byRaw[id]
		if !ok || ref == BlockedRef {
			continue
		}
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return nil
	}
	sort.SliceStable(refs, func(left, right int) bool {
		return refNum(refs[left]) < refNum(refs[right])
	})
	return &ResolvedSpan{StartRef: refs[0], EndRef: refs[len(refs)-1]}
}

// ActiveBlockSpans returns the resolved span of every active, resolvable block
// in creation order.
func ActiveBlockSpans(state *CompressionState) []BlockSpan {
	spans := make([]BlockSpan, 0)
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		span := ResolveBlockSpan(block, state.MessageRefs.ByRaw)
		if span == nil {
			continue
		}
		spans = append(spans, BlockSpan{
			BlockID:  block.BlockID,
			Tier:     block.Tier,
			StartRef: span.StartRef,
			EndRef:   span.EndRef,
		})
	}
	return spans
}

// FormatCreatedBlocks formats newly created blocks for tool-result display,
// e.g. "blocks: b3=m00044–m00097, b4=m00103–m00123". Empty string when no
// blocks were created.
func FormatCreatedBlocks(state *CompressionState, newBlocks []*CompressionBlock) string {
	if len(newBlocks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(newBlocks))
	for _, block := range newBlocks {
		if block == nil {
			continue
		}
		span := ResolveBlockSpan(block, state.MessageRefs.ByRaw)
		if span == nil {
			parts = append(parts, block.BlockID)
			continue
		}
		parts = append(parts, block.BlockID+"="+span.StartRef+"–"+span.EndRef)
	}
	if len(parts) == 0 {
		return ""
	}
	return "blocks: " + strings.Join(parts, ", ")
}
