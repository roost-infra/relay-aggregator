package acp

import (
	"sort"
	"strings"
	"unicode"
)

// SummaryHeader prefixes every rendered block summary (kernel/src/prune.ts
// SUMMARY_HEADER).
const SummaryHeader = "[Compressed conversation section]"

// summaryIDPrefix is the reserved prefix for rendered-summary ids. Hosts own
// their message ids and must never assign one with this prefix.
const summaryIDPrefix = "acp_summary_"

// SummaryMessageID is the transient visible id of an active block's rendered
// summary message. It is view-only and must never be persisted into a block's
// coverage.
func SummaryMessageID(blockID string) string {
	return summaryIDPrefix + blockID
}

// IsSummaryMessageID reports whether id carries the reserved summary prefix.
func IsSummaryMessageID(id string) bool {
	return strings.HasPrefix(id, summaryIDPrefix)
}

// BaseIDOf is everything before the first '#'. Sub-id projections
// (base#callId, base#r0, ...) are alternate renderings of the same original
// message, so coverage is decided per original message (#231). A leading '#'
// (index 0) is not a split point, matching upstream.
func BaseIDOf(id string) string {
	hash := strings.Index(id, "#")
	if hash > 0 {
		return id[:hash]
	}
	return id
}

// IsCovered reports whether id falls under any covered original message.
// coveredBases must be the baseIdOf set of the covered ids, built once per
// pass.
func IsCovered(id string, coveredBases map[string]struct{}) bool {
	_, ok := coveredBases[BaseIDOf(id)]
	return ok
}

// SeqInterval is one active block's exact unified-ledger coverage claim,
// [Start, End] inclusive.
type SeqInterval struct {
	Start int
	End   int
}

// CoveredSeqIntervals collects the exact ledger intervals of active blocks.
// The -1/-1 "no claim" sentinel written by host storage contributes nothing,
// and so does any interval with a negative bound; [0,0] remains a real claim
// (a block can genuinely cover only seq 0).
func CoveredSeqIntervals(state *CompressionState) []SeqInterval {
	intervals := make([]SeqInterval, 0)
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		if block.StartSeq != nil && block.EndSeq != nil &&
			*block.StartSeq >= 0 && *block.EndSeq >= *block.StartSeq {
			intervals = append(intervals, SeqInterval{Start: *block.StartSeq, End: *block.EndSeq})
		}
	}
	return intervals
}

// IsCoveredBySeq reports whether a message's ledger stamp falls inside any
// active block's exact interval claim. A nil seq (unstamped message) is never
// covered this way.
func IsCoveredBySeq(seq *int, intervals []SeqInterval) bool {
	if seq == nil {
		return false
	}
	for _, interval := range intervals {
		if *seq >= interval.Start && *seq <= interval.End {
			return true
		}
	}
	return false
}

// IsRenderedSummaryMessage reports whether a message has the exact shape prune
// emits. The reserved prefix alone is not sufficient: a host-authored message
// that reuses the id must not be treated as a rendered summary.
func IsRenderedSummaryMessage(message CoreMessage) bool {
	return IsSummaryMessageID(message.ID) &&
		message.Role == RoleSystem &&
		message.ContentType == ContentTypeText
}

// PruneOptions mirrors PruneOptions in kernel/src/prune.ts. InjectSummaries
// defaults to true when nil, HeadSummaryAnchors defaults to false, and a nil
// IsCompressTool matches the bare tool name "compress" only.
type PruneOptions struct {
	InjectSummaries    *bool
	HeadSummaryAnchors bool
	IsCompressTool     func(toolName string) bool
}

// Prune mirrors prune() from kernel/src/prune.ts: drop covered messages, inject
// one fresh rendered summary per active block at its anchor, then strip orphaned
// tool calls/results and dangling reasoning runs.
func Prune(messages []CoreMessage, state *CompressionState, options PruneOptions) []CoreMessage {
	covered := CoveredMessageIDs(state)
	if len(covered) == 0 {
		return copyMessages(messages)
	}
	coveredBases := make(map[string]struct{}, len(covered))
	for id := range covered {
		coveredBases[BaseIDOf(id)] = struct{}{}
	}

	inject := true
	if options.InjectSummaries != nil {
		inject = *options.InjectSummaries
	}
	isCompressTool := options.IsCompressTool
	if isCompressTool == nil {
		isCompressTool = func(name string) bool { return name == "compress" }
	}

	firstUserIndex := -1
	for index := range messages {
		if messages[index].Role == RoleUser {
			firstUserIndex = index
			break
		}
	}
	// #3640: an unresolved anchor parks immediately BEFORE the newest user
	// message, never at the tail.
	lastUserIndex := -1
	for index := len(messages) - 1; index >= 0; index-- {
		if messages[index].Role == RoleUser {
			lastUserIndex = index
			break
		}
	}

	baseIndexByID := make(map[string]int, len(messages))
	summaryIndexByID := make(map[string]int)
	for index := range messages {
		message := &messages[index]
		base := BaseIDOf(message.ID)
		if existing, ok := baseIndexByID[base]; !ok || index < existing {
			baseIndexByID[base] = index
		}
		if IsRenderedSummaryMessage(*message) {
			summaryIndexByID[message.ID] = index
		}
	}

	// #4311: a wire-visible compress call already carries the summary draft in
	// its arguments, so its block skips the anchor render.
	visibleCompressCallIDs := make(map[string]struct{})
	if inject {
		for index := range messages {
			message := &messages[index]
			if message.ContentType == ContentTypeToolCall &&
				message.ToolCallID != nil && *message.ToolCallID != "" &&
				message.ToolName != nil && isCompressTool(*message.ToolName) {
				visibleCompressCallIDs[*message.ToolCallID] = struct{}{}
			}
		}
	}

	fallbackIndex := len(messages)
	if !options.HeadSummaryAnchors {
		if lastUserIndex >= 0 {
			fallbackIndex = lastUserIndex
		}
	} else {
		fallbackIndex = 0
	}
	var anchors []summaryAnchor
	if inject {
		anchors = collectSummaryAnchors(state, baseIndexByID, summaryIndexByID, fallbackIndex, visibleCompressCallIDs)
	}
	knownSummaryIDs := make(map[string]struct{})
	if inject {
		for _, block := range state.Blocks {
			knownSummaryIDs[SummaryMessageID(block.BlockID)] = struct{}{}
		}
	}

	rebuilt := rebuildMessages(
		messages,
		coveredBases,
		CoveredSeqIntervals(state),
		firstUserIndex,
		anchors,
		knownSummaryIDs,
		options.HeadSummaryAnchors,
	)
	return stripOrphanedReasoning(
		stripOrphanedToolResults(
			stripOrphanedToolCalls(rebuilt, isCompressTool),
		),
	)
}

func copyMessages(messages []CoreMessage) []CoreMessage {
	out := make([]CoreMessage, len(messages))
	copy(out, messages)
	return out
}

// summaryAnchor is one active block's render position (upstream's local
// SummaryAnchor interface; deliberately unexported).
type summaryAnchor struct {
	BlockID  string
	Summary  string
	Topic    *string
	InsertAt int
	// Unresolved is true when no anchor id was present in the input (the
	// substrate is off the wire). Unresolved anchors park before the newest user
	// message and are exempt from the first-user-pin lower bound.
	Unresolved bool
}

func collectSummaryAnchors(
	state *CompressionState,
	baseIndexByID map[string]int,
	summaryIndexByID map[string]int,
	fallbackIndex int,
	visibleCompressCallIDs map[string]struct{},
) []summaryAnchor {
	anchors := make([]summaryAnchor, 0)
	for _, block := range ActiveBlocks(state) {
		// #5765 retire: the block is intentionally out of the resident view.
		if block.Retired != nil && *block.Retired {
			continue
		}
		// #4311: the originating call is on the wire; its arguments carry the
		// summary text.
		if block.CompressCallID != nil {
			if _, visible := visibleCompressCallIDs[*block.CompressCallID]; visible {
				continue
			}
		}
		// Prefer the position of an already-rendered summary so it stays in
		// place on a previously-pruned view.
		if existingIndex, ok := summaryIndexByID[SummaryMessageID(block.BlockID)]; ok {
			anchors = append(anchors, summaryAnchor{
				BlockID:  block.BlockID,
				Summary:  block.Summary,
				Topic:    block.Topic,
				InsertAt: existingIndex,
			})
			continue
		}
		// #2733: anchor on the block's DIRECT range, not the merged effective
		// set; legacy persisted blocks fall back to the effective set.
		anchorIDs := block.DirectMessageIDs
		if len(anchorIDs) == 0 {
			anchorIDs = block.EffectiveMessageIDs
		}
		earliest := -1
		for _, id := range anchorIDs {
			index, ok := baseIndexByID[BaseIDOf(id)]
			if ok && (earliest < 0 || index < earliest) {
				earliest = index
			}
		}
		insertAt := fallbackIndex
		resolved := earliest >= 0
		if resolved {
			insertAt = earliest
		}
		anchors = append(anchors, summaryAnchor{
			BlockID:    block.BlockID,
			Summary:    block.Summary,
			Topic:      block.Topic,
			InsertAt:   insertAt,
			Unresolved: !resolved,
		})
	}
	sortAnchors(anchors)
	return anchors
}

func sortAnchors(anchors []summaryAnchor) {
	sort.SliceStable(anchors, func(left, right int) bool {
		return anchors[left].InsertAt < anchors[right].InsertAt
	})
}

// anchorPairingIndex holds per-rebuild indexes for anchor pairing (#498).
type anchorPairingIndex struct {
	// runStart[i] is the start of the maximal consecutive assistant-role run
	// containing i, or -1 when messages[i] is not assistant.
	runStart []int
	// prefixEnd[i] is the farthest firstResultIndex(callID)+1 across assistant
	// tool-call messages at positions < i. Length len(messages)+1.
	prefixEnd []int
}

func buildAnchorPairingIndex(messages []CoreMessage) anchorPairingIndex {
	n := len(messages)

	// A duplicate call id can appear on multiple results; the earliest position
	// is the pairing boundary.
	resultIndexByCallID := make(map[string]int)
	for at := range messages {
		message := &messages[at]
		if message.ContentType != ContentTypeToolResult {
			continue
		}
		if message.ToolCallID == nil {
			continue
		}
		if _, seen := resultIndexByCallID[*message.ToolCallID]; !seen {
			resultIndexByCallID[*message.ToolCallID] = at
		}
	}

	runStart := make([]int, n)
	for i := range runStart {
		runStart[i] = -1
	}
	for i := 0; i < n; {
		if messages[i].Role != RoleAssistant {
			i++
			continue
		}
		j := i
		for j+1 < n && messages[j+1].Role == RoleAssistant {
			j++
		}
		for k := i; k <= j; k++ {
			runStart[k] = i
		}
		i = j + 1
	}

	prefixEnd := make([]int, n+1)
	for i := 0; i < n; i++ {
		message := &messages[i]
		end := 0
		if message.Role == RoleAssistant &&
			message.ContentType == ContentTypeToolCall &&
			message.ToolCallID != nil {
			if resultIndex, ok := resultIndexByCallID[*message.ToolCallID]; ok {
				end = resultIndex + 1
			}
		}
		prefixEnd[i+1] = max(prefixEnd[i], end)
	}
	return anchorPairingIndex{runStart: runStart, prefixEnd: prefixEnd}
}

func pairSafeAnchorIndex(messages []CoreMessage, index int, ix anchorPairingIndex) int {
	n := len(messages)
	safe := index
	// Consecutive assistant cores merge into one wire message, so an anchor
	// inside a run moves back to the run's start.
	if safe > 0 && safe < n {
		start := ix.runStart[safe]
		if start >= 0 && messages[safe-1].Role == RoleAssistant {
			safe = start
		}
	}
	// Degenerate inputs outside [0, n] have no prefix to scan.
	if safe < 0 || safe > n {
		return safe
	}
	// A summary may never separate a tool call from its result: each move lands
	// just past a result, so the loop reaches a fixed point.
	for guard := 0; guard < n; guard++ {
		next := max(safe, ix.prefixEnd[safe])
		if next == safe {
			break
		}
		safe = next
	}
	return safe
}

func wireIndexOf(message CoreMessage) *int {
	return message.WireIndex
}

func rebuildMessages(
	messages []CoreMessage,
	coveredBases map[string]struct{},
	seqIntervals []SeqInterval,
	firstUserIndex int,
	anchors []summaryAnchor,
	knownSummaryIDs map[string]struct{},
	headAnchors bool,
) []CoreMessage {
	// #3642: the first-user pin protects the OPENING WIRE MESSAGE, not merely
	// its first core. Canonical granularity can split it into a run of user
	// cores sharing one wireIndex.
	firstUserPinEnd := firstUserIndex + 1
	if firstUserIndex >= 0 {
		if firstWire := wireIndexOf(messages[firstUserIndex]); firstWire != nil {
			for firstUserPinEnd < len(messages) &&
				messages[firstUserPinEnd].Role == RoleUser &&
				wireIndexOf(messages[firstUserPinEnd]) != nil &&
				*wireIndexOf(messages[firstUserPinEnd]) == *firstWire {
				firstUserPinEnd++
			}
		}
	}

	var ix *anchorPairingIndex
	if len(anchors) > 0 {
		built := buildAnchorPairingIndex(messages)
		ix = &built
	}
	safeAnchors := make([]summaryAnchor, len(anchors))
	for i, anchor := range anchors {
		safe := anchor
		if ix != nil {
			safe.InsertAt = pairSafeAnchorIndex(messages, anchor.InsertAt, *ix)
		}
		// #2733/#3642: a summary may NEVER precede the session's pinned opening
		// wire message; handoff views (headAnchors) keep chronological head
		// placement.
		if !headAnchors {
			if safe.Unresolved {
				safe.InsertAt = max(safe.InsertAt, firstUserIndex)
			} else {
				safe.InsertAt = max(safe.InsertAt, firstUserPinEnd)
			}
		}
		safeAnchors[i] = safe
	}
	sortAnchors(safeAnchors)

	result := make([]CoreMessage, 0, len(messages)+len(safeAnchors))
	pending := 0
	for index := 0; index < len(messages); index++ {
		for pending < len(safeAnchors) && safeAnchors[pending].InsertAt == index {
			result = append(result, renderSummary(safeAnchors[pending]))
			pending++
		}
		// First-user-message pin: deliberately BEFORE the covered check, so a
		// compress range can never strip the last guaranteed user message.
		if index == firstUserIndex && firstUserIndex >= 0 {
			for k := index; k < firstUserPinEnd; k++ {
				result = append(result, messages[k])
			}
			index = firstUserPinEnd - 1
			continue
		}
		if IsCovered(messages[index].ID, coveredBases) {
			continue
		}
		// #4316 layer 3: positional coverage; runs after the pin and the id
		// path so unstamped behavior is untouched.
		if IsCoveredBySeq(messages[index].LedgerSeq, seqIntervals) {
			continue
		}
		// A stale rendered copy from a previously-pruned view is replaced by the
		// fresh render above (active blocks) or by the successor's summary
		// (consumed blocks, #2733).
		if IsRenderedSummaryMessage(messages[index]) {
			if _, known := knownSummaryIDs[messages[index].ID]; known {
				continue
			}
		}
		result = append(result, messages[index])
	}
	for pending < len(safeAnchors) {
		result = append(result, renderSummary(safeAnchors[pending]))
		pending++
	}
	return result
}

func renderSummary(anchor summaryAnchor) CoreMessage {
	body := jsTrimSpace(anchor.Summary)
	topicLine := SummaryHeader
	if anchor.Topic != nil && *anchor.Topic != "" {
		topicLine = SummaryHeader + " — " + *anchor.Topic
	}
	text := topicLine
	if len(body) != 0 {
		text = topicLine + "\n" + body
	}
	return CoreMessage{
		ID:          SummaryMessageID(anchor.BlockID),
		Role:        RoleSystem,
		ContentType: ContentTypeText,
		Text:        &text,
	}
}

// stripOrphanedToolResults drops tool-results whose declaring tool-call is not
// visible *before* them. Pairing is by order, not set membership (#3046).
func stripOrphanedToolResults(messages []CoreMessage) []CoreMessage {
	openCallIDs := make(map[string]struct{})
	drop := make(map[int]struct{})
	for i := range messages {
		message := &messages[i]
		if message.ContentType == ContentTypeToolCall {
			if message.ToolCallID != nil && *message.ToolCallID != "" {
				openCallIDs[*message.ToolCallID] = struct{}{}
			}
		} else if message.ContentType == ContentTypeToolResult &&
			message.ToolCallID != nil && *message.ToolCallID != "" {
			if _, open := openCallIDs[*message.ToolCallID]; !open {
				drop[i] = struct{}{}
			}
		}
	}
	if len(drop) == 0 {
		return messages
	}
	return filterOut(messages, drop)
}

// stripOrphanedToolCalls drops tool-calls that no visible tool-result answers
// *after* them, except compress calls (their result is managed by
// hideConsumedCompressCalls).
func stripOrphanedToolCalls(messages []CoreMessage, isCompressTool func(toolName string) bool) []CoreMessage {
	answeredCallIDs := make(map[string]struct{})
	drop := make(map[int]struct{})
	for i := len(messages) - 1; i >= 0; i-- {
		message := &messages[i]
		if message.ContentType == ContentTypeToolResult {
			if message.ToolCallID != nil && *message.ToolCallID != "" {
				answeredCallIDs[*message.ToolCallID] = struct{}{}
			}
		} else if message.ContentType == ContentTypeToolCall &&
			message.ToolCallID != nil && *message.ToolCallID != "" {
			if message.ToolName != nil && isCompressTool(*message.ToolName) {
				continue
			}
			if _, answered := answeredCallIDs[*message.ToolCallID]; !answered {
				drop[i] = struct{}{}
			}
		}
	}
	if len(drop) == 0 {
		return messages
	}
	return filterOut(messages, drop)
}

// stripOrphanedReasoning drops reasoning runs that are not immediately
// followed by their assistant text/tool-call companion.
func stripOrphanedReasoning(messages []CoreMessage) []CoreMessage {
	drop := make(map[int]struct{})
	for i := 0; i < len(messages); i++ {
		if _, dropped := drop[i]; dropped {
			continue
		}
		if messages[i].ContentType != ContentTypeReasoning {
			continue
		}
		j := i
		for j+1 < len(messages) && messages[j+1].ContentType == ContentTypeReasoning {
			j++
		}
		var companion *CoreMessage
		if j+1 < len(messages) {
			companion = &messages[j+1]
		}
		hasCompanion := companion != nil &&
			companion.Role == RoleAssistant &&
			(companion.ContentType == ContentTypeText || companion.ContentType == ContentTypeToolCall)
		if !hasCompanion {
			for k := i; k <= j; k++ {
				drop[k] = struct{}{}
			}
		}
	}
	if len(drop) == 0 {
		return messages
	}
	return filterOut(messages, drop)
}

// jsTrimSpace is JavaScript's String.prototype.trim character set: the
// ECMAScript WhiteSpace + LineTerminator set. Go's strings.TrimSpace differs at
// the edges (it trims U+0085 but not U+FEFF), and summary bodies are rendered
// verbatim into model-visible bytes.
func jsTrimSpace(text string) string {
	return strings.TrimFunc(text, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\ufeff', '\u2028', '\u2029':
			return true
		}
		return unicode.Is(unicode.Zs, r)
	})
}

func filterOut(messages []CoreMessage, drop map[int]struct{}) []CoreMessage {
	out := make([]CoreMessage, 0, len(messages)-len(drop))
	for index := range messages {
		if _, dropped := drop[index]; dropped {
			continue
		}
		out = append(out, messages[index])
	}
	return out
}
