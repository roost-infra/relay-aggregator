package core

import (
	"sort"
	"strings"
)

func isRenderedSummary(m Message) bool {
	return IsSummaryMessageID(messageKey(m)) &&
		strings.EqualFold(m.Role, "system") &&
		(strings.EqualFold(m.ContentType, "text") || m.ContentType == "")
}

func renderSummaryMessage(b Block) Message {
	header := SummaryHeader
	if topic := strings.TrimSpace(b.Topic); topic != "" {
		header += " — " + topic
	}
	body := strings.TrimSpace(b.Summary)
	text := header
	if body != "" {
		text += "\n" + body
	}
	return Message{
		RawID:       SummaryMessageID(b.BlockID),
		Role:        "system",
		ContentType: "text",
		Text:        text,
	}
}

type summaryAnchor struct {
	block    Block
	insertAt int
}

// pruneMessages rebuilds the visible view. Covered raw messages are removed,
// active blocks are rendered at the position of their earliest covered
// message, and the first user message survives even when covered. It also
// restores tool-call/tool-result pairing so strict providers never see half a
// pair.
func pruneMessages(messages []Message, state State) ([]Message, []string) {
	if len(messages) == 0 {
		return nil, nil
	}
	covered := coveredMessageKeys(state)
	active := activeBlocks(state)

	firstUser := -1
	lastUser := -1
	for i := range messages {
		if !strings.EqualFold(messages[i].Role, "user") {
			continue
		}
		if firstUser < 0 {
			firstUser = i
		}
		lastUser = i
	}
	_ = lastUser

	indexByKey := make(map[string]int, len(messages))
	indexBySummaryID := make(map[string]int)
	for i := range messages {
		key := messageKey(messages[i])
		if _, exists := indexByKey[key]; !exists {
			indexByKey[key] = i
		}
		if isRenderedSummary(messages[i]) {
			indexBySummaryID[key] = i
		}
	}

	knownSummaryIDs := make(map[string]bool, len(state.Blocks))
	for _, b := range state.Blocks {
		knownSummaryIDs[SummaryMessageID(b.BlockID)] = true
	}

	fallback := lastUser
	if fallback < 0 {
		fallback = len(messages)
	}
	anchors := make([]summaryAnchor, 0, len(active))
	for _, b := range active {
		if idx, ok := indexBySummaryID[SummaryMessageID(b.BlockID)]; ok {
			anchors = append(anchors, summaryAnchor{block: b, insertAt: idx})
			continue
		}
		earliest := -1
		for _, key := range b.DirectMessageIDs {
			if idx, ok := indexByKey[key]; ok && (earliest < 0 || idx < earliest) {
				earliest = idx
			}
		}
		if earliest < 0 {
			for _, key := range b.EffectiveMessageIDs {
				if idx, ok := indexByKey[key]; ok && (earliest < 0 || idx < earliest) {
					earliest = idx
				}
			}
		}
		if earliest < 0 {
			earliest = fallback
		}
		anchors = append(anchors, summaryAnchor{block: b, insertAt: earliest})
	}

	pairing := buildAnchorPairing(messages)
	minAnchor := 0
	if firstUser >= 0 {
		minAnchor = firstUser + 1
	}
	for i := range anchors {
		at := pairSafeAnchorIndex(messages, anchors[i].insertAt, pairing)
		if at < 0 {
			at = 0
		}
		if at > len(messages) {
			at = len(messages)
		}
		if at < minAnchor {
			at = minAnchor
		}
		anchors[i].insertAt = at
	}
	sort.SliceStable(anchors, func(i, j int) bool {
		if anchors[i].insertAt != anchors[j].insertAt {
			return anchors[i].insertAt < anchors[j].insertAt
		}
		return numericBlockID(anchors[i].block.BlockID) < numericBlockID(anchors[j].block.BlockID)
	})

	out := make([]Message, 0, len(messages)+len(anchors))
	var dropped []string
	pending := 0
	inject := func(at int) {
		for pending < len(anchors) && anchors[pending].insertAt <= at {
			out = append(out, renderSummaryMessage(anchors[pending].block))
			pending++
		}
	}
	for i := 0; i < len(messages); i++ {
		inject(i)
		m := messages[i]
		if i == firstUser && firstUser >= 0 {
			m.Pinned = true
			out = append(out, m)
			continue
		}
		if _, isCovered := covered[messageKey(m)]; isCovered {
			ref := refForMessage(m, state)
			if ref == "" {
				ref = messageKey(m)
			}
			dropped = append(dropped, ref)
			continue
		}
		if isRenderedSummary(m) && knownSummaryIDs[messageKey(m)] {
			// A previous view's rendering of a block. The fresh anchor above
			// replaces it (active block) or its successor covers it.
			continue
		}
		out = append(out, m)
	}
	inject(len(messages))
	for pending < len(anchors) {
		out = append(out, renderSummaryMessage(anchors[pending].block))
		pending++
	}
	out = stripOrphanedToolResults(out)
	out = stripOrphanedToolCalls(out)
	out = stripOrphanedReasoning(out)
	return out, dedupeStrings(dropped)
}

type anchorPairing struct {
	runStart  []int
	prefixEnd []int
}

func buildAnchorPairing(messages []Message) *anchorPairing {
	n := len(messages)
	p := &anchorPairing{
		runStart:  make([]int, n),
		prefixEnd: make([]int, n+1),
	}
	for i := range p.runStart {
		p.runStart[i] = -1
	}
	resultIndex := make(map[string]int)
	for i := range messages {
		if !strings.EqualFold(messages[i].ContentType, "tool-result") {
			continue
		}
		if messages[i].ToolCallID == "" {
			continue
		}
		if _, exists := resultIndex[messages[i].ToolCallID]; !exists {
			resultIndex[messages[i].ToolCallID] = i
		}
	}
	for i := 0; i < n; {
		if !strings.EqualFold(messages[i].Role, "assistant") {
			i++
			continue
		}
		j := i
		for j+1 < n && strings.EqualFold(messages[j+1].Role, "assistant") {
			j++
		}
		for k := i; k <= j; k++ {
			p.runStart[k] = i
		}
		i = j + 1
	}
	for i := 0; i < n; i++ {
		end := 0
		m := messages[i]
		if strings.EqualFold(m.Role, "assistant") &&
			strings.EqualFold(m.ContentType, "tool-call") && m.ToolCallID != "" {
			if idx, ok := resultIndex[m.ToolCallID]; ok {
				end = idx + 1
			}
		}
		p.prefixEnd[i+1] = p.prefixEnd[i]
		if end > p.prefixEnd[i+1] {
			p.prefixEnd[i+1] = end
		}
	}
	return p
}

func pairSafeAnchorIndex(messages []Message, index int, p *anchorPairing) int {
	n := len(messages)
	safe := index
	if safe > 0 && safe < n {
		start := p.runStart[safe]
		if start >= 0 && strings.EqualFold(messages[safe-1].Role, "assistant") {
			safe = start
		}
	}
	if safe < 0 || safe > n {
		return safe
	}
	for guard := 0; guard < n; guard++ {
		next := safe
		if p.prefixEnd[safe] > next {
			next = p.prefixEnd[safe]
		}
		if next == safe {
			break
		}
		safe = next
	}
	return safe
}

// stripOrphanedToolResults drops results whose declaring call is not visible
// before them.
func stripOrphanedToolResults(messages []Message) []Message {
	open := make(map[string]bool)
	drop := make(map[int]bool)
	for i := range messages {
		m := messages[i]
		switch {
		case strings.EqualFold(m.ContentType, "tool-call"):
			if m.ToolCallID != "" {
				open[m.ToolCallID] = true
			}
		case strings.EqualFold(m.ContentType, "tool-result"):
			if m.ToolCallID != "" && !open[m.ToolCallID] {
				drop[i] = true
			}
		}
	}
	if len(drop) == 0 {
		return messages
	}
	out := make([]Message, 0, len(messages)-len(drop))
	for i := range messages {
		if !drop[i] {
			out = append(out, messages[i])
		}
	}
	return out
}

// stripOrphanedToolCalls drops calls that no later result answers. Context
// tools are exempt: hideContextToolCalls owns their lifecycle.
func stripOrphanedToolCalls(messages []Message) []Message {
	answered := make(map[string]bool)
	drop := make(map[int]bool)
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		switch {
		case strings.EqualFold(m.ContentType, "tool-result"):
			if m.ToolCallID != "" {
				answered[m.ToolCallID] = true
			}
		case strings.EqualFold(m.ContentType, "tool-call"):
			if m.ToolCallID == "" {
				continue
			}
			if IsContextToolName(m.ToolName) {
				continue
			}
			if !answered[m.ToolCallID] {
				drop[i] = true
			}
		}
	}
	if len(drop) == 0 {
		return messages
	}
	out := make([]Message, 0, len(messages)-len(drop))
	for i := range messages {
		if !drop[i] {
			out = append(out, messages[i])
		}
	}
	return out
}

// stripOrphanedReasoning drops a reasoning run that no assistant text/tool
// call follows. Strict thinking models reject a dangling reasoning block.
func stripOrphanedReasoning(messages []Message) []Message {
	drop := make(map[int]bool)
	for i := 0; i < len(messages); i++ {
		if drop[i] || !strings.EqualFold(messages[i].ContentType, "reasoning") {
			continue
		}
		j := i
		for j+1 < len(messages) && strings.EqualFold(messages[j+1].ContentType, "reasoning") {
			j++
		}
		companion := false
		if j+1 < len(messages) {
			c := messages[j+1]
			if strings.EqualFold(c.Role, "assistant") &&
				(strings.EqualFold(c.ContentType, "text") || strings.EqualFold(c.ContentType, "tool-call")) {
				companion = true
			}
		}
		if !companion {
			for k := i; k <= j; k++ {
				drop[k] = true
			}
		}
		i = j
	}
	if len(drop) == 0 {
		return messages
	}
	out := make([]Message, 0, len(messages)-len(drop))
	for i := range messages {
		if !drop[i] {
			out = append(out, messages[i])
		}
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
