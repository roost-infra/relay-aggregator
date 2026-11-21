package acp

import (
	"encoding/json"
	"regexp"
	"strings"
)

// This file ports the subset of kernel/src/protected.ts that CCR needs:
// tool-pattern matching, the compress-call recognizers, and the protection
// predicates used by storeLargeResults. The remaining protection surface
// (media payload classification, latest-protected collection, recent-zone
// helpers) belongs to unported modules and is out of this slice.
//
// ACP tool-name sets are the two that ccr.ts imports from compress-tools.ts.

var acpToolNames = map[string]struct{}{
	"compress":       {},
	"decompress":     {},
	"search_context": {},
	"acp_status":     {},
	"acp_cache":      {},
}

var blockOpToolNames = map[string]struct{}{
	"acp_retire":  {},
	"acp_restore": {},
	"acp_rewrite": {},
}

var alwaysProtectedTools = []string{"compress", "acp_rule"}

var failedCompressResultPrefixes = []string{
	"[Compression FAILED",
	"[Compression refused",
	"[Compression no-op",
}

func isCompressToolName(toolName string, config Config) bool {
	if toolName == "" {
		return false
	}
	return toolName == "compress" || (config.IsCompressTool != nil && config.IsCompressTool(toolName))
}

func isFailedCompressResult(message CoreMessage, config Config) bool {
	toolName := ""
	if message.ToolName != nil {
		toolName = *message.ToolName
	}
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	if message.ContentType != ContentTypeToolResult || !isCompressToolName(toolName, config) {
		return false
	}
	for _, prefix := range failedCompressResultPrefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

// collectFailedCompressCallIDs mirrors collectFailedCompressCallIds().
func collectFailedCompressCallIDs(messages []CoreMessage, config Config) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, message := range messages {
		if isFailedCompressResult(message, config) && truthyStringPtr(message.ToolCallID) {
			ids[*message.ToolCallID] = struct{}{}
		}
	}
	return ids
}

// matchToolPattern mirrors matchToolPattern(): exact name or trailing-`*`
// prefix glob, case-insensitive on both sides.
func matchToolPattern(toolName, pattern string) bool {
	name := strings.ToLower(toolName)
	pat := strings.ToLower(pattern)
	if strings.HasSuffix(pat, "*") {
		return strings.HasPrefix(name, pat[:len(pat)-1])
	}
	return name == pat
}

// SKILL_MD_ANCHOR_RE is the protected.ts regex over raw JSON text (escaped
// backslash pair, a single backslash, or a slash before SKILL.md).
var skillMDAnchorPattern = regexp.MustCompile(`(?i)([A-Za-z0-9][A-Za-z0-9._-]*)(?:\\\\|\\|/)SKILL\.md`)

var validSkillNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func isValidSkillName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	return validSkillNamePattern.MatchString(name)
}

func skillNameFromCallText(text *string) *string {
	if text == nil || *text == "" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(*text), &parsed); err != nil {
		return nil
	}
	record, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"skill", "name", "command"} {
		value, ok := record[key].(string)
		if ok && isValidSkillName(value) {
			return stringPtr(value)
		}
	}
	return nil
}

// toolPathOf mirrors toolPathOf(): skill loads project to skill/<name>, every
// other exchange is the bare tool name.
func toolPathOf(message CoreMessage) string {
	toolName := ""
	if message.ToolName != nil {
		toolName = *message.ToolName
	}
	if toolName == "" || message.ContentType != ContentTypeToolCall {
		return toolName
	}
	if strings.ToLower(toolName) == "skill" {
		if name := skillNameFromCallText(message.Text); name != nil {
			return "skill/" + *name
		}
	}
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	if match := skillMDAnchorPattern.FindStringSubmatch(text); match != nil && isValidSkillName(match[1]) {
		return "skill/" + match[1]
	}
	return toolName
}

// matchToolPath mirrors matchToolPath(): per-segment matching, a single-segment
// pattern matching the first segment (node and descendants), and `x/*`
// equivalent to `x`.
func matchToolPath(path, pattern string) bool {
	patSegs := strings.Split(strings.ToLower(pattern), "/")
	patFirst := ""
	if len(patSegs) > 0 {
		patFirst = patSegs[0]
	}
	pathFirst := strings.Split(strings.ToLower(path), "/")[0]
	if len(patSegs) == 1 {
		return matchToolPattern(pathFirst, patFirst)
	}
	pathSegs := strings.Split(strings.ToLower(path), "/")
	if len(patSegs) == 2 && patSegs[1] == "*" {
		return matchToolPattern(pathFirst, patFirst)
	}
	if len(patSegs) != len(pathSegs) {
		return false
	}
	for index, segment := range patSegs {
		if !matchToolPattern(pathSegs[index], segment) {
			return false
		}
	}
	return true
}

func matchToolMessagePattern(message CoreMessage, pattern string) bool {
	toolName := ""
	if message.ToolName != nil {
		toolName = *message.ToolName
	}
	if toolName == "" {
		return false
	}
	return matchToolPath(toolPathOf(message), pattern) || matchToolPattern(toolName, pattern)
}

func virtualToolPathOf(message CoreMessage, config Config) *string {
	if message.ContentType == ContentTypeToolCall || message.ContentType == ContentTypeToolResult {
		return nil
	}
	if config.MessagePathOf == nil {
		return nil
	}
	return config.MessagePathOf(message)
}

// isMessageProtected mirrors isMessageProtected() for the protection sources
// that can affect a CCR-stored result. The media-payload checks live in
// protected.ts but are applied by other pipeline stages, not this one.
func isMessageProtected(message CoreMessage, config Config, failedToolCallIDs map[string]struct{}) bool {
	if config.IsMessageProtected != nil && config.IsMessageProtected(message) {
		return true
	}
	if isFailedCompressResult(message, config) {
		return false
	}
	if message.ToolCallID != nil && failedToolCallIDs != nil {
		if _, failed := failedToolCallIDs[*message.ToolCallID]; failed {
			return false
		}
	}
	toolName := ""
	if message.ToolName != nil {
		toolName = *message.ToolName
	}
	if (message.ContentType != ContentTypeToolCall && message.ContentType != ContentTypeToolResult) || toolName == "" {
		if virtualPath := virtualToolPathOf(message, config); virtualPath != nil && *virtualPath != "" {
			for _, pattern := range config.ProtectedTools {
				if matchToolPath(*virtualPath, pattern) {
					return true
				}
			}
		}
		return false
	}
	for _, protected := range alwaysProtectedTools {
		if toolName == protected {
			return true
		}
	}
	for _, pattern := range config.ProtectedTools {
		if matchToolMessagePattern(message, pattern) {
			return true
		}
	}
	if config.IsToolProtected != nil && config.IsToolProtected(toolName, message.Text) {
		return true
	}
	return false
}

// isMessageProtectedWithPairing mirrors isMessageProtectedWithPairing().
func isMessageProtectedWithPairing(message CoreMessage, config Config, protectedCallIDs, failedToolCallIDs map[string]struct{}) bool {
	if isMessageProtected(message, config, failedToolCallIDs) {
		return true
	}
	if message.ContentType == ContentTypeToolResult && truthyStringPtr(message.ToolCallID) &&
		!isFailedCompressResult(message, config) {
		if _, protected := protectedCallIDs[*message.ToolCallID]; protected {
			return true
		}
	}
	return false
}

// collectProtectedToolCallIDs mirrors collectProtectedToolCallIds().
func collectProtectedToolCallIDs(messages []CoreMessage, config Config) map[string]struct{} {
	ids := make(map[string]struct{})
	failed := collectFailedCompressCallIDs(messages, config)
	for _, message := range messages {
		if message.ContentType == ContentTypeToolCall && truthyStringPtr(message.ToolCallID) &&
			isMessageProtected(message, config, failed) {
			ids[*message.ToolCallID] = struct{}{}
		}
	}
	return ids
}

func truthyStringPtr(value *string) bool {
	return value != nil && *value != ""
}

// --- recent-zone / latest / media helpers (recommend + compress parity) ----

// CompressExchangeKeepRecent mirrors COMPRESS_EXCHANGE_KEEP_RECENT.
const CompressExchangeKeepRecent = 3

// NeverPreserveRecentTools mirrors NEVER_PRESERVE_RECENT_TOOLS.
var NeverPreserveRecentTools = []string{"decompress", "search_context", "read", "bash"}

// IsNeverPreserveRecent mirrors isNeverPreserveRecent. patterns is a pointer so
// nil (upstream undefined) selects NeverPreserveRecentTools while an explicit
// empty slice replaces it verbatim; preservePatterns is subtracted from the
// effective list.
func IsNeverPreserveRecent(message CoreMessage, patterns *[]string, preservePatterns []string) bool {
	if message.ContentType != ContentTypeToolCall && message.ContentType != ContentTypeToolResult {
		return false
	}
	if message.ToolName == nil || *message.ToolName == "" {
		return false
	}
	base := NeverPreserveRecentTools
	if patterns != nil {
		base = *patterns
	}
	list := base
	if len(preservePatterns) > 0 {
		filtered := make([]string, 0, len(base))
		for _, tool := range base {
			preserved := false
			for _, pattern := range preservePatterns {
				if matchToolPattern(tool, pattern) {
					preserved = true
					break
				}
			}
			if !preserved {
				filtered = append(filtered, tool)
			}
		}
		list = filtered
	}
	for _, pattern := range list {
		if matchToolPattern(*message.ToolName, pattern) {
			return true
		}
	}
	return false
}

// CollectAgedCompressCallIDs mirrors collectAgedCompressCallIds: every compress
// exchange except the newest keepRecent ones.
func CollectAgedCompressCallIDs(messages []CoreMessage, config Config, keepRecent int) map[string]struct{} {
	recent := make([]string, 0)
	limit := keepRecent
	if limit < 0 {
		limit = 0
	}
	for _, message := range messages {
		if message.ContentType != ContentTypeToolCall || message.ToolCallID == nil ||
			*message.ToolCallID == "" || !isCompressToolName(*message.ToolName, config) {
			continue
		}
		callID := *message.ToolCallID
		at := -1
		for i, existing := range recent {
			if existing == callID {
				at = i
				break
			}
		}
		if at >= 0 {
			recent = append(recent[:at], recent[at+1:]...)
		}
		recent = append(recent, callID)
		if len(recent) > limit {
			recent = recent[1:]
		}
	}
	keep := make(map[string]struct{}, len(recent))
	for _, id := range recent {
		keep[id] = struct{}{}
	}
	aged := make(map[string]struct{})
	for _, message := range messages {
		if message.ContentType != ContentTypeToolCall || message.ToolCallID == nil || *message.ToolCallID == "" {
			continue
		}
		if message.ToolName == nil || !isCompressToolName(*message.ToolName, config) {
			continue
		}
		if _, ok := keep[*message.ToolCallID]; !ok {
			aged[*message.ToolCallID] = struct{}{}
		}
	}
	return aged
}

// LatestProtected mirrors the LatestProtected interface: latest calls with a
// toolCallId live in CallIDs (pairing covers the result half); latest calls
// without one live in MsgIDs.
type LatestProtected struct {
	CallIDs map[string]struct{}
	MsgIDs  map[string]struct{}
}

// CollectLatestProtected mirrors collectLatestProtected.
func CollectLatestProtected(messages []CoreMessage, config Config) LatestProtected {
	result := LatestProtected{
		CallIDs: make(map[string]struct{}),
		MsgIDs:  make(map[string]struct{}),
	}
	patterns := config.ProtectedLatestTools
	if len(patterns) == 0 {
		return result
	}
	addLast := func(last *CoreMessage) {
		if last == nil {
			return
		}
		if last.ToolCallID != nil && *last.ToolCallID != "" {
			result.CallIDs[*last.ToolCallID] = struct{}{}
		} else {
			result.MsgIDs[last.ID] = struct{}{}
		}
	}
	for _, pattern := range patterns {
		if strings.Contains(pattern, "/") {
			// Per-path latest, in first-insertion order of the paths.
			paths := make([]string, 0)
			lastByPath := make(map[string]*CoreMessage)
			for i := range messages {
				message := &messages[i]
				if message.ContentType == ContentTypeToolCall && message.ToolName != nil {
					if !matchToolMessagePattern(*message, pattern) {
						continue
					}
					path := toolPathOf(*message)
					if _, exists := lastByPath[path]; !exists {
						paths = append(paths, path)
					}
					lastByPath[path] = message
					continue
				}
				if virtual := virtualToolPathOf(*message, config); virtual != nil && matchToolPath(*virtual, pattern) {
					if _, exists := lastByPath[*virtual]; !exists {
						paths = append(paths, *virtual)
					}
					lastByPath[*virtual] = message
				}
			}
			for _, path := range paths {
				addLast(lastByPath[path])
			}
			continue
		}
		var last *CoreMessage
		for i := range messages {
			message := &messages[i]
			if message.ContentType == ContentTypeToolCall && message.ToolName != nil {
				if matchToolMessagePattern(*message, pattern) {
					last = message
				}
				continue
			}
			if virtual := virtualToolPathOf(*message, config); virtual != nil && matchToolPath(*virtual, pattern) {
				last = message
			}
		}
		addLast(last)
	}
	return result
}

// IsMessageLatestProtected mirrors isMessageLatestProtected.
func IsMessageLatestProtected(message CoreMessage, latest LatestProtected) bool {
	if _, ok := latest.MsgIDs[message.ID]; ok {
		return true
	}
	if (message.ContentType == ContentTypeToolCall || message.ContentType == ContentTypeToolResult) &&
		message.ToolCallID != nil && *message.ToolCallID != "" {
		if _, ok := latest.CallIDs[*message.ToolCallID]; ok {
			return true
		}
	}
	return false
}

// LastUserAnchor mirrors lastUserAnchor (#5109): the newest human user request,
// skipping summary carriers, covered ids and host-declared injection carriers.
func LastUserAnchor(messages []CoreMessage, covered map[string]struct{}, config Config) *CoreMessage {
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		if message.Role != RoleUser {
			continue
		}
		if message.Text != nil && strings.HasPrefix(*message.Text, SummaryHeader) {
			continue
		}
		if _, ok := covered[message.ID]; ok {
			continue
		}
		if virtualToolPathOf(message, config) != nil {
			continue
		}
		return &messages[i]
	}
	return nil
}

// HasMediaPayload mirrors hasMediaPayload: true when bytes live outside
// msg.text.
func HasMediaPayload(message CoreMessage) bool {
	if message.ImageBase64 != nil && *message.ImageBase64 != "" {
		return true
	}
	if message.RawOpenAIContent != nil {
		return true
	}
	if len(message.RawOpenAIContentPart) > 0 {
		return true
	}
	ab := asObj(message.RawAnthropicBlock)
	if isObjWith(ab, "type", "image") {
		return true
	}
	if isObjWith(ab, "type", "tool_result") {
		if content, ok := ab["content"].([]any); ok {
			for _, p := range content {
				if !isObjWith(p, "type", "text") {
					return true
				}
			}
		}
	}
	if ab != nil {
		abType, ok := ab["type"].(string)
		if ok && abType != "image" && abType != "tool_result" && abType != "redacted_thinking" {
			return true
		}
	}
	item := asObj(message.RawResponsesItem)
	if isObjWith(item, "type", "input_image") {
		return true
	}
	if item != nil {
		if content, ok := item["content"].([]any); ok {
			for _, p := range content {
				if isObjWith(p, "type", "input_image") {
					return true
				}
			}
		}
	}
	return false
}

// HasUnrecoverableMediaPayload mirrors hasUnrecoverableMediaPayload: state that
// cannot survive folding (control-plane structured system messages, media with
// no extractable re-access handle).
func HasUnrecoverableMediaPayload(message CoreMessage) bool {
	if message.RawAnthropicMessage != nil {
		return !IsPlainTextSystemMessage(message.RawAnthropicMessage)
	}
	if message.RawOpenAIMessage != nil {
		return !IsPlainTextSystemMessage(message.RawOpenAIMessage)
	}
	if message.Role == RoleSystem && message.RawResponsesItem != nil {
		return !isPlainTextResponsesSystemItem(message.RawResponsesItem)
	}

	if roc := asObj(message.RawOpenAIContent); roc != nil {
		url := any(nil)
		if roc["type"] == "image_url" {
			url = asObj(roc["image_url"])["url"]
		}
		if !isInlineDataURL(url) {
			return !HasRefRecoverableMediaPayload(message)
		}
	}

	for _, p := range message.RawOpenAIContentPart {
		part := asObj(p)
		url := any(nil)
		if part != nil && part["type"] == "image_url" {
			url = asObj(part["image_url"])["url"]
		}
		if !isInlineDataURL(url) {
			return !HasRefRecoverableMediaPayload(message)
		}
	}

	if ab := asObj(message.RawAnthropicBlock); ab != nil {
		if ab["type"] == "image" && !anthropicSourceArchivable(asObj(ab["source"])) {
			return !HasRefRecoverableMediaPayload(message)
		}
		if ab["type"] == "tool_result" {
			if content, ok := ab["content"].([]any); ok {
				for _, b := range content {
					blk := asObj(b)
					if blk == nil || blk["type"] == "text" {
						continue
					}
					if blk["type"] == "image" {
						if !anthropicSourceArchivable(asObj(blk["source"])) {
							return !HasRefRecoverableMediaPayload(message)
						}
						continue
					}
					return true
				}
			}
		}
		if abType, ok := ab["type"].(string); ok &&
			abType != "image" && abType != "tool_result" && abType != "redacted_thinking" {
			return true
		}
	}

	if item := asObj(message.RawResponsesItem); item != nil {
		parts := make([]map[string]any, 0)
		if item["type"] == "input_image" {
			parts = append(parts, item)
		}
		for _, key := range []string{"content", "output"} {
			if arr, ok := item[key].([]any); ok {
				for _, p := range arr {
					if record := asObj(p); record != nil && record["type"] == "input_image" {
						parts = append(parts, record)
					}
				}
			}
		}
		for _, p := range parts {
			if !isInlineDataURL(p["image_url"]) {
				return !HasRefRecoverableMediaPayload(message)
			}
		}
	}

	for _, p := range message.RawGoogleParts {
		part := asObj(p)
		if part == nil {
			continue
		}
		if part["fileData"] != nil || part["videoMetadata"] != nil {
			return !HasRefRecoverableMediaPayload(message)
		}
		if fr := asObj(part["functionResponse"]); fr != nil {
			if nested, ok := fr["parts"].([]any); ok {
				for _, np := range nested {
					sub := asObj(np)
					if sub != nil && (sub["fileData"] != nil || sub["videoMetadata"] != nil) {
						return !HasRefRecoverableMediaPayload(message)
					}
				}
			}
		}
	}

	return false
}

func anthropicSourceArchivable(source map[string]any) bool {
	if source == nil {
		return false
	}
	switch source["type"] {
	case "base64":
		_, ok := source["data"].(string)
		return ok
	case "url":
		return isInlineDataURL(source["url"])
	}
	return false
}

// IsPlainTextSystemMessage mirrors isPlainTextSystemMessage: a mid-conversation
// anthropic role:"system" message whose whole payload is text.
func IsPlainTextSystemMessage(raw any) bool {
	message := asObj(raw)
	if message == nil {
		return false
	}
	for key := range message {
		if key != "role" && key != "content" {
			return false
		}
	}
	if _, ok := message["content"].(string); ok {
		return true
	}
	content, ok := message["content"].([]any)
	if !ok || len(content) == 0 {
		return false
	}
	for _, b := range content {
		block := asObj(b)
		if block == nil || block["type"] != "text" {
			return false
		}
		for key := range block {
			if key != "type" && key != "text" && key != "cache_control" {
				return false
			}
		}
	}
	return true
}

func isPlainTextResponsesSystemItem(raw any) bool {
	message := asObj(raw)
	if message == nil {
		return false
	}
	for key := range message {
		if key != "type" && key != "role" && key != "content" {
			return false
		}
	}
	if _, ok := message["content"].(string); ok {
		return true
	}
	content, ok := message["content"].([]any)
	if !ok || len(content) == 0 {
		return false
	}
	for _, b := range content {
		block := asObj(b)
		if block == nil {
			return false
		}
		if block["type"] != "input_text" && block["type"] != "output_text" {
			return false
		}
		if _, ok := block["text"].(string); !ok {
			return false
		}
		for key := range block {
			if key != "type" && key != "text" {
				return false
			}
		}
	}
	return true
}
