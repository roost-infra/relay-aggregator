package acp

import (
	"crypto/sha1"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
)

// This file ports kernel/src/wire/compress-detect.ts: compress-call detection
// on the core stream plus the replay guard that proves recorded ranges still
// cover the same content. Pure functions — no host types, no I/O.

// StreamCompressRange is one validated compress range.
type StreamCompressRange struct {
	StartRef        string
	EndRef          string
	Summary         string
	Topic           *string
	SummaryMaxChars *float64
	CompressCallID  string
}

// StreamCompressCall is a compress tool call normalized to validated ranges.
// ID is the tool-call id (replay dedup key).
type StreamCompressCall struct {
	ID     string
	Ranges []StreamCompressRange
}

// CompressToolCall is the call shape CompressToolArgs inspects.
type CompressToolCall struct {
	Name      string
	Arguments any
}

// CompressArgs is a normalized compress tool call: the content array plus the
// optional topic / summaryMaxChars from wherever they live.
type CompressArgs struct {
	Content         []any
	Topic           any
	SummaryMaxChars any
}

// CompressToolArgs mirrors compressToolArgs: extract a compress tool's
// arguments from two call shapes — direct `compress`, and the legacy `write` to
// `xd://compress` with args JSON-encoded one or two levels deep.
func CompressToolArgs(call CompressToolCall) (CompressArgs, bool) {
	args := call.Arguments
	if text, ok := args.(string); ok {
		parsed, ok := parseJSJSON(text)
		if !ok {
			return CompressArgs{}, false
		}
		args = parsed
	}
	if args == nil || !wireIsJSONObject(args) || wireIsArray(args) {
		return CompressArgs{}, false
	}
	if call.Name == "compress" {
		content, ok := wireArrayItems(wireGet(args, "content"))
		if !ok {
			return CompressArgs{}, false
		}
		return CompressArgs{
			Content:         content,
			Topic:           wireGet(args, "topic"),
			SummaryMaxChars: wireGet(args, "summaryMaxChars"),
		}, true
	}
	if call.Name != "write" {
		return CompressArgs{}, false
	}
	path := ""
	if rawPath, ok := wireGetString(args, "path"); ok {
		path = strings.SplitN(rawPath, "?", 2)[0]
		path = strings.TrimRight(path, "/")
	}
	if path != "xd://compress" {
		return CompressArgs{}, false
	}
	inner := wireGet(args, "content")
	if text, ok := inner.(string); ok {
		parsed, ok := parseJSJSON(text)
		if !ok {
			return CompressArgs{}, false
		}
		inner = parsed
	}
	if inner == nil || !wireIsObject(inner) {
		return CompressArgs{}, false
	}
	if content, ok := wireArrayItems(inner); ok {
		return CompressArgs{Content: content}, true
	}
	if content, ok := wireArrayItems(wireGet(inner, "content")); ok {
		return CompressArgs{
			Content:         content,
			Topic:           wireGet(inner, "topic"),
			SummaryMaxChars: wireGet(inner, "summaryMaxChars"),
		}, true
	}
	return CompressArgs{Content: []any{inner}}, true
}

// ToolCallNames mirrors toolCallNames: toolCallId → toolName for every
// tool-call piece.
func ToolCallNames(msgs []CoreMessage) map[string]string {
	names := make(map[string]string, len(msgs))
	for _, message := range msgs {
		if message.ContentType != ContentTypeToolCall || message.ToolCallID == nil ||
			*message.ToolCallID == "" || message.ToolName == nil || *message.ToolName == "" {
			continue
		}
		names[*message.ToolCallID] = *message.ToolName
	}
	return names
}

// ToolResultTextsCore mirrors toolResultTextsCore: toolCallId → result text.
func ToolResultTextsCore(msgs []CoreMessage) map[string]string {
	results := make(map[string]string, len(msgs))
	for _, message := range msgs {
		if message.ContentType != ContentTypeToolResult || message.ToolCallID == nil || *message.ToolCallID == "" {
			continue
		}
		results[*message.ToolCallID] = coreTextValue(message)
	}
	return results
}

// FindCompressCallsCore mirrors findCompressCallsCore: compress calls carried by
// a core tool-call piece.
func FindCompressCallsCore(msg CoreMessage) []StreamCompressCall {
	if msg.ContentType != ContentTypeToolCall || msg.ToolName == nil || *msg.ToolName == "" {
		return nil
	}
	var arguments any
	if msg.Text != nil {
		arguments = *msg.Text
	}
	args, ok := CompressToolArgs(CompressToolCall{Name: *msg.ToolName, Arguments: arguments})
	if !ok {
		return nil
	}
	callID := ""
	if msg.ToolCallID != nil {
		callID = *msg.ToolCallID
	}
	var callTopic *string
	if topic, ok := args.Topic.(string); ok {
		callTopic = &topic
	}
	var summaryMaxChars *float64
	if value, ok := args.SummaryMaxChars.(float64); ok {
		summaryMaxChars = &value
	}
	ranges := make([]StreamCompressRange, 0, len(args.Content))
	for _, item := range args.Content {
		startID, okStart := wireGetString(item, "startId")
		endID, okEnd := wireGetString(item, "endId")
		summary, okSummary := wireGetString(item, "summary")
		if !okStart || !okEnd || !okSummary || summary == "" {
			continue
		}
		var topic *string
		if itemTopic, ok := wireGetString(item, "topic"); ok {
			topic = &itemTopic
		} else {
			topic = callTopic
		}
		ranges = append(ranges, StreamCompressRange{
			StartRef:        startID,
			EndRef:          endID,
			Summary:         summary,
			Topic:           topic,
			SummaryMaxChars: summaryMaxChars,
			CompressCallID:  callID,
		})
	}
	if len(ranges) == 0 {
		return nil
	}
	return []StreamCompressCall{{ID: callID, Ranges: ranges}}
}

// CorePieceKey mirrors corePieceKey: role, contentType, toolName and the FIRST
// 4096 chars of text. The 4096 cap tells a benign tail drift from a genuine
// rewrite.
func CorePieceKey(cm CoreMessage) string {
	return string(cm.Role) + "|" + string(cm.ContentType) + "|" + coreStringValue(cm.ToolName, "") + "|" + jsCodeUnitSlice(coreTextValue(cm), 4096)
}

// SpanFingerprintCore mirrors spanFingerprintCore: SHA-1 of the content keys of
// the exact first/last covered pieces, first 8 hex chars.
func SpanFingerprintCore(coreMessages []CoreMessage, startID string, endID string) string {
	find := func(id string) *CoreMessage {
		for index := range coreMessages {
			if coreMessages[index].ID == id {
				return &coreMessages[index]
			}
		}
		return nil
	}
	first := find(startID)
	last := find(endID)
	if first == nil || last == nil {
		return ""
	}
	return sha1Prefix8(CorePieceKey(*first) + "\x00" + CorePieceKey(*last))
}

// SpanFingerprintCoreIdx mirrors spanFingerprintCoreIdx: index-based fallback
// fingerprint for a drifted boundary.
func SpanFingerprintCoreIdx(coreMessages []CoreMessage, startIdx int, endIdx int) string {
	if startIdx < 0 || startIdx >= len(coreMessages) || endIdx < 0 || endIdx >= len(coreMessages) {
		return ""
	}
	return sha1Prefix8(CorePieceKey(coreMessages[startIdx]) + "\x00" + CorePieceKey(coreMessages[endIdx]))
}

func sha1Prefix8(text string) string {
	sum := sha1.Sum([]byte(text))
	return hex.EncodeToString(sum[:])[:8]
}

// BlockLike is the structural subset the boundary resolvers need from a
// compression block. CompressionBlock satisfies it via BlockLikes.
type BlockLike struct {
	BlockID             string
	EffectiveMessageIDs []string
}

// BlockLikes converts kernel compression blocks into BlockLike values.
func BlockLikes(blocks []CompressionBlock) []BlockLike {
	likes := make([]BlockLike, 0, len(blocks))
	for _, block := range blocks {
		likes = append(likes, BlockLike{
			BlockID:             block.BlockID,
			EffectiveMessageIDs: block.EffectiveMessageIDs,
		})
	}
	return likes
}

var (
	boundaryBlockRefPattern = regexp.MustCompile(`(?i)^b([0-9]+)$`)
	boundaryMRefPattern     = regexp.MustCompile(`(?i)^m[0-9]+$`)
	posHintPattern          = regexp.MustCompile(`\[pos=([0-9,-]+)\]`)
	fpHintPattern           = regexp.MustCompile(`\[fp=([0-9a-f,-]+)\]`)
)

// BoundaryPick selects the earliest or latest covered piece for a block ref.
type BoundaryPick string

const (
	BoundaryPickMin BoundaryPick = "min"
	BoundaryPickMax BoundaryPick = "max"
)

// BoundaryRawCore mirrors boundaryRawCore: resolve a range boundary to the exact
// id of the piece it names, in content-hash space.
func BoundaryRawCore(ref string, byRef map[string]string, blocks []BlockLike, coreMessages []CoreMessage, pick BoundaryPick) string {
	if raw := byRef[ref]; raw != "" {
		return raw
	}
	match := boundaryBlockRefPattern.FindStringSubmatch(trimJSSpace(ref))
	if match == nil {
		return ""
	}
	want := "b" + match[1]
	var block *BlockLike
	for index := range blocks {
		if strings.ToLower(blocks[index].BlockID) == want {
			block = &blocks[index]
			break
		}
	}
	if block == nil {
		return ""
	}
	indexOf := func(id string) int {
		target := id
		if mapped, ok := byRef[id]; ok {
			target = mapped
		}
		for index := range coreMessages {
			if coreMessages[index].ID == target {
				return index
			}
		}
		return -1
	}
	best := -1
	for _, id := range block.EffectiveMessageIDs {
		index := indexOf(id)
		if index < 0 {
			continue
		}
		if best < 0 || (pick == BoundaryPickMin && index < best) || (pick == BoundaryPickMax && index > best) {
			best = index
		}
	}
	if best < 0 {
		return ""
	}
	return coreMessages[best].ID
}

// BoundaryIndexCore mirrors boundaryIndexCore: the STREAM INDEX of a boundary;
// on a dangling id fall back to the compress-time recorded index.
func BoundaryIndexCore(ref string, byRef map[string]string, blocks []BlockLike, coreMessages []CoreMessage, pick BoundaryPick, fallbackIdx int) int {
	id := BoundaryRawCore(ref, byRef, blocks, coreMessages, pick)
	if id != "" {
		for index := range coreMessages {
			if coreMessages[index].ID == id {
				return index
			}
		}
	}
	if fallbackIdx >= 0 && fallbackIdx < len(coreMessages) {
		return fallbackIdx
	}
	return -1
}

// RecoveredPosition is the diagnostic position pair of a recovered range.
type RecoveredPosition struct {
	Pos      string
	StartIdx int
	EndIdx   int
}

// ReplayRangeVerdict is the structured replay-guard verdict (issue #91).
type ReplayRangeVerdict struct {
	// Reject: the range must be dropped.
	Reject *string
	// Remap: dangling m-refs recovered by position, remapped to current refs.
	RemapStartRef *string
	RemapEndRef   *string
	// Hint: the result text carried a [pos=] pair for this range.
	Hint bool
	// Recovered: diagnostics — always logged when a recovery happens.
	Recovered *RecoveredPosition
}

// RefOfPieceCore mirrors refOfPieceCore: the current m-ref of the piece at
// stream index idx (inverse byRef scan). "" when the piece has no ref.
func RefOfPieceCore(coreMessages []CoreMessage, idx int, byRef map[string]string) string {
	if idx < 0 || idx >= len(coreMessages) {
		return ""
	}
	id := coreMessages[idx].ID
	if id == "" {
		return ""
	}
	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	jsSortStrings(refs)
	for _, ref := range refs {
		if byRef[ref] == id {
			return ref
		}
	}
	return ""
}

// RangeRef is a range boundary pair.
type RangeRef struct {
	StartRef string
	EndRef   string
}

// StaleRangeCore mirrors staleRangeCore: validate one recorded range against the
// rebuilt stream.
func StaleRangeCore(r RangeRef, rangeIndex int, resultText string, coreMessages []CoreMessage, callIndex int, byRef map[string]string, blocks []BlockLike) ReplayRangeVerdict {
	// Compress-time boundary positions (issue #91): the stream index each
	// boundary sat at when the call was recorded.
	pair := "-"
	if match := posHintPattern.FindStringSubmatch(resultText); match != nil {
		pieces := strings.Split(match[1], ",")
		if rangeIndex < len(pieces) {
			pair = pieces[rangeIndex]
		}
	}
	hinted := pair != "-"
	ps, pe := "", ""
	if pair != "-" {
		pieces := strings.Split(pair, "-")
		if len(pieces) > 0 {
			ps = pieces[0]
		}
		if len(pieces) > 1 {
			pe = pieces[1]
		}
	}
	fbStart := -1
	if ps != "" {
		if parsed, err := strconv.Atoi(ps); err == nil {
			fbStart = parsed
		}
	}
	fbEnd := -1
	if pe != "" {
		if parsed, err := strconv.Atoi(pe); err == nil {
			fbEnd = parsed
		}
	}
	startRaw := BoundaryRawCore(r.StartRef, byRef, blocks, coreMessages, BoundaryPickMin)
	endRaw := BoundaryRawCore(r.EndRef, byRef, blocks, coreMessages, BoundaryPickMax)
	rawStartIdx := -1
	if startRaw != "" {
		for index := range coreMessages {
			if coreMessages[index].ID == startRaw {
				rawStartIdx = index
				break
			}
		}
	}
	rawEndIdx := -1
	if endRaw != "" {
		for index := range coreMessages {
			if coreMessages[index].ID == endRaw {
				rawEndIdx = index
				break
			}
		}
	}
	startIdx := rawStartIdx
	if startIdx < 0 && fbStart >= 0 && fbStart < len(coreMessages) {
		startIdx = fbStart
	}
	endIdx := rawEndIdx
	if endIdx < 0 && fbEnd >= 0 && fbEnd < len(coreMessages) {
		endIdx = fbEnd
	}
	if startIdx < 0 || endIdx < 0 {
		if !boundaryBlockRefPattern.MatchString(trimJSSpace(r.StartRef)) &&
			!boundaryBlockRefPattern.MatchString(trimJSSpace(r.EndRef)) {
			reject := "unresolved " + r.StartRef + ".." + r.EndRef + " -> " +
				strconv.Itoa(startIdx) + ".." + strconv.Itoa(endIdx)
			return ReplayRangeVerdict{Reject: &reject, Hint: hinted}
		}
		return ReplayRangeVerdict{}
	}
	// The end piece must precede the call that issued it.
	if endIdx > callIndex {
		reject := "end idx " + strconv.Itoa(endIdx) + " > callIndex " + strconv.Itoa(callIndex)
		return ReplayRangeVerdict{Reject: &reject, Hint: hinted}
	}
	if match := fpHintPattern.FindStringSubmatch(resultText); match != nil {
		want := ""
		found := false
		pieces := strings.Split(match[1], ",")
		if rangeIndex < len(pieces) {
			want = pieces[rangeIndex]
			found = true
		}
		if found && want != "-" {
			got := SpanFingerprintCoreIdx(coreMessages, startIdx, endIdx)
			if want != got {
				reject := "fp " + r.StartRef + ".." + r.EndRef + " want " + want + " got " + got +
					" @" + strconv.Itoa(startIdx) + ".." + strconv.Itoa(endIdx)
				return ReplayRangeVerdict{Reject: &reject, Hint: hinted}
			}
		}
	}
	var remapStart, remapEnd *string
	if boundaryMRefPattern.MatchString(trimJSSpace(r.StartRef)) && rawStartIdx < 0 {
		ref := RefOfPieceCore(coreMessages, startIdx, byRef)
		if ref == "" {
			reject := "recovered " + r.StartRef + " @" + strconv.Itoa(startIdx) + " has no ref (protected piece)"
			return ReplayRangeVerdict{Reject: &reject, Hint: hinted}
		}
		remapStart = &ref
	}
	if boundaryMRefPattern.MatchString(trimJSSpace(r.EndRef)) && rawEndIdx < 0 {
		ref := RefOfPieceCore(coreMessages, endIdx, byRef)
		if ref == "" {
			reject := "recovered " + r.EndRef + " @" + strconv.Itoa(endIdx) + " has no ref (protected piece)"
			return ReplayRangeVerdict{Reject: &reject, Hint: hinted}
		}
		remapEnd = &ref
	}
	if remapStart == nil && remapEnd == nil {
		return ReplayRangeVerdict{}
	}
	return ReplayRangeVerdict{
		RemapStartRef: remapStart,
		RemapEndRef:   remapEnd,
		Recovered:     &RecoveredPosition{Pos: pair, StartIdx: startIdx, EndIdx: endIdx},
	}
}

// RangeFingerprintsCore mirrors rangeFingerprintsCore: one fingerprint per range
// for the replay guard, content-hash space.
func RangeFingerprintsCore(ranges []RangeRef, coreMessages []CoreMessage, byRef map[string]string, blocks []BlockLike) []string {
	fingerprints := make([]string, len(ranges))
	for index, r := range ranges {
		start := BoundaryRawCore(r.StartRef, byRef, blocks, coreMessages, BoundaryPickMin)
		end := ""
		if start != "" {
			end = BoundaryRawCore(r.EndRef, byRef, blocks, coreMessages, BoundaryPickMax)
		}
		if start != "" && end != "" {
			if fp := SpanFingerprintCore(coreMessages, start, end); len(fp) > 0 {
				fingerprints[index] = fp
				continue
			}
		}
		fingerprints[index] = "-"
	}
	return fingerprints
}

// RangePositionsCore mirrors rangePositionsCore: one boundary-index pair per
// range for the replay fallback (issue #91), aligned with
// RangeFingerprintsCore.
func RangePositionsCore(ranges []RangeRef, coreMessages []CoreMessage, byRef map[string]string, blocks []BlockLike) []string {
	positions := make([]string, len(ranges))
	for index, r := range ranges {
		start := BoundaryIndexCore(r.StartRef, byRef, blocks, coreMessages, BoundaryPickMin, -1)
		end := -1
		if start >= 0 {
			end = BoundaryIndexCore(r.EndRef, byRef, blocks, coreMessages, BoundaryPickMax, -1)
		}
		if start >= 0 && end >= 0 {
			positions[index] = strconv.Itoa(start) + "-" + strconv.Itoa(end)
		} else {
			positions[index] = "-"
		}
	}
	return positions
}
