package acp

import (
	"strconv"
	"strings"
)

// This file ports kernel/src/nudge-text.ts.

// NudgeProtocol mirrors NudgeProtocol. "" means the caller did not declare one.
type NudgeProtocol string

const (
	NudgeProtocolAnthropic NudgeProtocol = "anthropic"
	NudgeProtocolOpenAI    NudgeProtocol = "openai"
	NudgeProtocolResponses NudgeProtocol = "responses"
	NudgeProtocolGoogle    NudgeProtocol = "google"
)

// NudgeVoice mirrors NudgeVoice.
type NudgeVoice string

const (
	NudgeVoiceGentle    NudgeVoice = "gentle"
	NudgeVoiceEmergency NudgeVoice = "emergency"
)

// NudgePromptSections mirrors NudgePromptSections. Nil means upstream
// undefined (use the default); a non-nil empty string overrides with "".
type NudgePromptSections struct {
	EfficiencyNote  *string
	EmergencyHeader *string
	T2Guidance      *string
	T3Guidance      *string
}

// RenderedNudge mirrors RenderedNudge.
type RenderedNudge struct {
	Voice NudgeVoice
	Text  string
}

func nudgeEfficiencyNote(prompts Prompts, sections NudgePromptSections) *string {
	if sections.EfficiencyNote != nil {
		return sections.EfficiencyNote
	}
	value := "This is an efficiency nudge to compress early and keep context lean — not an overflow warning. A separate, stronger alert will appear if the context is actually full.\n\n" + prompts.CompressPhilosophy
	return &value
}

func nudgeEmergencyHeader(prompts Prompts, sections NudgePromptSections) *string {
	if sections.EmergencyHeader != nil {
		return sections.EmergencyHeader
	}
	value := "⚠️ Context limit reached — compress now. Prioritize consumed tool outputs.\n\n" + prompts.CompressPhilosophy
	return &value
}

func formatK(n int) string {
	if n >= 1000 {
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "K"
	}
	return strconv.Itoa(n)
}

func formatBreakdown(breakdown *ContextBreakdown) string {
	if breakdown == nil {
		return ""
	}
	parts := make([]string, 0, 5)
	if breakdown.System > 0 {
		parts = append(parts, formatK(breakdown.System)+" system")
	}
	if breakdown.Tool > 0 {
		parts = append(parts, formatK(breakdown.Tool)+" tool")
	}
	if breakdown.Summaries > 0 {
		parts = append(parts, formatK(breakdown.Summaries)+" summaries")
	}
	if breakdown.Code > 0 {
		parts = append(parts, formatK(breakdown.Code)+" code")
	}
	if breakdown.Text > 0 {
		parts = append(parts, formatK(breakdown.Text)+" text")
	}
	growth := ""
	if breakdown.Growth > 0 {
		growth = "\n+" + formatK(breakdown.Growth) + " since last nudge"
	}
	return "Context breakdown: " + strings.Join(parts, " | ") + growth
}

func formatTierTargetBlocks(blocks []*CompressionBlock) string {
	if len(blocks) == 0 {
		return "Target blocks: (none — no tier blocks found)"
	}
	lines := make([]string, 0, len(blocks))
	for _, block := range blocks {
		summaryTokens := (utf16Units(block.Summary) + 3) / 4
		topic := ""
		if block.Topic != nil {
			topic = "  \"" + *block.Topic + "\""
		}
		lines = append(lines, "  "+block.BlockID+"  "+strconv.Itoa(len(block.EffectiveMessageIDs))+" msgs  "+
			formatK(block.CompressedTokens)+"→"+formatK(summaryTokens)+topic)
	}
	kind := "tier-2"
	if blocks[0].Tier == 1 {
		kind = "tier-1"
	}
	return "Target " + kind + " blocks to distill (" + strconv.Itoa(len(blocks)) + "):\n" + strings.Join(lines, "\n")
}

const blockMapMaxShown = 8

func formatBlockMap(spans []BlockSpan) string {
	if len(spans) == 0 {
		return ""
	}
	hidden := len(spans) - blockMapMaxShown
	if hidden < 0 {
		hidden = 0
	}
	shown := spans
	if hidden > 0 {
		shown = spans[len(spans)-blockMapMaxShown:]
	}
	items := make([]string, len(shown))
	for i, span := range shown {
		tier := ""
		if span.Tier > 1 {
			tier = " t" + strconv.Itoa(span.Tier)
		}
		items[i] = span.BlockID + "=" + span.StartRef + "–" + span.EndRef + tier
	}
	prefix := ""
	if hidden > 0 {
		prefix = "…+" + strconv.Itoa(hidden) + " older · "
	}
	return "Active blocks (" + strconv.Itoa(len(spans)) + "): " + prefix + strings.Join(items, " · ")
}

type mergedRange struct {
	startRef          string
	endRef            string
	startNum          int
	endNum            int
	startPos          int
	endPos            int
	count             int
	tokens            int
	userMsgs          int
	compressibleToken int
	compressibleCount int
	protectedTokens   int
	protectedCount    int
	protectedTools    []string
	toolPct           int
	textPct           int
	dangerous         bool
	noMergeBefore     bool
}

func nudgeRefNum(ref string) int {
	digits := make([]byte, 0)
	started := false
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
			started = true
			continue
		}
		if started {
			break
		}
	}
	if len(digits) == 0 {
		return 0
	}
	value, err := strconv.Atoi(string(digits))
	if err != nil {
		return 0
	}
	return value
}

// FormatRanges mirrors formatRanges.
func FormatRanges(compressible []CompressibleRange, protectedRanges []ProtectedRange) string {
	if len(compressible) == 0 && len(protectedRanges) == 0 {
		return "[No specific ranges detected — compress any consumed content.]"
	}
	entries := make([]mergedRange, 0, len(compressible)+len(protectedRanges))
	for _, r := range compressible {
		startPos := nudgeRefNum(r.StartRef)
		if r.StartIndex != nil {
			startPos = *r.StartIndex
		}
		endPos := nudgeRefNum(r.EndRef)
		if r.EndIndex != nil {
			endPos = *r.EndIndex
		}
		userMsgs := 0
		if r.UserMsgs != nil {
			userMsgs = *r.UserMsgs
		}
		dangerous := r.Dangerous != nil && *r.Dangerous
		noMerge := r.NoMergeBefore != nil && *r.NoMergeBefore
		entries = append(entries, mergedRange{
			startRef:          r.StartRef,
			endRef:            r.EndRef,
			startNum:          nudgeRefNum(r.StartRef),
			endNum:            nudgeRefNum(r.EndRef),
			startPos:          startPos,
			endPos:            endPos,
			count:             r.Count,
			tokens:            r.Tokens,
			userMsgs:          userMsgs,
			toolPct:           r.ToolPct,
			textPct:           r.TextPct,
			compressibleToken: r.Tokens,
			compressibleCount: r.Count,
			protectedTools:    []string{},
			dangerous:         dangerous,
			noMergeBefore:     noMerge,
		})
	}
	for _, r := range protectedRanges {
		noMerge := r.NoMergeBefore != nil && *r.NoMergeBefore
		entries = append(entries, mergedRange{
			startRef:        r.StartRef,
			endRef:          r.EndRef,
			startNum:        nudgeRefNum(r.StartRef),
			endNum:          nudgeRefNum(r.EndRef),
			startPos:        r.StartIndex,
			endPos:          r.EndIndex,
			count:           r.Count,
			tokens:          r.Tokens,
			protectedTokens: r.Tokens,
			protectedCount:  r.Count,
			protectedTools:  append(make([]string, 0, len(r.Tools)), r.Tools...),
			noMergeBefore:   noMerge,
		})
	}
	sortMergedRanges(entries)
	merged := make([]mergedRange, 0, len(entries))
	for _, entry := range entries {
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if !entry.noMergeBefore && entry.startPos <= last.endPos+1 {
				last.endRef = entry.endRef
				if entry.endNum > last.endNum {
					last.endNum = entry.endNum
				}
				if entry.endPos > last.endPos {
					last.endPos = entry.endPos
				}
				last.count += entry.count
				last.tokens += entry.tokens
				last.userMsgs += entry.userMsgs
				last.compressibleToken += entry.compressibleToken
				last.compressibleCount += entry.compressibleCount
				last.protectedTokens += entry.protectedTokens
				last.protectedCount += entry.protectedCount
				if entry.dangerous {
					last.dangerous = true
				}
				for _, tool := range entry.protectedTools {
					if !containsString(last.protectedTools, tool) {
						last.protectedTools = append(last.protectedTools, tool)
					}
				}
				continue
			}
		}
		merged = append(merged, entry)
	}
	userNote := func(n int) string {
		if n > 0 {
			suffix := "s"
			if n <= 1 {
				suffix = ""
			}
			return " · " + strconv.Itoa(n) + " user msg" + suffix
		}
		return ""
	}
	lines := make([]string, 0, len(merged))
	for _, entry := range merged {
		lo, hi := OrderedRefPair(entry.startRef, entry.endRef)
		suffix := ""
		if entry.dangerous && entry.compressibleToken > 0 {
			suffix = "  ⚠️ NOT recommended unless you are certain."
		}
		if entry.protectedTokens > 0 && entry.compressibleToken == 0 {
			lines = append(lines, "  "+lo+"–"+hi+"  "+strconv.Itoa(entry.count)+" msgs  "+
				formatK(entry.tokens)+" [PROTECTED: "+strings.Join(entry.protectedTools, ", ")+" — not compressible]"+suffix)
			continue
		}
		if entry.protectedTokens > 0 && entry.compressibleToken > 0 {
			lines = append(lines, "  "+lo+"–"+hi+"  "+strconv.Itoa(entry.count)+" msgs  "+
				formatK(entry.tokens)+" ["+formatK(entry.compressibleToken)+" compressible | "+
				formatK(entry.protectedTokens)+" protected: "+strings.Join(entry.protectedTools, ", ")+"]"+
				userNote(entry.userMsgs)+suffix)
			continue
		}
		lines = append(lines, "  "+lo+"–"+hi+"  "+strconv.Itoa(entry.count)+" msgs  "+
			formatK(entry.tokens)+" [tool "+strconv.Itoa(entry.toolPct)+"% | text "+
			strconv.Itoa(entry.textPct)+"%]"+userNote(entry.userMsgs)+suffix)
	}
	return "Compressible ranges (" + strconv.Itoa(len(merged)) + ", oldest first):\n" + strings.Join(lines, "\n")
}

func sortMergedRanges(entries []mergedRange) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			left, right := entries[j-1], entries[j]
			swap := left.startPos > right.startPos
			if left.startPos == right.startPos && left.startNum > right.startNum {
				swap = true
			}
			if !swap {
				break
			}
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
}

const defaultT2Guidance = `Your tier-1 compression summaries have accumulated. Distill them into a single denser tier-2 summary. Use block IDs as boundaries (startId and endId as bN). Any raw (uncompressed) messages sitting between the boundary blocks are absorbed into the tier-2 block as well — apply HOW TO COMPRESS to those raw messages and the TIER 2 distillation rules to the existing summaries, so the whole span is covered and nothing is lost.`

const defaultT3Guidance = `Your tier-2 compression summaries have accumulated. Condense them further into a tier-3 ultra-condensed summary. Use block IDs as boundaries (startId and endId as bN). Any raw (uncompressed) messages sitting between the boundary blocks are absorbed into the tier-3 block as well — apply HOW TO COMPRESS to those raw messages and the TIER 3 condensation rules to the existing summaries, so the whole span is covered and nothing is lost.`

func tierGuidance(tier int, sections NudgePromptSections) *string {
	value := sections.T2Guidance
	if tier != 2 {
		value = sections.T3Guidance
	}
	if value != nil {
		return value
	}
	if tier == 2 {
		out := defaultT2Guidance
		return &out
	}
	out := defaultT3Guidance
	return &out
}

func compactParts(parts []string) []string {
	for len(parts) > 0 && parts[0] == "" {
		parts = parts[1:]
	}
	return parts
}

// OneCallHint mirrors ONE_CALL_HINT.
const OneCallHint = "ONE call, ONE string — fold every range you keep into a single compress call: one JSON-escaped string holding one block per range ('m00150–m00220 topic' header line, then the summary). Ranges you still need can wait — they reappear in later nudges; never split the batch across separate calls."

const anthropicLaneNote = "Write the summary ONLY as the `compress` tool's `content` argument. Never emit `<analysis>` or `<summary>` tags in your reply text — they are not parsed, and a reply without a tool call ends the turn."

// RenderNudgeText mirrors renderNudgeText. prompts nil selects DefaultPrompts.
func RenderNudgeText(decision *NudgeDecision, prompts *Prompts, sections NudgePromptSections, protocol NudgeProtocol) RenderedNudge {
	activePrompts := DefaultPrompts
	if prompts != nil {
		activePrompts = *prompts
	}
	breakdownStr := formatBreakdown(decision.ContextBreakdown)
	rangesStr := FormatRanges(decision.CompressibleRanges, decision.ProtectedRanges)
	blockMapStr := formatBlockMap(decision.ActiveBlockSpans)
	var laneNote *string
	if protocol == NudgeProtocolAnthropic {
		value := anthropicLaneNote
		laneNote = &value
	}
	isEmergency := decision.Breakdown.EmergencyOverride != 0 || decision.Breakdown.OverLimit != 0

	if decision.Tier != nil && *decision.Tier >= 2 {
		isT2 := *decision.Tier == 2
		targets := decision.TierTargetBlocks
		blockList := formatTierTargetBlocks(targets)
		startID := "b1"
		endID := "b5"
		if len(targets) > 0 {
			startID = targets[0].BlockID
			endID = targets[len(targets)-1].BlockID
		}
		voice := NudgeVoiceGentle
		triggerLine := ""
		if isEmergency {
			voice = NudgeVoiceEmergency
			layer := "DISTILLATION"
			if !isT2 {
				layer = "CONDENSATION"
			}
			triggerLine = "[EMERGENCY — TIER " + strconv.Itoa(*decision.Tier) + " " + layer +
				"] Context limit reached — distill NOW into a denser summary to reclaim tokens."
		} else {
			layer := "CONDENSATION"
			if isT2 {
				layer = "DISTILLATION"
			}
			triggerLine = "[TIER " + strconv.Itoa(*decision.Tier) + " " + layer + " TRIGGER]"
		}
		guidance := tierGuidance(2, sections)
		if !isT2 {
			guidance = tierGuidance(3, sections)
		}
		head := nudgeEfficiencyNote(activePrompts, sections)
		parts := make([]string, 0, 16)
		if head != nil {
			parts = append(parts, *head)
		}
		parts = append(parts, "", breakdownStr, "", triggerLine)
		if guidance != nil {
			parts = append(parts, *guidance)
		}
		parts = append(parts, blockList,
			"Example: compress({ content: \""+startID+"–"+endID+" optional topic\\nsummary markdown...\" })",
			"", activePrompts.HowToCompressRules, "")
		if isT2 {
			parts = append(parts, activePrompts.Tier2DistillRules)
		} else {
			parts = append(parts, activePrompts.Tier3CondenseRules)
		}
		if laneNote != nil {
			parts = append(parts, "", *laneNote)
		}
		return RenderedNudge{Voice: voice, Text: strings.Join(compactParts(parts), "\n")}
	}

	if isEmergency {
		head := nudgeEmergencyHeader(activePrompts, sections)
		parts := make([]string, 0, 14)
		if head != nil {
			parts = append(parts, *head)
		}
		parts = append(parts, "", breakdownStr, "", activePrompts.HowToCompressRules, "",
			"Only use IDs from visible messages above. Compress older work first.",
			"", rangesStr)
		if blockMapStr != "" {
			parts = append(parts, "", blockMapStr)
		}
		parts = append(parts, "", OneCallHint)
		if laneNote != nil {
			parts = append(parts, "", *laneNote)
		}
		return RenderedNudge{Voice: NudgeVoiceEmergency, Text: strings.Join(compactParts(parts), "\n")}
	}

	gentleHead := nudgeEfficiencyNote(activePrompts, sections)
	parts := make([]string, 0, 14)
	if gentleHead != nil {
		parts = append(parts, *gentleHead)
	}
	parts = append(parts, "", breakdownStr, "", activePrompts.HowToCompressRules, "", rangesStr)
	if blockMapStr != "" {
		parts = append(parts, "", blockMapStr)
	}
	parts = append(parts, "",
		"💡 If you compress, fold the ranges you keep in ONE call — ONE plain string holding every range, each block starting with its 'mNNNNN–mNNNNN topic' header line (a valid JSON string: \\\" and \\n). Ranges the task still needs can wait — they reappear in later nudges.")
	if laneNote != nil {
		parts = append(parts, "", *laneNote)
	}
	return RenderedNudge{Voice: NudgeVoiceGentle, Text: strings.Join(compactParts(parts), "\n")}
}
