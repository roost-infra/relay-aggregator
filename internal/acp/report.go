package acp

import (
	"sort"
	"strconv"
	"strings"
)

// This file ports kernel/src/report.ts: the acp_status report
// (buildStatusReport) and the block recap (buildRecap).

func reportFormatTokens(n int) string {
	if n <= 0 {
		return "0"
	}
	if n >= 1000 {
		return jsToFixed(float64(n)/1000, 1) + "K"
	}
	return strconv.Itoa(n)
}

func reportPct(n, total int) int {
	if n <= 0 || total <= 0 {
		return 0
	}
	return jsRoundToInt(float64(n) / float64(total) * 100)
}

func numericPart(blockID string) int {
	if len(blockID) < 2 || blockID[0] != 'b' {
		return 0
	}
	number, err := strconv.Atoi(blockID[1:])
	if err != nil || number < 0 {
		return 0
	}
	return number
}

func summaryTokensOf(block *CompressionBlock, countTokens TokenCountFn) int {
	return countTokens(block.Summary)
}

func effectiveCompressedTokens(block *CompressionBlock, _ *CompressionState, _ TokenCountFn) int {
	// block.compressedTokens already records the full input token count of the
	// operation that created this block: for a tier-1 block that is the raw
	// messages; for a tier-2 block it is the tier-1 summaries + the new
	// messages it spans. Recursing into directBlockIds would double-count the
	// consumed children, so return the block's own value directly.
	return block.CompressedTokens
}

func tierLabel(block *CompressionBlock) string {
	return "T" + strconv.Itoa(block.Tier)
}

func tierBreakdown(blocks []*CompressionBlock, countTokens TokenCountFn) *string {
	tierTokens := make(map[int]int)
	tierCounts := make(map[int]int)
	for _, block := range blocks {
		tierTokens[block.Tier] += summaryTokensOf(block, countTokens)
		tierCounts[block.Tier]++
	}
	if len(tierTokens) <= 1 {
		return nil
	}
	parts := make([]string, 0, 3)
	for _, tier := range []int{1, 2, 3} {
		if tierTokens[tier] != 0 {
			parts = append(parts, "T"+strconv.Itoa(tier)+": "+reportFormatTokens(tierTokens[tier])+
				" ("+strconv.Itoa(tierCounts[tier])+" blocks)")
		}
	}
	out := strings.Join(parts, " | ")
	return &out
}

func blockRetired(block *CompressionBlock) bool {
	return block.Retired != nil && *block.Retired
}

type visibleMessageInfo struct {
	Ref       string
	Tokens    int
	Tool      string
	IsTool    bool
	Index     int
	IsUser    bool
	GapBefore bool
}

// orderedToolTokens mirrors a JS Map<string, number> (insertion order kept).
type orderedToolTokens struct {
	keys   []string
	values map[string]int
}

func newOrderedToolTokens() *orderedToolTokens {
	return &orderedToolTokens{values: make(map[string]int)}
}

func (m *orderedToolTokens) add(key string, tokens int) {
	if _, exists := m.values[key]; !exists {
		m.keys = append(m.keys, key)
	}
	m.values[key] += tokens
}

func collectVisible(messages []CoreMessage, state *CompressionState, countTokens TokenCountFn) ([]visibleMessageInfo, int) {
	coveredIDs := make(map[string]struct{})
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			coveredIDs[id] = struct{}{}
		}
	}
	summaryTokens := 0
	for _, block := range state.Blocks {
		// #5765: retired summaries are not resident in the view — counting them
		// here would report context mass that is no longer on the wire.
		if block.Active && !blockRetired(block) {
			summaryTokens += summaryTokensOf(block, countTokens)
		}
	}
	visible := make([]visibleMessageInfo, 0, len(messages))
	toolCallNames := make(map[string]string)
	for _, message := range messages {
		if message.ContentType == ContentTypeToolCall && message.ToolCallID != nil &&
			*message.ToolCallID != "" && message.ToolName != nil && *message.ToolName != "" {
			toolCallNames[*message.ToolCallID] = *message.ToolName
		}
	}
	// A numbered-ref message that is not shown (covered by a block) consumes a
	// slot and opens a gap — same array-adjacency rule buildCompressibleRanges
	// applies to its skipped entries. Unrefed / BLOCKED / zero-token entries
	// consume no slot.
	pendingGap := false
	for index, message := range messages {
		ref, ok := RefForRaw(state.MessageRefs, message.ID)
		if !ok {
			continue
		}
		tokens := CountMessageTokens(message, countTokens)
		if _, covered := coveredIDs[message.ID]; !covered && tokens > 0 {
			isTool := IsToolMessage(message)
			tool := "text"
			if isTool {
				tool = "tool"
				if message.ToolName != nil {
					tool = *message.ToolName
				} else if message.ToolCallID != nil {
					if name, ok := toolCallNames[*message.ToolCallID]; ok {
						tool = name
					}
				}
			}
			visible = append(visible, visibleMessageInfo{
				Ref:       ref,
				Tokens:    tokens,
				Tool:      tool,
				IsTool:    isTool,
				Index:     index,
				IsUser:    message.Role == RoleUser,
				GapBefore: pendingGap,
			})
			// #2663: a live checkpoint carrier stays listed (it IS visible mass)
			// but must not be bridged across by a range row — the apply side
			// refuses to fold it in a plain range. Stale carriers keep the
			// old (no-gap) behavior.
			pendingGap = IsLiveCheckpointCarrier(message.SummaryOfBlockID, state)
			continue
		}
		if ref != BlockedRef && tokens > 0 {
			pendingGap = true
		}
	}
	return visible, summaryTokens
}

// StatusReportMeta mirrors StatusReportMeta: host-declared surface facts.
type StatusReportMeta struct {
	Pack        *string `json:"pack,omitempty"`
	PackVersion *string `json:"packVersion,omitempty"`
	Host        *string `json:"host,omitempty"`
}

// StatusReportOptions mirrors StatusReportOptions.
type StatusReportOptions struct {
	Scope            string            `json:"scope,omitempty"`
	View             string            `json:"view,omitempty"`
	Tool             *string           `json:"tool,omitempty"`
	Sort             string            `json:"sort,omitempty"`
	Limit            *int              `json:"limit,omitempty"`
	Meta             *StatusReportMeta `json:"meta,omitempty"`
	Config           *Config           `json:"-"`
	OriginalMessages []CoreMessage     `json:"originalMessages,omitempty"`
}

// BuildStatusReport mirrors buildStatusReport.
func BuildStatusReport(state *CompressionState, messages []CoreMessage, countTokens TokenCountFn, options StatusReportOptions) string {
	scope := options.Scope
	view := options.View
	if view == "" {
		view = "ranges"
	}
	var toolFilter *string
	if options.Tool != nil {
		value := *options.Tool
		toolFilter = &value
	}
	sortMode := options.Sort
	if sortMode == "" {
		sortMode = "size"
	}
	limit := 30
	if options.Limit != nil {
		limit = *options.Limit
	}

	activeBlocks := make([]*CompressionBlock, 0)
	for _, block := range state.Blocks {
		if block.Active {
			activeBlocks = append(activeBlocks, block)
		}
	}
	sort.SliceStable(activeBlocks, func(a, b int) bool {
		return numericPart(activeBlocks[a].BlockID) < numericPart(activeBlocks[b].BlockID)
	})
	residentBlocks := make([]*CompressionBlock, 0, len(activeBlocks))
	retiredBlocks := make([]*CompressionBlock, 0)
	for _, block := range activeBlocks {
		if blockRetired(block) {
			retiredBlocks = append(retiredBlocks, block)
		} else {
			residentBlocks = append(residentBlocks, block)
		}
	}

	if scope == "compressed" {
		return renderCompressedDrilldown(activeBlocks, state, sortMode, limit, countTokens, options.Meta)
	}

	visible, summaryTokens := collectVisible(messages, state, countTokens)

	if scope == "uncompressed" {
		if view == "messages" {
			return renderMessageDrilldown(visible, toolFilter, sortMode, limit)
		}
		return renderUncompressedRanges(visible, sortMode, limit, state, countTokens, options.Config, options.OriginalMessages)
	}

	return renderOverview(visible, summaryTokens, residentBlocks, retiredBlocks, state, countTokens, limit, options.Meta)
}

func surfaceLine(meta *StatusReportMeta) *string {
	if meta == nil {
		return nil
	}
	parts := make([]string, 0, 2)
	if meta.Pack != nil && *meta.Pack != "" {
		part := "pack=" + *meta.Pack
		if meta.PackVersion != nil && *meta.PackVersion != "" {
			part += " v" + *meta.PackVersion
		}
		parts = append(parts, part)
	}
	if meta.Host != nil && *meta.Host != "" {
		parts = append(parts, "host="+*meta.Host)
	}
	if len(parts) == 0 {
		return nil
	}
	out := "ACTIVE SURFACE: " + strings.Join(parts, " | ")
	return &out
}

func renderOverview(visible []visibleMessageInfo, summaryTokens int, blocks []*CompressionBlock, retiredBlocks []*CompressionBlock, state *CompressionState, countTokens TokenCountFn, limit int, meta *StatusReportMeta) string {
	lines := make([]string, 0)
	if surface := surfaceLine(meta); surface != nil {
		lines = append(lines, *surface)
		lines = append(lines, "")
	}
	toolTypeMap := newOrderedToolTokens()
	for _, message := range visible {
		toolTypeMap.add(message.Tool, message.Tokens)
	}
	topTool := ""
	hasTopTool := false
	{
		sorted := toolTypeMap.sortedByTokens()
		if len(sorted) > 0 {
			topTool = sorted[0].key
			hasTopTool = true
		}
	}

	totalTool := 0
	totalText := 0
	for _, message := range visible {
		if message.IsTool {
			totalTool += message.Tokens
		} else {
			totalText += message.Tokens
		}
	}
	total := summaryTokens + totalTool + totalText

	lines = append(lines, "CONTEXT BREAKDOWN")
	lines = append(lines, "  "+reportFormatTokens(totalTool)+" tool ("+strconv.Itoa(reportPct(totalTool, total))+"%) | "+
		reportFormatTokens(totalText)+" text ("+strconv.Itoa(reportPct(totalText, total))+"%) | "+
		reportFormatTokens(summaryTokens)+" summaries ("+strconv.Itoa(reportPct(summaryTokens, total))+"%)")
	topTypes := toolTypeMap.sortedByTokens()
	if len(topTypes) > 3 {
		topTypes = topTypes[:3]
	}
	if len(topTypes) > 0 {
		parts := make([]string, 0, len(topTypes))
		for _, entry := range topTypes {
			parts = append(parts, entry.key+" ("+strconv.Itoa(reportPct(entry.tokens, total))+"%)")
		}
		lines = append(lines, "  Top tools: "+strings.Join(parts, ", "))
	}

	lines = append(lines, "")
	if len(blocks) == 0 {
		lines = append(lines, "COMPRESSED BLOCKS")
		lines = append(lines, "  No compressed blocks.")
	} else {
		totalSummary := 0
		totalEffective := 0
		for _, block := range blocks {
			totalSummary += summaryTokensOf(block, countTokens)
			totalEffective += effectiveCompressedTokens(block, state, countTokens)
		}
		lines = append(lines, "COMPRESSED BLOCKS — "+strconv.Itoa(len(blocks))+" active ("+
			reportFormatTokens(totalSummary)+" summary, "+reportFormatTokens(totalEffective)+" original)")
		if breakdown := tierBreakdown(blocks, countTokens); breakdown != nil {
			lines = append(lines, "  Tier usage: "+*breakdown)
		}
		lines = append(lines, "")
		sorted := append([]*CompressionBlock(nil), blocks...)
		sort.SliceStable(sorted, func(a, b int) bool {
			effectA := effectiveCompressedTokens(sorted[a], state, countTokens)
			effectB := effectiveCompressedTokens(sorted[b], state, countTokens)
			if effectA != effectB {
				return effectA > effectB
			}
			return sorted[a].CreatedAt > sorted[b].CreatedAt
		})
		shown := sorted[:jsSliceEnd(len(sorted), limit)]
		for _, block := range shown {
			topic := "(no topic)"
			if block.Topic != nil {
				topic = *block.Topic
			}
			effective := effectiveCompressedTokens(block, state, countTokens)
			lines = append(lines, "  "+block.BlockID+" ("+tierLabel(block)+")  "+
				reportFormatTokens(effective)+"→"+reportFormatTokens(summaryTokensOf(block, countTokens))+"  "+
				strconv.Itoa(len(block.EffectiveMessageIDs))+" msgs  \""+topic+"\"")
		}
		if len(blocks) > limit {
			lines = append(lines, "  ... and "+strconv.Itoa(len(blocks)-limit)+
				" more blocks not shown (scope:\"compressed\", limit:"+strconv.Itoa(len(blocks))+" for full list)")
		}
	}

	// #5765 retire: retired blocks live in their own section.
	if len(retiredBlocks) > 0 {
		freed := 0
		for _, block := range retiredBlocks {
			freed += summaryTokensOf(block, countTokens)
		}
		lines = append(lines, "")
		lines = append(lines, "RETIRED BLOCKS — "+strconv.Itoa(len(retiredBlocks))+
			" out of the resident view ("+reportFormatTokens(freed)+" summary kept off the wire)")
		sorted := append([]*CompressionBlock(nil), retiredBlocks...)
		sort.SliceStable(sorted, func(a, b int) bool {
			return numericPart(sorted[a].BlockID) < numericPart(sorted[b].BlockID)
		})
		shown := sorted[:jsSliceEnd(len(sorted), limit)]
		for _, block := range shown {
			topic := "(no topic)"
			if block.Topic != nil {
				topic = *block.Topic
			}
			lines = append(lines, "  "+block.BlockID+" ("+tierLabel(block)+")  "+
				reportFormatTokens(summaryTokensOf(block, countTokens))+" summary  "+
				strconv.Itoa(len(block.EffectiveMessageIDs))+" msgs  \""+topic+"\"")
		}
		if len(retiredBlocks) > limit {
			lines = append(lines, "  ... and "+strconv.Itoa(len(retiredBlocks)-limit)+" more retired blocks not shown")
		}
		lines = append(lines, "  acp_restore({ blockId }) puts a block back into the view; decompress/search_context work on retired blocks as usual.")
	}

	lines = append(lines, "")
	tip := "Tip: call again with scope:\"uncompressed\", view:\"messages\""
	if hasTopTool {
		tip += ", tool:\"" + topTool + "\""
	}
	tip += " for a per-message listing"
	lines = append(lines, tip)
	return strings.Join(lines, "\n")
}

type toolTokenEntry struct {
	key    string
	tokens int
}

func (m *orderedToolTokens) sortedByTokens() []toolTokenEntry {
	entries := make([]toolTokenEntry, 0, len(m.keys))
	for _, key := range m.keys {
		entries = append(entries, toolTokenEntry{key: key, tokens: m.values[key]})
	}
	sort.SliceStable(entries, func(a, b int) bool {
		return entries[a].tokens > entries[b].tokens
	})
	return entries
}

func dominantTool(toolTokens *orderedToolTokens) string {
	best := "text"
	bestN := -1
	for _, key := range toolTokens.keys {
		n := toolTokens.values[key]
		if n > bestN {
			best = key
			bestN = n
		}
	}
	return best
}

type reportMergedRange struct {
	startRef   string
	endRef     string
	startIndex int
	count      int
	tokens     int
	toolTokens *orderedToolTokens
}

func renderUncompressedRanges(visible []visibleMessageInfo, sortMode string, limit int, state *CompressionState, countTokens TokenCountFn, config *Config, original []CoreMessage) string {
	lines := make([]string, 0)
	totalTokens := 0
	for _, message := range visible {
		totalTokens += message.Tokens
	}
	lines = append(lines, "UNCOMPRESSED — "+reportFormatTokens(totalTokens)+" | "+strconv.Itoa(len(visible))+" visible messages")
	lines = append(lines, "")
	if len(visible) == 0 {
		lines = append(lines, "  (no uncompressed messages)")
		return strings.Join(lines, "\n")
	}
	// Segment via the shared primitive (segment.ts) — identical split rules to
	// buildCompressibleRanges — then aggregate token counts and dominant tool.
	groups := SegmentGroupsBy(visible, func(message visibleMessageInfo) SegmentItem {
		return SegmentItem{Ref: message.Ref, GapBefore: message.GapBefore, IsUser: message.IsUser}
	})
	merged := make([]*reportMergedRange, 0, len(groups))
	for _, group := range groups {
		first := group[0]
		entry := &reportMergedRange{
			startRef:   first.Ref,
			endRef:     first.Ref,
			startIndex: first.Index,
			count:      1,
			tokens:     first.Tokens,
			toolTokens: newOrderedToolTokens(),
		}
		entry.toolTokens.add(first.Tool, first.Tokens)
		for i := 1; i < len(group); i++ {
			message := group[i]
			entry.endRef = message.Ref
			entry.count++
			entry.tokens += message.Tokens
			entry.toolTokens.add(message.Tool, message.Tokens)
		}
		merged = append(merged, entry)
	}
	// Array index is the correct time proxy even on surface-replace hosts.
	if sortMode != "time" {
		sort.SliceStable(merged, func(a, b int) bool {
			if merged[a].tokens != merged[b].tokens {
				return merged[a].tokens > merged[b].tokens
			}
			return merged[a].startIndex < merged[b].startIndex
		})
	}
	// #3236: screen displayed rows through the SAME projection applySingleRange
	// executes so a row that would be rejected wholesale carries a ⚠ flag.
	var flagFor func(*reportMergedRange) *string
	if config != nil && original != nil {
		coverage := CollectCoverage(state)
		protectedRefs := ComputeProtectedRefs(original, state, *config, countTokens)
		shared := BuildProjectionShared(original, state, *config)
		splitDescOf := func(projection UnitProjection) string {
			parts := make([]string, 0, 2)
			if projection.SplitTurnCount > 0 {
				parts = append(parts, strconv.Itoa(projection.SplitTurnCount)+" turn(s)")
			}
			if projection.SplitPairCount > 0 {
				parts = append(parts, strconv.Itoa(projection.SplitPairCount)+" tool call/result pair(s)")
			}
			if len(parts) == 0 {
				return "turn structure"
			}
			return strings.Join(parts, " and ")
		}
		flagFor = func(entry *reportMergedRange) *string {
			projection, err := ProjectUnit(UnitProjectionInput{
				Messages:            original,
				State:               state,
				Config:              *config,
				StartRef:            entry.startRef,
				EndRef:              entry.endRef,
				PreExistingCoverage: coverage,
				ProtectedMessageIDs: protectedRefs,
				Shared:              shared,
			})
			if err != nil {
				value := "⚠ not foldable: refs unresolvable"
				return &value
			}
			if projection.Fatal != nil {
				if projection.Fatal.Kind == "zone" {
					value := "⚠ not foldable: protected zone only"
					return &value
				}
				if projection.Fatal.Kind == "split" {
					value := "⚠ not foldable: would split " + splitDescOf(projection)
					return &value
				}
			}
			if len(projection.FilteredIDs) == 0 && len(projection.ConsumedBlockIDs) == 0 {
				value := "⚠ not foldable: nothing new to fold"
				return &value
			}
			return nil
		}
	}
	if sortMode == "time" {
		lines = append(lines, "Sorted by time")
	} else {
		lines = append(lines, "Sorted by size")
	}
	lines = append(lines, "")
	shown := merged[:jsSliceEnd(len(merged), limit)]
	for _, entry := range shown {
		// Ascending endpoint labels: non-monotonic refs (#1001) can make a
		// positional span's labels numerically descending (#2168).
		rangeText := entry.startRef
		if entry.count > 1 {
			start, end := OrderedRefPair(entry.startRef, entry.endRef)
			rangeText = start + "–" + end
		}
		flag := ""
		if flagFor != nil {
			if value := flagFor(entry); value != nil {
				flag = "  " + *value
			}
		}
		detail := ""
		if entry.count > 1 {
			detail = " (" + strconv.Itoa(jsRoundToInt(float64(entry.tokens)/float64(entry.count))) + "/msg)"
		}
		lines = append(lines, "  "+rangeText+"  ("+strconv.Itoa(entry.count)+" msgs, "+
			reportFormatTokens(entry.tokens)+detail+") "+dominantTool(entry.toolTokens)+flag)
	}
	if len(merged) > limit {
		lines = append(lines, "  ... and "+strconv.Itoa(len(merged)-limit)+" more ranges")
	}
	return strings.Join(lines, "\n")
}

func renderMessageDrilldown(visible []visibleMessageInfo, toolFilter *string, sortMode string, limit int) string {
	filtered := append([]visibleMessageInfo(nil), visible...)
	if toolFilter != nil {
		next := make([]visibleMessageInfo, 0, len(filtered))
		for _, message := range filtered {
			if message.Tool == *toolFilter {
				next = append(next, message)
			}
		}
		filtered = next
	}

	switch sortMode {
	case "time":
		sort.SliceStable(filtered, func(a, b int) bool {
			return filtered[a].Index < filtered[b].Index
		})
	case "tool":
		// Upstream uses String.prototype.localeCompare; Go's byte order is the
		// documented stand-in (see doc.go).
		sort.SliceStable(filtered, func(a, b int) bool {
			if filtered[a].Tool != filtered[b].Tool {
				return filtered[a].Tool < filtered[b].Tool
			}
			return filtered[a].Tokens > filtered[b].Tokens
		})
	default:
		sort.SliceStable(filtered, func(a, b int) bool {
			return filtered[a].Tokens > filtered[b].Tokens
		})
	}

	totalTokens := 0
	for _, message := range filtered {
		totalTokens += message.Tokens
	}
	allTokens := 0
	for _, message := range visible {
		allTokens += message.Tokens
	}
	header := ""
	if toolFilter != nil {
		header = "UNCOMPRESSED — " + *toolFilter + ": " + reportFormatTokens(totalTokens) + " | " +
			strconv.Itoa(len(filtered)) + " msgs | " + strconv.Itoa(reportPct(totalTokens, allTokens)) + "% of visible"
	} else {
		header = "UNCOMPRESSED — " + reportFormatTokens(totalTokens) + " | " + strconv.Itoa(len(filtered)) + " msgs"
	}
	lines := []string{header, "Sorted by " + sortMode, ""}
	shown := filtered[:jsSliceEnd(len(filtered), limit)]
	for _, message := range shown {
		lines = append(lines, "  "+message.Ref+" ("+reportFormatTokens(message.Tokens)+") "+message.Tool)
	}
	if len(filtered) > len(shown) {
		lines = append(lines, "")
		lines = append(lines, strconv.Itoa(len(shown))+" of "+strconv.Itoa(len(filtered))+" shown.")
	}
	return strings.Join(lines, "\n")
}

func renderCompressedDrilldown(blocks []*CompressionBlock, state *CompressionState, sortMode string, limit int, countTokens TokenCountFn, meta *StatusReportMeta) string {
	sorted := append([]*CompressionBlock(nil), blocks...)
	switch sortMode {
	case "time":
		sort.SliceStable(sorted, func(a, b int) bool {
			return sorted[a].CreatedAt < sorted[b].CreatedAt
		})
	case "age":
		sort.SliceStable(sorted, func(a, b int) bool {
			return sorted[a].SurvivedCount > sorted[b].SurvivedCount
		})
	default:
		sort.SliceStable(sorted, func(a, b int) bool {
			effectA := effectiveCompressedTokens(sorted[a], state, countTokens)
			effectB := effectiveCompressedTokens(sorted[b], state, countTokens)
			if effectA != effectB {
				return effectA > effectB
			}
			return sorted[a].CreatedAt > sorted[b].CreatedAt
		})
	}

	totalSummary := 0
	totalEffective := 0
	for _, block := range sorted {
		totalSummary += summaryTokensOf(block, countTokens)
		totalEffective += effectiveCompressedTokens(block, state, countTokens)
	}
	lines := make([]string, 0)
	if surface := surfaceLine(meta); surface != nil {
		lines = append(lines, *surface)
		lines = append(lines, "")
	}
	lines = append(lines, "COMPRESSED — "+strconv.Itoa(len(sorted))+" blocks | "+
		reportFormatTokens(totalEffective)+" original → "+reportFormatTokens(totalSummary)+" summary")
	if breakdown := tierBreakdown(sorted, countTokens); breakdown != nil {
		lines = append(lines, "Tier usage: "+*breakdown)
	}
	lines = append(lines, "")
	shown := sorted[:jsSliceEnd(len(sorted), limit)]
	for _, block := range shown {
		nested := ""
		if len(block.DirectBlockIDs) > 0 {
			nested = " nested=[" + strings.Join(block.DirectBlockIDs, ",") + "]"
		}
		topic := "(no topic)"
		if block.Topic != nil {
			topic = *block.Topic
		}
		effective := effectiveCompressedTokens(block, state, countTokens)
		retiredMark := ""
		if blockRetired(block) {
			retiredMark = ", retired"
		}
		lines = append(lines, "  "+block.BlockID+" ("+tierLabel(block)+retiredMark+")  "+
			reportFormatTokens(effective)+"→"+reportFormatTokens(summaryTokensOf(block, countTokens))+"  "+
			strconv.Itoa(len(block.EffectiveMessageIDs))+" msgs  age="+strconv.Itoa(block.SurvivedCount)+
			" "+string(block.Generation)+nested)
		lines = append(lines, "    \""+topic+"\"")
	}
	if len(sorted) > len(shown) {
		lines = append(lines, "")
		lines = append(lines, strconv.Itoa(len(shown))+" of "+strconv.Itoa(len(sorted))+" shown.")
	}
	return strings.Join(lines, "\n")
}

// BuildRecap mirrors buildRecap.
func BuildRecap(state *CompressionState, blockID *string) string {
	activeBlocks := make([]*CompressionBlock, 0)
	for _, block := range state.Blocks {
		if block.Active {
			activeBlocks = append(activeBlocks, block)
		}
	}
	sort.SliceStable(activeBlocks, func(a, b int) bool {
		return numericPart(activeBlocks[a].BlockID) < numericPart(activeBlocks[b].BlockID)
	})

	if blockID != nil {
		var block *CompressionBlock
		for _, candidate := range state.Blocks {
			if candidate.BlockID == *blockID {
				block = candidate
				break
			}
		}
		if block == nil {
			ids := make([]string, 0, len(activeBlocks))
			for _, candidate := range activeBlocks {
				ids = append(ids, candidate.BlockID)
			}
			return "Block " + *blockID + " not found. Active blocks: " + strings.Join(ids, ", ")
		}
		if !block.Active {
			return "Block " + *blockID + " is inactive (deactivated by nested compression)."
		}
		rangeText := strconv.Itoa(len(block.EffectiveMessageIDs)) + " messages"
		topic := "(none)"
		if block.Topic != nil {
			topic = *block.Topic
		}
		return "[Compressed conversation section]\n" + block.Summary + "\n\n[" + *blockID +
			" | " + rangeText + " | topic: \"" + topic + "\"]"
	}

	if len(activeBlocks) == 0 {
		return "No active compression blocks."
	}

	lines := make([]string, 0, 2*len(activeBlocks)+2)
	lines = append(lines, "Active compression blocks ("+strconv.Itoa(len(activeBlocks))+"):")
	for _, block := range activeBlocks {
		rangeText := strconv.Itoa(len(block.EffectiveMessageIDs)) + " messages"
		preview := ClampPrefix(block.Summary, 200)
		topic := "(none)"
		if block.Topic != nil {
			topic = *block.Topic
		}
		lines = append(lines, "\n"+block.BlockID+" | "+rangeText+" | \""+topic+"\"")
		suffix := ""
		if jsStringLength(block.Summary) > 200 {
			suffix = "..."
		}
		lines = append(lines, "  "+preview+suffix)
	}
	lines = append(lines, "\nCall with blockId to get the full summary.")
	return strings.Join(lines, "\n")
}
