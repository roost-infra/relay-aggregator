package acp

import (
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// This file ports kernel/src/recommend.ts: protection + recommendation.

// estimateTextTokens mirrors estimateTextTokens (chars/4, UTF-16 length).
func estimateTextTokens(text string) int {
	return (utf16Units(text) + 3) / 4
}

func isSyntheticOrPruned(message CoreMessage, covered map[string]struct{}) bool {
	if message.Text != nil && strings.HasPrefix(*message.Text, SummaryHeader) {
		return true
	}
	_, isCovered := covered[message.ID]
	return isCovered
}

var refNumberPattern = regexp.MustCompile(`(?i)^m(\d+)$`)

func refNumberOrNil(ref string) (int, bool) {
	match := refNumberPattern.FindStringSubmatch(ref)
	if match == nil {
		return 0, false
	}
	value, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, false
	}
	return value, true
}

func hasDeadRefBetween(deadRefNums map[int]struct{}, lo, hi int) bool {
	for n := range deadRefNums {
		if n > lo && n < hi {
			return true
		}
	}
	return false
}

// ComputeProtectedRefs mirrors computeProtectedRefs: the soft-protection zone
// at the tail of the conversation (last N messages, last N tokens, last visible
// user message, plus tool-pair closure #2886).
func ComputeProtectedRefs(messages []CoreMessage, state *CompressionState, config Config, countTokens TokenCountFn) map[string]struct{} {
	if countTokens == nil {
		countTokens = estimateTextTokens
	}
	preserveN := config.PreserveRecentMessages
	preserveTokens := config.PreserveRecentTokens
	covered := CoveredMessageIDs(state)

	result := make(map[string]struct{})
	type visibleEntry struct {
		ref    string
		tokens int
	}
	visible := make([]visibleEntry, 0)

	for _, message := range messages {
		if isSyntheticOrPruned(message, covered) {
			continue
		}
		patterns := config.NeverPreserveRecentTools
		var patternsPtr *[]string
		if patterns != nil {
			patternsPtr = &patterns
		}
		if IsNeverPreserveRecent(message, patternsPtr, config.PreserveRecentTools) {
			continue
		}
		ref, ok := state.MessageRefs.ByRaw[message.ID]
		if !ok || ref == BlockedRef {
			continue
		}
		visible = append(visible, visibleEntry{ref: ref, tokens: CountMessageTokens(message, countTokens)})
	}

	if preserveN > 0 {
		start := len(visible) - preserveN
		if start < 0 {
			start = 0
		}
		for _, entry := range visible[start:] {
			result[entry.ref] = struct{}{}
		}
	}

	if preserveTokens > 0 {
		tokenAccum := 0
		for i := len(visible) - 1; i >= 0 && tokenAccum < preserveTokens; i-- {
			result[visible[i].ref] = struct{}{}
			tokenAccum += visible[i].tokens
		}
	}

	if preserveN > 0 {
		anchor := LastUserAnchor(messages, covered, config)
		if anchor != nil {
			if ref, ok := state.MessageRefs.ByRaw[anchor.ID]; ok && ref != BlockedRef {
				result[ref] = struct{}{}
			}
		}
	}

	// #2886: close the tool-pair gap.
	{
		msgByRef := make(map[string]*CoreMessage)
		for i := range messages {
			message := &messages[i]
			if message.ID == "" {
				continue
			}
			ref, ok := state.MessageRefs.ByRaw[message.ID]
			if ok && ref != BlockedRef {
				msgByRef[ref] = message
			}
		}
		callRefByToolCallID := make(map[string]string)
		resultRefByToolCallID := make(map[string]string)
		for _, message := range messages {
			if message.ID == "" || message.ToolCallID == nil {
				continue
			}
			if isSyntheticOrPruned(message, covered) {
				continue
			}
			ref, ok := state.MessageRefs.ByRaw[message.ID]
			if !ok || ref == BlockedRef {
				continue
			}
			if message.ContentType == ContentTypeToolCall {
				callRefByToolCallID[*message.ToolCallID] = ref
			} else if message.ContentType == ContentTypeToolResult {
				resultRefByToolCallID[*message.ToolCallID] = ref
			}
		}
		snapshot := make([]string, 0, len(result))
		for ref := range result {
			snapshot = append(snapshot, ref)
		}
		sort.Strings(snapshot)
		for _, ref := range snapshot {
			message := msgByRef[ref]
			if message == nil || message.ToolCallID == nil {
				continue
			}
			if message.ContentType == ContentTypeToolCall {
				if paired, ok := resultRefByToolCallID[*message.ToolCallID]; ok {
					result[paired] = struct{}{}
				}
			} else if message.ContentType == ContentTypeToolResult {
				if paired, ok := callRefByToolCallID[*message.ToolCallID]; ok {
					result[paired] = struct{}{}
				}
			}
		}
	}

	return result
}

type compressibleInfo struct {
	id     string
	ref    string
	gap    bool
	tokens int
	chars  int
	isTool bool
	isUser bool
	index  int
}

type protectedInfo struct {
	ref    string
	gap    bool
	tokens int
	tools  []string
	index  int
}

// BuildCompressibleRanges mirrors buildCompressibleRanges. protectedZoneRefs
// holds REF ids; integritySource nil means "use messages".
func BuildCompressibleRanges(messages []CoreMessage, state *CompressionState, config Config, protectedZoneRefs map[string]struct{}, countTokens TokenCountFn, integritySource []CoreMessage) ContextRanges {
	if countTokens == nil {
		countTokens = estimateTextTokens
	}
	compressibleMsgs := make([]compressibleInfo, 0)
	protectedMsgs := make([]protectedInfo, 0)
	covered := CoveredMessageIDs(state)

	protectedCallIDs := collectProtectedToolCallIDs(messages, config)
	failedCompressCallIDs := collectFailedCompressCallIDs(messages, config)
	latest := CollectLatestProtected(messages, config)
	for id := range latest.CallIDs {
		protectedCallIDs[id] = struct{}{}
	}

	skipSinceCompressible := false
	skipSinceProtected := false
	msgIndex := -1
	deadRefNums := make(map[int]struct{})
	for _, ref := range state.DeadRefs {
		if num, ok := refNumberOrNil(ref); ok {
			deadRefNums[num] = struct{}{}
		}
	}
	lastCompressibleRefNum := -1
	haveLastCompressible := false

	for _, message := range messages {
		msgIndex++
		ref, ok := state.MessageRefs.ByRaw[message.ID]
		if !ok || ref == BlockedRef {
			continue
		}
		if isSyntheticOrPruned(message, covered) {
			skipSinceCompressible = true
			skipSinceProtected = true
			continue
		}
		if IsLiveCheckpointCarrier(message.SummaryOfBlockID, state) {
			skipSinceCompressible = true
			skipSinceProtected = true
			continue
		}
		if HasUnrecoverableMediaPayload(message) {
			skipSinceCompressible = true
			skipSinceProtected = true
			continue
		}
		if isMessageProtectedWithPairing(message, config, protectedCallIDs, failedCompressCallIDs) ||
			IsMessageLatestProtected(message, latest) {
			tools := make([]string, 0)
			if message.ToolName != nil && *message.ToolName != "" {
				tools = append(tools, *message.ToolName)
			}
			protectedMsgs = append(protectedMsgs, protectedInfo{
				ref:    ref,
				gap:    skipSinceProtected,
				tokens: CountMessageTokens(message, countTokens),
				tools:  tools,
				index:  msgIndex,
			})
			skipSinceProtected = false
			skipSinceCompressible = true
			continue
		}
		if protectedZoneRefs != nil {
			if _, inZone := protectedZoneRefs[ref]; inZone {
				skipSinceCompressible = true
				skipSinceProtected = true
				continue
			}
		}

		curRefNum, haveCurRef := refNumberOrNil(ref)
		if len(deadRefNums) > 0 && haveCurRef && haveLastCompressible {
			lo, hi := curRefNum, lastCompressibleRefNum
			if lo > hi {
				lo, hi = hi, lo
			}
			if hi-lo > 1 && hasDeadRefBetween(deadRefNums, lo, hi) {
				skipSinceCompressible = true
			}
		}
		chars := 0
		if message.Text != nil {
			chars = utf16Units(*message.Text)
		}
		compressibleMsgs = append(compressibleMsgs, compressibleInfo{
			id:     message.ID,
			ref:    ref,
			gap:    skipSinceCompressible,
			tokens: CountMessageTokens(message, countTokens),
			chars:  chars,
			isTool: IsToolMessage(message),
			isUser: message.Role == RoleUser,
			index:  msgIndex,
		})
		if haveCurRef {
			lastCompressibleRefNum = curRefNum
			haveLastCompressible = true
		}
		skipSinceCompressible = false
		skipSinceProtected = true
	}

	source := integritySource
	if source == nil {
		source = messages
	}
	foldable := make(map[string]struct{}, len(compressibleMsgs))
	for _, info := range compressibleMsgs {
		foldable[info.id] = struct{}{}
	}
	unfoldedIDs := ComputeIntegrityWithdrawals(source, foldable, nil, covered).Withdrawn
	if unfoldedIDs.Len() > 0 {
		gapPending := false
		kept := make([]compressibleInfo, 0, len(compressibleMsgs))
		for _, info := range compressibleMsgs {
			if unfoldedIDs.Has(info.id) {
				gapPending = true
				continue
			}
			if gapPending {
				info.gap = true
			}
			kept = append(kept, info)
			gapPending = false
		}
		compressibleMsgs = kept
	}

	compressible := make([]CompressibleRange, 0)
	groups := SegmentGroupsBy(compressibleMsgs, func(info compressibleInfo) SegmentItem {
		return SegmentItem{Ref: info.ref, GapBefore: info.gap, IsUser: info.isUser}
	})
	for _, group := range groups {
		first := group[0]
		startIndex := first.index
		endIndex := first.index
		count := 1
		tokens := first.tokens
		chars := first.chars
		toolPct := 0
		if first.isTool {
			toolPct = 100
		}
		userMsgs := 0
		if first.isUser {
			userMsgs = 1
		}
		_ = userMsgs
		rangeItem := CompressibleRange{
			StartRef:   first.ref,
			EndRef:     first.ref,
			StartIndex: &startIndex,
			EndIndex:   &endIndex,
			Count:      count,
			Tokens:     tokens,
			Chars:      &chars,
			ToolPct:    toolPct,
			TextPct:    100 - toolPct,
		}
		rangeItem.UserMsgs = &userMsgs
		for i := 1; i < len(group); i++ {
			info := group[i]
			rangeItem.EndRef = info.ref
			endIndex = info.index
			rangeItem.EndIndex = &endIndex
			rangeItem.Count++
			rangeItem.Tokens += info.tokens
			chars += info.chars
			rangeItem.Chars = &chars
			if info.isUser {
				userMsgs++
				rangeItem.UserMsgs = &userMsgs
			}
			if info.isTool {
				rangeItem.ToolPct = jsRound(float64(rangeItem.ToolPct*(rangeItem.Count-1)+100) / float64(rangeItem.Count))
			} else {
				rangeItem.ToolPct = jsRound(float64(rangeItem.ToolPct*(rangeItem.Count-1)) / float64(rangeItem.Count))
			}
			rangeItem.TextPct = 100 - rangeItem.ToolPct
		}
		compressible = append(compressible, rangeItem)
	}

	protectedRanges := make([]ProtectedRange, 0)
	var pcur *ProtectedRange
	for _, info := range protectedMsgs {
		if pcur != nil && info.gap {
			protectedRanges = append(protectedRanges, *pcur)
			pcur = nil
		}
		if pcur == nil {
			pcur = &ProtectedRange{
				StartRef:   info.ref,
				EndRef:     info.ref,
				Count:      1,
				Tokens:     info.tokens,
				Tools:      append(make([]string, 0, len(info.tools)), info.tools...),
				StartIndex: info.index,
				EndIndex:   info.index,
			}
		} else {
			pcur.EndRef = info.ref
			pcur.EndIndex = info.index
			pcur.Count++
			pcur.Tokens += info.tokens
			for _, tool := range info.tools {
				if !containsString(pcur.Tools, tool) {
					pcur.Tools = append(pcur.Tools, tool)
				}
			}
		}
	}
	if pcur != nil {
		protectedRanges = append(protectedRanges, *pcur)
	}

	markNoMergeAcrossDeadHoles(compressible, protectedRanges, deadRefNums)

	filtered := make([]CompressibleRange, 0, len(compressible))
	for _, item := range compressible {
		if item.Tokens > 0 {
			filtered = append(filtered, item)
		}
	}
	return ContextRanges{Compressible: filtered, Protected: protectedRanges}
}

func markNoMergeAcrossDeadHoles(compressible []CompressibleRange, protected []ProtectedRange, deadRefNums map[int]struct{}) {
	if len(deadRefNums) == 0 || len(compressible)+len(protected) < 2 {
		return
	}
	type target struct {
		startIndex *int
		startRef   string
		endRef     string
		noMerge    **bool
	}
	all := make([]target, 0, len(compressible)+len(protected))
	startPos := func(startIndex *int, startRef string) int {
		if startIndex != nil {
			return *startIndex
		}
		if num, ok := refNumberOrNil(startRef); ok {
			return num
		}
		return 0
	}
	for i := range compressible {
		all = append(all, target{
			startIndex: compressible[i].StartIndex,
			startRef:   compressible[i].StartRef,
			endRef:     compressible[i].EndRef,
			noMerge:    &compressible[i].NoMergeBefore,
		})
	}
	for i := range protected {
		all = append(all, target{
			startIndex: func() *int { value := protected[i].StartIndex; return &value }(),
			startRef:   protected[i].StartRef,
			endRef:     protected[i].EndRef,
			noMerge:    &protected[i].NoMergeBefore,
		})
	}
	sort.SliceStable(all, func(i, j int) bool {
		return startPos(all[i].startIndex, all[i].startRef) < startPos(all[j].startIndex, all[j].startRef)
	})
	for i := 1; i < len(all); i++ {
		prevEnd, okPrev := refNumberOrNil(all[i-1].endRef)
		curStart, okCur := refNumberOrNil(all[i].startRef)
		if !okPrev || !okCur {
			continue
		}
		lo, hi := prevEnd, curStart
		if lo > hi {
			lo, hi = hi, lo
		}
		if hi-lo > 1 && hasDeadRefBetween(deadRefNums, lo, hi) {
			if all[i].noMerge != nil {
				value := true
				*all[i].noMerge = &value
			}
		}
	}
}

func jsRound(value float64) int {
	return int(math.Floor(value + 0.5))
}

func rangeChars(r CompressibleRange) int {
	if r.Chars != nil {
		return *r.Chars
	}
	return r.Tokens * 4
}

func mergeBatch(batch []CompressibleRange) CompressibleRange {
	first := batch[0]
	last := batch[len(batch)-1]
	count := 0
	tokens := 0
	chars := 0
	toolPctAccum := 0
	userMsgs := 0
	for _, r := range batch {
		count += r.Count
		tokens += r.Tokens
		chars += rangeChars(r)
		toolPctAccum += r.ToolPct * r.Count
		if r.UserMsgs != nil {
			userMsgs += *r.UserMsgs
		}
	}
	toolPct := jsRound(float64(toolPctAccum) / float64(count))
	merged := CompressibleRange{
		StartRef: first.StartRef,
		EndRef:   last.EndRef,
		Count:    count,
		Tokens:   tokens,
		Chars:    &chars,
		ToolPct:  toolPct,
		TextPct:  100 - toolPct,
	}
	merged.UserMsgs = &userMsgs
	if first.StartIndex != nil && last.EndIndex != nil {
		minStart := first.StartIndex
		maxEnd := last.EndIndex
		for _, r := range batch {
			if r.StartIndex != nil && *r.StartIndex < *minStart {
				value := *r.StartIndex
				minStart = &value
			}
			if r.EndIndex != nil && *r.EndIndex > *maxEnd {
				value := *r.EndIndex
				maxEnd = &value
			}
		}
		merged.StartIndex = minStart
		merged.EndIndex = maxEnd
	}
	for _, r := range batch {
		if r.Dangerous != nil && *r.Dangerous {
			value := true
			merged.Dangerous = &value
			break
		}
	}
	if first.NoMergeBefore != nil && *first.NoMergeBefore {
		value := true
		merged.NoMergeBefore = &value
	}
	return merged
}

// MergeRangesToThreshold mirrors mergeRangesToThreshold: batch adjacent ranges
// so every emitted batch alone clears minChars of real text.
func MergeRangesToThreshold(ranges []CompressibleRange, minChars int) []CompressibleRange {
	if minChars <= 0 || len(ranges) == 0 {
		return ranges
	}
	result := make([]CompressibleRange, 0)
	batch := make([]CompressibleRange, 0)
	batchChars := 0
	closeBatch := func() {
		if len(batch) > 0 {
			if batchChars >= minChars {
				result = append(result, mergeBatch(batch))
			}
			batch = make([]CompressibleRange, 0)
			batchChars = 0
		}
	}
	for _, r := range ranges {
		if r.NoMergeBefore != nil && *r.NoMergeBefore {
			closeBatch()
		}
		var prev *CompressibleRange
		if len(batch) > 0 {
			prev = &batch[len(batch)-1]
		}
		if prev != nil && prev.EndIndex != nil && r.StartIndex != nil && *r.StartIndex > *prev.EndIndex+1 {
			closeBatch()
		}
		batch = append(batch, r)
		batchChars += rangeChars(r)
		if batchChars >= minChars {
			closeBatch()
		}
	}
	if len(batch) > 0 && len(result) > 0 {
		prev := result[len(result)-1]
		contiguous := !(batch[0].NoMergeBefore != nil && *batch[0].NoMergeBefore) &&
			(prev.EndIndex == nil || batch[0].StartIndex == nil || *batch[0].StartIndex <= *prev.EndIndex+1)
		if contiguous {
			merged := mergeBatch(append([]CompressibleRange{prev}, batch...))
			result[len(result)-1] = merged
		} else if batchChars >= minChars {
			result = append(result, mergeBatch(batch))
		}
	}
	return result
}

// ScreenRecommendedUnits mirrors screenRecommendedUnits (#3236): re-screen each
// merged unit through the same projectUnit judgment apply executes.
func ScreenRecommendedUnits(units []CompressibleRange, source []CoreMessage, state *CompressionState, config Config, protectedRefs map[string]struct{}) []CompressibleRange {
	if len(units) == 0 {
		return units
	}
	coverage := CollectCoverage(state)
	shared := BuildProjectionShared(source, state, config)
	out := make([]CompressibleRange, 0, len(units))
	for _, unit := range units {
		projection, err := ProjectUnit(UnitProjectionInput{
			Messages:            source,
			State:               state,
			Config:              config,
			StartRef:            unit.StartRef,
			EndRef:              unit.EndRef,
			PreExistingCoverage: coverage,
			ProtectedMessageIDs: protectedRefs,
			Shared:              shared,
		})
		if err != nil {
			var notFound *BoundaryNotFoundError
			if !errors.As(err, &notFound) {
				// Upstream console.warn's unexpected projection errors and
				// drops the unit; the drop is the observable behavior.
			}
			continue
		}
		if projection.Fatal != nil {
			continue
		}
		if len(projection.FilteredIDs) == 0 && len(projection.ConsumedBlockIDs) == 0 {
			continue
		}
		if len(projection.FilteredIDs) == 0 && len(projection.ConsumedBlockIDs) > 0 && !projection.IsBlockBoundary &&
			EvaluateRefold(state, unit.StartRef, unit.EndRef).Kind != "refold" {
			continue
		}
		out = append(out, unit)
	}
	return out
}
