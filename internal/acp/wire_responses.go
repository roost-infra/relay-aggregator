package acp

import (
	"os"
	"strconv"
	"strings"
)

// This file ports kernel/src/wire/responses.ts: the Responses API projection
// (messages + system parts + preamble + layout), patch/replay input, verbatim
// rebuilding, conversation identity, and the host-owned subagent namespace
// store.

// ResponsesStringInput is the string-`input` shorthand projection.
type ResponsesStringInput struct {
	Original string
	CoreID   string
}

// ResponsesLayoutSlot tracks one input item and the cores it produced (#3642:
// canonical granularity splits one item into one core per content part).
type ResponsesLayoutSlot struct {
	Original any
	CoreID   *string
	CoreIDs  []string
}

// ResponsesProjection is the full projection of a Responses request body.
type ResponsesProjection struct {
	Msgs              []CoreMessage
	SystemParts       []string
	Preamble          []any
	CustomToolCallIDs map[string]struct{}
	Layout            []ResponsesLayoutSlot
	StringInput       *ResponsesStringInput
	// HeadRole is the role of the client's leading system/developer message when
	// it was hoisted into SystemParts ("" means the body carried no head).
	HeadRole         string
	DroppedReasoning int
}

var responsesOpaqueItemTypes = map[string]struct{}{
	"additional_tools": {},
	"mcp_list_tools":   {},
}

var responsesEasyInputRoles = map[string]struct{}{
	"user":      {},
	"assistant": {},
	"system":    {},
	"developer": {},
}

func responsesIsOpaqueItem(item any) bool {
	itemType, _ := wireGetString(item, "type")
	_, ok := responsesOpaqueItemTypes[itemType]
	return ok
}

// responsesNormalizeEasyInputItem: OpenAI's EasyInputMessage shorthand legally
// omits `type`; without normalization those items would fall into the preamble
// and never be folded.
func responsesNormalizeEasyInputItem(item any) any {
	if _, ok := wireGetString(item, "type"); ok {
		return item
	}
	role := jsStringValue(wireGet(item, "role"))
	if _, ok := responsesEasyInputRoles[role]; !ok {
		return item
	}
	message := wireOrderedObject(item)
	if message == nil {
		return item
	}
	message.set("type", "message")
	return message
}

func responsesShouldDropAllReasoning() bool {
	return strings.ToLower(trimJSSpace(os.Getenv("ACP_REASONING_KEEP"))) == "none"
}

func responsesPartText(part any) string {
	partType, _ := wireGetString(part, "type")
	if partType != "input_text" && partType != "output_text" {
		return ""
	}
	text, _ := wireGetString(part, "text")
	return text
}

// responsesTextOf is the text view of a system/developer message item's
// content — the same flattening responsesToCore applies.
func responsesTextOf(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	parts, ok := wireArrayItems(content)
	if !ok {
		return ""
	}
	texts := make([]string, len(parts))
	for index, part := range parts {
		if wireIsJSONObject(part) {
			texts[index], _ = wireGetString(part, "text")
		}
	}
	return strings.Join(texts, "\n")
}

// responsesIsPlainContent: true when content is a plain string or an all-text
// parts array, whose bytes live entirely in `text`.
func responsesIsPlainContent(content any) bool {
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
		partType, _ := wireGetString(part, "type")
		if partType != "input_text" && partType != "output_text" {
			return false
		}
		if _, ok := wireGetString(part, "text"); !ok {
			return false
		}
	}
	return true
}

func responsesMessageContent(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	parts, ok := wireArrayItems(content)
	if !ok {
		return ""
	}
	texts := make([]string, len(parts))
	for index, part := range parts {
		texts[index] = responsesPartText(part)
	}
	return strings.Join(texts, "\n")
}

// responsesUserDisplayText is the SINGLE SOURCE OF TRUTH for the encode side
// and the decode-side verbatim condition; the two must agree byte-for-byte.
func responsesUserDisplayText(content any, text string) string {
	if _, ok := content.(string); ok {
		return text
	}
	parts, _ := wireArrayItems(content)
	hasImage := false
	hasTextPart := false
	for _, part := range parts {
		partType, _ := wireGetString(part, "type")
		if partType == "input_image" {
			hasImage = true
		}
		if partType == "input_text" || partType == "output_text" {
			hasTextPart = true
		}
	}
	if text == "" || (hasImage && !hasTextPart) {
		return CanonicalImageText
	}
	return text
}

// responsesReasoningText extracts the reasoning text from a reasoning item: the
// host carries it in `content` (reasoning_text parts); the primeFold mirror
// carries it in `summary` (summary_text parts).
func responsesReasoningText(item any) string {
	fromParts := func(raw any, partType string) string {
		parts, ok := wireArrayItems(raw)
		if !ok {
			return ""
		}
		texts := make([]string, 0, len(parts))
		for _, part := range parts {
			if !wireIsJSONObject(part) || !wireHas(part, "type") || !wireHas(part, "text") {
				continue
			}
			if kind, _ := wireGetString(part, "type"); kind != partType {
				continue
			}
			if text, ok := wireGetString(part, "text"); ok {
				texts = append(texts, text)
			}
		}
		return strings.Join(texts, "\n")
	}
	fromContent := fromParts(wireGet(item, "content"), "reasoning_text")
	if fromContent != "" {
		return fromContent
	}
	return fromParts(wireGet(item, "summary"), "summary_text")
}

// ResponsesToCore mirrors responsesToCore.
func ResponsesToCore(body any) ResponsesProjection {
	projection := ResponsesProjection{
		Msgs:              []CoreMessage{},
		SystemParts:       []string{},
		Preamble:          []any{},
		CustomToolCallIDs: map[string]struct{}{},
		Layout:            []ResponsesLayoutSlot{},
	}
	clusters := NewClusterCounter()
	// Backfill toolName onto call outputs from their paired calls — kernel
	// guards are name-based and the backfill is not part of the seed.
	toolNames := map[string]string{}
	idx := 0
	if instructions, ok := wireGetString(body, "instructions"); ok && trimJSSpace(instructions) != "" {
		projection.SystemParts = append(projection.SystemParts, instructions)
	}
	if input, ok := wireGet(body, "input").(string); ok {
		id := clusters.Next(DeriveCanonicalMessageID("user", "text", input, CanonicalMessageIDOptions{}))
		projection.Msgs = append(projection.Msgs, CoreMessage{
			ID:          id,
			Role:        RoleUser,
			ContentType: ContentTypeText,
			Text:        stringPtr(input),
		})
		projection.StringInput = &ResponsesStringInput{Original: input, CoreID: id}
		return projection
	}
	rawInput, _ := wireArrayItems(wireGet(body, "input"))
	sysDevHead := true
	for wireIndex, raw := range rawInput {
		item := responsesNormalizeEasyInputItem(raw)
		before := len(projection.Msgs)
		if responsesIsOpaqueItem(item) {
			projection.Preamble = append(projection.Preamble, item)
		}
		itemType, _ := wireGetString(item, "type")
		switch itemType {
		case "reasoning":
			if responsesShouldDropAllReasoning() {
				projection.DroppedReasoning++
				continue
			}
			text := responsesReasoningText(item)
			rid := text
			if len(text) == 0 {
				rid = CanonicalOpaqueSeed(item)
			}
			projection.Msgs = append(projection.Msgs, CoreMessage{
				ID:               clusters.Next(DeriveCanonicalMessageID("assistant", "reasoning", rid, CanonicalMessageIDOptions{})),
				Role:             RoleAssistant,
				ContentType:      ContentTypeReasoning,
				Text:             stringPtr(rid),
				RawResponsesItem: item,
			})
		case "message":
			content := wireGet(item, "content")
			text := responsesMessageContent(content)
			role, _ := wireGetString(item, "role")
			if role == "system" || role == "developer" {
				if sysDevHead {
					if projection.HeadRole == "" {
						projection.HeadRole = role
					}
					projection.SystemParts = append(projection.SystemParts, text)
					idx++
					continue
				}
				base := DeriveCanonicalMessageID(role, "text", text, CanonicalMessageIDOptions{})
				projection.Msgs = append(projection.Msgs, CoreMessage{
					ID:               clusters.Next(base),
					Role:             RoleSystem,
					ContentType:      ContentTypeText,
					Text:             stringPtr(text),
					OriginalRole:     stringPtr(role),
					RawResponsesItem: item,
				})
				break
			}
			if role != "user" && !(role == "assistant" && text != "") {
				break
			}
			parts, isArray := wireArrayItems(content)
			splittable := role == "user" && isArray && len(parts) > 1
			if splittable {
				for _, part := range parts {
					if !wireIsJSONObject(part) {
						splittable = false
						break
					}
					partType, _ := wireGetString(part, "type")
					if partType != "input_text" && partType != "output_text" && partType != "input_image" {
						splittable = false
						break
					}
				}
			}
			if splittable {
				for _, part := range parts {
					if !wireIsJSONObject(part) {
						continue
					}
					partType, _ := wireGetString(part, "type")
					if partType == "input_text" || partType == "output_text" {
						partText, ok := wireGetString(part, "text")
						if !ok || partText == "" {
							continue
						}
						base := DeriveCanonicalMessageID("user", "text", partText, CanonicalMessageIDOptions{})
						projection.Msgs = append(projection.Msgs, CoreMessage{
							ID:          clusters.Next(base),
							Role:        RoleUser,
							ContentType: ContentTypeText,
							Text:        stringPtr(partText),
						})
					} else if partType == "input_image" {
						imageURL, ok := wireGetString(part, "image_url")
						if !ok {
							continue
						}
						mediaType, base64Data, parsed := ParseDataURL(imageURL)
						fingerprintInput := imageURL
						if parsed {
							fingerprintInput = base64Data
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
							RawResponsesItem: item,
						}
						if parsed {
							core.ImageMediaType = stringPtr(mediaType)
							core.ImageBase64 = stringPtr(base64Data)
						}
						projection.Msgs = append(projection.Msgs, core)
					}
				}
				break
			}
			effectiveText := text
			if role == "assistant" {
				if split := SplitDemotedThinking(text); split != nil {
					projection.Msgs = append(projection.Msgs, CoreMessage{
						ID:               clusters.Next(DeriveCanonicalMessageID("assistant", "reasoning", split.Reasoning, CanonicalMessageIDOptions{})),
						Role:             RoleAssistant,
						ContentType:      ContentTypeReasoning,
						Text:             stringPtr(split.Reasoning),
						RawResponsesItem: item,
					})
					effectiveText = split.Text
				}
			}
			hasImage := false
			if isArray {
				for _, part := range parts {
					if partType, _ := wireGetString(part, "type"); partType == "input_image" {
						hasImage = true
						break
					}
				}
			}
			if effectiveText == "" && !(role == "user" && hasImage) {
				break
			}
			displayText := effectiveText
			if role == "user" {
				displayText = responsesUserDisplayText(content, effectiveText)
			}
			var mediaFingerprint *string
			if isArray {
				fingerprints := make([]string, 0, len(parts))
				for _, part := range parts {
					if partType, _ := wireGetString(part, "type"); partType != "input_image" {
						continue
					}
					rawURL, ok := wireGetString(part, "image_url")
					if !ok {
						continue
					}
					if _, decoded, parsed := ParseDataURL(rawURL); parsed {
						fingerprints = append(fingerprints, ImageMediaFingerprint(decoded))
					} else {
						fingerprints = append(fingerprints, ImageMediaFingerprint(rawURL))
					}
				}
				if joined := strings.Join(fingerprints, ","); joined != "" {
					mediaFingerprint = &joined
				}
			}
			core := CoreMessage{
				ID: clusters.Next(DeriveCanonicalMessageID(role, "text", displayText, CanonicalMessageIDOptions{
					MediaFingerprint: mediaFingerprint,
				})),
				Role:             MessageRole(role),
				ContentType:      ContentTypeText,
				Text:             stringPtr(displayText),
				RawResponsesItem: item,
			}
			if isArray {
				for _, part := range parts {
					if partType, _ := wireGetString(part, "type"); partType != "input_image" {
						continue
					}
					imageURL, ok := wireGetString(part, "image_url")
					if !ok {
						continue
					}
					if mediaType, base64Data, parsed := ParseDataURL(imageURL); parsed {
						core.ImageMediaType = stringPtr(mediaType)
						core.ImageBase64 = stringPtr(base64Data)
					}
					break
				}
			}
			projection.Msgs = append(projection.Msgs, core)
		case "function_call":
			name, _ := wireGetString(item, "name")
			arguments, ok := wireGetString(item, "arguments")
			if !ok {
				arguments = ""
			}
			callID, _ := wireGetString(item, "call_id")
			base := DeriveCanonicalMessageID("assistant", "tool-call", CanonicalToolArgs(arguments), CanonicalMessageIDOptions{
				ToolName: &name,
			})
			projection.Msgs = append(projection.Msgs, CoreMessage{
				ID:               clusters.Next(base),
				Role:             RoleAssistant,
				ContentType:      ContentTypeToolCall,
				ToolName:         stringPtr(name),
				ToolCallID:       stringPtr(callID),
				Text:             stringPtr(arguments),
				RawResponsesItem: item,
			})
			toolNames[callID] = name
		case "function_call_output":
			callID, _ := wireGetString(item, "call_id")
			text := ""
			if direct, ok := wireGet(item, "output").(string); ok {
				text = direct
			} else if output := wireGet(item, "output"); output != nil {
				text = stringifyJSJSON(output)
			}
			name, hasName := toolNames[callID]
			var options CanonicalMessageIDOptions
			if hasName {
				options.ToolName = &name
			}
			core := CoreMessage{
				ID:               clusters.Next(DeriveCanonicalMessageID("tool", "tool-result", text, options)),
				Role:             RoleTool,
				ContentType:      ContentTypeToolResult,
				ToolCallID:       stringPtr(callID),
				Text:             stringPtr(text),
				RawResponsesItem: item,
			}
			if name != "" {
				core.ToolName = stringPtr(name)
			}
			projection.Msgs = append(projection.Msgs, core)
		case "computer_call", "computer_call_output", "file_search_call", "web_search_call",
			"image_generation_call", "code_interpreter_call", "mcp_call":
			rid := CanonicalOpaqueSeed(item)
			projection.Msgs = append(projection.Msgs, CoreMessage{
				ID:               clusters.Next(DeriveCanonicalMessageID("assistant", "responses-call", rid, CanonicalMessageIDOptions{})),
				Role:             RoleAssistant,
				ContentType:      ContentTypeReasoning,
				Text:             stringPtr(rid),
				RawResponsesItem: item,
			})
		case "custom_tool_call":
			callID, ok := wireGetString(item, "call_id")
			if !ok {
				callID = "call_" + wireItoa(idx)
			}
			projection.CustomToolCallIDs[callID] = struct{}{}
			name, hasName := wireGetString(item, "name")
			if !hasName {
				name = "custom"
			}
			argText, ok := wireGetString(item, "input")
			if !ok {
				argText, _ = wireGetString(item, "arguments")
			}
			base := DeriveCanonicalMessageID("assistant", "tool-call", argText, CanonicalMessageIDOptions{
				ToolName: &name,
			})
			projection.Msgs = append(projection.Msgs, CoreMessage{
				ID:               clusters.Next(base),
				Role:             RoleAssistant,
				ContentType:      ContentTypeToolCall,
				ToolName:         stringPtr(name),
				ToolCallID:       stringPtr(callID),
				Text:             stringPtr(argText),
				RawResponsesItem: item,
			})
			toolNames[callID] = name
		case "custom_tool_call_output":
			callID, ok := wireGetString(item, "call_id")
			if !ok {
				callID = "call_" + wireItoa(idx)
			}
			projection.CustomToolCallIDs[callID] = struct{}{}
			output := wireGet(item, "output")
			outText := ""
			if direct, ok := output.(string); ok {
				outText = direct
			} else if output != nil {
				outText = stringifyJSJSON(output)
			}
			name, hasName := toolNames[callID]
			var options CanonicalMessageIDOptions
			if hasName {
				options.ToolName = &name
			}
			core := CoreMessage{
				ID:               clusters.Next(DeriveCanonicalMessageID("tool", "tool-result", outText, options)),
				Role:             RoleTool,
				ContentType:      ContentTypeToolResult,
				ToolCallID:       stringPtr(callID),
				Text:             stringPtr(outText),
				RawResponsesItem: item,
			}
			if name != "" {
				core.ToolName = stringPtr(name)
			}
			projection.Msgs = append(projection.Msgs, core)
		default:
			if !responsesIsOpaqueItem(item) {
				projection.Preamble = append(projection.Preamble, item)
			}
		}
		for index := before; index < len(projection.Msgs); index++ {
			projection.Msgs[index].WireIndex = intPtr(wireIndex)
		}
		role, _ := wireGetString(item, "role")
		isSysDevMsgItem := (itemType == "" || itemType == "message") && (role == "system" || role == "developer")
		if !isSysDevMsgItem && itemType != "additional_tools" && itemType != "mcp_list_tools" {
			sysDevHead = false
		}
		produced := make([]string, 0, len(projection.Msgs)-before)
		for index := before; index < len(projection.Msgs); index++ {
			produced = append(produced, projection.Msgs[index].ID)
		}
		slot := ResponsesLayoutSlot{Original: item}
		if len(produced) > 0 {
			slot.CoreID = stringPtr(produced[0])
		}
		if len(produced) > 1 {
			slot.CoreIDs = produced
		}
		projection.Layout = append(projection.Layout, slot)
		idx++
	}
	return projection
}

func wireItoa(value int) string {
	return strconv.Itoa(value)
}

func coreTextValue(message CoreMessage) string {
	if message.Text == nil {
		return ""
	}
	return *message.Text
}

func coreStringEqual(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func responsesPatchTextParts(parts []any, text string) []any {
	textIndexes := make([]int, 0, len(parts))
	for index, part := range parts {
		partType, _ := wireGetString(part, "type")
		if partType == "input_text" || partType == "output_text" {
			textIndexes = append(textIndexes, index)
		}
	}
	if len(textIndexes) == 0 {
		out := make([]any, 0, len(parts)+1)
		out = append(out, wireObjectOf("type", "input_text", "text", text))
		out = append(out, parts...)
		return out
	}
	first := textIndexes[0]
	remaining := make(map[int]struct{}, len(textIndexes)-1)
	for _, index := range textIndexes[1:] {
		remaining[index] = struct{}{}
	}
	out := make([]any, 0, len(parts))
	for index, part := range parts {
		if part == nil {
			continue
		}
		if _, drop := remaining[index]; drop {
			continue
		}
		if index == first {
			block := wireOrderedObject(part)
			if block == nil {
				block = newJSObject()
			}
			block.set("text", text)
			out = append(out, block)
			continue
		}
		out = append(out, part)
	}
	return out
}

func responsesPatchOriginalItem(original any, source CoreMessage, next CoreMessage) any {
	if coreStringEqual(source.Text, next.Text) &&
		coreStringEqual(source.ToolName, next.ToolName) &&
		coreStringEqual(source.ToolCallID, next.ToolCallID) &&
		source.Role == next.Role &&
		source.ContentType == next.ContentType {
		return original
	}
	itemType, _ := wireGetString(original, "type")
	switch itemType {
	case "message":
		content := wireGet(original, "content")
		var patched any
		if _, ok := content.(string); ok {
			patched = coreTextValue(next)
		} else {
			parts, _ := wireArrayItems(content)
			patched = &jsArray{items: responsesPatchTextParts(parts, coreTextValue(next))}
		}
		message := wireOrderedObject(original)
		if message == nil {
			message = newJSObject()
		}
		message.set("content", patched)
		return message
	case "function_call":
		name := "unknown"
		if next.ToolName != nil {
			name = *next.ToolName
		} else {
			originalName := wireGet(original, "name")
			if originalName != nil {
				name = jsStringValue(originalName)
			}
		}
		callID := ""
		if next.ToolCallID != nil {
			callID = *next.ToolCallID
		} else {
			if originalCallID := wireGet(original, "call_id"); originalCallID != nil {
				callID = jsStringValue(originalCallID)
			}
		}
		message := wireOrderedObject(original)
		if message == nil {
			message = newJSObject()
		}
		message.set("name", name)
		message.set("call_id", callID)
		message.set("arguments", ProtocolPayloadText(next))
		return message
	case "function_call_output":
		callID := ""
		if next.ToolCallID != nil {
			callID = *next.ToolCallID
		} else {
			if originalCallID := wireGet(original, "call_id"); originalCallID != nil {
				callID = jsStringValue(originalCallID)
			}
		}
		message := wireOrderedObject(original)
		if message == nil {
			message = newJSObject()
		}
		message.set("call_id", callID)
		message.set("output", ProtocolPayloadText(next))
		return message
	}
	return original
}

// PatchResponsesInput mirrors patchResponsesInput: rebuild the input item array
// from a projection and the kernel's (possibly compressed) message list.
func PatchResponsesInput(projection ResponsesProjection, messages []CoreMessage) any {
	if projection.StringInput != nil {
		var original *CoreMessage
		for index := range projection.Msgs {
			if projection.Msgs[index].ID == projection.StringInput.CoreID {
				original = &projection.Msgs[index]
				break
			}
		}
		var next *CoreMessage
		for index := range messages {
			if messages[index].ID == projection.StringInput.CoreID {
				next = &messages[index]
				break
			}
		}
		if original != nil && next != nil && len(messages) == 1 &&
			next.Role == RoleUser && next.ContentType == ContentTypeText {
			if coreStringEqual(next.Text, original.Text) {
				return projection.StringInput.Original
			}
			return coreTextValue(*next)
		}
		return CoreToResponses(messages, projection.CustomToolCallIDs)
	}
	sourceByID := make(map[string]CoreMessage, len(projection.Msgs))
	for _, message := range projection.Msgs {
		sourceByID[message.ID] = message
	}
	nextByID := make(map[string]CoreMessage, len(messages))
	for _, message := range messages {
		nextByID[message.ID] = message
	}
	slotByID := make(map[string]int, len(projection.Layout))
	for index, slot := range projection.Layout {
		if slot.CoreID != nil {
			slotByID[*slot.CoreID] = index
		}
	}
	insertions := map[int][]any{}
	for index, message := range messages {
		if _, ok := sourceByID[message.ID]; ok {
			continue
		}
		target := len(projection.Layout)
		for nextIndex := index + 1; nextIndex < len(messages); nextIndex++ {
			if slot, ok := slotByID[messages[nextIndex].ID]; ok {
				target = slot
				break
			}
		}
		generated := CoreToResponses([]CoreMessage{message}, projection.CustomToolCallIDs)
		if len(generated) > 0 {
			insertions[target] = append(insertions[target], generated...)
		}
	}
	out := make([]any, 0, len(projection.Layout))
	for index, slot := range projection.Layout {
		out = append(out, insertions[index]...)
		if len(slot.CoreIDs) > 1 {
			type entry struct {
				core    CoreMessage
				hasCore bool
				next    CoreMessage
				hasNext bool
			}
			entries := make([]entry, 0, len(slot.CoreIDs))
			allAbsent := true
			for _, id := range slot.CoreIDs {
				core, hasCore := sourceByID[id]
				next, hasNext := nextByID[id]
				if hasNext {
					allAbsent = false
				}
				entries = append(entries, entry{core: core, hasCore: hasCore, next: next, hasNext: hasNext})
			}
			if allAbsent {
				continue
			}
			original := slot.Original
			allSurvive := true
			changed := false
			for _, item := range entries {
				if !item.hasNext {
					allSurvive = false
				}
				if item.hasCore && item.hasNext && coreTextValue(item.core) != coreTextValue(item.next) {
					changed = true
				}
			}
			if allSurvive && !changed {
				out = append(out, slot.Original)
				continue
			}
			imageParts := make([]any, 0)
			if content, ok := wireArrayItems(wireGet(original, "content")); ok {
				for _, part := range content {
					if partType, _ := wireGetString(part, "type"); partType == "input_image" {
						imageParts = append(imageParts, part)
					}
				}
			}
			imageIndex := 0
			parts := make([]any, 0, len(entries))
			for _, item := range entries {
				if !item.hasNext {
					continue
				}
				if item.hasCore && item.core.ImagePart != nil && *item.core.ImagePart ||
					coreTextValue(item.next) == CanonicalImageText {
					if imageIndex < len(imageParts) {
						parts = append(parts, imageParts[imageIndex])
					}
					imageIndex++
				} else if coreTextValue(item.next) != "" {
					parts = append(parts, wireObjectOf("type", "input_text", "text", coreTextValue(item.next)))
				}
			}
			if len(parts) > 0 {
				message := wireOrderedObject(original)
				if message == nil {
					message = newJSObject()
				}
				message.set("content", &jsArray{items: parts})
				out = append(out, message)
			}
			continue
		}
		if slot.CoreID == nil {
			out = append(out, slot.Original)
			continue
		}
		source, hasSource := sourceByID[*slot.CoreID]
		next, hasNext := nextByID[*slot.CoreID]
		if hasSource && hasNext {
			out = append(out, responsesPatchOriginalItem(slot.Original, source, next))
		}
	}
	out = append(out, insertions[len(projection.Layout)]...)
	return out
}

// CoreToResponses mirrors coreToResponses: rebuild the Responses input items.
func CoreToResponses(messages []CoreMessage, customToolCallIDs map[string]struct{}) []any {
	if customToolCallIDs == nil {
		customToolCallIDs = map[string]struct{}{}
	}
	out := make([]any, 0, len(messages))
	userRun := make([]CoreMessage, 0, 2)
	flushUserRun := func(run []CoreMessage) {
		if len(run) == 0 {
			return
		}
		if len(run) == 1 {
			message := run[0]
			raw := message.RawResponsesItem
			rawMessage := raw
			if rawType, _ := wireGetString(raw, "type"); rawType != "message" {
				rawMessage = nil
			}
			if rawMessage != nil && responsesUserDisplayText(
				wireGet(rawMessage, "content"),
				responsesMessageContent(wireGet(rawMessage, "content")),
			) == coreTextValue(message) {
				out = append(out, rawMessage)
				return
			}
			isImage := message.ImagePart != nil && *message.ImagePart || coreTextValue(message) == CanonicalImageText
			if isImage && rawMessage != nil {
				if content, ok := wireArrayItems(wireGet(rawMessage, "content")); ok {
					imageParts := make([]any, 0, len(content))
					for _, part := range content {
						if partType, _ := wireGetString(part, "type"); partType == "input_image" {
							imageParts = append(imageParts, part)
						}
					}
					out = append(out, wireObjectOf("type", "message", "role", "user", "content", &jsArray{items: imageParts}))
					return
				}
			}
			out = append(out, wireObjectOf("type", "message", "role", "user", "content", coreTextValue(message)))
			return
		}
		var rawCarrier *CoreMessage
		for index := range run {
			if run[index].RawResponsesItem != nil {
				rawCarrier = &run[index]
				break
			}
		}
		var rawItem any
		if rawCarrier != nil {
			rawItem = rawCarrier.RawResponsesItem
		}
		var rawMessage any
		if rawType, _ := wireGetString(rawItem, "type"); rawType == "message" {
			rawMessage = rawItem
		}
		var rawContent []any
		hasRawContent := false
		if rawMessage != nil {
			rawContent, hasRawContent = wireArrayItems(wireGet(rawMessage, "content"))
		}
		if hasRawContent && len(rawContent) == len(run) {
			out = append(out, rawMessage)
			return
		}
		imageParts := make([]any, 0)
		if hasRawContent {
			for _, part := range rawContent {
				if partType, _ := wireGetString(part, "type"); partType == "input_image" {
					imageParts = append(imageParts, part)
				}
			}
		}
		imageIndex := 0
		parts := make([]any, 0, len(run))
		for _, message := range run {
			isImage := message.ImagePart != nil && *message.ImagePart
			if isImage && message.RawResponsesItem != nil {
				if imageIndex < len(imageParts) {
					parts = append(parts, imageParts[imageIndex])
				}
				imageIndex++
			} else if coreTextValue(message) != "" {
				parts = append(parts, wireObjectOf("type", "input_text", "text", coreTextValue(message)))
			}
		}
		var content any = ""
		if len(parts) > 0 {
			content = &jsArray{items: parts}
		}
		out = append(out, wireObjectOf("type", "message", "role", "user", "content", content))
	}
	for _, message := range messages {
		if message.Role == RoleUser {
			userRun = append(userRun, message)
			continue
		}
		flushUserRun(userRun)
		userRun = userRun[:0]
		raw := message.RawResponsesItem
		switch message.Role {
		case RoleSystem:
			rawMessage := raw
			rawType, hasRawType := wireGetString(raw, "type")
			if hasRawType && rawType != "message" {
				rawMessage = nil
			}
			rawRole, _ := wireGetString(rawMessage, "role")
			isSysDevRaw := rawMessage != nil && (!hasRawType || rawType == "message") &&
				(rawRole == "system" || rawRole == "developer")
			if isSysDevRaw {
				rawContent := wireGet(rawMessage, "content")
				if coreTextValue(message) != responsesTextOf(rawContent) && responsesIsPlainContent(rawContent) {
					var content any = coreTextValue(message)
					if _, ok := rawContent.(string); !ok {
						content = &jsArray{items: []any{wireObjectOf("type", "input_text", "text", coreTextValue(message))}}
					}
					out = append(out, wireObjectOf("type", "message", "role", rawRole, "content", content))
				} else {
					out = append(out, rawMessage)
				}
			} else {
				out = append(out, wireObjectOf("type", "message", "role", "developer", "content", coreTextValue(message)))
			}
		case RoleAssistant:
			switch message.ContentType {
			case ContentTypeText:
				out = append(out, wireObjectOf("type", "message", "role", "assistant", "content", coreTextValue(message)))
			case ContentTypeToolCall:
				callID := "call_" + message.ID
				if message.ToolCallID != nil {
					callID = *message.ToolCallID
				}
				name := "unknown"
				if message.ToolName != nil {
					name = *message.ToolName
				}
				if _, custom := customToolCallIDs[callID]; custom {
					out = append(out, wireObjectOf(
						"type", "custom_tool_call",
						"call_id", callID,
						"name", name,
						"input", ProtocolPayloadText(message),
						"status", "completed",
					))
				} else {
					out = append(out, wireObjectOf(
						"type", "function_call",
						"call_id", callID,
						"name", name,
						"arguments", ProtocolPayloadText(message),
					))
				}
			case ContentTypeReasoning:
				if raw != nil {
					out = append(out, raw)
				}
			}
		case RoleTool:
			callID := ""
			if message.ToolCallID != nil {
				callID = *message.ToolCallID
			}
			if _, custom := customToolCallIDs[callID]; custom {
				out = append(out, wireObjectOf(
					"type", "custom_tool_call_output",
					"call_id", callID,
					"output", ProtocolPayloadText(message),
				))
			} else {
				out = append(out, wireObjectOf(
					"type", "function_call_output",
					"call_id", callID,
					"output", ProtocolPayloadText(message),
				))
			}
		}
	}
	flushUserRun(userRun)
	return out
}

// InjectResponsesDeveloperMessage mirrors injectResponsesDeveloperMessage.
// role "" means the historical "developer".
func InjectResponsesDeveloperMessage(input any, content string, role string) []any {
	if role == "" {
		role = "developer"
	}
	var items []any
	if text, ok := input.(string); ok {
		items = []any{wireObjectOf("type", "message", "role", "user", "content", text)}
	} else if existing, ok := wireArrayItems(input); ok {
		items = append([]any{}, existing...)
	} else {
		items = []any{}
	}
	index := 0
	for index < len(items) {
		if itemType, _ := wireGetString(items[index], "type"); itemType != "additional_tools" {
			break
		}
		index++
	}
	out := make([]any, 0, len(items)+1)
	out = append(out, items[:index]...)
	out = append(out, wireObjectOf("type", "message", "role", role, "content", content))
	out = append(out, items[index:]...)
	return out
}

// ConversationIdentityResponses mirrors conversationIdentityResponses.
func ConversationIdentityResponses(body any, headerValue string) ConversationIdentity {
	if headerValue != "" && trimJSSpace(headerValue) != "" {
		return ConversationIdentity{
			Value:          trimJSSpace(headerValue),
			Source:         IdentitySourceHeader,
			ClientProvided: true,
		}
	}
	if sessionID, ok := wireGetString(body, "session_id"); ok && trimJSSpace(sessionID) != "" {
		return ConversationIdentity{
			Value:          trimJSSpace(sessionID),
			Source:         IdentitySourceBodySession,
			ClientProvided: true,
		}
	}
	if metadataSession, ok := wireGetString(wireGet(body, "metadata"), "session_id"); ok && trimJSSpace(metadataSession) != "" {
		return ConversationIdentity{
			Value:          trimJSSpace(metadataSession),
			Source:         IdentitySourceMetadataSession,
			ClientProvided: true,
		}
	}
	if previousResponse, ok := wireGetString(body, "previous_response_id"); ok && trimJSSpace(previousResponse) != "" {
		return ConversationIdentity{
			Value:          trimJSSpace(previousResponse),
			Source:         IdentitySourcePreviousResponse,
			ClientProvided: false,
		}
	}
	value := wireGet(body, "input")
	if value == nil {
		value = &jsArray{items: []any{}}
	}
	return ConversationIdentity{
		Value:          HashID(stringifyJSJSON(value)),
		Source:         IdentitySourceContentFingerprint,
		ClientProvided: false,
	}
}

// ConversationSignalResponses mirrors conversationSignalResponses.
func ConversationSignalResponses(body any, headerValue string) string {
	return ConversationIdentityResponses(body, headerValue).Value
}

// SubagentNamespaces mirrors the SubagentNamespaces interface: the anchor map is
// per-conversation mutable state owned by the host.
type SubagentNamespaces struct {
	anchors map[string]string
}

// CreateSubagentNamespaces returns an empty namespace store. Keep one instance
// for the process lifetime (or persist it alongside the session store).
func CreateSubagentNamespaces() *SubagentNamespaces {
	return &SubagentNamespaces{anchors: map[string]string{}}
}

// NamespaceFor resolves the compression-state namespace for a request: the
// identity itself for the anchored (main) instructions, `identity|sub:<fp>` for
// any other instructions value. First-seen instructions anchor.
func (namespaces *SubagentNamespaces) NamespaceFor(identityValue string, instructions any) string {
	text, ok := instructions.(string)
	if !ok || trimJSSpace(text) == "" {
		return identityValue
	}
	fingerprint := HashID(text)
	if namespaces.anchors == nil {
		namespaces.anchors = map[string]string{}
	}
	anchor, exists := namespaces.anchors[identityValue]
	if !exists {
		namespaces.anchors[identityValue] = fingerprint
		return identityValue
	}
	if anchor == fingerprint {
		return identityValue
	}
	return identityValue + "|sub:" + fingerprint
}

// defaultSubagentNamespaces is the convenience singleton for single-process
// proxies that do not manage per-session state themselves.
var defaultSubagentNamespaces = CreateSubagentNamespaces()

// SubagentNamespace mirrors subagentNamespace on the singleton store.
func SubagentNamespace(identityValue string, instructions any) string {
	return defaultSubagentNamespaces.NamespaceFor(identityValue, instructions)
}
