package acp

import (
	"encoding/json"
	"regexp"
	"strings"
)

// This file ports src/subagent-sessions.ts (#1702): capture opencode sub-agent
// session ids mechanically at fold commit into a session-metadata sidecar and
// re-attach them at render time, so the id survives regardless of summary
// quality.

// SubagentToolNames is SUBAGENT_TOOL_NAMES: "task" (opencode 1.x) and
// "subagent" (opencode 2.x).
var SubagentToolNames = map[string]struct{}{"task": {}, "subagent": {}}

const (
	subagentMaxIdsPerBlock = 100
	subagentMetadataKey    = "subagentSessions"
	subagentPluginAgent    = "opencode"
)

var (
	sesIDPattern        = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)
	taskEnvelopePattern = regexp.MustCompile(`^<(?:task id|subagent sessionID)="(ses_[A-Za-z0-9]+)"(?:\s[^>]*)?>`)
)

// SubagentMessage is the minimal message shape captureSubagentSessionIds reads.
type SubagentMessage struct {
	ID          string
	ContentType string
	ToolName    *string
	Text        string
}

// SubagentBlock is the minimal block shape syncSubagentSessions reads.
type SubagentBlock struct {
	BlockID             string
	EffectiveMessageIDs []string
	DirectBlockIDs      []string
}

func subagentEnabled(session *Session) bool {
	if session == nil || session.Metadata == nil {
		return false
	}
	lane, _ := session.Metadata["pluginAgent"].(string)
	return lane == subagentPluginAgent
}

// SubagentSessionsOf mirrors subagentSessionsOf: the validated metadata bag
// (string arrays only). Returns an empty map for absent/malformed values.
func SubagentSessionsOf(session *Session) map[string][]string {
	out := map[string][]string{}
	if session == nil || session.Metadata == nil {
		return out
	}
	bag, ok := session.Metadata[subagentMetadataKey].(map[string]any)
	if !ok {
		return out
	}
	for key, value := range bag {
		switch typed := value.(type) {
		case []string:
			out[key] = typed
		case []any:
			ids := make([]string, 0, len(typed))
			for _, item := range typed {
				if text, ok := item.(string); ok {
					ids = append(ids, text)
				}
			}
			out[key] = ids
		}
	}
	return out
}

// CaptureSubagentSessionIds mirrors captureSubagentSessionIds: structured
// extraction ONLY from the two machine-written carriers (call-arguments JSON,
// result-envelope header).
func CaptureSubagentSessionIds(messages []SubagentMessage, covered map[string]struct{}) []string {
	ids := make([]string, 0)
	seen := map[string]struct{}{}
	add := func(id string) {
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, message := range messages {
		if _, isCovered := covered[message.ID]; !isCovered {
			continue
		}
		if message.ToolName == nil {
			continue
		}
		if _, isSubagentTool := SubagentToolNames[*message.ToolName]; !isSubagentTool {
			continue
		}
		if message.ContentType == "tool-result" {
			first := ""
			if index := strings.IndexByte(message.Text, '\n'); index >= 0 {
				first = message.Text[:index]
			} else {
				first = message.Text
			}
			first = trimJSSpace(first)
			if match := taskEnvelopePattern.FindStringSubmatch(first); match != nil {
				add(match[1])
			}
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(message.Text), &parsed); err != nil {
			continue
		}
		object, ok := parsed.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"sessionId", "sessionID", "session_id"} {
			value, ok := object[key].(string)
			if ok && sesIDPattern.MatchString(value) {
				add(value)
			}
		}
	}
	return ids
}

// SyncSubagentSessions mirrors syncSubagentSessions: the fold-commit hook.
// `changed` = new blocks plus refolds; a changed block whose re-capture comes up
// empty keeps its previous entry; entries for blocks no longer in state are
// pruned.
func SyncSubagentSessions(session *Session, changed []SubagentBlock, messages []SubagentMessage) {
	if !subagentEnabled(session) {
		return
	}
	bag := SubagentSessionsOf(session)
	for _, block := range changed {
		covered := make(map[string]struct{}, len(block.EffectiveMessageIDs))
		for _, id := range block.EffectiveMessageIDs {
			covered[id] = struct{}{}
		}
		captured := CaptureSubagentSessionIds(messages, covered)
		inherited := []string{}
		for _, childID := range block.DirectBlockIDs {
			inherited = append(inherited, bag[childID]...)
		}
		ids := make([]string, 0, len(captured)+len(inherited))
		seen := map[string]struct{}{}
		for _, id := range append(append([]string{}, captured...), inherited...) {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) > subagentMaxIdsPerBlock {
			ids = ids[:subagentMaxIdsPerBlock]
		}
		if len(ids) > 0 {
			bag[block.BlockID] = ids
		}
	}
	live := map[string]struct{}{}
	if session.State != nil {
		for _, block := range session.State.Blocks {
			live[block.BlockID] = struct{}{}
		}
	}
	for key := range bag {
		if _, exists := live[key]; !exists {
			delete(bag, key)
		}
	}
	ensureMetadata(session)
	converted := map[string]any{}
	for key, ids := range bag {
		converted[key] = ids
	}
	session.Metadata[subagentMetadataKey] = converted
}

// SubagentSessionNote mirrors subagentSessionNote: the compress receipt line
// (the plugin-mode carrier).
func SubagentSessionNote(blockID string, ids []string) string {
	return "[acp-subagent-sessions " + blockID + ": " + strings.Join(ids, ", ") + "]"
}

// AttachSubagentSessions mirrors attachSubagentSessions: the render-time attach
// for the proxy-mode carrier. Active-block summary messages gain a trailing id
// line; input messages are never mutated and an untouched conversation returns
// the original slice.
func AttachSubagentSessions(messages []CoreMessage, session *Session) []CoreMessage {
	if !subagentEnabled(session) {
		return messages
	}
	bag := SubagentSessionsOf(session)
	if len(bag) == 0 {
		return messages
	}
	active := map[string]struct{}{}
	if session.State != nil {
		for _, block := range session.State.Blocks {
			if block.Active {
				active[block.BlockID] = struct{}{}
			}
		}
	}
	prefix := SummaryMessageID("")
	touched := false
	out := make([]CoreMessage, len(messages))
	for index := range messages {
		message := messages[index]
		if !IsSummaryMessageID(message.ID) {
			out[index] = message
			continue
		}
		blockID := strings.TrimPrefix(message.ID, prefix)
		if _, isActive := active[blockID]; !isActive {
			out[index] = message
			continue
		}
		ids := bag[blockID]
		if len(ids) == 0 {
			out[index] = message
			continue
		}
		touched = true
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		text = text + "\n\n[acp-subagent-sessions: " + strings.Join(ids, ", ") + "]"
		updated := message
		updated.Text = &text
		out[index] = updated
	}
	if touched {
		return out
	}
	return messages
}
