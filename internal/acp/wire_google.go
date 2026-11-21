package acp

import (
	"regexp"
	"strings"
)

// This file ports kernel/src/wire/google.ts: the Gemini native wire codec.
// Gemini verifies what it sent (thought signatures, functionCall ids, part
// shapes), so parts the core does not model ride verbatim in
// CoreMessage.RawGoogleParts; Gemini also rejects non-alternating roles, so the
// reverse mapping merges runs of same-side cores into one content.

// GoogleFlat is the result of GoogleToCore.
type GoogleFlat struct {
	Msgs       []CoreMessage
	SystemText string
}

// GoogleSystemText mirrors googleSystemText: the hoisted system dimension.
func GoogleSystemText(body any) string {
	parts, ok := wireArrayItems(wireGet(wireGet(body, "systemInstruction"), "parts"))
	if !ok {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if text, ok := wireGetString(part, "text"); ok && text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// GoogleToCore mirrors googleToCore.
func GoogleToCore(body any) GoogleFlat {
	flat := GoogleFlat{Msgs: []CoreMessage{}}
	clusters := NewClusterCounter()
	// name -> toolCallIds of calls not yet answered, in wire order. A
	// functionResponse without an id pairs with the EARLIEST unmatched call of
	// the same name.
	unmatchedCalls := map[string][]string{}
	contents, _ := wireArrayItems(wireGet(body, "contents"))
	for contentIndex, content := range contents {
		before := len(flat.Msgs)
		parts, _ := wireArrayItems(wireGet(content, "parts"))
		role, _ := wireGetString(content, "role")
		isModel := role == "model"
		coreRole := MessageRole(RoleUser)
		if isModel {
			coreRole = RoleAssistant
		}

		// 1. Tool results first: their cores precede the content's own core.
		for _, part := range parts {
			functionResponse := wireGet(part, "functionResponse")
			name, hasName := wireGetString(functionResponse, "name")
			if functionResponse == nil || !hasName {
				continue
			}
			response := wireGet(functionResponse, "response")
			if response == nil {
				response = newJSObject()
			}
			text := ""
			if wireIsJSONObject(response) && !wireIsArray(response) {
				keys := wireKeys(response)
				if len(keys) == 1 && keys[0] == "output" {
					if output, ok := wireGetString(response, "output"); ok {
						text = output
					} else {
						text = googleJSONText(response)
					}
				} else {
					text = googleJSONText(response)
				}
			} else {
				text = googleJSONText(response)
			}
			wireID, hasWireID := wireGetString(functionResponse, "id")
			queue := unmatchedCalls[name]
			paired := ""
			hasPaired := false
			if hasWireID {
				for index, candidate := range queue {
					if candidate == wireID {
						unmatchedCalls[name] = append(queue[:index], queue[index+1:]...)
						break
					}
				}
			} else if len(queue) > 0 {
				paired = queue[0]
				hasPaired = true
				unmatchedCalls[name] = queue[1:]
			}
			base := DeriveCanonicalMessageID("tool", "tool-result", text, CanonicalMessageIDOptions{
				ToolName: &name,
			})
			id := clusters.Next(base)
			callID := id
			if hasWireID {
				callID = wireID
			} else if hasPaired {
				callID = paired
			}
			flat.Msgs = append(flat.Msgs, CoreMessage{
				ID:             id,
				Role:           RoleTool,
				ContentType:    ContentTypeToolResult,
				ToolName:       stringPtr(name),
				ToolCallID:     stringPtr(callID),
				Text:           stringPtr(text),
				RawGoogleParts: []any{part},
			})
		}

		// 2. Thinking parts.
		for _, part := range parts {
			if !wireGetBool(part, "thought") {
				continue
			}
			text, ok := wireGetString(part, "text")
			if !ok {
				continue
			}
			core := CoreMessage{
				ID:             clusters.Next(DeriveCanonicalMessageID("assistant", "reasoning", text, CanonicalMessageIDOptions{})),
				Role:           RoleAssistant,
				ContentType:    ContentTypeReasoning,
				Text:           stringPtr(text),
				RawGoogleParts: []any{part},
			}
			if signature, ok := wireGetString(part, "thoughtSignature"); ok {
				core.GoogleThoughtSignature = stringPtr(signature)
			}
			flat.Msgs = append(flat.Msgs, core)
		}

		rest := make([]any, 0, len(parts))
		for _, part := range parts {
			if googleIsContentPart(part) {
				rest = append(rest, part)
			}
		}
		// 3. The content's own text/media cores — one core per content part.
		lastTextCore := -1
		leftover := make([]any, 0)
		for _, part := range rest {
			text, hasText := wireGetString(part, "text")
			if hasText && !wireGetBool(part, "thought") {
				core := CoreMessage{
					ID:             clusters.Next(DeriveCanonicalMessageID(string(coreRole), "text", text, CanonicalMessageIDOptions{})),
					Role:           coreRole,
					ContentType:    ContentTypeText,
					Text:           stringPtr(text),
					RawGoogleParts: []any{part},
				}
				if signature, ok := wireGetString(part, "thoughtSignature"); ok {
					core.GoogleThoughtSignature = stringPtr(signature)
				}
				flat.Msgs = append(flat.Msgs, core)
				lastTextCore = len(flat.Msgs) - 1
				continue
			}
			inline := wireGet(part, "inlineData")
			mimeType, hasMime := wireGetString(inline, "mimeType")
			data, hasData := wireGetString(inline, "data")
			if hasMime && hasData {
				fingerprint := ImageMediaFingerprint(data)
				flat.Msgs = append(flat.Msgs, CoreMessage{
					ID:             clusters.Next(DeriveCanonicalMessageID(string(coreRole), "text", CanonicalImageText, CanonicalMessageIDOptions{MediaFingerprint: &fingerprint})),
					Role:           coreRole,
					ContentType:    ContentTypeText,
					Text:           stringPtr(CanonicalImageText),
					ImagePart:      boolPtr(true),
					ImageMediaType: stringPtr(mimeType),
					ImageBase64:    stringPtr(data),
					RawGoogleParts: []any{part},
				})
				continue
			}
			// Other opaque content parts (fileData, executableCode, …) attach
			// to the PRECEDING text core's raw sidecar so the verbatim rebuild
			// keeps them in place.
			if lastTextCore >= 0 {
				flat.Msgs[lastTextCore].RawGoogleParts = append(flat.Msgs[lastTextCore].RawGoogleParts, part)
			} else {
				leftover = append(leftover, part)
			}
		}
		if len(leftover) > 0 {
			textParts := googleTextPartsOf(leftover)
			texts := make([]string, len(textParts))
			for index, part := range textParts {
				texts[index], _ = wireGetString(part, "text")
			}
			text := strings.Join(texts, "\n")
			flat.Msgs = append(flat.Msgs, CoreMessage{
				ID:             clusters.Next(DeriveCanonicalMessageID(string(coreRole), "text", text, CanonicalMessageIDOptions{})),
				Role:           coreRole,
				ContentType:    ContentTypeText,
				Text:           stringPtr(text),
				RawGoogleParts: leftover,
			})
		}

		// 4. Function calls last, so a call core sits immediately before the
		// tool-result cores that answer it.
		for _, part := range parts {
			functionCall := wireGet(part, "functionCall")
			name, hasName := wireGetString(functionCall, "name")
			if functionCall == nil || !hasName {
				continue
			}
			args := wireGet(functionCall, "args")
			if args == nil {
				args = newJSObject()
			}
			text := googleJSONText(args)
			wireID, hasWireID := wireGetString(functionCall, "id")
			base := DeriveCanonicalMessageID("assistant", "tool-call", CanonicalToolArgs(text), CanonicalMessageIDOptions{
				ToolName: &name,
			})
			id := clusters.Next(base)
			callID := id
			if hasWireID {
				callID = wireID
			}
			unmatchedCalls[name] = append(unmatchedCalls[name], callID)
			core := CoreMessage{
				ID:             id,
				Role:           RoleAssistant,
				ContentType:    ContentTypeToolCall,
				ToolName:       stringPtr(name),
				ToolCallID:     stringPtr(callID),
				Text:           stringPtr(text),
				RawGoogleParts: []any{part},
			}
			if signature, ok := wireGetString(part, "thoughtSignature"); ok {
				core.GoogleThoughtSignature = stringPtr(signature)
			}
			flat.Msgs = append(flat.Msgs, core)
		}
		for index := before; index < len(flat.Msgs); index++ {
			flat.Msgs[index].WireIndex = intPtr(contentIndex)
		}
	}
	flat.SystemText = GoogleSystemText(body)
	return flat
}

// claudeWireModel mirrors CLAUDE_WIRE_MODEL (#5390): Claude-family backends
// behind Google's wire need responses-first part order.
var claudeWireModel = regexp.MustCompile(`(?i)claude`)

// NormalizeGoogleUserPartOrder mirrors normalizeGoogleUserPartOrder (#3159,
// #5390): stable-partition unsigned non-thought plain text ahead of every
// non-text part when a movable text part trails a functionResponse; otherwise
// return the input untouched so already-safe shapes stay byte-identical.
func NormalizeGoogleUserPartOrder(parts []any, model string) []any {
	if model != "" && claudeWireModel.MatchString(model) {
		return parts
	}
	firstFunctionResponse := -1
	for index, part := range parts {
		if wireHas(part, "functionResponse") {
			firstFunctionResponse = index
			break
		}
	}
	if firstFunctionResponse == -1 {
		return parts
	}
	movable := func(part any) bool {
		if _, ok := wireGetString(part, "text"); !ok {
			return false
		}
		if wireGetBool(part, "thought") {
			return false
		}
		if _, ok := wireGetString(part, "thoughtSignature"); ok {
			return false
		}
		return true
	}
	reorder := false
	for index := firstFunctionResponse; index < len(parts); index++ {
		if movable(parts[index]) {
			reorder = true
			break
		}
	}
	if !reorder {
		return parts
	}
	moved := make([]any, 0, len(parts))
	rest := make([]any, 0, len(parts))
	for _, part := range parts {
		if movable(part) {
			moved = append(moved, part)
		} else {
			rest = append(rest, part)
		}
	}
	return append(moved, rest...)
}

// CoreToGoogle mirrors coreToGoogle. Runs of same-side cores are merged into
// ONE content (Gemini rejects non-alternating roles): an assistant run becomes
// one `{"role":"model"}` content ordered reasoning, text, tool-call; a
// user-side run becomes one `{"role":"user"}` content normalized by
// NormalizeGoogleUserPartOrder.
func CoreToGoogle(messages []CoreMessage, model string) []any {
	out := make([]any, 0, len(messages))
	var modelRun struct {
		reasoning []any
		text      []any
		calls     []any
	}
	modelActive := false
	var userRun struct {
		responses []any
		content   []any
	}
	userActive := false
	flushModel := func() {
		if !modelActive {
			return
		}
		parts := make([]any, 0, len(modelRun.reasoning)+len(modelRun.text)+len(modelRun.calls))
		parts = append(parts, modelRun.reasoning...)
		parts = append(parts, modelRun.text...)
		parts = append(parts, modelRun.calls...)
		modelActive = false
		modelRun = struct {
			reasoning []any
			text      []any
			calls     []any
		}{}
		if len(parts) > 0 {
			out = append(out, wireObjectOf("role", "model", "parts", &jsArray{items: parts}))
		}
	}
	flushUser := func() {
		if !userActive {
			return
		}
		parts := make([]any, 0, len(userRun.responses)+len(userRun.content))
		parts = append(parts, userRun.responses...)
		parts = append(parts, userRun.content...)
		userActive = false
		userRun = struct {
			responses []any
			content   []any
		}{}
		parts = NormalizeGoogleUserPartOrder(parts, model)
		if len(parts) > 0 {
			out = append(out, wireObjectOf("role", "user", "parts", &jsArray{items: parts}))
		}
	}
	for _, message := range messages {
		if message.Role == RoleAssistant {
			flushUser()
			if !modelActive {
				modelActive = true
			}
			switch message.ContentType {
			case ContentTypeReasoning:
				modelRun.reasoning = append(modelRun.reasoning, googleReasoningPart(message))
			case ContentTypeToolCall:
				modelRun.calls = append(modelRun.calls, googleToolCallPart(message))
			default:
				modelRun.text = append(modelRun.text, googleContentParts(message)...)
			}
		} else {
			flushModel()
			if !userActive {
				userActive = true
			}
			if message.Role == RoleTool || message.ContentType == ContentTypeToolResult {
				userRun.responses = append(userRun.responses, googleToolResultParts(message)...)
			} else {
				userRun.content = append(userRun.content, googleContentParts(message)...)
			}
		}
	}
	flushModel()
	flushUser()
	return out
}

// InjectGoogleSystem mirrors injectGoogleSystem: prepend the text to the
// leading user content, or create one.
func InjectGoogleSystem(contents []any, parts []string) []any {
	if len(parts) == 0 {
		return contents
	}
	extra := strings.Join(parts, "\n\n")
	var head any
	if len(contents) > 0 {
		head = contents[0]
	}
	if head != nil {
		if role, _ := wireGetString(head, "role"); role == "user" {
			headObject := wireOrderedObject(head)
			existing, _ := wireArrayItems(wireGet(headObject, "parts"))
			prefixed := make([]any, 0, len(existing)+1)
			prefixed = append(prefixed, wireObjectOf("text", extra))
			prefixed = append(prefixed, existing...)
			headObject.set("parts", &jsArray{items: prefixed})
			out := make([]any, 0, len(contents))
			out = append(out, headObject)
			out = append(out, contents[1:]...)
			return out
		}
	}
	out := make([]any, 0, len(contents)+1)
	out = append(out, wireObjectOf("role", "user", "parts", &jsArray{items: []any{wireObjectOf("text", extra)}}))
	out = append(out, contents...)
	return out
}

// ConversationSignalGoogle mirrors conversationSignalGoogle.
func ConversationSignalGoogle(body any, headerValue string) string {
	if headerValue != "" && trimJSSpace(headerValue) != "" {
		return trimJSSpace(headerValue)
	}
	contents, _ := wireArrayItems(wireGet(body, "contents"))
	found := false
	var firstUser any
	for _, content := range contents {
		if role, _ := wireGetString(content, "role"); role != "model" {
			firstUser = content
			found = true
			break
		}
	}
	if !found {
		return HashID("default")
	}
	parts, _ := wireArrayItems(wireGet(firstUser, "parts"))
	texts := make([]string, len(parts))
	for index, part := range parts {
		texts[index], _ = wireGetString(part, "text")
	}
	return HashID(strings.Join(texts, "\n"))
}

func googleReasoningPart(message CoreMessage) any {
	text := ProtocolPayloadText(message)
	raw := googleRawParts(message)
	if len(raw) > 0 {
		part := wireOrderedObject(raw[0])
		part.set("text", text)
		part.set("thought", true)
		return part
	}
	part := wireObjectOf("text", text, "thought", true)
	if message.GoogleThoughtSignature != nil {
		part.set("thoughtSignature", *message.GoogleThoughtSignature)
	}
	return part
}

func googleToolCallPart(message CoreMessage) any {
	raw := googleRawParts(message)
	if len(raw) > 0 {
		if wireGet(raw[0], "functionCall") != nil {
			return raw[0]
		}
	}
	functionCall := wireObjectOf("name", coreStringValue(message.ToolName, "unknown"), "args", googleJSONValue(ProtocolPayloadText(message)))
	if message.ToolCallID != nil && *message.ToolCallID != "" {
		functionCall.set("id", *message.ToolCallID)
	}
	part := wireObjectOf("functionCall", functionCall)
	if message.GoogleThoughtSignature != nil {
		part.set("thoughtSignature", *message.GoogleThoughtSignature)
	}
	return part
}

func googleToolResultParts(message CoreMessage) []any {
	raw := googleRawParts(message)
	allFunctionResponse := len(raw) > 0
	for _, part := range raw {
		if !jsTruthy(wireGet(part, "functionResponse")) {
			allFunctionResponse = false
			break
		}
	}
	if allFunctionResponse {
		return raw
	}
	functionResponse := wireObjectOf(
		"name", coreStringValue(message.ToolName, "unknown"),
		"response", googleJSONValue(ProtocolPayloadText(message)),
	)
	if message.ToolCallID != nil && *message.ToolCallID != "" {
		functionResponse.set("id", *message.ToolCallID)
	}
	return []any{wireObjectOf("functionResponse", functionResponse)}
}

// googleContentParts: parts for a text/media core. Raw parts are preferred
// verbatim EXCEPT where they carry the text the kernel owns.
func googleContentParts(message CoreMessage) []any {
	text := coreTextValue(message)
	raw := googleRawParts(message)
	includeText := text != "" && text != CanonicalImageText && !coreIsImagePart(message)
	textPart := func() any {
		part := wireObjectOf("text", text)
		if message.GoogleThoughtSignature != nil {
			part.set("thoughtSignature", *message.GoogleThoughtSignature)
		}
		return part
	}
	if len(raw) == 0 {
		parts := make([]any, 0, 2)
		if includeText {
			parts = append(parts, textPart())
		}
		// The image sidecars are separate from the raw parts, so an image
		// survives even a core that lost its raw array (rebased/persisted).
		if message.ImageBase64 != nil && message.ImageMediaType != nil &&
			*message.ImageBase64 != "" && *message.ImageMediaType != "" {
			parts = append(parts, wireObjectOf(
				"inlineData", wireObjectOf("mimeType", *message.ImageMediaType, "data", *message.ImageBase64),
			))
		}
		return parts
	}
	rawTexts := googleTextPartsOf(raw)
	rawJoined := make([]string, len(rawTexts))
	for index, part := range rawTexts {
		rawJoined[index], _ = wireGetString(part, "text")
	}
	if strings.Join(rawJoined, "\n") == text {
		return raw
	}
	parts := make([]any, 0, len(raw)+1)
	if includeText {
		parts = append(parts, textPart())
	}
	for _, part := range raw {
		keep := true
		for _, rawText := range rawTexts {
			if part == rawText {
				keep = false
				break
			}
		}
		if keep {
			parts = append(parts, part)
		}
	}
	return parts
}

func googleRawParts(message CoreMessage) []any {
	parts := make([]any, 0, len(message.RawGoogleParts))
	for _, item := range message.RawGoogleParts {
		if !wireIsJSONObject(item) {
			continue
		}
		if object := wireOrderedObject(item); object != nil {
			parts = append(parts, object)
		}
	}
	return parts
}

// googleTextPartsOf: the parts whose text the core projects into
// CoreMessage.Text.
func googleTextPartsOf(parts []any) []any {
	textParts := make([]any, 0, len(parts))
	for _, part := range parts {
		if _, ok := wireGetString(part, "text"); !ok {
			continue
		}
		if wireGetBool(part, "thought") {
			continue
		}
		textParts = append(textParts, part)
	}
	return textParts
}

// googleIsContentPart: everything that is not a tool pair member or a thinking
// part with text.
func googleIsContentPart(part any) bool {
	if wireHas(part, "functionCall") || wireHas(part, "functionResponse") {
		return false
	}
	if wireGetBool(part, "thought") {
		if _, ok := wireGetString(part, "text"); ok {
			return false
		}
	}
	return true
}

// googleJSONText mirrors jsonText: JSON.stringify(value) ?? "".
func googleJSONText(value any) string {
	return stringifyJSJSON(value)
}

// googleJSONValue mirrors jsonValue: parse the core text back into a JSON
// value; unparseable text degrades to {output: text}.
func googleJSONValue(text string) any {
	if text == "" {
		return newJSObject()
	}
	parsed, ok := parseJSJSON(text)
	if !ok {
		return wireObjectOf("output", text)
	}
	if parsed == nil {
		return newJSObject()
	}
	return parsed
}

func coreStringValue(value *string, fallback string) string {
	if value == nil {
		return fallback
	}
	return *value
}
