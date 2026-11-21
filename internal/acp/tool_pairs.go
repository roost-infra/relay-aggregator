package acp

// This file ports kernel/src/tool-pairs.ts: id-exact tool call/result pairing
// and the boundary widener used by unit projection.

// BuildToolPairExtremes mirrors buildToolPairExtremes: per-toolCallId
// [lowest, highest] positions over the whole array (#5751).
func BuildToolPairExtremes(messages []CoreMessage) map[string][2]int {
	extremes := make(map[string][2]int)
	for i, message := range messages {
		if message.ToolCallID == nil || *message.ToolCallID == "" {
			continue
		}
		current, exists := extremes[*message.ToolCallID]
		if !exists {
			extremes[*message.ToolCallID] = [2]int{i, i}
			continue
		}
		if i < current[0] {
			current[0] = i
		}
		if i > current[1] {
			current[1] = i
		}
		extremes[*message.ToolCallID] = current
	}
	return extremes
}

// AdjustBoundariesForToolPairs mirrors adjustBoundariesForToolPairs: widen the
// message-boundary range to include both halves of every tool pair to a fixed
// point. extremes may be nil (built inline).
func AdjustBoundariesForToolPairs(startIndex, endIndex int, messages []CoreMessage, extremes map[string][2]int) (int, int) {
	pairExtremes := extremes
	if pairExtremes == nil {
		pairExtremes = BuildToolPairExtremes(messages)
	}
	newStartIndex := startIndex
	newEndIndex := endIndex
	settled := make(map[string]struct{})
	changed := true
	for changed {
		changed = false
		for i := newStartIndex; i <= newEndIndex && i < len(messages); i++ {
			message := messages[i]
			if message.ToolCallID == nil || *message.ToolCallID == "" {
				continue
			}
			if _, done := settled[*message.ToolCallID]; done {
				continue
			}
			if message.ToolName != nil && *message.ToolName == "compress" {
				continue
			}
			settled[*message.ToolCallID] = struct{}{}
			extent, ok := pairExtremes[*message.ToolCallID]
			if !ok {
				continue
			}
			if extent[0] < newStartIndex {
				newStartIndex = extent[0]
				changed = true
			}
			if extent[1] > newEndIndex {
				newEndIndex = extent[1]
				changed = true
			}
		}
	}
	return newStartIndex, newEndIndex
}
