package acp

import (
	"math"
	"strconv"
	"strings"
)

// HideConsumedResult is the result of hideConsumedCompressCalls
// (kernel/src/hide-consumed.ts HideConsumedResult).
type HideConsumedResult struct {
	Messages []CoreMessage `json:"messages"`
	Hidden   int           `json:"hidden"`
	// HiddenOrphanRefs holds the padded refs of ALL currently-hidden orphan
	// compress call/result messages (the persistent swept set, not just this
	// pass). Consumed by boundary resolution to snap a range endpoint onto a
	// hidden-but-intact orphan (#396).
	HiddenOrphanRefs []string `json:"hiddenOrphanRefs"`
	// NewlySweptCallIDs holds the orphan call ids newly swept by THIS pass (only
	// when a fold was pending); the node unions these into
	// state.sweptOrphanCallIds. Empty on quiet turns.
	NewlySweptCallIDs []string `json:"newlySweptCallIds"`
}

// CompressToolName is the bare compress tool name (kernel/src/compress-tools.ts
// COMPRESS_TOOL_NAME). It is the default isCompressTool predicate.
const CompressToolName = "compress"

const summaryStubChars = 200

// RefNum is the numeric position of a padded ref (mNNNNN -> NNNNN); nil when
// unmapped/blocked so the caller treats it as "position unknown" and never sweeps
// on a guess. Exported because applyCompression derives the fold sweep marker
// from covered message refs through the same helper so both sides agree on
// "unknown" (#3769).
func RefNum(ref *string) *int {
	if ref == nil || *ref == "" || *ref == BlockedRef {
		return nil
	}
	digits := make([]byte, 0, len(*ref))
	for index := 0; index < len(*ref); index++ {
		unit := (*ref)[index]
		if unit >= '0' && unit <= '9' {
			digits = append(digits, unit)
		}
	}
	if len(digits) == 0 {
		zero := 0
		return &zero
	}
	value, err := strconv.ParseFloat(string(digits), 64)
	if err != nil {
		if math.IsInf(value, 0) || math.IsNaN(value) {
			return nil
		}
	}
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return nil
	}
	if value > math.MaxInt64 {
		// JavaScript compares the float itself; any such ref is past every fold
		// marker the int-typed state can carry.
		saturated := math.MaxInt64
		return &saturated
	}
	number := int(value)
	return &number
}

func rangeKey(startRef string, endRef string) string {
	return startRef + "::" + endRef
}

// parsedCallText mirrors ParsedCallText: the rendered-tag prefix, the parsed
// ordered object, the content entries and whether content arrived stringified.
type parsedCallText struct {
	prefix           string
	object           *jsObject
	content          []any
	contentWasString bool
}

// parseCallText locates the first "{" (adapters persist a rendered ref tag in
// front of the tool-call text) and parses the rest. Returns nil when the args are
// absent, not JSON, not an object, or carry no usable content array.
func parseCallText(text *string) *parsedCallText {
	raw := ""
	if text != nil {
		raw = *text
	}
	start := strings.IndexByte(raw, '{')
	if start < 0 {
		return nil
	}
	parsed, ok := parseJSJSON(raw[start:])
	if !ok {
		return nil
	}
	object, ok := parsed.(*jsObject)
	if !ok {
		return nil
	}
	var content []any
	contentWasString := false
	if rawContent, ok := object.get("content"); ok {
		switch typed := rawContent.(type) {
		case *jsArray:
			content = typed.items
		case string:
			// Non-strict-tool providers sometimes stringify the content array
			// inside the JSON args; the compress tool accepts it, so the rewrite
			// must too (#230).
			contentWasString = true
			if inner, ok := parseJSJSON(typed); ok {
				if array, ok := inner.(*jsArray); ok {
					content = array.items
				}
			}
		}
	}
	if len(content) == 0 {
		return nil
	}
	return &parsedCallText{
		prefix:           raw[:start],
		object:           object,
		content:          content,
		contentWasString: contentWasString,
	}
}

// entryRange extracts (startId, endId) with the messageId fallback shared by
// every range comparison in the module. The fallback keys off the VALUE's type,
// exactly like upstream: an explicitly empty string is still a string and does
// NOT fall back.
func entryRange(entry any) (string, string) {
	object, ok := entry.(*jsObject)
	if !ok {
		return "", ""
	}
	return rangeField(object, "startId"), rangeField(object, "endId")
}

// rangeField mirrors `typeof e.<primary> === "string" ? e.<primary> :
// typeof e.messageId === "string" ? e.messageId : ""`.
func rangeField(object *jsObject, primary string) string {
	if value, ok := object.get(primary); ok {
		if text, ok := value.(string); ok {
			return text
		}
	}
	if value, ok := object.get("messageId"); ok {
		if text, ok := value.(string); ok {
			return text
		}
	}
	return ""
}

// quoteEntries returns the entries quotesActiveBlock/parseCallText inspect: the
// content array, a parsed stringified content array, or the object itself
// (flat {startId,endId} shape). ok=false means the stringified content is
// unparseable.
func quoteEntries(object *jsObject) ([]any, bool) {
	content, ok := object.get("content")
	if !ok {
		return []any{object}, true
	}
	switch typed := content.(type) {
	case *jsArray:
		return typed.items, true
	case string:
		inner, ok := parseJSJSON(typed)
		if !ok {
			return nil, false
		}
		array, ok := inner.(*jsArray)
		if !ok {
			return []any{}, true
		}
		return array.items, true
	}
	return []any{object}, true
}

// quotedRangeKeys returns the range keys a compress call's args quote.
func quotedRangeKeys(text *string) map[string]struct{} {
	parsed := parseCallText(text)
	keys := make(map[string]struct{})
	if parsed == nil {
		return keys
	}
	for _, entry := range parsed.content {
		start, end := entryRange(entry)
		if start != "" && end != "" {
			keys[rangeKey(start, end)] = struct{}{}
		}
	}
	return keys
}

// quotesActiveBlock reports whether this call's args quote the folded range of an
// ACTIVE block. Such a re-sent pair IS that block's summary carrier, so the
// fold-gated sweep must leave it alone. Unparseable args fail safe as NOT a
// carrier (under-sweep is safe, over-sweep is not).
func quotesActiveBlock(text *string, activeRangeKeys map[string]struct{}) bool {
	raw := ""
	if text != nil {
		raw = *text
	}
	start := strings.IndexByte(raw, '{')
	if start < 0 {
		return false
	}
	parsed, ok := parseJSJSON(raw[start:])
	if !ok {
		return false
	}
	object, ok := parsed.(*jsObject)
	if !ok {
		return false
	}
	entries, ok := quoteEntries(object)
	if !ok {
		return false
	}
	for _, entry := range entries {
		entryStart, entryEnd := entryRange(entry)
		if entryStart == "" || entryEnd == "" {
			continue
		}
		if _, ok := activeRangeKeys[rangeKey(entryStart, entryEnd)]; ok {
			return true
		}
	}
	return false
}

// compactEntry keeps a 200-char leading stub of an over-long summary; the block
// remains the durable record.
func compactEntry(entry any) (any, bool) {
	object, ok := entry.(*jsObject)
	if !ok {
		return entry, false
	}
	summaryValue, ok := object.get("summary")
	if !ok {
		return entry, false
	}
	summary, ok := summaryValue.(string)
	if !ok || utf16Units(summary) <= summaryStubChars {
		return entry, false
	}
	clone := object.clone()
	clone.set("summary", ClampPrefix(summary, summaryStubChars-1)+"…")
	return clone, true
}

// serializeCompacted rebuilds the args object with its content entries compacted,
// preserving the original shape (a stringified content array stays a string).
func serializeCompacted(object *jsObject, content []any, contentWasString bool) (string, bool) {
	changed := false
	compacted := make([]any, 0, len(content))
	for _, entry := range content {
		next, entryChanged := compactEntry(entry)
		if entryChanged {
			changed = true
		}
		compacted = append(compacted, next)
	}
	var outContent any
	if contentWasString {
		outContent = stringifyJSJSON(&jsArray{items: compacted})
	} else {
		outContent = &jsArray{items: compacted}
	}
	next := object.clone()
	next.set("content", outContent)
	return stringifyJSJSON(next), changed
}

func rewriteCompressText(text *string, liveKeys map[string]struct{}) *string {
	parsed := parseCallText(text)
	if parsed == nil {
		return nil
	}
	kept := make([]any, 0)
	for _, entry := range parsed.content {
		start, end := entryRange(entry)
		if _, ok := liveKeys[rangeKey(start, end)]; !ok {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == 0 {
		return nil
	}
	compacted, _ := serializeCompacted(parsed.object, kept, parsed.contentWasString)
	rewritten := parsed.prefix + compacted
	return &rewritten
}

func compactCompressText(text *string) *string {
	parsed := parseCallText(text)
	if parsed == nil {
		return nil
	}
	compacted, changed := serializeCompacted(parsed.object, parsed.content, parsed.contentWasString)
	if !changed {
		return nil
	}
	rewritten := parsed.prefix + compacted
	return &rewritten
}

type compressFate string

const (
	fateActive   compressFate = "active"
	fateInactive compressFate = "inactive"
	fateOrphan   compressFate = "orphan"
)

type messageInfo struct {
	isCompressCall bool
	fate           compressFate
}

// HideConsumedCompressCalls estimates which compress tool call/result pairs are
// already represented by a block and either hides them or rewrites their args
// (kernel/src/hide-consumed.ts).
//
// Orphaned compress calls (no matching block — failed attempts, or historical
// calls whose blocks predate compressCallId recording) stay visible until a REAL
// fold gives a cache-safe place to remove them (#3769). On a fold the node sweeps
// orphans at/after the fold's earliest start ref onto the persistent
// sweptOrphanCallIds set; orphans quoting an ACTIVE block's folded range are that
// block's summary carrier and are exempt. A nil isCompressTool matches the bare
// tool name "compress" only.
func HideConsumedCompressCalls(state *CompressionState, messages []CoreMessage, isCompressTool func(toolName string) bool) HideConsumedResult {
	if isCompressTool == nil {
		isCompressTool = func(toolName string) bool { return toolName == CompressToolName }
	}

	allBlockCallIDs := make(map[string]struct{})
	activeCallIDs := make(map[string]struct{})
	liveRangeKeysByCallID := make(map[string]map[string]struct{})
	legacyLiveByCallID := make(map[string]struct{})
	// Range keys over ALL blocks / ACTIVE blocks only — identity-by-range for
	// foreign-name carriers whose synthetic block id never equals the re-sent
	// host call id (#2970).
	anyBlockRangeKeys := make(map[string]struct{})
	activeRangeKeys := make(map[string]struct{})
	for _, block := range state.Blocks {
		if block.CompressCallID == nil || *block.CompressCallID == "" {
			continue
		}
		callID := *block.CompressCallID
		allBlockCallIDs[callID] = struct{}{}
		if block.StartRef != nil && block.EndRef != nil {
			anyBlockRangeKeys[rangeKey(*block.StartRef, *block.EndRef)] = struct{}{}
		}
		if !block.Active {
			continue
		}
		activeCallIDs[callID] = struct{}{}
		if block.StartRef == nil || block.EndRef == nil {
			legacyLiveByCallID[callID] = struct{}{}
			continue
		}
		key := rangeKey(*block.StartRef, *block.EndRef)
		activeRangeKeys[key] = struct{}{}
		if liveRangeKeysByCallID[callID] == nil {
			liveRangeKeysByCallID[callID] = make(map[string]struct{})
		}
		liveRangeKeysByCallID[callID][key] = struct{}{}
	}

	resolveFate := func(message *CoreMessage) compressFate {
		id := ""
		if message.ToolCallID != nil {
			id = *message.ToolCallID
		}
		if id != "" {
			if _, ok := activeCallIDs[id]; ok {
				return fateActive
			}
			if _, ok := allBlockCallIDs[id]; ok {
				return fateInactive
			}
		}
		// Foreign-name carriers resolve by the range they quote (their block's
		// startRef/endRef). Bare-name is always id-matched, so this branch is
		// unreachable for it.
		if id == "" || (message.ToolName != nil && *message.ToolName == CompressToolName) {
			return fateOrphan
		}
		quoted := quotedRangeKeys(message.Text)
		for key := range quoted {
			if _, ok := activeRangeKeys[key]; ok {
				return fateActive
			}
		}
		for key := range quoted {
			if _, ok := anyBlockRangeKeys[key]; ok {
				return fateInactive
			}
		}
		return fateOrphan
	}

	infos := make([]messageInfo, len(messages))
	for index := range messages {
		message := &messages[index]
		isCompressCall := message.ToolName != nil && *message.ToolName != "" &&
			isCompressTool(*message.ToolName) &&
			message.ContentType == ContentTypeToolCall
		fate := fateOrphan
		if isCompressCall {
			fate = resolveFate(message)
		}
		infos[index] = messageInfo{isCompressCall: isCompressCall, fate: fate}
	}

	// #3769: orphans are removed only where a real fold already moved the cached
	// breakpoint. sweptSet holds orphans removed on earlier folds (persistent and
	// monotonic across turns/restarts/upgrades); pendingOrphanSweepMinRef carries
	// this fold's earliest start ref so orphans at/after it are swept too.
	sweptSet := make(map[string]struct{}, len(state.SweptOrphanCallIDs))
	for _, callID := range state.SweptOrphanCallIDs {
		sweptSet[callID] = struct{}{}
	}
	foldMinRef := state.PendingOrphanSweepMinRef
	newlySweptCallIDs := make([]string, 0)

	keepCallIDs := make(map[string]struct{})
	hiddenCallIDs := make(map[string]struct{})
	for index := range messages {
		info := infos[index]
		callID := ""
		if messages[index].ToolCallID != nil {
			callID = *messages[index].ToolCallID
		}
		if !info.isCompressCall || callID == "" {
			continue
		}
		hide := false
		if info.fate == fateInactive {
			hide = true
		} else if info.fate == fateOrphan {
			var ref *string
			if value, ok := state.MessageRefs.ByRaw[messages[index].ID]; ok {
				ref = &value
			}
			if _, ok := sweptSet[callID]; ok {
				hide = true
			} else if ref != nil && containsString(state.HiddenOrphanRefs, *ref) {
				// Pre-#3769 states persisted the rotation's hidden set as message
				// refs (hiddenOrphanRefs). Honor it on upgrade: resurrecting a pair
				// the old kernel already removed would re-insert it mid-history and
				// break the cached prefix again.
				hide = true
			} else if foldMinRef != nil && !quotesActiveBlock(messages[index].Text, activeRangeKeys) {
				if number := RefNum(ref); number != nil && *number >= *foldMinRef {
					hide = true
					newlySweptCallIDs = append(newlySweptCallIDs, callID)
				}
			}
		}
		if hide {
			hiddenCallIDs[callID] = struct{}{}
		} else {
			keepCallIDs[callID] = struct{}{}
		}
	}

	fateByCallID := make(map[string]compressFate)
	for index := range messages {
		info := infos[index]
		var callID string
		if messages[index].ToolCallID != nil {
			callID = *messages[index].ToolCallID
		}
		if info.isCompressCall && callID != "" {
			fateByCallID[callID] = info.fate
		}
	}

	hidden := 0
	hiddenOrphanRefs := make([]string, 0)
	rememberHiddenRef := func(message *CoreMessage) {
		callID := ""
		if message.ToolCallID != nil {
			callID = *message.ToolCallID
		}
		if callID == "" {
			return
		}
		fate, ok := fateByCallID[callID]
		if !ok || fate != fateOrphan {
			return
		}
		ref, ok := state.MessageRefs.ByRaw[message.ID]
		if ok && ref != "" && ref != BlockedRef && !containsString(hiddenOrphanRefs, ref) {
			hiddenOrphanRefs = append(hiddenOrphanRefs, ref)
		}
	}

	result := make([]CoreMessage, 0, len(messages))
	for index := range messages {
		message := &messages[index]
		info := infos[index]
		hasCallID := message.ToolCallID != nil && *message.ToolCallID != ""
		callID := ""
		if hasCallID {
			callID = *message.ToolCallID
		}
		if info.isCompressCall && (!hasCallID || inSet(hiddenCallIDs, callID)) {
			hidden++
			rememberHiddenRef(message)
			continue
		}
		if message.ContentType == ContentTypeToolResult && hasCallID && inSet(hiddenCallIDs, callID) {
			hidden++
			rememberHiddenRef(message)
			continue
		}
		if info.isCompressCall && hasCallID && inSet(keepCallIDs, callID) {
			liveKeys, hasLiveKeys := liveRangeKeysByCallID[callID]
			if !hasLiveKeys && !inSet(legacyLiveByCallID, callID) &&
				(message.ToolName == nil || *message.ToolName != CompressToolName) {
				// Foreign-name carrier: derive live ranges from what it quotes.
				derived := make(map[string]struct{})
				for key := range quotedRangeKeys(message.Text) {
					if _, ok := activeRangeKeys[key]; ok {
						derived[key] = struct{}{}
					}
				}
				liveKeys = derived
				hasLiveKeys = true
			}
			if hasLiveKeys && len(liveKeys) > 0 && !inSet(legacyLiveByCallID, callID) {
				if rewritten := rewriteCompressText(message.Text, liveKeys); rewritten != nil {
					clone := *message
					clone.Text = rewritten
					result = append(result, clone)
					continue
				}
			}
			if compacted := compactCompressText(message.Text); compacted != nil {
				clone := *message
				clone.Text = compacted
				result = append(result, clone)
				continue
			}
		}
		result = append(result, *message)
	}

	return HideConsumedResult{
		Messages:          result,
		Hidden:            hidden,
		HiddenOrphanRefs:  hiddenOrphanRefs,
		NewlySweptCallIDs: newlySweptCallIDs,
	}
}

func inSet(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}
