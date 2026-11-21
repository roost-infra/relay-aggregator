package core

import (
	"fmt"
	"strings"
)

// ProtectionKind explains why a message may not be folded. Pinned messages are
// special: they may be *covered* by a block but are always rendered back into
// the visible view by prune.
type ProtectionKind string

const (
	ProtectionNone       ProtectionKind = ""
	ProtectionPinned     ProtectionKind = "pinned_first_user"
	ProtectionSummary    ProtectionKind = "rendered_summary"
	ProtectionRecent     ProtectionKind = "recent_zone"
	ProtectionLastUser   ProtectionKind = "last_user_message"
	ProtectionTool       ProtectionKind = "context_tool"
	ProtectionToolPair   ProtectionKind = "tool_pair"
	ProtectionConfigured ProtectionKind = "configured_tool"
	ProtectionPending    ProtectionKind = "pending_tool_call"
)

type protectionInfo struct {
	Kind ProtectionKind
	Tool string
}

// ProtectionMap maps message indices (into the array passed to the core) to
// the reason that index is protected.
type ProtectionMap map[int]protectionInfo

var alwaysContextTools = map[string]struct{}{
	"compress":             {},
	"decompress":           {},
	"search":               {},
	"status":               {},
	"acp_compress":         {},
	"acp_decompress":       {},
	"acp_search":           {},
	"acp_status":           {},
	"compress_context":     {},
	"decompress_context":   {},
	"search_context":       {},
	"context_status":       {},
	"context_compress":     {},
	"context_decompress":   {},
	"context_search":       {},
	"context_compression":  {},
	"acp_search_context":   {},
	"acp_decompress_block": {},
}

// toolBaseName strips common MCP/provider namespacing so that mcp__relay__compress
// and compress are recognized as the same tool.
func toolBaseName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return ""
	}
	if idx := strings.LastIndex(n, "__"); idx >= 0 && idx+2 < len(n) {
		n = n[idx+2:]
	}
	if idx := strings.LastIndex(n, "."); idx >= 0 && idx+1 < len(n) {
		n = n[idx+1:]
	}
	return n
}

// IsContextToolName reports whether a tool is one of the core's own context
// tools. Those exchanges are always protected from folding and are hidden from
// the visible view after use.
func IsContextToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if _, ok := alwaysContextTools[n]; ok {
		return true
	}
	base := toolBaseName(n)
	if _, ok := alwaysContextTools[base]; ok {
		return true
	}
	for _, suffix := range []string{"_compress", "_decompress", "_search", "_status"} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

// IsCompressionToolName is the compress-only subset.
func IsCompressionToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "compress" || n == "acp_compress" || n == "context_compress" ||
		n == "compress_context" || n == "acp_compression" || n == "compression" {
		return true
	}
	base := toolBaseName(n)
	return base == "compress" || strings.HasSuffix(base, "_compress")
}

// MatchToolPattern matches a tool name against an exact name or a trailing-*
// prefix glob. Matching is case-insensitive.
func MatchToolPattern(name, pattern string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if name == "" || pattern == "" {
		return false
	}
	matches := func(candidate string) bool {
		if strings.HasSuffix(pattern, "*") {
			return strings.HasPrefix(candidate, strings.TrimSuffix(pattern, "*"))
		}
		return candidate == pattern
	}
	if matches(name) {
		return true
	}
	base := toolBaseName(name)
	return base != name && matches(base)
}

// IsConfiguredProtectedTool reports whether any protectedTools pattern matches.
func IsConfiguredProtectedTool(name string, cfg Config) bool {
	for _, pattern := range cfg.ProtectedTools {
		if MatchToolPattern(name, pattern) {
			return true
		}
		if base := toolBaseName(name); MatchToolPattern(base, pattern) {
			return true
		}
	}
	return false
}

// computeProtection builds the hard-protection map for the current message
// array. The first user message is the only entry whose kind is pinned: it is
// never dropped by prune, but it does not block compression of a range that
// contains it.
func computeProtection(messages []Message, state State, cfg Config) ProtectionMap {
	pm := make(ProtectionMap)
	firstUser := -1
	lastUser := -1
	for i := range messages {
		switch strings.ToLower(strings.TrimSpace(messages[i].Role)) {
		case "user":
			if firstUser < 0 {
				firstUser = i
			}
			lastUser = i
		}
	}
	if firstUser >= 0 {
		pm[firstUser] = protectionInfo{Kind: ProtectionPinned}
	}
	for i := range messages {
		if isRenderedSummary(messages[i]) {
			pm[i] = protectionInfo{Kind: ProtectionSummary}
		}
	}
	if lastUser >= 0 {
		pm[lastUser] = protectionInfo{Kind: ProtectionLastUser}
	}

	// Recent-message window.
	if cfg.PreserveRecentMessages > 0 {
		start := len(messages) - cfg.PreserveRecentMessages
		if start < 0 {
			start = 0
		}
		for i := start; i < len(messages); i++ {
			if _, exists := pm[i]; !exists {
				pm[i] = protectionInfo{Kind: ProtectionRecent}
			}
		}
	}
	// Recent-token window, expanded backward from the tail.
	if cfg.PreserveRecentTokens > 0 {
		var accumulated int64
		for i := len(messages) - 1; i >= 0 && accumulated < cfg.PreserveRecentTokens; i-- {
			if _, exists := pm[i]; !exists {
				pm[i] = protectionInfo{Kind: ProtectionRecent}
			}
			accumulated += CountMessageTokens(messages[i])
		}
	}

	// Context tools and configured tools. Pair results by tool-call id.
	callName := make(map[string]string)
	for i := range messages {
		m := messages[i]
		if strings.EqualFold(m.ContentType, "tool-call") && m.ToolCallID != "" {
			callName[m.ToolCallID] = m.ToolName
		}
	}
	markTool := func(i int, kind ProtectionKind, tool string) {
		if _, exists := pm[i]; exists && pm[i].Kind != ProtectionToolPair {
			return
		}
		pm[i] = protectionInfo{Kind: kind, Tool: tool}
	}
	for i := range messages {
		m := messages[i]
		name := m.ToolName
		if name == "" && m.ToolCallID != "" {
			name = callName[m.ToolCallID]
		}
		if name == "" {
			continue
		}
		if IsContextToolName(name) {
			markTool(i, ProtectionTool, name)
			continue
		}
		if IsConfiguredProtectedTool(name, cfg) {
			markTool(i, ProtectionConfigured, name)
		}
	}

	// Pending tool calls: a call with no result yet must stay visible so the
	// next request can still be answered.
	answered := make(map[string]bool)
	for _, m := range messages {
		if strings.EqualFold(m.ContentType, "tool-result") && m.ToolCallID != "" {
			answered[m.ToolCallID] = true
		}
	}
	for i, m := range messages {
		if !strings.EqualFold(m.ContentType, "tool-call") || m.ToolCallID == "" {
			continue
		}
		if !answered[m.ToolCallID] {
			markTool(i, ProtectionPending, m.ToolName)
		}
	}

	// Pair closure: a protected half protects the other half.
	closed := true
	for closed {
		closed = false
		protectedIDs := make(map[string]bool)
		for i := range messages {
			info, ok := pm[i]
			if !ok || info.Kind == ProtectionSummary || info.Kind == ProtectionPinned {
				continue
			}
			if id := messages[i].ToolCallID; id != "" {
				protectedIDs[id] = true
			}
		}
		if len(protectedIDs) == 0 {
			break
		}
		for i := range messages {
			id := messages[i].ToolCallID
			if id == "" || !protectedIDs[id] {
				continue
			}
			if _, exists := pm[i]; exists {
				continue
			}
			pm[i] = protectionInfo{Kind: ProtectionToolPair, Tool: messages[i].ToolName}
			closed = true
		}
	}
	return pm
}

// hardProtectionReason returns the blocking reason for index i, ignoring the
// first-user pin and rendered summaries (which never block a range).
func (pm ProtectionMap) hardProtectionReason(i int) (ProtectionKind, bool) {
	info, ok := pm[i]
	if !ok {
		return ProtectionNone, false
	}
	switch info.Kind {
	case ProtectionPinned, ProtectionSummary, ProtectionNone:
		return ProtectionNone, false
	default:
		return info.Kind, true
	}
}

func protectionMessage(index int, kind ProtectionKind, m Message, tool string) string {
	toolPart := ""
	if tool != "" {
		toolPart = fmt.Sprintf(" (tool %q)", tool)
	}
	return fmt.Sprintf("message %d (%s/%s%s) is protected by %s",
		index, m.Role, m.ContentType, toolPart, kind)
}

// IsProtectedMessage reports whether a single message would be hard protected
// in a typical session. It is a convenience for adapters; the authoritative
// decision is made against the full message array by ApplyCompression.
func IsProtectedMessage(m Message, cfg Config) bool {
	if isRenderedSummary(m) {
		return false
	}
	if strings.EqualFold(m.Role, "user") {
		// A single message cannot tell whether it is the last user message.
		return false
	}
	name := m.ToolName
	if name != "" && (IsContextToolName(name) || IsConfiguredProtectedTool(name, cfg)) {
		return true
	}
	return false
}
