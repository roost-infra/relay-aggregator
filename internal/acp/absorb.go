package acp

import (
	"strconv"
	"strings"
)

// This file ports the kernel/src/absorb.ts surface that processTurn needs:
// config resolution, the forced absorption prompt, and the absorbed-pair hide
// pass. applyAbsorb/parseAbsorbInput belong to the host-facing absorb lane and
// are not part of the ProcessTurn pipeline.

// AbsorbPromptMarker mirrors ABSORB_PROMPT_MARKER.
const AbsorbPromptMarker = "[ACP absorb]"

// DefaultAbsorbConfig mirrors DEFAULT_ABSORB_CONFIG.
var DefaultAbsorbConfig = AbsorbConfig{
	Enabled:             false,
	ToolName:            "absorb",
	MinToolTokens:       4000,
	ContextThresholdPct: 0,
	ExcludeTools:        []string{},
}

// ResolveAbsorbConfig mirrors resolveAbsorbConfig.
func ResolveAbsorbConfig(config Config) AbsorbConfig {
	resolved := DefaultAbsorbConfig
	resolved.ExcludeTools = append([]string(nil), DefaultAbsorbConfig.ExcludeTools...)
	if config.Absorb != nil {
		resolved.Enabled = config.Absorb.Enabled
		resolved.ToolName = config.Absorb.ToolName
		resolved.MinToolTokens = config.Absorb.MinToolTokens
		resolved.ContextThresholdPct = config.Absorb.ContextThresholdPct
		if config.Absorb.ExcludeTools != nil {
			resolved.ExcludeTools = append([]string(nil), config.Absorb.ExcludeTools...)
		}
		if config.Absorb.MediaOnly != nil {
			value := *config.Absorb.MediaOnly
			resolved.MediaOnly = &value
		}
	}
	return resolved
}

func formatAbsorbTokenCount(tokens int) string {
	if tokens < 1000 {
		return strconv.Itoa(tokens)
	}
	if tokens < 10000 {
		return strconv.FormatFloat(float64(tokens)/1000, 'f', 1, 64) + "K"
	}
	return strconv.Itoa(int(float64(tokens)/1000+0.5)) + "K"
}

// BuildAbsorbPrompt mirrors buildAbsorbPrompt.
func BuildAbsorbPrompt(ref string, tokens int, toolName string) string {
	if toolName == "" {
		toolName = "absorb"
	}
	return AbsorbPromptMarker + " This tool result (~" + formatAbsorbTokenCount(tokens) +
		" tokens) will be REMOVED from context. " +
		`Your IMMEDIATE next action: call ` + toolName + `({ ref: "` + ref + `", summary: "..." }) — summary = distilled essentials only ` +
		`(outcome, key values, exact paths:lines, error text verbatim, decisions). ` +
		`Afterwards work from your summary; do NOT re-run this tool. ` +
		`If the result contains nothing you need, call ` + toolName + ` with summary "(nothing needed)".`
}

// BuildAbsorbSystemPrompt mirrors buildAbsorbSystemPrompt.
func BuildAbsorbSystemPrompt(toolName string) string {
	if toolName == "" {
		toolName = "absorb"
	}
	return "INSTANT TOOL-RESULT ABSORPTION (" + toolName + ")\n\nSome tool results end with a " +
		AbsorbPromptMarker + " instruction. When you see one, your IMMEDIATE next action must be calling " +
		toolName + "({ ref, summary }) — distill that tool result's essentials into summary: outcome, key values, exact paths:lines, error text verbatim, decisions. The original output is then removed from context; your " +
		toolName + " summary becomes the only durable record of it, so distill carefully. Never call another tool or answer the user before absorbing a marked result. Do not re-run the original tool afterwards — work from your summary. " +
		toolName + " calls are ordinary context: the regular compression system may fold them later like any other message."
}

func isAcpOrConfiguredTool(toolName string, cfg AbsorbConfig) bool {
	if toolName == "" {
		return false
	}
	if toolName == cfg.ToolName {
		return true
	}
	if _, ok := acpToolNames[toolName]; ok {
		return true
	}
	_, ok := blockOpToolNames[toolName]
	return ok
}

// IsAbsorbCandidate mirrors isAbsorbCandidate.
func IsAbsorbCandidate(message CoreMessage, config Config, latest *LatestProtected, protectedCallIDs, failedCompressCallIDs map[string]struct{}) bool {
	if message.ContentType != ContentTypeToolResult || message.ToolCallID == nil || *message.ToolCallID == "" {
		return false
	}
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	if IsStoredPlaceholderText(text) {
		return false
	}
	cfg := ResolveAbsorbConfig(config)
	toolName := ""
	if message.ToolName != nil {
		toolName = *message.ToolName
	}
	if isAcpOrConfiguredTool(toolName, cfg) {
		return false
	}
	calls := protectedCallIDs
	if calls == nil {
		calls = map[string]struct{}{}
	}
	if isMessageProtectedWithPairing(message, config, calls, failedCompressCallIDs) {
		return false
	}
	if latest != nil && IsMessageLatestProtected(message, *latest) {
		return false
	}
	for _, pattern := range cfg.ExcludeTools {
		if toolName != "" && matchToolPattern(toolName, pattern) {
			return false
		}
	}
	if cfg.MediaOnly != nil && *cfg.MediaOnly && !HasMediaPayload(message) {
		return false
	}
	return true
}

// HideAbsorbedMessages mirrors hideAbsorbedMessages.
func HideAbsorbedMessages(messages []CoreMessage, state *CompressionState) []CoreMessage {
	if len(state.Absorbed) == 0 {
		return messages
	}
	hidden := make(map[string]struct{})
	for _, record := range state.Absorbed {
		if record.CallMessageID != "" {
			hidden[record.CallMessageID] = struct{}{}
		}
		if record.ResultMessageID != "" {
			hidden[record.ResultMessageID] = struct{}{}
		}
	}
	out := make([]CoreMessage, 0, len(messages))
	for _, message := range messages {
		if _, isHidden := hidden[message.ID]; isHidden {
			continue
		}
		out = append(out, message)
	}
	return out
}

// AppendAbsorbPromptsResult mirrors AppendAbsorbPromptsResult.
type AppendAbsorbPromptsResult struct {
	Messages      []CoreMessage
	PromptedCount int
}

// AppendAbsorbPrompts mirrors appendAbsorbPrompts.
func AppendAbsorbPrompts(messages []CoreMessage, state *CompressionState, config Config, tokenCount int, countTokens TokenCountFn) AppendAbsorbPromptsResult {
	cfg := ResolveAbsorbConfig(config)
	if !cfg.Enabled {
		return AppendAbsorbPromptsResult{Messages: messages}
	}
	limit := config.ModelContextLimit
	if cfg.ContextThresholdPct > 0 && limit > 0 && float64(tokenCount) < cfg.ContextThresholdPct*float64(limit) {
		return AppendAbsorbPromptsResult{Messages: messages}
	}
	absorbedIDs := make(map[string]struct{})
	for _, record := range state.Absorbed {
		if record.ResultMessageID != "" {
			absorbedIDs[record.ResultMessageID] = struct{}{}
		}
	}
	latest := CollectLatestProtected(messages, config)
	protectedCallIDs := collectProtectedToolCallIDs(messages, config)
	failedCompressCallIDs := collectFailedCompressCallIDs(messages, config)
	promptedCount := 0
	out := make([]CoreMessage, len(messages))
	for i, message := range messages {
		out[i] = message
		if !IsAbsorbCandidate(message, config, &latest, protectedCallIDs, failedCompressCallIDs) {
			continue
		}
		if _, already := absorbedIDs[message.ID]; already {
			continue
		}
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		if strings.Contains(text, AbsorbPromptMarker) {
			continue
		}
		tokens := countTokens(text)
		mediaExempt := cfg.MediaOnly != nil && *cfg.MediaOnly && HasMediaPayload(message)
		if !mediaExempt && tokens < cfg.MinToolTokens {
			continue
		}
		ref, ok := RefForRaw(state.MessageRefs, message.ID)
		if !ok || ref == BlockedRef {
			continue
		}
		promptedCount++
		copied := message
		copied.Text = stringPtr(text + "\n\n" + BuildAbsorbPrompt(ref, tokens, cfg.ToolName))
		out[i] = copied
	}
	return AppendAbsorbPromptsResult{Messages: out, PromptedCount: promptedCount}
}
