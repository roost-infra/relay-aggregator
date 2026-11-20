package acp

import "strings"

// This file ports kernel/src/wire/anthropic.ts: Anthropic Messages request
// parsing into CoreMessage, response (wire) rebuilding, the mid-conversation
// system-position heals, and the conversation signal.

// AnthropicFlat is the result of AnthropicToCore: the core messages plus the
// client's cache-control breakpoints keyed by core message id.
type AnthropicFlat struct {
	Msgs          []CoreMessage
	CacheControls map[string]any
}

// ExtractSystem mirrors extractSystem: the top-level system prompt as text.
func ExtractSystem(system any) string {
	if !jsTruthy(system) {
		return ""
	}
	if text, ok := system.(string); ok {
		return text
	}
	blocks, ok := wireArrayItems(system)
	if !ok {
		return ""
	}
	texts := make([]string, len(blocks))
	for index, block := range blocks {
		texts[index], _ = wireGetString(block, "text")
	}
	return strings.Join(texts, "\n\n")
}

// BuildSystem mirrors buildSystem: rebuild the top-level system prompt, keeping
// the original block shape (and its cache-control mark) when it was an array.
func BuildSystem(text string, original any) any {
	if blocks, ok := wireArrayItems(original); ok && len(blocks) > 0 {
		var ccBlock any
		for _, block := range blocks {
			if cacheControl := wireGet(block, "cache_control"); jsTruthy(cacheControl) {
				ccBlock = block
				break
			}
		}
		block := wireObjectOf("type", "text", "text", text)
		if ccBlock != nil {
			block.set("cache_control", wireGet(ccBlock, "cache_control"))
		}
		return &jsArray{items: []any{block}}
	}
	return text
}

// AnthropicToCore mirrors anthropicToCore. body is a wire body produced by
// ParseWireJSON (or any JSON-shaped value); a body without a messages array
// yields an empty projection instead of throwing.
func AnthropicToCore(body any) AnthropicFlat {
	flat := AnthropicFlat{Msgs: []CoreMessage{}, CacheControls: map[string]any{}}
	clusters := NewClusterCounter()
	// Backfill toolName onto tool-results from their paired tool_use: the wire
	// format only carries the call id on results, but kernel guards are
	// name-based. Not part of the result identity seed.
	toolNames := map[string]string{}
	messages, _ := wireArrayItems(wireGet(body, "messages"))
	for wireIndex, message := range messages {
		before := len(flat.Msgs)
		role, _ := wireGetString(message, "role")
		if role == "system" {
			core := anthropicSystemMessageCore(message, clusters)
			core.WireIndex = intPtr(wireIndex)
			flat.Msgs = append(flat.Msgs, core)
			if mark := anthropicSystemMessageMark(message); jsTruthy(mark) {
				flat.CacheControls[core.ID] = mark
			}
			continue
		}
		var blocks []any
		if content, ok := wireGet(message, "content").(string); ok {
			blocks = []any{wireObjectOf("type", "text", "text", content)}
		} else if items, ok := wireArrayItems(wireGet(message, "content")); ok {
			blocks = items
		}
		for _, block := range blocks {
			blockType, _ := wireGetString(block, "type")
			switch blockType {
			case "text":
				text, _ := wireGetString(block, "text")
				id := clusters.Next(DeriveCanonicalMessageID(role, "text", text, CanonicalMessageIDOptions{}))
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:          id,
					Role:        MessageRole(role),
					ContentType: ContentTypeText,
					Text:        stringPtr(text),
				})
				if cacheControl := wireGet(block, "cache_control"); jsTruthy(cacheControl) {
					flat.CacheControls[id] = cacheControl
				}
			case "tool_use":
				callID, _ := wireGetString(block, "id")
				name, _ := wireGetString(block, "name")
				args := anthropicSafeStringify(wireGet(block, "input"))
				base := DeriveCanonicalMessageID("assistant", "tool-call", CanonicalToolArgs(args), CanonicalMessageIDOptions{
					ToolName: &name,
				})
				id := clusters.Next(base)
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:          id,
					Role:        RoleAssistant,
					ContentType: ContentTypeToolCall,
					ToolName:    stringPtr(name),
					ToolCallID:  stringPtr(callID),
					Text:        stringPtr(args),
				})
				toolNames[callID] = name
				if cacheControl := wireGet(block, "cache_control"); jsTruthy(cacheControl) {
					flat.CacheControls[id] = cacheControl
				}
			case "tool_result":
				content := wireGet(block, "content")
				hasNonText := false
				text := ""
				if direct, ok := content.(string); ok {
					text = direct
				} else if parts, ok := wireArrayItems(content); ok {
					texts := make([]string, len(parts))
					for index, part := range parts {
						partType, _ := wireGetString(part, "type")
						if partType != "text" {
							hasNonText = true
							continue
						}
						texts[index], _ = wireGetString(part, "text")
					}
					text = strings.Join(texts, "\n")
				}
				callID, _ := wireGetString(block, "tool_use_id")
				name, hasName := toolNames[callID]
				var options CanonicalMessageIDOptions
				if hasName {
					options.ToolName = &name
				}
				id := clusters.Next(DeriveCanonicalMessageID("tool", "tool-result", text, options))
				core := CoreMessage{
					ID:          id,
					Role:        RoleTool,
					ContentType: ContentTypeToolResult,
					ToolCallID:  stringPtr(callID),
					Text:        stringPtr(text),
				}
				if name != "" {
					core.ToolName = stringPtr(name)
				}
				if errorFlag, ok := wireGet(block, "is_error").(bool); ok && errorFlag {
					core.ToolIsError = boolPtr(true)
				}
				if hasNonText {
					core.RawAnthropicBlock = block
				}
				flat.Msgs = append(flat.Msgs, core)
				if cacheControl := wireGet(block, "cache_control"); jsTruthy(cacheControl) {
					flat.CacheControls[id] = cacheControl
				}
			case "thinking":
				thinking, _ := wireGetString(block, "thinking")
				id := clusters.Next(DeriveCanonicalMessageID("assistant", "reasoning", thinking, CanonicalMessageIDOptions{}))
				core := CoreMessage{
					ID:          id,
					Role:        RoleAssistant,
					ContentType: ContentTypeReasoning,
					Text:        stringPtr(thinking),
				}
				if signature, ok := wireGetString(block, "signature"); ok && signature != "" {
					core.ThinkingSignature = stringPtr(signature)
				}
				flat.Msgs = append(flat.Msgs, core)
			case "image":
				source := wireGet(block, "source")
				sourceType, _ := wireGetString(source, "type")
				sourceData, hasData := wireGetString(source, "data")
				sourceURL, hasURL := wireGetString(source, "url")
				var fingerprint *string
				switch {
				case sourceType == "base64" && hasData:
					fingerprint = stringPtr(ImageMediaFingerprint(sourceData))
				case hasURL:
					fingerprint = stringPtr(ImageMediaFingerprint(sourceURL))
				}
				id := clusters.Next(DeriveCanonicalMessageID(role, "text", CanonicalImageText, CanonicalMessageIDOptions{
					MediaFingerprint: fingerprint,
				}))
				core := CoreMessage{
					ID:                id,
					Role:              MessageRole(role),
					ContentType:       ContentTypeText,
					Text:              stringPtr(CanonicalImageText),
					ImagePart:         boolPtr(true),
					RawAnthropicBlock: block,
				}
				if sourceType == "base64" && hasData {
					if mediaType, ok := wireGetString(source, "media_type"); ok {
						core.ImageMediaType = stringPtr(mediaType)
						core.ImageBase64 = stringPtr(sourceData)
					}
				}
				flat.Msgs = append(flat.Msgs, core)
			case "redacted_thinking":
				id := clusters.Next(DeriveCanonicalMessageID(role, "text", CanonicalRedactedThinkingText, CanonicalMessageIDOptions{}))
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:                id,
					Role:              MessageRole(role),
					ContentType:       ContentTypeText,
					Text:              stringPtr(CanonicalRedactedThinkingText),
					RawAnthropicBlock: block,
				})
			default:
				// #3410: unknown top-level block types (document/PDF, ...) ride
				// the sidecar so coreToAnthropic re-emits them verbatim.
				label := "[unknown]"
				if blockType != "" {
					label = "[" + blockType + "]"
				}
				id := clusters.Next(DeriveCanonicalMessageID(role, "text", label, CanonicalMessageIDOptions{}))
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:                id,
					Role:              MessageRole(role),
					ContentType:       ContentTypeText,
					Text:              stringPtr(label),
					RawAnthropicBlock: block,
				})
			}
		}
		for index := before; index < len(flat.Msgs); index++ {
			flat.Msgs[index].WireIndex = intPtr(wireIndex)
		}
	}
	return flat
}

// anthropicSystemMessageCore keeps one core per mid-conversation system wire
// message: host control-plane state, re-emitted verbatim, never split into the
// user/assistant block stream.
func anthropicSystemMessageCore(message any, clusters *ClusterCounter) CoreMessage {
	label := anthropicSystemMessageText(message)
	id := clusters.Next(DeriveCanonicalMessageID("system", "text", label, CanonicalMessageIDOptions{}))
	return CoreMessage{
		ID:                  id,
		Role:                RoleSystem,
		ContentType:         ContentTypeText,
		Text:                stringPtr(label),
		RawAnthropicMessage: message,
	}
}

func anthropicSystemMessageText(message any) string {
	var text string
	if direct, ok := wireGet(message, "content").(string); ok {
		text = direct
	} else if blocks, ok := wireArrayItems(wireGet(message, "content")); ok {
		parts := make([]string, len(blocks))
		for index, block := range blocks {
			if !wireIsJSONObject(block) {
				// The TS branch reads b.type off a non-object block, so the
				// label is the literal "[undefined]".
				parts[index] = "[undefined]"
				continue
			}
			if blockType, _ := wireGetString(block, "type"); blockType == "text" {
				parts[index], _ = wireGetString(block, "text")
			} else {
				parts[index] = "[" + blockType + "]"
			}
		}
		text = strings.Join(parts, "\n")
	}
	if text != "" {
		return text
	}
	return "[system]"
}

func anthropicSystemMessageMark(message any) any {
	if _, ok := wireGet(message, "content").(string); ok {
		return nil
	}
	var mark any
	if blocks, ok := wireArrayItems(wireGet(message, "content")); ok {
		for _, block := range blocks {
			if cacheControl := wireGet(block, "cache_control"); jsTruthy(cacheControl) {
				mark = cacheControl
			}
		}
	}
	return mark
}

// anthropicRebuildSystemMessage: verbatim unless the kernel rewrote the text
// (e.g. emergency truncation) — re-emitting the original would undo it. A mark
// the original lacks (host-stamped, #1637) lands on the last block.
func anthropicRebuildSystemMessage(message CoreMessage, mark any) any {
	raw := message.RawAnthropicMessage
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	if text != anthropicSystemMessageText(raw) && IsPlainTextSystemMessage(wirePlain(raw)) {
		block := wireObjectOf("type", "text", "text", text)
		if jsTruthy(mark) {
			block.set("cache_control", mark)
		}
		return wireObjectOf("role", "system", "content", &jsArray{items: []any{block}})
	}
	if !jsTruthy(mark) || jsTruthy(anthropicSystemMessageMark(raw)) {
		return raw
	}
	if _, ok := wireGet(raw, "content").(string); ok {
		return raw
	}
	content, ok := wireArrayItems(wireGet(raw, "content"))
	if !ok {
		return raw
	}
	last := len(content) - 1
	if last < 0 {
		return raw
	}
	rebuilt := make([]any, len(content))
	for index, block := range content {
		if index != last {
			rebuilt[index] = block
			continue
		}
		blockObject := wireOrderedObject(block)
		if blockObject == nil {
			blockObject = newJSObject()
		}
		if jsTruthy(mark) {
			blockObject.set("cache_control", mark)
		}
		rebuilt[index] = blockObject
	}
	rawObject := wireOrderedObject(raw)
	rawObject.set("content", &jsArray{items: rebuilt})
	return rawObject
}

func anthropicRole(value any) string {
	role, _ := wireGetString(value, "role")
	return role
}

// isDirectiveOnlySystem: empty content + output_config, whose effort/tool
// semantics a user re-voice would destroy.
func isDirectiveOnlySystem(entry any) bool {
	if anthropicRole(entry) != "system" {
		return false
	}
	content, ok := wireArrayItems(wireGet(entry, "content"))
	if !ok || len(content) != 0 {
		return false
	}
	return wireGet(entry, "output_config") != nil
}

func isToolUpdateBlock(block any) bool {
	blockType, _ := wireGetString(block, "type")
	return blockType == "tool_addition" || blockType == "tool_removal"
}

// legitimatesFollowSide: does this wire message legitimize a following
// mid-conversation system? A user message always does; an assistant message
// does when its LAST content block ends a tool result.
func legitimatesFollowSide(message any) bool {
	if message == nil {
		return true
	}
	role := anthropicRole(message)
	if role == "user" {
		return true
	}
	if role != "assistant" {
		return false
	}
	content, ok := wireArrayItems(wireGet(message, "content"))
	if !ok || len(content) == 0 {
		return false
	}
	lastType, ok := wireGetString(content[len(content)-1], "type")
	if !ok {
		return false
	}
	return strings.HasSuffix(lastType, "tool_result")
}

func spliceRemove(values []any, index int) []any {
	return append(values[:index], values[index+1:]...)
}

// healIllegalSystemPositions: the position-based backstop for mid-conversation
// system messages (#4457/#5438/#7270). Fresh objects only.
func healIllegalSystemPositions(out []any) []any {
	prevNonSystem := -1
	movedDirectives := make([]any, 0)
	for j := 0; j < len(out); j++ {
		entry := out[j]
		if entry == nil {
			continue
		}
		if anthropicRole(entry) != "system" {
			prevNonSystem = j
			continue
		}
		nextIndex := j + 1
		for nextIndex < len(out) && anthropicRole(out[nextIndex]) == "system" {
			nextIndex++
		}
		var next any
		if nextIndex < len(out) {
			next = out[nextIndex]
		}
		if isDirectiveOnlySystem(entry) {
			badPrecede := next != nil && anthropicRole(next) != "assistant"
			if badPrecede {
				out = spliceRemove(out, j)
				movedDirectives = append(movedDirectives, entry)
				j--
			}
			continue
		}
		badPrecede := next != nil && anthropicRole(next) != "assistant"
		var predecessor any
		if prevNonSystem >= 0 {
			predecessor = out[prevNonSystem]
		}
		badFollow := !legitimatesFollowSide(predecessor)
		if !badPrecede && !badFollow {
			continue
		}
		if content, ok := wireGet(entry, "content").(string); ok {
			if content == "" {
				out = spliceRemove(out, j)
				j--
			} else {
				out[j] = wireObjectOf("role", "user", "content", content)
				prevNonSystem = j
			}
			continue
		}
		content, _ := wireArrayItems(wireGet(entry, "content"))
		kept := make([]any, 0, len(content))
		for _, block := range content {
			if isToolUpdateBlock(block) {
				continue
			}
			kept = append(kept, block)
		}
		if len(kept) == 0 {
			out = spliceRemove(out, j)
			j--
			continue
		}
		out[j] = wireObjectOf("role", "user", "content", &jsArray{items: kept})
		prevNonSystem = j
	}
	out = append(out, movedDirectives...)
	return out
}

// InsertBeforeTrailingSystemRun mirrors insertBeforeTrailingSystemRun (#5438):
// insert ephemeral tail additions BEFORE any trailing run of system messages.
// Empty additions return the SAME slice reference.
func InsertBeforeTrailingSystemRun(messages []any, additions []any) []any {
	if len(additions) == 0 {
		return messages
	}
	index := len(messages)
	for index > 0 && anthropicRole(messages[index-1]) == "system" {
		index--
	}
	out := make([]any, 0, len(messages)+len(additions))
	out = append(out, messages[:index]...)
	out = append(out, additions...)
	out = append(out, messages[index:]...)
	return out
}

// HealAnthropicSystemPositions mirrors healAnthropicSystemPositions (#4570): a
// standalone pass over a FINAL Anthropic messages array.
func HealAnthropicSystemPositions(messages []any) []any {
	out := append([]any{}, messages...)
	return healIllegalSystemPositions(out)
}

func isServerToolResultBlock(block any) bool {
	blockType, ok := wireGetString(block, "type")
	if !ok || blockType == "tool_result" {
		return false
	}
	return strings.HasSuffix(blockType, "_tool_result")
}

const serverToolFoldedPlaceholder = "(server tool exchange folded)"

// healUnpairedServerToolBlocks: per assistant message, drop a `*_tool_result`
// whose `tool_use_id` has no `server_tool_use` in the same message, and a
// `server_tool_use` without its result — except in the LAST message, where an
// open server call is legal client state. Returns the number of dropped blocks.
func healUnpairedServerToolBlocks(out []any) int {
	dropped := 0
	for messageIndex := 0; messageIndex < len(out); messageIndex++ {
		message := out[messageIndex]
		if anthropicRole(message) != "assistant" {
			continue
		}
		blocks, ok := wireArrayItems(wireGet(message, "content"))
		if !ok {
			continue
		}
		uses := map[string]struct{}{}
		results := map[string]struct{}{}
		for _, block := range blocks {
			if !wireIsJSONObject(block) {
				continue
			}
			blockType, _ := wireGetString(block, "type")
			if blockType == "server_tool_use" {
				if id, ok := wireGetString(block, "id"); ok {
					uses[id] = struct{}{}
				}
			} else if isServerToolResultBlock(block) {
				if id, ok := wireGetString(block, "tool_use_id"); ok {
					results[id] = struct{}{}
				}
			}
		}
		if len(uses) == 0 && len(results) == 0 {
			continue
		}
		isLast := messageIndex == len(out)-1
		kept := make([]any, 0, len(blocks))
		for _, block := range blocks {
			if !wireIsJSONObject(block) {
				kept = append(kept, block)
				continue
			}
			blockType, _ := wireGetString(block, "type")
			if blockType == "server_tool_use" {
				if id, ok := wireGetString(block, "id"); ok {
					if _, paired := results[id]; !paired && !isLast {
						continue
					}
				}
			}
			if isServerToolResultBlock(block) {
				if id, ok := wireGetString(block, "tool_use_id"); ok {
					if _, paired := uses[id]; !paired {
						continue
					}
				}
			}
			kept = append(kept, block)
		}
		if len(kept) == len(blocks) {
			continue
		}
		dropped += len(blocks) - len(kept)
		content := any(&jsArray{items: kept})
		if len(kept) == 0 {
			content = &jsArray{items: []any{
				wireObjectOf("type", "text", "text", serverToolFoldedPlaceholder),
			}}
		}
		out[messageIndex] = wireObjectOf("role", "assistant", "content", content)
	}
	return dropped
}

// CoreToAnthropic mirrors coreToAnthropic: rebuild the Anthropic wire
// messages, then run the server-tool pairing and system-position backstops.
func CoreToAnthropic(messages []CoreMessage, cacheControls map[string]any) []any {
	out := make([]any, 0, len(messages))
	var current struct {
		role   string
		blocks []any
	}
	active := false
	flush := func() {
		if active && len(current.blocks) > 0 {
			out = append(out, wireObjectOf("role", current.role, "content", &jsArray{items: current.blocks}))
		}
		current = struct {
			role   string
			blocks []any
		}{}
		active = false
	}
	cacheControl := func(id string) *jsObject {
		object := newJSObject()
		if cacheControls != nil {
			if mark, ok := cacheControls[id]; ok && jsTruthy(mark) {
				object.set("cache_control", mark)
			}
		}
		return object
	}
	pushBlock := func(block *jsObject, id string) {
		mark := cacheControl(id)
		for _, key := range mark.keys {
			block.set(key, mark.values[key])
		}
		current.blocks = append(current.blocks, block)
	}
	for _, message := range messages {
		if message.RawAnthropicMessage != nil {
			flush()
			out = append(out, anthropicRebuildSystemMessage(message, cacheControls[message.ID]))
			continue
		}
		target := "user"
		if message.Role == RoleAssistant {
			target = "assistant"
		}
		if !active || current.role != target {
			flush()
			current = struct {
				role   string
				blocks []any
			}{role: target, blocks: []any{}}
			active = true
		}
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		switch message.ContentType {
		case ContentTypeText:
			if message.RawAnthropicBlock != nil {
				current.blocks = append(current.blocks, message.RawAnthropicBlock)
				break
			}
			pushBlock(wireObjectOf("type", "text", "text", text), message.ID)
		case ContentTypeToolCall:
			callID := "call_" + message.ID
			if message.ToolCallID != nil {
				callID = *message.ToolCallID
			}
			name := "unknown"
			if message.ToolName != nil {
				name = *message.ToolName
			}
			block := wireObjectOf("type", "tool_use", "id", callID, "name", name, "input", anthropicSafeParse(text))
			pushBlock(block, message.ID)
		case ContentTypeToolResult:
			if message.RawAnthropicBlock != nil {
				current.blocks = append(current.blocks, message.RawAnthropicBlock)
				break
			}
			callID := ""
			if message.ToolCallID != nil {
				callID = *message.ToolCallID
			}
			block := wireObjectOf("type", "tool_result", "tool_use_id", callID, "content", text)
			if message.ToolIsError != nil && *message.ToolIsError {
				block.set("is_error", true)
			}
			pushBlock(block, message.ID)
		case ContentTypeReasoning:
			block := wireObjectOf("type", "thinking", "thinking", text)
			if message.ThinkingSignature != nil && *message.ThinkingSignature != "" {
				block.set("signature", *message.ThinkingSignature)
			}
			current.blocks = append(current.blocks, block)
		}
	}
	flush()
	healUnpairedServerToolBlocks(out)
	out = healIllegalSystemPositions(out)
	return out
}

// ConversationSignalAnthropic mirrors conversationSignalAnthropic: a
// client-provided session header if present, else a content fingerprint of the
// first user message.
func ConversationSignalAnthropic(body any, headerValue string) string {
	if headerValue != "" && trimJSSpace(headerValue) != "" {
		return trimJSSpace(headerValue)
	}
	messages, _ := wireArrayItems(wireGet(body, "messages"))
	var seed any
	found := false
	for _, message := range messages {
		if role, _ := wireGetString(message, "role"); role == "user" {
			seed = wireGet(message, "content")
			found = true
			break
		}
	}
	if !found {
		return HashID("default")
	}
	return HashID(stringifyJSJSON(seed))
}

func anthropicSafeStringify(value any) string {
	if value == nil {
		return "{}"
	}
	return stringifyJSJSON(value)
}

func anthropicSafeParse(text string) any {
	if text == "" {
		return newJSObject()
	}
	parsed, ok := parseJSJSON(text)
	if !ok {
		return newJSObject()
	}
	return parsed
}
