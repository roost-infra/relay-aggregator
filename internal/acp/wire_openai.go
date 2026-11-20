package acp

import "strings"

// This file ports kernel/src/wire/openai.ts: OpenAI Chat Completions request
// parsing, wire rebuilding, system injection and the conversation signal.

// OpenAIFlat is the result of OpenAIToCore: the core messages plus the hoisted
// leading system/developer prefix text.
type OpenAIFlat struct {
	Msgs       []CoreMessage
	SystemText string
}

// OpenAIToCore mirrors openaiToCore. The system prompt is hoisted out of the
// fold space; mid-conversation system/developer messages stay in it as verbatim
// sidecars.
func OpenAIToCore(body any) OpenAIFlat {
	flat := OpenAIFlat{Msgs: []CoreMessage{}}
	systemParts := make([]string, 0, 1)
	clusters := NewClusterCounter()
	// Backfill toolName onto role:"tool" results from their paired tool_call —
	// kernel guards are name-based, and the backfill is not part of the seed.
	toolNames := map[string]string{}
	messages, _ := wireArrayItems(wireGet(body, "messages"))
	for wireIndex, message := range messages {
		before := len(flat.Msgs)
		role, _ := wireGetString(message, "role")
		switch role {
		case "system", "developer":
			content := wireGet(message, "content")
			if len(flat.Msgs) == 0 {
				systemParts = append(systemParts, openaiStringContent(content))
				break
			}
			text := openaiStringContent(content)
			base := DeriveCanonicalMessageID(role, "text", text, CanonicalMessageIDOptions{})
			flat.Msgs = append(flat.Msgs, CoreMessage{
				ID:               clusters.Next(base),
				Role:             RoleSystem,
				ContentType:      ContentTypeText,
				Text:             stringPtr(text),
				OriginalRole:     stringPtr(role),
				RawOpenAIMessage: message,
			})
		case "user":
			content := wireGet(message, "content")
			direct, isString := content.(string)
			if isString || content == nil || !wireIsArray(content) {
				text := ""
				if isString {
					text = direct
				}
				base := DeriveCanonicalMessageID("user", "text", text, CanonicalMessageIDOptions{})
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:          clusters.Next(base),
					Role:        RoleUser,
					ContentType: ContentTypeText,
					Text:        stringPtr(text),
				})
				break
			}
			parts, _ := wireArrayItems(content)
			lastTextCore := -1
			leadingOpaque := make([]any, 0)
			sawText := false
			for _, part := range parts {
				if text, ok := part.(string); ok {
					base := DeriveCanonicalMessageID("user", "text", text, CanonicalMessageIDOptions{})
					core := CoreMessage{
						ID:          clusters.Next(base),
						Role:        RoleUser,
						ContentType: ContentTypeText,
						Text:        stringPtr(text),
					}
					flat.Msgs = append(flat.Msgs, core)
					lastTextCore = len(flat.Msgs) - 1
					sawText = true
					continue
				}
				if partType, _ := wireGetString(part, "type"); partType == "text" {
					if text, ok := wireGetString(part, "text"); ok {
						base := DeriveCanonicalMessageID("user", "text", text, CanonicalMessageIDOptions{})
						core := CoreMessage{
							ID:          clusters.Next(base),
							Role:        RoleUser,
							ContentType: ContentTypeText,
							Text:        stringPtr(text),
						}
						flat.Msgs = append(flat.Msgs, core)
						lastTextCore = len(flat.Msgs) - 1
						sawText = true
						continue
					}
				}
				if partType, _ := wireGetString(part, "type"); partType == "image_url" {
					url, hasURL := wireGetString(wireGet(part, "image_url"), "url")
					mediaType, base64Data, parsed := "", "", false
					if hasURL {
						mediaType, base64Data, parsed = ParseDataURL(url)
					}
					fingerprintInput := ""
					switch {
					case parsed:
						fingerprintInput = base64Data
					case hasURL:
						fingerprintInput = url
					}
					fingerprint := ImageMediaFingerprint(fingerprintInput)
					base := DeriveCanonicalMessageID("user", "text", CanonicalImageText, CanonicalMessageIDOptions{
						MediaFingerprint: &fingerprint,
					})
					core := CoreMessage{
						ID:               clusters.Next(base),
						Role:             RoleUser,
						ContentType:      ContentTypeText,
						Text:             stringPtr(CanonicalImageText),
						ImagePart:        boolPtr(true),
						RawOpenAIContent: part,
					}
					if parsed {
						core.ImageMediaType = stringPtr(mediaType)
						core.ImageBase64 = stringPtr(base64Data)
					}
					flat.Msgs = append(flat.Msgs, core)
					continue
				}
				// Unknown opaque part: never dropped (#1205). Attach to the
				// preceding text core; parts seen before any text core wait for
				// the first one so the rebuild's part order matches the wire.
				if lastTextCore >= 0 {
					flat.Msgs[lastTextCore].RawOpenAIContentPart = append(flat.Msgs[lastTextCore].RawOpenAIContentPart, part)
				} else {
					leadingOpaque = append(leadingOpaque, part)
				}
			}
			if len(leadingOpaque) > 0 {
				if sawText && len(flat.Msgs) > before {
					host := -1
					for index := before; index < len(flat.Msgs); index++ {
						core := flat.Msgs[index]
						if core.Role == RoleUser && core.ContentType == ContentTypeText && core.RawOpenAIContent == nil {
							host = index
							break
						}
					}
					if host < 0 {
						host = len(flat.Msgs) - 1
					}
					existing := flat.Msgs[host].RawOpenAIContentPart
					merged := make([]any, 0, len(leadingOpaque)+len(existing))
					merged = append(merged, leadingOpaque...)
					merged = append(merged, existing...)
					flat.Msgs[host].RawOpenAIContentPart = merged
				} else {
					fingerprints := openaiImageFingerprintsOfParts(leadingOpaque)
					var mediaFingerprint *string
					if joined := strings.Join(fingerprints, ","); joined != "" {
						mediaFingerprint = &joined
					}
					base := DeriveCanonicalMessageID("user", "text", "", CanonicalMessageIDOptions{
						MediaFingerprint: mediaFingerprint,
					})
					flat.Msgs = append(flat.Msgs, CoreMessage{
						ID:                   clusters.Next(base),
						Role:                 RoleUser,
						ContentType:          ContentTypeText,
						Text:                 stringPtr(""),
						RawOpenAIContentPart: leadingOpaque,
					})
				}
			}
		case "assistant":
			content := wireGet(message, "content")
			rawReasoning, fieldPresent := wireGetString(message, "reasoning_content")
			reasoning := rawReasoning
			text := openaiStringContent(content)
			if reasoning == "" {
				if split := SplitDemotedThinking(text); split != nil {
					reasoning = split.Reasoning
					text = split.Text
				}
			}
			blankEcho := fieldPresent && len(reasoning) == 0
			if reasoning != "" {
				base := DeriveCanonicalMessageID("assistant", "reasoning", reasoning, CanonicalMessageIDOptions{})
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:               clusters.Next(base),
					Role:             RoleAssistant,
					ContentType:      ContentTypeReasoning,
					Text:             stringPtr(reasoning),
					ReasoningContent: stringPtr(reasoning),
				})
			}
			if text != "" {
				base := DeriveCanonicalMessageID("assistant", "text", text, CanonicalMessageIDOptions{})
				core := CoreMessage{
					ID:          clusters.Next(base),
					Role:        RoleAssistant,
					ContentType: ContentTypeText,
					Text:        stringPtr(text),
				}
				if blankEcho {
					core.ReasoningPresent = boolPtr(true)
				}
				flat.Msgs = append(flat.Msgs, core)
			}
			if toolCalls, ok := wireArrayItems(wireGet(message, "tool_calls")); ok {
				for _, call := range toolCalls {
					function := wireGet(call, "function")
					name, _ := wireGetString(function, "name")
					arguments, hasArguments := wireGetString(function, "arguments")
					callText := ""
					if hasArguments {
						callText = arguments
					}
					callID, _ := wireGetString(call, "id")
					base := DeriveCanonicalMessageID("assistant", "tool-call", CanonicalToolArgs(callText), CanonicalMessageIDOptions{
						ToolName: &name,
					})
					core := CoreMessage{
						ID:          clusters.Next(base),
						Role:        RoleAssistant,
						ContentType: ContentTypeToolCall,
						ToolName:    stringPtr(name),
						ToolCallID:  stringPtr(callID),
						Text:        stringPtr(callText),
					}
					if blankEcho {
						core.ReasoningPresent = boolPtr(true)
					}
					flat.Msgs = append(flat.Msgs, core)
					toolNames[callID] = name
				}
			}
		case "tool":
			callID, _ := wireGetString(message, "tool_call_id")
			name, _ := wireGetString(message, "name")
			if name == "" {
				name = toolNames[callID]
			}
			text := openaiStringContent(wireGet(message, "content"))
			var options CanonicalMessageIDOptions
			if name != "" {
				options.ToolName = &name
			}
			core := CoreMessage{
				ID:          clusters.Next(DeriveCanonicalMessageID("tool", "tool-result", text, options)),
				Role:        RoleTool,
				ContentType: ContentTypeToolResult,
				ToolCallID:  stringPtr(callID),
				Text:        stringPtr(text),
			}
			if name != "" {
				core.ToolName = stringPtr(name)
			}
			flat.Msgs = append(flat.Msgs, core)
		}
		for index := before; index < len(flat.Msgs); index++ {
			flat.Msgs[index].WireIndex = intPtr(wireIndex)
		}
	}
	flat.SystemText = strings.Join(systemParts, "\n\n")
	return flat
}

// openaiImageFingerprintsOfParts mirrors imageFingerprintsOfParts (#3751):
// ordered fingerprints of a legacy plural-sidecar part list.
func openaiImageFingerprintsOfParts(parts []any) []string {
	fingerprints := make([]string, 0, len(parts))
	for _, part := range parts {
		if !wireIsJSONObject(part) {
			continue
		}
		partType, _ := wireGetString(part, "type")
		if partType != "image_url" {
			continue
		}
		url, ok := wireGetString(wireGet(part, "image_url"), "url")
		if !ok {
			continue
		}
		if _, base64Data, parsed := ParseDataURL(url); parsed {
			fingerprints = append(fingerprints, ImageMediaFingerprint(base64Data))
		} else {
			fingerprints = append(fingerprints, ImageMediaFingerprint(url))
		}
	}
	return fingerprints
}

// CoreToOpenAI mirrors coreToOpenai: rebuild OpenAI Chat messages from kernel
// messages. PURE in the core array — the same logical shape serializes to
// identical bytes on every request (#3938 / #3939⑥).
func CoreToOpenAI(messages []CoreMessage) []any {
	out := make([]any, 0, len(messages))
	userRun := make([]CoreMessage, 0, 2)
	flushUserRun := func() {
		if len(userRun) == 0 {
			return
		}
		parts := make([]any, 0, len(userRun))
		plain := true
		for _, message := range userRun {
			text := ""
			if message.Text != nil {
				text = *message.Text
			}
			if len(message.RawOpenAIContentPart) > 0 {
				if text != "" {
					parts = append(parts, wireObjectOf("type", "text", "text", text))
				}
				parts = append(parts, message.RawOpenAIContentPart...)
				plain = false
			} else if message.RawOpenAIContent != nil {
				if text != "" && !coreIsImagePart(message) {
					parts = append(parts, wireObjectOf("type", "text", "text", text))
				}
				parts = append(parts, message.RawOpenAIContent)
				plain = false
			} else if message.ImageBase64 != nil && message.ImageMediaType != nil &&
				*message.ImageBase64 != "" && *message.ImageMediaType != "" {
				parts = append(parts, wireObjectOf(
					"type", "image_url",
					"image_url", wireObjectOf("url", "data:"+*message.ImageMediaType+";base64,"+*message.ImageBase64),
				))
				plain = false
			} else {
				parts = append(parts, wireObjectOf("type", "text", "text", text))
			}
		}
		if plain && len(userRun) == 1 {
			text := ""
			if userRun[0].Text != nil {
				text = *userRun[0].Text
			}
			out = append(out, wireObjectOf("role", "user", "content", text))
		} else {
			out = append(out, wireObjectOf("role", "user", "content", &jsArray{items: parts}))
		}
		userRun = userRun[:0]
	}
	type pendingState struct {
		text             *string
		toolCalls        []any
		reasoning        *string
		reasoningPresent bool
	}
	var pending *pendingState
	flush := func() {
		if pending == nil {
			return
		}
		var reasoningField *jsObject
		if pending.reasoning != nil && len(*pending.reasoning) > 0 {
			reasoningField = wireObjectOf("reasoning_content", *pending.reasoning)
		} else if pending.reasoningPresent {
			reasoningField = wireObjectOf("reasoning_content", "")
		}
		if len(pending.toolCalls) > 0 {
			var content any
			if pending.text != nil {
				content = *pending.text
			}
			message := wireObjectOf("role", "assistant", "content", content, "tool_calls", &jsArray{items: pending.toolCalls})
			if reasoningField != nil {
				for _, key := range reasoningField.keys {
					message.set(key, reasoningField.values[key])
				}
			}
			out = append(out, message)
		} else if pending.text != nil {
			message := wireObjectOf("role", "assistant", "content", *pending.text)
			if reasoningField != nil {
				for _, key := range reasoningField.keys {
					message.set(key, reasoningField.values[key])
				}
			}
			out = append(out, message)
		} else if pending.reasoning != nil && len(*pending.reasoning) > 0 {
			out = append(out, wireObjectOf("role", "assistant", "content", nil, "reasoning_content", *pending.reasoning))
		}
		pending = nil
	}
	for _, message := range messages {
		if message.Role == RoleAssistant {
			flushUserRun()
			if pending == nil {
				pending = &pendingState{toolCalls: []any{}}
			}
			if message.ReasoningPresent != nil && *message.ReasoningPresent {
				pending.reasoningPresent = true
			}
			switch message.ContentType {
			case ContentTypeReasoning:
				addition := ""
				if message.ReasoningContent != nil {
					addition = *message.ReasoningContent
				} else if message.Text != nil {
					addition = *message.Text
				}
				base := ""
				if pending.reasoning != nil {
					base = *pending.reasoning
				}
				joined := base + addition
				pending.reasoning = &joined
			case ContentTypeText:
				text := ""
				if message.Text != nil {
					text = *message.Text
				}
				base := ""
				if pending.text != nil {
					base = *pending.text
				}
				joined := base + text
				pending.text = &joined
			case ContentTypeToolCall:
				callID := "call_" + message.ID
				if message.ToolCallID != nil {
					callID = *message.ToolCallID
				}
				name := "unknown"
				if message.ToolName != nil {
					name = *message.ToolName
				}
				arguments := ""
				if message.Text != nil {
					arguments = *message.Text
				}
				pending.toolCalls = append(pending.toolCalls, wireObjectOf(
					"id", callID,
					"type", "function",
					"function", wireObjectOf("name", name, "arguments", arguments),
				))
			}
		} else {
			if message.Role != RoleUser {
				flush()
				flushUserRun()
			}
			text := ""
			if message.Text != nil {
				text = *message.Text
			}
			if message.Role == RoleSystem {
				if message.RawOpenAIMessage != nil {
					raw := message.RawOpenAIMessage
					rawContent := wireGet(raw, "content")
					if text != openaiStringContent(rawContent) && openaiIsPlainStringOrTextParts(rawContent) {
						role := "system"
						if message.OriginalRole != nil && *message.OriginalRole == "developer" {
							role = "developer"
						}
						var content any = text
						if _, ok := rawContent.(string); !ok {
							content = &jsArray{items: []any{wireObjectOf("type", "text", "text", text)}}
						}
						out = append(out, wireObjectOf("role", role, "content", content))
					} else {
						out = append(out, raw)
					}
				} else {
					role := "system"
					if message.OriginalRole != nil && *message.OriginalRole == "developer" {
						role = "developer"
					}
					out = append(out, wireObjectOf("role", role, "content", text))
				}
			} else if message.Role == RoleUser && IsSummaryMessageID(message.ID) && message.ContentType == ContentTypeText {
				flush()
				flushUserRun()
				out = append(out, wireObjectOf("role", "user", "content", text))
			} else if message.Role == RoleUser {
				flush()
				if len(userRun) > 0 {
					previous := userRun[len(userRun)-1]
					if previous.WireIndex != nil && message.WireIndex != nil && *previous.WireIndex != *message.WireIndex {
						flushUserRun()
					}
				}
				userRun = append(userRun, message)
			} else if message.Role == RoleTool {
				callID := ""
				if message.ToolCallID != nil {
					callID = *message.ToolCallID
				}
				out = append(out, wireObjectOf("role", "tool", "tool_call_id", callID, "content", text))
			}
		}
	}
	flush()
	flushUserRun()
	return out
}

// InjectOpenAISystem mirrors injectOpenaiSystem: merge extra system parts into
// the leading system/developer message, or insert one.
func InjectOpenAISystem(messages []any, parts []string) []any {
	if len(parts) == 0 {
		return messages
	}
	extra := strings.Join(parts, "\n\n")
	if len(messages) > 0 {
		headRole, _ := wireGetString(messages[0], "role")
		if headRole == "system" || headRole == "developer" {
			head := wireOrderedObject(messages[0])
			base := openaiStringContent(wireGet(head, "content"))
			merged := extra
			if base != "" {
				merged = base + "\n\n---\n\n" + extra
			}
			head.set("content", merged)
			out := make([]any, 0, len(messages))
			out = append(out, head)
			out = append(out, messages[1:]...)
			return out
		}
	}
	out := make([]any, 0, len(messages)+1)
	out = append(out, wireObjectOf("role", "system", "content", extra))
	out = append(out, messages...)
	return out
}

// ConversationSignalOpenai mirrors conversationSignalOpenai.
func ConversationSignalOpenai(body any, headerValue string) string {
	if headerValue != "" && trimJSSpace(headerValue) != "" {
		return trimJSSpace(headerValue)
	}
	messages, _ := wireArrayItems(wireGet(body, "messages"))
	found := false
	seed := ""
	for _, message := range messages {
		if role, _ := wireGetString(message, "role"); role == "user" {
			seed = openaiStringContent(wireGet(message, "content"))
			found = true
			break
		}
	}
	if !found {
		seed = "default"
	}
	return HashID(seed)
}

func openaiStringContent(content any) string {
	if content == nil {
		return ""
	}
	if text, ok := content.(string); ok {
		return text
	}
	parts, ok := wireArrayItems(content)
	if !ok {
		return ""
	}
	texts := make([]string, len(parts))
	for index, part := range parts {
		if text, ok := part.(string); ok {
			texts[index] = text
			continue
		}
		if partType, _ := wireGetString(part, "type"); partType == "text" {
			texts[index], _ = wireGetString(part, "text")
		}
	}
	return strings.Join(texts, "\n")
}

// openaiIsPlainStringOrTextParts mirrors isPlainStringOrTextParts (#4166): true
// when content is a plain string or an all-text parts array.
func openaiIsPlainStringOrTextParts(content any) bool {
	if content == nil {
		return true
	}
	if _, ok := content.(string); ok {
		return true
	}
	parts, ok := wireArrayItems(content)
	if !ok || len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if !wireIsJSONObject(part) {
			return false
		}
		if partType, _ := wireGetString(part, "type"); partType != "text" {
			return false
		}
	}
	return true
}

func coreIsImagePart(message CoreMessage) bool {
	return message.ImagePart != nil && *message.ImagePart
}
