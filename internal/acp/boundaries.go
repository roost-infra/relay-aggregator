package acp

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// This file ports kernel/src/boundaries.ts: boundary-ref parsing, anchoring
// against the visible context, and block visibility tests. resolveBoundaries
// depends on ccr.go's IsRetrievedMessage (retrieval-injection exclusion).

// BoundaryKind mirrors BoundaryKind.
type BoundaryKind string

const (
	BoundaryKindMessage BoundaryKind = "message"
	BoundaryKindBlock   BoundaryKind = "block"
)

// ParsedBoundary mirrors ParsedBoundary.
type ParsedBoundary struct {
	Kind      BoundaryKind
	NumericID int
	Raw       string
}

var (
	messageRefPattern = regexp.MustCompile(`^m0*(\d{1,7})$`)
	blockRefPattern   = regexp.MustCompile(`^b(\d{1,9})$`)
)

// ParseBoundary mirrors parseBoundary(): trims/lowercases, accepts message refs
// m1..m9999999 and block refs b1+ (any zero padding).
func ParseBoundary(ref string) *ParsedBoundary {
	normalized := strings.ToLower(jsTrimSpace(ref))
	if match := messageRefPattern.FindStringSubmatch(normalized); match != nil {
		numericID, err := strconv.Atoi(match[1])
		if err == nil && numericID >= 1 && numericID <= 9_999_999 {
			return &ParsedBoundary{Kind: BoundaryKindMessage, NumericID: numericID, Raw: normalized}
		}
	}
	if match := blockRefPattern.FindStringSubmatch(normalized); match != nil {
		numericID, err := strconv.Atoi(match[1])
		if err == nil && numericID >= 1 {
			return &ParsedBoundary{Kind: BoundaryKindBlock, NumericID: numericID, Raw: normalized}
		}
	}
	return nil
}

// BoundaryNotFoundError mirrors BoundaryNotFoundError. Kind is "unknown" or
// "consumed"; Endpoint is "start" or "end".
type BoundaryNotFoundError struct {
	Code     string
	Kind     string
	Endpoint string
	Message  string
}

// NewBoundaryNotFoundError mirrors the upstream constructor.
func NewBoundaryNotFoundError(kind, endpoint, message string) *BoundaryNotFoundError {
	return &BoundaryNotFoundError{
		Code:     "BOUNDARY_NOT_FOUND",
		Kind:     kind,
		Endpoint: endpoint,
		Message:  message,
	}
}

// Error implements error. Upstream also sets name="BoundaryNotFoundError".
func (e *BoundaryNotFoundError) Error() string {
	return e.Message
}

// BuildIndexByMessageID mirrors buildIndexByMessageId(): duplicate ids resolve
// to their LAST position.
func BuildIndexByMessageID(messages []CoreMessage) map[string]int {
	byID := make(map[string]int, len(messages))
	for index := range messages {
		byID[messages[index].ID] = index
	}
	return byID
}

// ResolveBoundariesInput mirrors ResolveBoundariesInput.
type ResolveBoundariesInput struct {
	StartRef string
	EndRef   string
	Messages []CoreMessage
	State    *CompressionState
	// IndexByMessageID is an optional prebuilt raw-id -> index map over exactly
	// Messages; nil builds one.
	IndexByMessageID map[string]int
}

// ResolvedRange mirrors ResolvedRange.
type ResolvedRange struct {
	StartIndex        int
	EndIndex          int
	MessageIDs        []string
	NestedBlockIDs    []string
	BoundaryKind      BoundaryKind
	ProtectedGaps     []int
	SnappedBoundaries []string
	ReversedNote      *string
}

// ResolveBoundaries mirrors resolveBoundaries(). BoundaryNotFoundError values
// are returned for parsed-but-unanchorable refs; a plain error covers
// unparseable refs, matching upstream's two throw classes.
func ResolveBoundaries(input ResolveBoundariesInput) (ResolvedRange, error) {
	start := ParseBoundary(input.StartRef)
	end := ParseBoundary(input.EndRef)
	if start == nil || end == nil {
		return ResolvedRange{}, fmt.Errorf(
			"Invalid boundary ref(s): startId=%q, endId=%q. Use mNNNNN or bN.",
			input.StartRef, input.EndRef,
		)
	}
	indexByMessageID := input.IndexByMessageID
	if indexByMessageID == nil {
		indexByMessageID = BuildIndexByMessageID(input.Messages)
	}

	snappedBoundaries := make([]string, 0, 2)
	startIndex, snapped, err := resolveAnchorIndex(start, input.State, indexByMessageID, "start")
	if err != nil {
		return ResolvedRange{}, err
	}
	if snapped != nil {
		snappedBoundaries = append(snappedBoundaries, *snapped)
	}
	endIndex, snapped, err := resolveAnchorIndex(end, input.State, indexByMessageID, "end")
	if err != nil {
		return ResolvedRange{}, err
	}
	if snapped != nil {
		snappedBoundaries = append(snappedBoundaries, *snapped)
	}

	var reversedNote *string
	if startIndex > endIndex {
		startIndex, endIndex = endIndex, startIndex
		note := fmt.Sprintf(
			"note: refs were given reversed (%s→%s), normalized to %s..%s",
			start.Raw, end.Raw, end.Raw, start.Raw,
		)
		reversedNote = &note
	}

	messageIDs := make([]string, 0)
	for index := startIndex; index <= endIndex; index++ {
		if index < 0 || index >= len(input.Messages) {
			continue
		}
		message := input.Messages[index]
		if !IsRenderedSummaryMessage(message) && !IsRetrievedMessage(message) {
			messageIDs = append(messageIDs, message.ID)
		}
	}

	boundaryKind := BoundaryKindMessage
	if start.Kind == BoundaryKindBlock || end.Kind == BoundaryKindBlock {
		boundaryKind = BoundaryKindBlock
	}

	nestedBlockIDs := make([]string, 0)
	nestedSeen := make(map[string]struct{})
	for _, block := range ActiveBlocks(input.State) {
		if blockVisibleInRange(block, indexByMessageID, startIndex, endIndex) {
			if _, seen := nestedSeen[block.BlockID]; !seen {
				nestedSeen[block.BlockID] = struct{}{}
				nestedBlockIDs = append(nestedBlockIDs, block.BlockID)
			}
		}
	}

	return ResolvedRange{
		StartIndex:        startIndex,
		EndIndex:          endIndex,
		MessageIDs:        messageIDs,
		NestedBlockIDs:    nestedBlockIDs,
		BoundaryKind:      boundaryKind,
		ProtectedGaps:     []int{},
		SnappedBoundaries: snappedBoundaries,
		ReversedNote:      reversedNote,
	}, nil
}

func resolveAnchorIndex(boundary *ParsedBoundary, state *CompressionState, indexByMessageID map[string]int, endpoint string) (int, *string, error) {
	label := "startId"
	if endpoint == "end" {
		label = "endId"
	}
	if boundary.Kind == BoundaryKindMessage {
		paddedRef := formatPaddedRef(boundary.NumericID)
		rawID, ok := state.MessageRefs.ByRef[boundary.Raw]
		if !ok {
			rawID, ok = state.MessageRefs.ByRef[paddedRef]
		}
		if !ok || rawID == "" {
			if containsString(state.DeadRefs, paddedRef) {
				neighbor, found := snapToNeighborVisible(state, indexByMessageID, boundary.NumericID, endpoint)
				if found {
					message := fmt.Sprintf(
						"%s=%q no longer backs any visible message (its content was pruned or removed by the client) — anchored to the nearest visible message instead, so the range folds slightly less than requested.",
						label, boundary.Raw,
					)
					return neighbor, &message, nil
				}
				return 0, nil, NewBoundaryNotFoundError("consumed", endpoint,
					fmt.Sprintf("%s=%q is a dead ref (its message was pruned or removed by the client) and no adjacent visible message exists to anchor to — nothing left to fold here. run acp_status for live refs.", label, boundary.Raw))
			}
			highest := HighestUsedIndex(state.MessageRefs)
			highestLabel := "none"
			if highest > 0 {
				highestLabel = formatPaddedRef(highest)
			}
			if boundary.NumericID > highest {
				if endpoint == "end" {
					neighbor, found := snapToNeighborVisible(state, indexByMessageID, boundary.NumericID, endpoint)
					if found {
						message := fmt.Sprintf(
							"%s=%q is above this session's highest allocated ref (%s) — clamped to it (refs are minted in order and never pre-allocated, so higher numbers do not exist yet). The range folds up to the last visible message.",
							label, boundary.Raw, highestLabel,
						)
						return neighbor, &message, nil
					}
				}
				return 0, nil, NewBoundaryNotFoundError("unknown", endpoint,
					fmt.Sprintf("%s=%q is above this session's highest allocated ref (%s) — refs are minted in order and never pre-allocated, so it cannot exist in this session (stale artifact from an earlier generation, or a typo). run acp_status for current refs.", label, boundary.Raw, highestLabel))
			}
			return 0, nil, NewBoundaryNotFoundError("unknown", endpoint,
				fmt.Sprintf("%s=%q was never allocated in this session or was pruned after allocation — the ref space is sparse, so a number at or below the highest is not necessarily present; this is not a cross-session ref. run acp_status for current refs.", label, boundary.Raw))
		}
		if index, found := indexByMessageID[rawID]; found {
			return index, nil, nil
		}
		if owner, found := activeOwnerAnchor(state, []string{rawID}, indexByMessageID); found {
			message := fmt.Sprintf(
				"%s=%q refers to a message already compressed into an active block — anchored to the active block covering it instead.",
				label, boundary.Raw,
			)
			return owner, &message, nil
		}
		if containsString(state.HiddenOrphanRefs, paddedRef) {
			neighbor, found := snapToNeighborVisible(state, indexByMessageID, boundary.NumericID, endpoint)
			if found {
				direction := "the next visible message after it"
				if endpoint == "end" {
					direction = "the previous visible message before it"
				}
				message := fmt.Sprintf(
					"%s=%q is a hidden orphan compress call (no matching block) — snapped to %s instead.",
					label, boundary.Raw, direction,
				)
				return neighbor, &message, nil
			}
			return 0, nil, NewBoundaryNotFoundError("consumed", endpoint,
				fmt.Sprintf("%s=%q is a hidden orphan compress call with no adjacent visible message to anchor to — run acp_status for current refs.", label, boundary.Raw))
		}
		return 0, nil, NewBoundaryNotFoundError("consumed", endpoint,
			fmt.Sprintf("%s=%q not found in visible context (likely consumed by an existing block).", label, boundary.Raw))
	}

	block := BlockByID(state, "b"+strconv.Itoa(boundary.NumericID))
	if block == nil {
		return 0, nil, NewBoundaryNotFoundError("unknown", endpoint,
			fmt.Sprintf("%s=%q does not exist in this session (typo or wrong session) — run acp_status for current refs.", label, "b"+strconv.Itoa(boundary.NumericID)))
	}
	if block.Active {
		if anchor, found := visibleBlockAnchor(block, indexByMessageID); found {
			return anchor, nil, nil
		}
	}
	if owner, found := activeOwnerAnchor(state, block.EffectiveMessageIDs, indexByMessageID); found {
		message := fmt.Sprintf(
			"%s=%q was consumed by a higher-tier block — anchored to the active block covering its content instead.",
			label, "b"+strconv.Itoa(boundary.NumericID),
		)
		return owner, &message, nil
	}
	if !block.Active {
		return 0, nil, NewBoundaryNotFoundError("consumed", endpoint,
			fmt.Sprintf("%s=%q not found in visible context (block distilled/consumed by a higher-tier block).", label, "b"+strconv.Itoa(boundary.NumericID)))
	}
	return 0, nil, NewBoundaryNotFoundError("consumed", endpoint,
		fmt.Sprintf("%s=%q is an active block but none of its content (raw messages or rendered summary) is visible in the current context — run acp_status to verify.", label, "b"+strconv.Itoa(boundary.NumericID)))
}

// activeOwnerAnchor mirrors activeOwnerAnchor(): snap a consumed anchor to the
// earliest active block that INHERITED the content by consuming another block.
func activeOwnerAnchor(state *CompressionState, ownedIDs []string, indexByMessageID map[string]int) (int, bool) {
	if len(ownedIDs) == 0 {
		return 0, false
	}
	owned := make(map[string]struct{}, len(ownedIDs))
	for _, id := range ownedIDs {
		owned[id] = struct{}{}
	}
	best := -1
	for _, block := range state.Blocks {
		if block == nil || !block.Active {
			continue
		}
		inherited := inheritedContentIDs(state, block)
		ownsInherited := false
		for id := range owned {
			if _, ok := inherited[id]; ok {
				ownsInherited = true
				break
			}
		}
		if !ownsInherited {
			continue
		}
		anchor, found := visibleBlockAnchor(block, indexByMessageID)
		if !found {
			continue
		}
		if best == -1 || anchor < best {
			best = anchor
		}
	}
	if best == -1 {
		return 0, false
	}
	return best, true
}

// inheritedContentIDs mirrors inheritedContentIds(): the union of a block's
// children's effective coverage, derived from directBlockIds.
func inheritedContentIDs(state *CompressionState, block *CompressionBlock) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, childID := range block.DirectBlockIDs {
		child := BlockByID(state, childID)
		if child == nil {
			continue
		}
		for _, id := range child.EffectiveMessageIDs {
			ids[id] = struct{}{}
		}
	}
	return ids
}

// snapToNeighborVisible mirrors snapToNeighborVisible(): nearest visible
// message by ref number in the requested direction.
func snapToNeighborVisible(state *CompressionState, indexByMessageID map[string]int, refNumber int, endpoint string) (int, bool) {
	bestIndex := -1
	bestRef := -1
	for rawID, index := range indexByMessageID {
		refText, ok := state.MessageRefs.ByRaw[rawID]
		if !ok || refText == "" || refText == BlockedRef {
			continue
		}
		ref, ok := RefToIndex(refText)
		if !ok {
			continue
		}
		if endpoint == "start" {
			if ref > refNumber && (bestRef == -1 || ref < bestRef) {
				bestRef = ref
				bestIndex = index
			}
		} else if ref < refNumber && (bestRef == -1 || ref > bestRef) {
			bestRef = ref
			bestIndex = index
		}
	}
	return bestIndex, bestIndex != -1
}

func formatPaddedRef(index int) string {
	return fmt.Sprintf("m%05d", index)
}

// VisibleBlockAnchor mirrors visibleBlockAnchor(): the rendered summary
// message if present, else the earliest visible covered raw message.
func VisibleBlockAnchor(block *CompressionBlock, indexByMessageID map[string]int) (int, bool) {
	return visibleBlockAnchor(block, indexByMessageID)
}

func visibleBlockAnchor(block *CompressionBlock, indexByMessageID map[string]int) (int, bool) {
	if index, ok := indexByMessageID[SummaryMessageID(block.BlockID)]; ok {
		return index, true
	}
	return earliestIndexOfIDs(block.EffectiveMessageIDs, indexByMessageID)
}

// BlockVisibleInRange mirrors blockVisibleInRange(): true when the rendered
// summary OR the earliest surviving raw message falls inside the range.
func BlockVisibleInRange(block *CompressionBlock, indexByMessageID map[string]int, startIndex, endIndex int) bool {
	return blockVisibleInRange(block, indexByMessageID, startIndex, endIndex)
}

func blockVisibleInRange(block *CompressionBlock, indexByMessageID map[string]int, startIndex, endIndex int) bool {
	if summaryIndex, ok := indexByMessageID[SummaryMessageID(block.BlockID)]; ok &&
		summaryIndex >= startIndex && summaryIndex <= endIndex {
		return true
	}
	rawIndex, found := earliestIndexOfIDs(block.EffectiveMessageIDs, indexByMessageID)
	return found && rawIndex >= startIndex && rawIndex <= endIndex
}

// EarliestIndexOfIDs mirrors earliestIndexOfIds().
func EarliestIndexOfIDs(ids []string, indexByMessageID map[string]int) (int, bool) {
	return earliestIndexOfIDs(ids, indexByMessageID)
}

func earliestIndexOfIDs(ids []string, indexByMessageID map[string]int) (int, bool) {
	earliest := -1
	for _, id := range ids {
		index, ok := indexByMessageID[id]
		if !ok {
			continue
		}
		if earliest == -1 || index < earliest {
			earliest = index
		}
	}
	return earliest, earliest != -1
}

// ToResolvedBoundary mirrors toResolvedBoundary().
func ToResolvedBoundary(r ResolvedRange) ResolvedBoundary {
	return ResolvedBoundary{
		StartIndex:    r.StartIndex,
		EndIndex:      r.EndIndex,
		ProtectedGaps: r.ProtectedGaps,
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
