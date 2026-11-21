package acp

// Shared conversation segmentation — the single primitive both range views
// build on (kernel/src/segment.ts). buildCompressibleRanges (recommend.ts) and
// the uncompressed status view (report.ts) must segment identically, or the same
// session renders two disagreeing pictures of where its turns are.

// SegmentItem is one item of a range view.
type SegmentItem struct {
	// Ref is the display ref (mNNNNN); used verbatim as a group boundary, never
	// parsed.
	Ref string `json:"ref"`
	// GapBefore reports that a numbered-ref message was physically skipped
	// between this item and the previous one in the source array. Callers
	// compute it from ARRAY positions — never from ref arithmetic.
	GapBefore bool `json:"gapBefore"`
	// IsUser is true when this item is a user-role message (turn boundary
	// candidate).
	IsUser bool `json:"isUser"`
}

// SegmentGroups groups items into contiguous segments:
//
//   - a real array gap (item.GapBefore) always starts a new segment, AND
//   - a user message starts a new segment once the current one holds >= 3 items.
//
// Segmentation is ARRAY ADJACENCY, never ref arithmetic. Surface-replacing hosts
// leave holes in the ref map and insert mid-array summary nodes with fresh HIGH
// refs; ref contiguity would fragment every range there. Dense append-only hosts:
// both rules coincide.
func SegmentGroups(items []SegmentItem) [][]SegmentItem {
	return SegmentGroupsBy(items, func(item SegmentItem) SegmentItem { return item })
}

// SegmentGroupsBy is SegmentGroups for a caller-specific item type T, projecting
// each item to its SegmentItem shape (upstream's generic segmentGroups<T extends
// SegmentItem>). Extra fields pass through untouched.
func SegmentGroupsBy[T any](items []T, projection func(T) SegmentItem) [][]T {
	groups := make([][]T, 0)
	current := []T(nil)
	for _, item := range items {
		view := projection(item)
		if current != nil && ((view.IsUser && len(current) >= 3) || view.GapBefore) {
			groups = append(groups, current)
			current = nil
		}
		if current == nil {
			current = []T{item}
		} else {
			current = append(current, item)
		}
	}
	if current != nil {
		groups = append(groups, current)
	}
	return groups
}
