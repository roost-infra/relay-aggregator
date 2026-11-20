package core

import (
	"fmt"
	"strings"
)

const truncationMarker = "[truncated for context space]"

// emergencyTruncate is the last safety valve. It runs only when the caller's
// token count is at or above 95% of the window. The stages are ordered from
// least to most destructive: drop old tool pairs, fold the oldest droppable
// span into a mechanical summary, then hard-truncate/drop what remains. Every
// stage preserves the first and last user messages and keeps tool-call/result
// pairs together.
func emergencyTruncate(messages []Message, state *State, cfg Config, tokenCount int64) ([]Message, []string) {
	if cfg.ContextWindow <= 0 || tokenCount <= 0 {
		return messages, nil
	}
	threshold := int64(float64(cfg.ContextWindow) * 0.95)
	if tokenCount < threshold {
		return messages, nil
	}
	target := int64(float64(cfg.ContextWindow) * 0.90)
	remaining := tokenCount
	protection := computeProtection(messages, *state, cfg)
	protected := make([]bool, len(messages))
	for i := range messages {
		if _, ok := protection[i]; ok {
			protected[i] = true
		}
	}
	var dropped []string

	remove := func(msgs []Message, used map[int]bool) []Message {
		out := make([]Message, 0, len(msgs)-len(used))
		for i := range msgs {
			if used[i] {
				ref := refForMessage(msgs[i], *state)
				if ref == "" {
					ref = messageKey(msgs[i])
				}
				dropped = append(dropped, ref)
				remaining -= CountMessageTokens(msgs[i])
				continue
			}
			out = append(out, msgs[i])
		}
		return out
	}

	// Stage 1: remove the oldest complete tool exchanges.
	used := make(map[int]bool)
	var projected int64
	for i := 0; i < len(messages) && remaining-projected > target; i++ {
		if used[i] || protected[i] {
			continue
		}
		ct := strings.ToLower(messages[i].ContentType)
		if ct != "tool-result" && ct != "tool-call" {
			continue
		}
		group := pairGroup(messages, i)
		if groupProtected(group, protected) {
			continue
		}
		for _, idx := range group {
			if used[idx] {
				continue
			}
			used[idx] = true
			projected += CountMessageTokens(messages[idx])
		}
	}
	if len(used) > 0 {
		messages = remove(messages, used)
		protected = recomputeProtection(messages, *state, cfg)
	}

	// Stage 2: mechanically fold the oldest droppable span into one summary.
	foldBudget := 4
	for fold := 0; remaining > target && fold < foldBudget; fold++ {
		start := firstDroppable(messages, protected)
		if start < 0 {
			break
		}
		chunk := droppableChunk(messages, start, protected, 10)
		if len(chunk) < 3 {
			break
		}
		var oldTokens int64
		for _, idx := range chunk {
			oldTokens += CountMessageTokens(messages[idx])
		}
		summary := buildEmergencySummary(messages, chunk, fold+1, *state)
		summaryTokens := EstimateTokens(summary.Text)
		if summaryTokens >= oldTokens {
			break
		}
		next := make([]Message, 0, len(messages)-len(chunk)+1)
		next = append(next, messages[:chunk[0]]...)
		next = append(next, summary)
		next = append(next, messages[chunk[len(chunk)-1]+1:]...)
		messages = next
		remaining -= oldTokens - summaryTokens
		protected = recomputeProtection(messages, *state, cfg)
	}

	// Stage 3a: clip oversized old text before removing whole groups.
	for remaining > target {
		idx := firstDroppable(messages, protected)
		if idx < 0 {
			break
		}
		if !strings.EqualFold(messages[idx].Role, "system") && !strings.EqualFold(messages[idx].ContentType, "tool-call") {
			text := messages[idx].Text
			runes := []rune(text)
			if len(runes) > 200 {
				keep := 100
				clipped := string(runes[:keep]) + "\n\n..." + truncationMarker + "...\n\n" + string(runes[len(runes)-keep:])
				if len(clipped) < len(text) {
					saved := CountMessageTokens(messages[idx]) - EstimateTokens(clipped)
					messages[idx].Text = clipped
					if saved > 0 {
						remaining -= saved
					}
					continue
				}
			}
		}
		break
	}

	// Stage 3b: hard-drop the oldest droppable groups.
	used = make(map[int]bool)
	projected = 0
	for i := 0; i < len(messages) && remaining-projected > target; i++ {
		if used[i] || protected[i] || strings.EqualFold(messages[i].Role, "system") {
			continue
		}
		group := pairGroup(messages, i)
		if groupProtected(group, protected) {
			continue
		}
		for _, idx := range group {
			if used[idx] {
				continue
			}
			used[idx] = true
			projected += CountMessageTokens(messages[idx])
		}
	}
	if len(used) > 0 {
		messages = remove(messages, used)
	}

	messages = stripOrphanedToolResults(messages)
	messages = stripOrphanedToolCalls(messages)
	messages = stripOrphanedReasoning(messages)
	return messages, dedupeStrings(dropped)
}

func recomputeProtection(messages []Message, state State, cfg Config) []bool {
	pm := computeProtection(messages, state, cfg)
	out := make([]bool, len(messages))
	for i := range messages {
		if _, ok := pm[i]; ok {
			out[i] = true
		}
	}
	return out
}

func pairGroup(messages []Message, i int) []int {
	id := messages[i].ToolCallID
	if id == "" {
		return []int{i}
	}
	out := make([]int, 0, 2)
	for j := range messages {
		if messages[j].ToolCallID == id {
			out = append(out, j)
		}
	}
	return out
}

func groupProtected(group []int, protected []bool) bool {
	for _, idx := range group {
		if idx >= 0 && idx < len(protected) && protected[idx] {
			return true
		}
	}
	return false
}

func firstDroppable(messages []Message, protected []bool) int {
	for i := range messages {
		if protected[i] {
			continue
		}
		if strings.EqualFold(messages[i].Role, "system") {
			continue
		}
		if isRenderedSummary(messages[i]) {
			continue
		}
		return i
	}
	return -1
}

func droppableChunk(messages []Message, start int, protected []bool, max int) []int {
	var chunk []int
	seen := make(map[int]bool)
	for i := start; i < len(messages) && len(chunk) < max; i++ {
		if protected[i] || strings.EqualFold(messages[i].Role, "system") || isRenderedSummary(messages[i]) {
			break
		}
		group := pairGroup(messages, i)
		if groupProtected(group, protected) {
			break
		}
		for _, idx := range group {
			if idx < start || idx >= start+max || seen[idx] {
				continue
			}
			if protected[idx] {
				return chunk
			}
			seen[idx] = true
			chunk = append(chunk, idx)
		}
	}
	if len(chunk) == 0 {
		return nil
	}
	// Normalize to a contiguous ascending run.
	for i := range chunk {
		for j := i + 1; j < len(chunk); j++ {
			if chunk[j] < chunk[i] {
				chunk[i], chunk[j] = chunk[j], chunk[i]
			}
		}
	}
	for i := 1; i < len(chunk); i++ {
		if chunk[i] != chunk[0]+i {
			return chunk[:i]
		}
	}
	return chunk
}

func buildEmergencySummary(messages []Message, chunk []int, seq int, state State) Message {
	var b strings.Builder
	fmt.Fprintf(&b, "[context limit fold] %d older messages were condensed mechanically.\n", len(chunk))
	for _, idx := range chunk {
		m := messages[idx]
		ref := refForMessage(m, state)
		if ref == "" {
			ref = messageKey(m)
		}
		text := strings.TrimSpace(stripAllRefTags(m.Text))
		if len([]rune(text)) > 90 {
			text = string([]rune(text)[:90]) + "…"
		}
		if text == "" {
			text = "(no text)"
		}
		fmt.Fprintf(&b, "- %s %s: %s\n", ref, m.Role, text)
	}
	id := emergencySummaryID
	if seq > 1 {
		id = fmt.Sprintf("%s_%d", emergencySummaryID, seq)
	}
	return Message{
		RawID:       id,
		Role:        "system",
		ContentType: "text",
		Text:        b.String(),
	}
}
