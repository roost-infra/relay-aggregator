package core

import "strings"

var validRoles = map[string]bool{
	"user":      true,
	"assistant": true,
	"system":    true,
	"tool":      true,
}

var validContentTypes = map[string]bool{
	"text":        true,
	"tool-call":   true,
	"tool-result": true,
	"reasoning":   true,
	"image":       true,
}

// filterMessages enforces the role/type visibility policy. It is deliberately
// conservative: malformed role or content type values are dropped rather than
// forwarded to a strict upstream, while empty content types are normalized to
// text because many adapters omit them for plain text.
func filterMessages(messages []Message) []Message {
	out := make([]Message, 0, len(messages))
	for _, m := range messages {
		m.Role = strings.ToLower(strings.TrimSpace(m.Role))
		ct := strings.ToLower(strings.TrimSpace(m.ContentType))
		if ct == "" {
			ct = "text"
		}
		m.ContentType = ct
		if !validRoles[m.Role] {
			continue
		}
		if !validContentTypes[m.ContentType] {
			continue
		}
		out = append(out, m)
	}
	return out
}

// hideContextToolCalls removes the core's own tool exchanges from the visible
// view. Their calls and results carry no context value once executed, and a
// long session otherwise accumulates a large amount of machine exhaust.
func hideContextToolCalls(messages []Message) []Message {
	hiddenIDs := make(map[string]bool)
	for _, m := range messages {
		if strings.EqualFold(m.ContentType, "tool-call") && IsContextToolName(m.ToolName) {
			if m.ToolCallID != "" {
				hiddenIDs[m.ToolCallID] = true
			}
		}
		if strings.EqualFold(m.ContentType, "tool-result") && IsContextToolName(m.ToolName) {
			if m.ToolCallID != "" {
				hiddenIDs[m.ToolCallID] = true
			}
		}
	}
	out := make([]Message, 0, len(messages))
	for _, m := range messages {
		if m.ToolCallID != "" && hiddenIDs[m.ToolCallID] {
			if strings.EqualFold(m.ContentType, "tool-call") || strings.EqualFold(m.ContentType, "tool-result") {
				continue
			}
		}
		if strings.EqualFold(m.ContentType, "tool-call") && IsContextToolName(m.ToolName) {
			continue
		}
		if strings.EqualFold(m.ContentType, "tool-result") && IsContextToolName(m.ToolName) {
			continue
		}
		out = append(out, m)
	}
	return out
}
