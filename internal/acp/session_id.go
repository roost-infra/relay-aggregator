package acp

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// This file ports src/session-id.ts — the identity signal layer the proxy uses
// to bind a request to one compression session, plus the small dependencies the
// session-id module owns inline:
//
//	src/claude-lane-token.ts  isClaudeLaneToken / claudeLaneTokenIn
//	src/pck-probe.ts          pckKeyAbated (the ablation REGISTRY; the A/B
//	                          probe itself is host code)
//	src/server/lane-decisions.ts  the two-entry wire-client registry that
//	                          decides instructionsFingerprintKeyed /
//	                          personaOrderKeyed (detection only; every other
//	                          lane decision stays host-side)
//	kernel/src/wire/util.ts   normalizeUpstreamOrigin (URL-origin form)
//
// Header maps are map[string]string: Node lowercases inbound names, and the
// upstream code treats array-valued (repeated) headers as absent, which matches
// a single-value Go map.

// LaneTokenMarker is LANE_TOKEN_MARKER (#5095).
const LaneTokenMarker = "bili-lane-token:"

const laneTokenHexLen = 12

// IsClaudeLaneToken mirrors isClaudeLaneToken: exactly 12 lowercase hex chars.
func IsClaudeLaneToken(value any) bool {
	text, ok := value.(string)
	if !ok || len(text) != laneTokenHexLen {
		return false
	}
	for index := 0; index < len(text); index++ {
		char := text[index]
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// ClaudeLaneTokenIn mirrors claudeLaneTokenIn: the first lane token in a text
// blob, with hex-run boundary guards (RE2 has no lookbehind, so the boundary is
// checked by hand).
func ClaudeLaneTokenIn(text string) *string {
	searchFrom := 0
	for {
		index := strings.Index(text[searchFrom:], LaneTokenMarker)
		if index < 0 {
			return nil
		}
		start := searchFrom + index
		markerEnd := start + len(LaneTokenMarker)
		if markerEnd+laneTokenHexLen > len(text) {
			return nil
		}
		candidate := text[markerEnd : markerEnd+laneTokenHexLen]
		beforeOK := start == 0 || !isLowerHex(text[start-1])
		afterIndex := markerEnd + laneTokenHexLen
		afterOK := afterIndex >= len(text) || !isLowerHex(text[afterIndex])
		if beforeOK && afterOK && isLowerHexRun(candidate) {
			value := candidate
			return &value
		}
		searchFrom = start + 1
	}
}

func isLowerHex(char byte) bool {
	return (char >= '0' && char <= '9') || (char >= 'a' && char <= 'f')
}

func isLowerHexRun(text string) bool {
	if len(text) != laneTokenHexLen {
		return false
	}
	for index := 0; index < len(text); index++ {
		if !isLowerHex(text[index]) {
			return false
		}
	}
	return true
}

// --- prompt_cache_key ablation registry -----------------------------------

var pckAblationMu sync.Mutex
var pckAblations = map[string]struct{}{}

func pckKeyOf(origin string, model *string) string {
	if model != nil {
		return origin + "\x00" + *model
	}
	return origin + "\x00"
}

// NormalizeUpstreamOriginURL mirrors util.ts normalizeUpstreamOrigin: the URL
// origin (scheme://host[:port]) with the mitm:// scheme mapped to https, and a
// trimmed-string fallback for unparseable values.
func NormalizeUpstreamOriginURL(raw *string) *string {
	if raw == nil || *raw == "" {
		return nil
	}
	candidate := *raw
	if strings.HasPrefix(candidate, "mitm://") {
		candidate = "https://" + candidate[len("mitm://"):]
	}
	parsed, err := url.Parse(candidate)
	if err == nil && parsed.Scheme != "" && parsed.Host != "" {
		origin := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
		return &origin
	}
	trimmed := trimJSSpace(*raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// PckKeyAbated mirrors pckKeyAbated: true when this exact origin+model pair has
// been A/B-confirmed hostile to prompt_cache_key for this process's lifetime.
func PckKeyAbated(egressURL *string, fallbackOrigin *string, modelID *string) bool {
	origin := NormalizeUpstreamOriginURL(egressURL)
	if origin == nil {
		origin = NormalizeUpstreamOriginURL(fallbackOrigin)
	}
	if origin == nil {
		return false
	}
	model := modelID
	if model != nil && *model == "" {
		model = nil
	}
	pckAblationMu.Lock()
	defer pckAblationMu.Unlock()
	_, abated := pckAblations[pckKeyOf(*origin, model)]
	return abated
}

// RecordPckAblation records a confirmed prompt_cache_key-hostile origin+model
// pair (the host's A/B seam calls this once the retry-without-key is accepted).
func RecordPckAblation(origin string, model *string) {
	normalized := NormalizeUpstreamOriginURL(&origin)
	if normalized == nil {
		return
	}
	if model != nil && *model == "" {
		model = nil
	}
	pckAblationMu.Lock()
	pckAblations[pckKeyOf(*normalized, model)] = struct{}{}
	pckAblationMu.Unlock()
}

// ResetPckProbeForTest mirrors _resetPckProbeForTest.
func ResetPckProbeForTest() {
	pckAblationMu.Lock()
	pckAblations = map[string]struct{}{}
	pckAblationMu.Unlock()
}

// --- conversation headers -------------------------------------------------

// HeaderSource is one resolved conversation header.
type HeaderSource struct {
	Name  string
	Value string
}

// ClientConversationHeader mirrors clientConversationHeader.
func ClientConversationHeader(headers map[string]string) *string {
	source := ConversationHeaderSource(headers)
	if source == nil {
		return nil
	}
	return &source.Value
}

var conversationHeaderNames = []string{
	"x-bili-plugin-conversation",
	"x-claude-code-session-id",
	"x-grok-session-id",
	"x-grok-conv-id",
	"x-mavis-session-id",
	"agent-session-id",
	"x-opencode-session-id",
	"x-session-affinity",
	"x-acp-session",
	"x-conversation-id",
	"x-session-id",
	"x-opencode-session",
	"session-id",
	"session_id",
}

// ConversationHeaderSource mirrors conversationHeaderSource: the same header
// walk as clientConversationHeader, also reporting WHICH header won.
func ConversationHeaderSource(headers map[string]string) *HeaderSource {
	_, pluginMarker := headers["x-bili-plugin"]
	for _, name := range conversationHeaderNames {
		if name == "x-bili-plugin-conversation" && !pluginMarker {
			continue
		}
		value := trimJSSpace(headers[name])
		if value != "" {
			return &HeaderSource{Name: name, Value: value}
		}
	}
	return nil
}

var zcodeQueryPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ZcodeMemoryConversation mirrors zcodeMemoryConversation: memory workers
// replay the parent history but keep their tool tail private.
func ZcodeMemoryConversation(parent string, headers map[string]string) *string {
	if headers["x-zcode-query-source"] != "project_memory_extract" ||
		headers["x-zcode-session-type"] != "other" ||
		headers["x-session-id"] != parent {
		return nil
	}
	query := headers["x-query-id"]
	if query == "" || !zcodeQueryPattern.MatchString(query) {
		return nil
	}
	value := parent + "|aux:zcode-memory:" + query
	return &value
}

// --- wire-client profile registry (#3482 site 4) ------------------------

// WireClientSignals mirrors WireClientSignals.
type WireClientSignals struct {
	HeaderNames            map[string]struct{}
	ConversationSourceName *string
	CodexUserAgent         bool
	PersonaSplitOff        bool
}

// WireClientProfile is the two-field slice of HostProfile this module decides.
type WireClientProfile struct {
	InstructionsFingerprintKeyed bool
	PersonaOrderKeyed            bool
}

func wireClientSignalsOf(headers map[string]string, personaSplitOff bool) WireClientSignals {
	names := map[string]struct{}{}
	for name, value := range headers {
		if trimJSSpace(value) != "" {
			names[name] = struct{}{}
		}
	}
	signals := WireClientSignals{
		HeaderNames:     names,
		CodexUserAgent:  IsCodexClient(headers),
		PersonaSplitOff: personaSplitOff,
	}
	if source := ConversationHeaderSource(headers); source != nil {
		signals.ConversationSourceName = &source.Name
	}
	return signals
}

// ResolveWireClientProfile mirrors resolveWireClientProfile: first match wins,
// unknown clients resolve ANONYMOUS (key verbatim).
func ResolveWireClientProfile(signals WireClientSignals) WireClientProfile {
	_, hasPluginMarker := signals.HeaderNames["x-bili-plugin"]
	_, hasTurnMetadata := signals.HeaderNames["x-codex-turn-metadata"]
	if !hasPluginMarker && (hasTurnMetadata || signals.CodexUserAgent) {
		profile := WireClientProfile{InstructionsFingerprintKeyed: true}
		if signals.PersonaSplitOff {
			profile.InstructionsFingerprintKeyed = false
		}
		return profile
	}
	if signals.ConversationSourceName != nil && *signals.ConversationSourceName == "x-claude-code-session-id" {
		profile := WireClientProfile{InstructionsFingerprintKeyed: true, PersonaOrderKeyed: true}
		if signals.PersonaSplitOff {
			profile.InstructionsFingerprintKeyed = false
		}
		return profile
	}
	return WireClientProfile{}
}

// InstructionsFingerprintApplies mirrors instructionsFingerprintApplies: is the
// Responses-wire instructions fingerprint part of the compression-session key?
func InstructionsFingerprintApplies(headers map[string]string, personaSplitOff bool) bool {
	return ResolveWireClientProfile(wireClientSignalsOf(headers, personaSplitOff)).InstructionsFingerprintKeyed
}

// ClaudeAnthropicPersonaOrderApplies mirrors
// claudeAnthropicPersonaOrderApplies (#4352): should this request ride the
// continuity-aware order resolver?
func ClaudeAnthropicPersonaOrderApplies(headers map[string]string) bool {
	return ResolveWireClientProfile(wireClientSignalsOf(headers, false)).PersonaOrderKeyed
}

// ClaudeSubagentLaneTokenOf mirrors claudeSubagentLaneTokenOf (#5095 D1-C):
// extract the bili SubagentStart lane token from the dispatch's FIRST user
// message.
func ClaudeSubagentLaneTokenOf(messages any) *string {
	list, ok := messages.([]any)
	if !ok {
		return nil
	}
	for _, raw := range list {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := message["role"].(string); role != "user" {
			continue
		}
		content := message["content"]
		if text, ok := content.(string); ok {
			return ClaudeLaneTokenIn(text)
		}
		if blocks, ok := content.([]any); ok {
			for _, rawBlock := range blocks {
				block, ok := rawBlock.(map[string]any)
				if !ok {
					continue
				}
				if blockType, _ := block["type"].(string); blockType != "text" {
					continue
				}
				if text, ok := block["text"].(string); ok {
					if token := ClaudeLaneTokenIn(text); token != nil {
						return token
					}
				}
			}
		}
		return nil
	}
	return nil
}

// DshPersonaFingerprintApplies mirrors dshPersonaFingerprintApplies
// (#1916/#1307/#1314): the evidence-per-client allowlist.
func DshPersonaFingerprintApplies(headers map[string]string) bool {
	agent := headers["x-bili-plugin"]
	return trimJSSpace(agent) == "dsh"
}

// OpenAISystemTextForPersona mirrors openaiSystemTextForPersona: every
// system-role message's text joined with a blank line.
func OpenAISystemTextForPersona(body map[string]any) string {
	messages, _ := body["messages"].([]any)
	texts := []string{}
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := message["role"].(string); role != "system" {
			continue
		}
		switch content := message["content"].(type) {
		case string:
			if content != "" {
				texts = append(texts, content)
			}
		case []any:
			for _, rawPart := range content {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := part["text"].(string); ok && text != "" {
					texts = append(texts, text)
				}
			}
		}
	}
	return strings.Join(texts, "\n\n")
}

// utf16SliceEnd slices a string at a UTF-16 code-unit index (JS slice).
func utf16SliceEnd(text string, end int) string {
	if end <= 0 {
		return ""
	}
	units := 0
	for byteIndex, runeValue := range text {
		runeUnits := 1
		if runeValue > 0xFFFF {
			runeUnits = 2
		}
		if units+runeUnits > end {
			return text[:byteIndex]
		}
		units += runeUnits
		if units == end {
			return text[:byteIndex+len(string(runeValue))]
		}
	}
	return text
}

// AnthropicFirstUserFrag mirrors anthropicFirstUserFrag (#5095 D1-B): the first
// extractable top-level text of the dispatch's first user message, capped at
// 1024 UTF-16 units. "" when nothing usable.
func AnthropicFirstUserFrag(messages any) string {
	list, ok := messages.([]any)
	if !ok {
		return ""
	}
	const capUnits = 1024
	for _, raw := range list {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := message["role"].(string); role != "user" {
			continue
		}
		switch content := message["content"].(type) {
		case string:
			if content != "" {
				return utf16SliceEnd(content, capUnits)
			}
		case []any:
			parts := []string{}
			for _, rawPart := range content {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				if partType, _ := part["type"].(string); partType != "text" {
					continue
				}
				if text, ok := part["text"].(string); ok {
					parts = append(parts, text)
				}
			}
			joined := strings.Join(parts, "\n\n")
			if joined != "" {
				return utf16SliceEnd(joined, capUnits)
			}
		}
	}
	return ""
}

// AffinityToken mirrors affinityToken: only a client-supplied identity may be
// sent upstream as the affinity token.
func AffinityToken(identity *ConversationIdentity) *string {
	if identity == nil || !identity.ClientProvided {
		return nil
	}
	value := identity.Value
	return &value
}

// PromptCacheRouting mirrors PromptCacheRouting (#5079).
type PromptCacheRouting string

const (
	PromptCacheRoutingAuto     PromptCacheRouting = "auto"
	PromptCacheRoutingEnabled  PromptCacheRouting = "enabled"
	PromptCacheRoutingDisabled PromptCacheRouting = "disabled"
)

// RelayAffinityPckDecision is the outbound prompt_cache_key decision.
type RelayAffinityPckDecision string

const (
	RelayAffinityPckStamp      RelayAffinityPckDecision = "stamp"
	RelayAffinityPckKeepClient RelayAffinityPckDecision = "keep-client"
	RelayAffinityPckDrop       RelayAffinityPckDecision = "drop"
)

// ResolveRelayAffinityPck mirrors resolveRelayAffinityPck (#2218/#2645/#5079):
// decide what to do with `prompt_cache_key` on an outbound OpenAI chat body.
func ResolveRelayAffinityPck(
	identityHeaderName *string,
	clientPck any,
	egressURL *string,
	upstreamOrigin string,
	routing PromptCacheRouting,
	sessionID *string,
	modelID *string,
) RelayAffinityPckDecision {
	abated := PckKeyAbated(egressURL, &upstreamOrigin, modelID)
	internalLane := identityHeaderName != nil && *identityHeaderName == "x-bili-plugin-conversation"
	raw := ""
	if text, ok := clientPck.(string); ok {
		raw = trimJSSpace(text)
	}
	biliOwned := internalLane && raw != "" && sessionID != nil && raw == *sessionID
	if clientPck != nil && !biliOwned {
		if abated {
			return RelayAffinityPckDrop
		}
		return RelayAffinityPckKeepClient
	}
	if abated || !internalLane {
		return RelayAffinityPckDrop
	}
	if routing == PromptCacheRoutingDisabled {
		return RelayAffinityPckDrop
	}
	return RelayAffinityPckStamp
}

// PreferPromptCacheKeyIdentity mirrors preferPromptCacheKeyIdentity: promote a
// Responses body's prompt_cache_key over a content-fingerprint identity.
func PreferPromptCacheKeyIdentity(identity *ConversationIdentity, body map[string]any) *ConversationIdentity {
	if identity == nil || identity.Source != IdentitySourceContentFingerprint {
		return identity
	}
	pck := ""
	if text, ok := body["prompt_cache_key"].(string); ok {
		pck = trimJSSpace(text)
	}
	if pck == "" {
		return identity
	}
	return &ConversationIdentity{
		Value:          pck,
		Source:         IdentitySourcePromptCacheKey,
		ClientProvided: true,
	}
}

// CodexTurnIdentity mirrors CodexTurnIdentity (#316/PR-A).
type CodexTurnIdentity struct {
	Value        string
	ThreadSource string
}

// CodexTurnIdentityOf mirrors codexTurnIdentity: partition codex subagent
// threads by x-codex-turn-metadata, cross-checked against the thread-id header.
func CodexTurnIdentityOf(headers map[string]string) *CodexTurnIdentity {
	raw := headers["x-codex-turn-metadata"]
	if trimJSSpace(raw) == "" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	record, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	threadSource, ok := record["thread_source"].(string)
	if !ok || trimJSSpace(threadSource) == "" {
		return nil
	}
	metaThreadID, ok := record["thread_id"].(string)
	if !ok || trimJSSpace(metaThreadID) == "" {
		return nil
	}
	threadHeader := headers["thread-id"]
	if trimJSSpace(threadHeader) == "" || trimJSSpace(threadHeader) != trimJSSpace(metaThreadID) {
		return nil
	}
	if trimJSSpace(threadSource) == "user" {
		return nil
	}
	return &CodexTurnIdentity{Value: trimJSSpace(threadHeader), ThreadSource: threadSource}
}

// MainSystemPrefixes is MAIN_SYSTEM_PREFIXES (#970).
var MainSystemPrefixes = []string{"You are Claude Code", "You are an interactive agent"}

// ClaudeSubagentAgentId mirrors claudeSubagentAgentId: two-signal
// discrimination (header present AND no main system prefix).
func ClaudeSubagentAgentID(headers map[string]string, systemBlocks []string) *string {
	agent := trimJSSpace(headers["x-claude-code-agent-id"])
	parent := trimJSSpace(headers["x-claude-code-parent-agent-id"])
	agentID := (*string)(nil)
	if agent != "" {
		agentID = &agent
	}
	parentID := (*string)(nil)
	if parent != "" {
		parentID = &parent
	}
	if agentID == nil && parentID == nil {
		return nil
	}
	for _, block := range systemBlocks {
		trimmed := jsTrimStart(block)
		for _, prefix := range MainSystemPrefixes {
			if strings.HasPrefix(trimmed, prefix) {
				return nil
			}
		}
	}
	if agentID != nil {
		return agentID
	}
	return parentID
}

// ClaudeSubagentSplit mirrors claudeSubagentSplit: `<id>|sub:<agent-id>` for a
// Claude Code subagent; unchanged otherwise.
func ClaudeSubagentSplit(id string, headers map[string]string, systemBlocks []string) string {
	agent := ClaudeSubagentAgentID(headers, systemBlocks)
	if agent == nil {
		return id
	}
	return id + "|sub:" + *agent
}
