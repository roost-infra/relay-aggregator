package acp

import "strings"

// This file ports kernel/src/handoff.ts: the session-handoff markdown renderer
// (renderMessage / renderHandoff) and the session selector (matchSession).

// HandoffMeta mirrors HandoffMeta.
type HandoffMeta struct {
	Title         *string  `json:"title,omitempty"`
	Label         *string  `json:"label,omitempty"`
	SessionID     string   `json:"sessionId"`
	ContextTokens *int     `json:"contextTokens,omitempty"`
	ExtraBullets  []string `json:"extraBullets,omitempty"`
}

// HandoffBlockFull mirrors HandoffBlockFull: original messages per active
// block, recovered from the block content cache.
type HandoffBlockFull struct {
	BlockID  string  `json:"blockId"`
	Topic    *string `json:"topic,omitempty"`
	Count    int     `json:"count"`
	FullText string  `json:"fullText"`
}

// HandoffInput mirrors HandoffInput.
type HandoffInput struct {
	CoreMessages []CoreMessage     `json:"coreMessages"`
	State        *CompressionState `json:"state"`
	Full         bool              `json:"full"`
	// Folded marks CoreMessages as an already-pruned persisted snapshot
	// (#401 bounded folded tail): render it as-is instead of re-running prune.
	Folded bool `json:"folded"`
	// BlocksFull is appended after the conversation when Full && Folded.
	BlocksFull []HandoffBlockFull `json:"blocksFull"`
	Meta       HandoffMeta        `json:"meta"`
}

// RenderMessage mirrors renderMessage.
func RenderMessage(message CoreMessage) string {
	parts := ""
	switch message.ContentType {
	case ContentTypeText:
		if message.Text != nil {
			parts = *message.Text
		}
	case ContentTypeToolCall:
		toolName := "?"
		if message.ToolName != nil {
			toolName = *message.ToolName
		}
		callID := ""
		if message.ToolCallID != nil {
			callID = *message.ToolCallID
		}
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		parts = "`" + toolName + "(" + callID + ")` args: " + text
	case ContentTypeToolResult:
		toolName := "?"
		if message.ToolName != nil {
			toolName = *message.ToolName
		}
		callID := ""
		if message.ToolCallID != nil {
			callID = *message.ToolCallID
		}
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		parts = "`" + toolName + "(" + callID + ")` → " + text
	case ContentTypeReasoning:
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		parts = "_reasoning_: " + text
	}
	body := trimJSSpace(parts)
	if body == "" {
		return "_(empty)_"
	}
	return body + "\n"
}

// RenderHandoff mirrors renderHandoff.
func RenderHandoff(input HandoffInput) string {
	coreMessages := input.CoreMessages
	meta := input.Meta
	lines := make([]string, 0)
	lines = append(lines, "# billion-context session handoff")
	lines = append(lines, "")
	title := "(untitled)"
	if meta.Title != nil {
		title = *meta.Title
	}
	lines = append(lines, "- title: "+title)
	if meta.Label != nil && *meta.Label != "" {
		lines = append(lines, "- label: "+*meta.Label)
	}
	lines = append(lines, "- session id: "+meta.SessionID)
	lines = append(lines, meta.ExtraBullets...)
	if meta.ContextTokens != nil && *meta.ContextTokens != 0 {
		lines = append(lines, "- last context tokens: ~"+jsIntString(*meta.ContextTokens))
	}
	active := 0
	for _, block := range input.State.Blocks {
		if block.Active {
			active++
		}
	}
	lines = append(lines, "- compression blocks: "+jsIntString(len(input.State.Blocks))+
		" (active "+jsIntString(active)+")")
	lines = append(lines, "")
	folded := input.Folded
	var view []CoreMessage
	if input.Full || folded {
		view = coreMessages
	} else {
		// Handoff docs have no provider prefix cache at stake: keep the
		// chronological head placement for summaries of older, absent
		// material (#2733 made the request path pin-safe instead).
		view = Prune(coreMessages, input.State, PruneOptions{HeadSummaryAnchors: true})
	}
	switch {
	case input.Full && !folded:
		lines = append(lines, "## Full conversation ("+jsIntString(len(coreMessages))+" messages)")
	case folded:
		lines = append(lines, "## Conversation (persisted folded snapshot, "+jsIntString(len(coreMessages))+" messages)")
	default:
		lines = append(lines, "## Conversation (folded view as the model saw it, "+jsIntString(len(coreMessages))+" client messages)")
	}
	lines = append(lines, "")
	if len(view) == 0 {
		lines = append(lines, "No conversation messages to export.")
		lines = append(lines, "")
	}
	lastRole := ""
	for _, message := range view {
		role := string(message.Role)
		if role != lastRole {
			lines = append(lines, "### "+role)
			lines = append(lines, "")
			lastRole = role
		}
		lines = append(lines, RenderMessage(message))
	}
	lines = append(lines, "")
	if input.Full && folded {
		for _, block := range input.BlocksFull {
			heading := "## Block " + block.BlockID
			if block.Topic != nil && *block.Topic != "" {
				heading += " — " + *block.Topic
			}
			lines = append(lines, heading)
			lines = append(lines, "")
			lines = append(lines, "### Original messages ("+jsIntString(block.Count)+")")
			lines = append(lines, "")
			lines = append(lines, trimJSSpace(block.FullText))
			lines = append(lines, "")
		}
	}
	return strings.Join(lines, "\n")
}

// MatchSession mirrors matchSession. idOf reports s.id; labelOf reports the
// optional label. Upstream's `?? ""` for a missing label is handled here.
func MatchSession[T any](sessions []T, selector string, idOf func(T) string, labelOf func(T) *string) []T {
	exact := make([]T, 0)
	for _, session := range sessions {
		if idOf(session) == selector {
			exact = append(exact, session)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	byLabel := make([]T, 0)
	for _, session := range sessions {
		if label := labelOf(session); label != nil && *label == selector {
			byLabel = append(byLabel, session)
		}
	}
	if len(byLabel) > 0 {
		return byLabel
	}
	prefixed := make([]T, 0)
	for _, session := range sessions {
		label := ""
		if value := labelOf(session); value != nil {
			label = *value
		}
		if strings.HasPrefix(idOf(session), selector) || strings.HasPrefix(label, selector) {
			prefixed = append(prefixed, session)
		}
	}
	return prefixed
}
