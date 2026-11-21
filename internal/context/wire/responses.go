package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// responsesAdapter implements the OpenAI Responses dialect.
type responsesAdapter struct{}

// NewResponsesAdapter returns the OpenAI Responses adapter.
func NewResponsesAdapter() Adapter { return responsesAdapter{} }

func (responsesAdapter) Protocol() core.Protocol { return ProtocolOpenAIResponses }

// responsesEnvelope is the subset of POST /v1/responses the adapter inspects.
type responsesEnvelope struct {
	Model           string            `json:"model"`
	Input           json.RawMessage   `json:"input"`
	Instructions    json.RawMessage   `json:"instructions"`
	MaxOutputTokens *int64            `json:"max_output_tokens"`
	Stream          *bool             `json:"stream"`
	Tools           []json.RawMessage `json:"tools"`
}

// responsesItemEnvelope is one input[] item.
type responsesItemEnvelope struct {
	Type             string            `json:"type"`
	Role             string            `json:"role"`
	Content          json.RawMessage   `json:"content"`
	ID               string            `json:"id"`
	CallID           string            `json:"call_id"`
	Name             string            `json:"name"`
	Arguments        json.RawMessage   `json:"arguments"`
	Output           json.RawMessage   `json:"output"`
	Summary          []json.RawMessage `json:"summary"`
	EncryptedContent string            `json:"encrypted_content"`
	Status           string            `json:"status"`
}

// responsesToolEnvelope is one tools[] entry.
type responsesToolEnvelope struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Function    *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// ParseRequest flattens an OpenAI Responses request.
func (responsesAdapter) ParseRequest(body []byte) (*Request, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrMalformedRequest)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedRequest)
	}
	var env responsesEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedRequest, err)
	}
	req := &Request{
		Protocol: ProtocolOpenAIResponses,
		Model:    env.Model,
		Stream:   env.Stream != nil && *env.Stream,
		Original: append([]byte(nil), body...),
	}
	if env.MaxOutputTokens != nil {
		req.MaxTokens = *env.MaxOutputTokens
	}

	instructions, err := responsesInstructionsText(env.Instructions)
	if err != nil {
		return nil, err
	}
	systemParts := []string{instructions}

	input := bytes.TrimSpace(env.Input)
	switch {
	case len(input) == 0 || bytes.Equal(input, []byte("null")):
		// previous_response_id chaining may omit input; an empty context is
		// valid for parsing.
	case input[0] == '"':
		var text string
		if err := json.Unmarshal(input, &text); err != nil {
			return nil, fmt.Errorf("%w: input: %v", ErrMalformedRequest, err)
		}
		req.Messages = append(req.Messages, core.Message{
			Role:        "user",
			ContentType: "text",
			Text:        text,
			Meta:        map[string]string{MetaMsgIndex: "0", MetaContentString: "true", MetaOriginalText: text},
		})
	case input[0] == '[':
		var items []json.RawMessage
		if err := json.Unmarshal(input, &items); err != nil {
			return nil, fmt.Errorf("%w: input: %v", ErrMalformedRequest, err)
		}
		for i, raw := range items {
			msgs, sys, err := parseResponsesItem(raw, i)
			if err != nil {
				return nil, err
			}
			if sys != "" {
				systemParts = append(systemParts, sys)
			}
			req.Messages = append(req.Messages, msgs...)
		}
	default:
		return nil, fmt.Errorf("%w: input must be a string or an array", ErrMalformedRequest)
	}
	req.System = strings.Join(nonEmptyStrings(systemParts), "\n\n")

	for _, raw := range env.Tools {
		tool, ok, err := parseResponsesTool(raw)
		if err != nil {
			return nil, err
		}
		if ok {
			req.Tools = append(req.Tools, tool)
		}
	}
	return req, nil
}

// responsesInstructionsText flattens the instructions field, which is a string
// (or null) in the current API.
func responsesInstructionsText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] != '"' {
		return "", fmt.Errorf("%w: instructions must be a string", ErrMalformedRequest)
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return "", fmt.Errorf("%w: instructions: %v", ErrMalformedRequest, err)
	}
	return text, nil
}

// parseResponsesItem flattens one input item. System/developer messages are
// returned as system text; all other item types become core messages.
func parseResponsesItem(raw json.RawMessage, itemIndex int) ([]core.Message, string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, "", fmt.Errorf("%w: input item %d is null", ErrMalformedRequest, itemIndex)
	}
	var env responsesItemEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("%w: input item %d: %v", ErrMalformedRequest, itemIndex, err)
	}
	meta := map[string]string{MetaMsgIndex: strconv.Itoa(itemIndex)}
	if env.ID != "" {
		meta[MetaItemID] = env.ID
	}

	typ := env.Type
	if typ == "" {
		typ = "message"
	}
	switch typ {
	case "message":
		role := env.Role
		if role == "" {
			role = "user"
		}
		if role == "system" || role == "developer" {
			text, err := responsesContentText(env.Content)
			if err != nil {
				return nil, "", fmt.Errorf("%w: input item %d: %v", ErrMalformedRequest, itemIndex, err)
			}
			return nil, text, nil
		}
		if role == "tool" {
			text, err := responsesContentText(env.Content)
			if err != nil {
				return nil, "", fmt.Errorf("%w: input item %d: %v", ErrMalformedRequest, itemIndex, err)
			}
			msg := core.Message{
				Role:        "tool",
				ContentType: "tool-result",
				Text:        text,
				ToolCallID:  env.CallID,
				Meta:        meta,
			}
			msg.Meta[MetaRawBlock] = string(bytes.TrimSpace(raw))
			return []core.Message{msg}, "", nil
		}
		msgs, err := parseResponsesContentParts(env.Content, role, meta)
		if err != nil {
			return nil, "", fmt.Errorf("%w: input item %d: %v", ErrMalformedRequest, itemIndex, err)
		}
		if len(msgs) == 0 {
			msgs = []core.Message{{Role: role, ContentType: "text", Text: "", Meta: meta}}
		}
		return msgs, "", nil

	case "function_call":
		return []core.Message{{
			Role:        "assistant",
			ContentType: "tool-call",
			Text:        parseToolArguments(env.Arguments),
			ToolName:    env.Name,
			ToolCallID:  env.CallID,
			Meta:        withRaw(meta, raw),
		}}, "", nil

	case "function_call_output":
		output := responsesOutputText(env.Output)
		itemMeta := withRaw(meta, raw)
		itemMeta[MetaOriginalText] = output
		return []core.Message{{
			Role:        "tool",
			ContentType: "tool-result",
			Text:        output,
			ToolCallID:  env.CallID,
			Meta:        itemMeta,
		}}, "", nil

	case "reasoning":
		text := responsesReasoningText(env.Summary)
		msg := core.Message{
			Role:        "assistant",
			ContentType: "reasoning",
			Text:        text,
			Meta:        withRaw(meta, raw),
		}
		if env.EncryptedContent != "" {
			msg.Meta[MetaEncryptedContent] = env.EncryptedContent
		}
		return []core.Message{msg}, "", nil

	default:
		// item_reference, computer_call_output, local_shell_call, mcp_* and
		// future item types are opaque: replay the raw item on render.
		return []core.Message{{
			Role:        env.Role,
			ContentType: "text",
			Text:        "",
			Meta:        withRaw(meta, raw),
		}}, "", nil
	}
}

// withRaw attaches the raw item JSON to a Meta map.
func withRaw(meta map[string]string, raw json.RawMessage) map[string]string {
	out := cloneStringMap(meta)
	out[MetaRawBlock] = string(bytes.TrimSpace(raw))
	return out
}

// parseResponsesContentParts converts string-or-array message content into core
// messages.
func parseResponsesContentParts(raw json.RawMessage, role string, baseMeta map[string]string) ([]core.Message, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		meta := cloneStringMap(baseMeta)
		meta[MetaContentString] = "true"
		meta[MetaOriginalText] = text
		return []core.Message{{
			Role:        role,
			ContentType: "text",
			Text:        text,
			Meta:        meta,
		}}, nil
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, err
		}
		out := make([]core.Message, 0, len(parts))
		for partIndex, partRaw := range parts {
			part, err := decodeJSONObject(partRaw)
			if err != nil {
				return nil, fmt.Errorf("content part %d: %w", partIndex, err)
			}
			meta := cloneStringMap(baseMeta)
			meta[MetaBlockIndex] = strconv.Itoa(partIndex)
			meta[MetaRawBlock] = string(bytes.TrimSpace(partRaw))
			typ, _ := asString(part["type"])
			switch typ {
			case "input_text", "output_text", "text":
				text, _ := asString(part["text"])
				meta[MetaOriginalText] = text
				out = append(out, core.Message{
					Role:        role,
					ContentType: "text",
					Text:        text,
					Meta:        meta,
				})
			case "input_image":
				url, _ := asString(part["image_url"])
				if detail, _ := asString(part["detail"]); detail != "" {
					meta[MetaImageDetail] = detail
				}
				out = append(out, core.Message{
					Role:        role,
					ContentType: "image",
					Text:        url,
					Meta:        meta,
				})
			default:
				text := ""
				if t, ok := asString(part["text"]); ok {
					text = t
				}
				out = append(out, core.Message{
					Role:        role,
					ContentType: "text",
					Text:        text,
					Meta:        meta,
				})
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("content must be a string or an array")
	}
}

// responsesContentText flattens content for system/developer/tool messages.
func responsesContentText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", err
		}
		return text, nil
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", err
		}
		texts := make([]string, 0, len(parts))
		for _, partRaw := range parts {
			part, err := decodeJSONObject(partRaw)
			if err != nil {
				continue
			}
			if text, _ := asString(part["text"]); text != "" {
				texts = append(texts, text)
			}
		}
		return strings.Join(texts, "\n"), nil
	default:
		return "", fmt.Errorf("content must be a string or an array")
	}
}

// responsesOutputText flattens a function_call_output.output value, which may be
// a string or an array of content parts.
func responsesOutputText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return string(trimmed)
		}
		texts := make([]string, 0, len(parts))
		for _, partRaw := range parts {
			part, err := decodeJSONObject(partRaw)
			if err != nil {
				continue
			}
			if text, _ := asString(part["text"]); text != "" {
				texts = append(texts, text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return string(trimmed)
}

// responsesReasoningText flattens the summary array.
func responsesReasoningText(summary []json.RawMessage) string {
	texts := make([]string, 0, len(summary))
	for _, raw := range summary {
		part, err := decodeJSONObject(raw)
		if err != nil {
			continue
		}
		if text, _ := asString(part["text"]); text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

// parseResponsesTool converts one tools[] entry, accepting flat and nested
// function shapes.
func parseResponsesTool(raw json.RawMessage) (ToolDef, bool, error) {
	var env responsesToolEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ToolDef{}, false, fmt.Errorf("%w: tool: %v", ErrMalformedRequest, err)
	}
	name, description, parameters := env.Name, env.Description, env.Parameters
	if env.Function != nil {
		name = env.Function.Name
		description = env.Function.Description
		parameters = env.Function.Parameters
	}
	if name == "" {
		return ToolDef{}, false, nil
	}
	var schema map[string]any
	if len(bytes.TrimSpace(parameters)) > 0 && !bytes.Equal(bytes.TrimSpace(parameters), []byte("null")) {
		if err := json.Unmarshal(parameters, &schema); err != nil {
			return ToolDef{}, false, fmt.Errorf("%w: tool %q parameters: %v", ErrMalformedRequest, name, err)
		}
	}
	return ToolDef{Name: name, Description: description, Schema: schema}, true, nil
}

// RenderRequest rebuilds an OpenAI Responses request.
func (responsesAdapter) RenderRequest(req *Request, messages []core.Message, opts RenderOptions) ([]byte, error) {
	if req == nil {
		return nil, ErrNilRequest
	}
	fields, err := baseRequestFields(req)
	if err != nil {
		return nil, err
	}

	// The client's instructions are kept in req.Original. Core system messages
	// are conversation-positioned and render inline via responsesWireRole.
	extra := strings.TrimSpace(opts.SystemAppend)

	originalInput, err := originalResponsesInput(fields["input"])
	if err != nil {
		return nil, err
	}
	renderedInput, contextRewritten, err := renderResponsesInput(messages, originalInput, extra, opts.NudgeText)
	if err != nil {
		return nil, err
	}
	fields["input"] = renderedInput

	// Responses keeps the system prompt in "instructions"; system/developer
	// items inside input are preserved separately. Do not duplicate their text
	// into instructions when they are already present in input.
	fallbackSystem := req.System
	if hasSystemInputItems(originalInput.items) {
		fallbackSystem = ""
	}
	instructions, hasInstructions, err := renderResponsesInstructions(fields["instructions"], fallbackSystem, extra)
	if err != nil {
		return nil, err
	}
	if hasInstructions {
		fields["instructions"] = instructions
	} else {
		delete(fields, "instructions")
	}

	if _, ok := fields["model"]; !ok && req.Model != "" {
		fields["model"] = req.Model
	}
	if _, ok := fields["max_output_tokens"]; !ok && req.MaxTokens > 0 {
		fields["max_output_tokens"] = req.MaxTokens
	}
	if _, ok := fields["stream"]; !ok && req.Stream {
		fields["stream"] = true
	}

	if tools := opts.Tools; tools != nil {
		updated, err := upsertResponsesTools(fields["tools"], tools)
		if err != nil {
			return nil, err
		}
		fields["tools"] = updated
	}

	// Plan §5.4: a rewritten context invalidates the previous response chain, so
	// fall back to the full input. Pure round-trips keep the field untouched.
	if contextRewritten {
		delete(fields, "previous_response_id")
	}

	out, err := marshalNoEscape(fields)
	if err != nil {
		return nil, fmt.Errorf("wire: render responses request: %w", err)
	}
	return out, nil
}

// originalResponsesInput normalizes the input field to a list of raw items. A
// bare string input is returned as a one-item list with wasString=true.
func originalResponsesInput(value any) (originalInput, error) {
	if value == nil {
		return originalInput{}, nil
	}
	switch input := value.(type) {
	case string:
		return originalInput{items: []any{input}, wasString: true}, nil
	case []any:
		return originalInput{items: input}, nil
	default:
		return originalInput{}, fmt.Errorf("%w: input must be a string or an array", ErrMalformedRequest)
	}
}

// hasSystemInputItems reports whether the input array already carries a
// system/developer message item whose text is part of Request.System.
func hasSystemInputItems(items []any) bool {
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := asString(obj["type"])
		role, _ := asString(obj["role"])
		if (typ == "" || typ == "message") && (role == "system" || role == "developer") {
			return true
		}
	}
	return false
}

// originalInput is the decoded input field.
type originalInput struct {
	items     []any
	wasString bool
}

// renderResponsesInstructions appends extra text to the instructions string.
func renderResponsesInstructions(orig any, fallback, extra string) (any, bool, error) {
	switch value := orig.(type) {
	case nil:
		combined := appendSystemText(fallback, extra)
		if combined == "" {
			return nil, false, nil
		}
		return combined, true, nil
	case string:
		return appendSystemText(value, extra), true, nil
	default:
		return nil, false, fmt.Errorf("%w: instructions must be a string", ErrMalformedRequest)
	}
}

// renderResponsesInput rebuilds the input array. It reports whether the context
// was rewritten (synthetic summaries, pruned messages, text edits or an injected
// extra prompt), which drives previous_response_id invalidation.
func renderResponsesInput(messages []core.Message, original originalInput, extra, nudge string) (any, bool, error) {
	out := make([]any, 0, len(messages))
	rewritten := strings.TrimSpace(extra) != "" || strings.TrimSpace(nudge) != ""

	// Re-emit the original system/developer message items. They are not part of
	// core.Messages (they are flattened into Request.System), but they are part
	// of the input array and must survive a round-trip.
	originalItems := make([]map[string]any, len(original.items))
	for i, item := range original.items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		originalItems[i] = obj
		typ, _ := asString(obj["type"])
		role, _ := asString(obj["role"])
		if (typ == "" || typ == "message") && (role == "system" || role == "developer") {
			out = append(out, cloneMap(obj))
		}
	}

	represented := make(map[int]struct{}, len(messages))
	for _, group := range groupMessages(messages, responsesWireRole) {
		if group.role == "system" {
			continue
		}
		if group.msgIndex >= 0 {
			represented[group.msgIndex] = struct{}{}
		} else {
			rewritten = true
		}
		for _, msg := range group.messages {
			if metaInt(msg, MetaMsgIndex) < 0 {
				rewritten = true
			}
			if originalText := msg.Meta[MetaOriginalText]; originalText != "" && originalText != msg.Text {
				rewritten = true
			}
		}
		switch group.role {
		case "tool":
			for _, msg := range group.messages {
				item, err := renderResponsesToolResult(msg, originalItems)
				if err != nil {
					return nil, false, err
				}
				out = append(out, item)
			}
		case "assistant-tool":
			for _, msg := range group.messages {
				item, err := renderResponsesFunctionCall(msg, originalItems)
				if err != nil {
					return nil, false, err
				}
				out = append(out, item)
			}
		case "assistant-reasoning":
			for _, msg := range group.messages {
				item, err := renderResponsesReasoning(msg, originalItems)
				if err != nil {
					return nil, false, err
				}
				out = append(out, item)
			}
		case "summary":
			out = append(out, renderResponsesSummaryGroup(group))
		default:
			item, err := renderResponsesMessage(group, originalItems)
			if err != nil {
				return nil, false, err
			}
			if item != nil {
				out = append(out, item)
			}
		}
	}

	// Any original non-system item that is not represented in the rendered
	// conversation was pruned; the context is no longer the original chain.
	originalNonSystem := 0
	for _, obj := range originalItems {
		typ, _ := asString(obj["type"])
		role, _ := asString(obj["role"])
		if (typ == "" || typ == "message") && (role == "system" || role == "developer") {
			continue
		}
		originalNonSystem++
	}
	if len(represented) < originalNonSystem {
		rewritten = true
	}

	// Preserve a bare string input when the render still yields exactly one
	// plain user text message.
	if nudge = strings.TrimSpace(nudge); nudge != "" {
		// Trailing ephemeral user turn; instructions stay cache-stable.
		out = append(out, map[string]any{"type": "message", "role": "user", "content": nudge})
	}
	if original.wasString && len(out) == 1 && !rewritten {
		if item, ok := out[0].(map[string]any); ok {
			if role, _ := asString(item["role"]); role == "user" {
				if text, ok := item["content"].(string); ok {
					return text, false, nil
				}
			}
		}
	}
	if out == nil {
		out = []any{}
	}
	return out, rewritten, nil
}

// responsesWireRole maps core roles to the item-kind grouping used by the
// Responses renderer.
func responsesWireRole(msg core.Message) string {
	if msg.ContentType == "" || msg.ContentType == "text" {
		if msg.Role == "system" || msg.Role == "developer" {
			// Render inline: compressed/emergency summaries are positioned by
			// the core and are not part of the client's instructions.
			return "summary"
		}
	}
	switch msg.ContentType {
	case "tool-call":
		return "assistant-tool"
	case "reasoning":
		return "assistant-reasoning"
	case "tool-result":
		return "tool"
	default:
		if msg.Role == "assistant" {
			return "assistant"
		}
		return "user"
	}
}

// renderResponsesSummaryGroup renders compressed-section summaries as an
// inline system message input item.
func renderResponsesSummaryGroup(group messageGroup) map[string]any {
	texts := make([]string, 0, len(group.messages))
	for _, msg := range group.messages {
		if strings.TrimSpace(msg.Text) != "" {
			texts = append(texts, msg.Text)
		}
	}
	return map[string]any{"type": "message", "role": "system", "content": strings.Join(texts, "\n\n")}
}

// findOriginalItem locates an original input item by index, returning a clone.
func findOriginalItem(originals []map[string]any, index int) map[string]any {
	if index < 0 || index >= len(originals) {
		return nil
	}
	return cloneMap(originals[index])
}

// renderResponsesMessage renders one user or assistant text/image item.
func renderResponsesMessage(group messageGroup, originals []map[string]any) (map[string]any, error) {
	var base map[string]any
	original := findOriginalItem(originals, group.msgIndex)
	if original != nil {
		base = original
	} else {
		base = map[string]any{"type": "message"}
	}
	// Opaque item types are replayed verbatim.
	if typ, _ := asString(base["type"]); typ != "" && typ != "message" {
		return base, nil
	}
	// Preserve the client's shape: input items may omit "type" and default to
	// message. Only synthesize the field for brand-new items.
	if _, hasType := base["type"]; !hasType && original == nil {
		base["type"] = "message"
	}
	base["role"] = group.role

	var (
		texts    []string
		parts    []any
		hasImage bool
		rawParts []any
	)
	if content, ok := base["content"].([]any); ok {
		rawParts = content
	}
	for _, msg := range group.messages {
		switch msg.ContentType {
		case "", "text":
			raw, err := rawBlockObject(msg)
			if err != nil {
				return nil, err
			}
			rawType, _ := asString(raw["type"])
			if rawType != "" && rawType != "text" && rawType != "input_text" && rawType != "output_text" {
				parts = append(parts, raw)
				continue
			}
			texts = append(texts, msg.Text)
			parts = append(parts, responsesTextPart(msg, group.role, rawParts))
		case "image":
			part, err := renderResponsesImagePart(msg)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
			hasImage = true
		default:
			texts = append(texts, msg.Text)
			parts = append(parts, responsesTextPart(msg, group.role, rawParts))
		}
	}

	if len(parts) == 0 {
		base["content"] = ""
		return base, nil
	}
	if !hasImage && len(parts) == 1 {
		if original != nil {
			if _, wasString := original["content"].(string); wasString {
				base["content"] = texts[0]
				return base, nil
			}
		}
		if group.role != "assistant" {
			base["content"] = texts[0]
			return base, nil
		}
	}
	base["content"] = parts
	return base, nil
}

// responsesTextPart renders one text part, preserving the original part type
// and unknown fields when the block index is known.
func responsesTextPart(msg core.Message, role string, rawParts []any) map[string]any {
	if blockIndex := metaInt(msg, MetaBlockIndex); blockIndex >= 0 && blockIndex < len(rawParts) {
		if raw, ok := rawParts[blockIndex].(map[string]any); ok {
			part := cloneMap(raw)
			part["text"] = msg.Text
			return part
		}
	}
	partType := "input_text"
	if role == "assistant" {
		partType = "output_text"
	}
	return map[string]any{"type": partType, "text": msg.Text}
}

// renderResponsesImagePart renders one image part.
func renderResponsesImagePart(msg core.Message) (any, error) {
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		return raw, nil
	}
	part := map[string]any{"type": "input_image", "image_url": structuredText(msg)}
	if detail := strings.TrimSpace(msg.Meta[MetaImageDetail]); detail != "" {
		part["detail"] = detail
	}
	return part, nil
}

// renderResponsesFunctionCall renders one function_call item.
func renderResponsesFunctionCall(msg core.Message, originals []map[string]any) (map[string]any, error) {
	var base map[string]any
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, err
	}
	if raw != nil && strings.TrimSpace(fmt.Sprint(raw["type"])) == "function_call" {
		base = raw
	} else {
		base = findOriginalItem(originals, metaInt(msg, MetaMsgIndex))
		if base == nil {
			base = map[string]any{"type": "function_call"}
		}
	}
	base["type"] = "function_call"
	if msg.ToolCallID != "" {
		base["call_id"] = msg.ToolCallID
	}
	if msg.ToolName != "" {
		base["name"] = msg.ToolName
	}
	args := strings.TrimSpace(msg.Text)
	if args == "" {
		args = "{}"
	}
	base["arguments"] = args
	if itemID := msg.Meta[MetaItemID]; itemID != "" {
		base["id"] = itemID
	}
	return base, nil
}

// renderResponsesReasoning renders one reasoning item.
func renderResponsesReasoning(msg core.Message, originals []map[string]any) (map[string]any, error) {
	var base map[string]any
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, err
	}
	if raw != nil && strings.TrimSpace(fmt.Sprint(raw["type"])) == "reasoning" {
		base = raw
	} else {
		base = findOriginalItem(originals, metaInt(msg, MetaMsgIndex))
		if base == nil {
			base = map[string]any{"type": "reasoning"}
		}
	}
	base["type"] = "reasoning"
	if msg.Meta[MetaEncryptedContent] != "" {
		base["encrypted_content"] = msg.Meta[MetaEncryptedContent]
	}
	if msg.Text != "" {
		base["summary"] = []any{map[string]any{"type": "summary_text", "text": msg.Text}}
	}
	return base, nil
}

// renderResponsesToolResult renders one function_call_output item.
func renderResponsesToolResult(msg core.Message, originals []map[string]any) (map[string]any, error) {
	var base map[string]any
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, err
	}
	if raw != nil && strings.TrimSpace(fmt.Sprint(raw["type"])) == "function_call_output" {
		base = raw
	} else {
		base = findOriginalItem(originals, metaInt(msg, MetaMsgIndex))
		if base == nil {
			base = map[string]any{"type": "function_call_output"}
		}
	}
	base["type"] = "function_call_output"
	if msg.ToolCallID != "" {
		base["call_id"] = msg.ToolCallID
	}
	resultText := structuredText(msg)
	// Keep a content-part array when the output text was not edited.
	if _, isArray := base["output"].([]any); !isArray || resultText != msg.Meta[MetaOriginalText] {
		base["output"] = resultText
	}
	return base, nil
}

// upsertResponsesTools merges tool definitions into the original flat tools
// array.
func upsertResponsesTools(orig any, tools []ToolDef) ([]any, error) {
	originals := make([]any, 0)
	if orig != nil {
		arr, ok := orig.([]any)
		if !ok {
			return nil, fmt.Errorf("%w: tools must be an array", ErrMalformedRequest)
		}
		originals = append(originals, arr...)
	}
	index := make(map[string]int, len(originals))
	for i, entry := range originals {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := asString(obj["name"])
		if name == "" {
			if fn, ok := asObject(obj["function"]); ok {
				name, _ = asString(fn["name"])
			}
		}
		if name != "" {
			index[name] = i
		}
	}
	result := append([]any(nil), originals...)
	for _, tool := range tools {
		fresh := responsesTool(tool)
		if pos, ok := index[tool.Name]; ok {
			base, _ := result[pos].(map[string]any)
			if base == nil {
				base = map[string]any{}
			}
			base["type"] = "function"
			base["name"] = tool.Name
			base["description"] = tool.Description
			base["parameters"] = apiToolSchema(tool)
			result[pos] = base
			continue
		}
		index[tool.Name] = len(result)
		result = append(result, fresh)
	}
	return result, nil
}

// ParseResponse extracts usage and function_call items from a non-stream
// Responses object.
func (responsesAdapter) ParseResponse(body []byte) (*Usage, []ToolCall, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil, fmt.Errorf("%w: empty body", ErrMalformedResponse)
	}
	if trimmed[0] != '{' {
		return nil, nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedResponse)
	}
	var payload struct {
		Output []json.RawMessage      `json:"output"`
		Usage  *responsesUsagePayload `json:"usage"`
		Error  json.RawMessage        `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrMalformedResponse, err)
	}
	if len(payload.Error) > 0 && !bytes.Equal(bytes.TrimSpace(payload.Error), []byte("null")) {
		return nil, nil, upstreamError("responses", payload.Error)
	}
	var usage *Usage
	if payload.Usage != nil {
		u := payload.Usage.usage()
		usage = &u
	}
	tools, err := parseResponsesFunctionCalls(payload.Output)
	if err != nil {
		return nil, nil, err
	}
	return usage, tools, nil
}

// ParseToolCalls extracts complete function_call items.
func (a responsesAdapter) ParseToolCalls(body []byte) ([]ToolCall, error) {
	_, tools, err := a.ParseResponse(body)
	return tools, err
}

// parseResponsesFunctionCalls walks output items in order.
func parseResponsesFunctionCalls(items []json.RawMessage) ([]ToolCall, error) {
	var tools []ToolCall
	for i, raw := range items {
		item, err := decodeJSONObject(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: output item %d: %v", ErrMalformedResponse, i, err)
		}
		typ, _ := asString(item["type"])
		if typ != "function_call" {
			continue
		}
		callID, _ := asString(item["call_id"])
		if callID == "" {
			callID, _ = asString(item["id"])
		}
		name, _ := asString(item["name"])
		tools = append(tools, ToolCall{
			ID:        callID,
			Name:      name,
			Arguments: parseToolArguments(item["arguments"]),
			Index:     i,
		})
	}
	return tools, nil
}

// ParseStreamLine consumes one Responses SSE line.
func (a responsesAdapter) ParseStreamLine(line []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error) {
	if err := ensureAccProtocol(acc, ProtocolOpenAIResponses); err != nil {
		return nil, nil, err
	}
	parsed := parseSSELine(line)
	if !parsed.ok {
		return nil, nil, nil
	}
	switch parsed.field {
	case "event":
		acc.LastEvent = strings.TrimSpace(string(parsed.value))
		return nil, nil, nil
	case "data":
		payload := bytes.TrimSpace(parsed.value)
		if len(payload) == 0 {
			return nil, nil, nil
		}
		if isDonePayload(payload) {
			acc.Done = true
			return nil, nil, nil
		}
		return a.parseStreamData(payload, acc)
	default:
		return nil, nil, nil
	}
}

// responsesStreamEnvelope is the union of Responses SSE event payloads.
type responsesStreamEnvelope struct {
	Type        string `json:"type"`
	ItemID      string `json:"item_id"`
	OutputIndex *int   `json:"output_index"`
	Delta       string `json:"delta"`
	Text        string `json:"text"`
	Arguments   string `json:"arguments"`
	Item        *struct {
		ID               string            `json:"id"`
		Type             string            `json:"type"`
		Role             string            `json:"role"`
		CallID           string            `json:"call_id"`
		Name             string            `json:"name"`
		Arguments        json.RawMessage   `json:"arguments"`
		EncryptedContent string            `json:"encrypted_content"`
		Summary          []json.RawMessage `json:"summary"`
		Content          []json.RawMessage `json:"content"`
		Status           string            `json:"status"`
	} `json:"item"`
	Response *struct {
		ID     string                 `json:"id"`
		Status string                 `json:"status"`
		Usage  *responsesUsagePayload `json:"usage"`
		Output []json.RawMessage      `json:"output"`
		Error  json.RawMessage        `json:"error"`
	} `json:"response"`
	Error json.RawMessage `json:"error"`
}

func (a responsesAdapter) parseStreamData(payload []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error) {
	var env responsesStreamEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrMalformedStream, err)
	}
	typ := env.Type
	if typ == "" {
		typ = acc.LastEvent
	}
	if env.Response != nil && env.Response.ID != "" {
		acc.ResponseID = env.Response.ID
	}

	switch typ {
	case "response.created", "response.in_progress":
		return nil, nil, nil

	case "response.output_item.added":
		if env.Item == nil {
			return nil, nil, nil
		}
		switch env.Item.Type {
		case "function_call":
			index := indexOrZero(env.OutputIndex)
			item := acc.respItemFor(index, env.Item.ID)
			item.itemID = env.Item.ID
			item.callID = env.Item.CallID
			item.name = env.Item.Name
			item.started = true
			if args := parseToolArguments(env.Item.Arguments); args != "" && args != "{}" {
				item.args.WriteString(args)
			}
			return nil, []ToolCallDelta{{
				Index: index,
				ID:    firstNonEmpty(item.callID, item.itemID),
				Name:  item.name,
			}}, nil
		}
		return nil, nil, nil

	case "response.function_call_arguments.delta":
		item := acc.respItemByID(env.ItemID)
		if item == nil {
			item = acc.respItemFor(indexOrZero(env.OutputIndex), env.ItemID)
		}
		item.args.WriteString(env.Delta)
		return nil, []ToolCallDelta{{
			Index:          item.index,
			ID:             firstNonEmpty(item.callID, item.itemID),
			Name:           item.name,
			ArgumentsDelta: env.Delta,
		}}, nil

	case "response.function_call_arguments.done":
		item := acc.respItemByID(env.ItemID)
		if item == nil {
			item = acc.respItemFor(indexOrZero(env.OutputIndex), env.ItemID)
		}
		if env.Arguments != "" {
			item.full = env.Arguments
		}
		return nil, nil, nil

	case "response.output_item.done":
		if env.Item == nil || env.Item.Type != "function_call" {
			return nil, nil, nil
		}
		index := indexOrZero(env.OutputIndex)
		item := acc.respItemByID(env.Item.ID)
		if item == nil {
			item = acc.respItemFor(index, env.Item.ID)
		}
		item.itemID = firstNonEmpty(env.Item.ID, item.itemID)
		if env.Item.CallID != "" {
			item.callID = env.Item.CallID
		}
		if env.Item.Name != "" {
			item.name = env.Item.Name
		}
		if args := parseToolArguments(env.Item.Arguments); args != "" {
			item.full = args
		}
		item.done = true
		return nil, []ToolCallDelta{{
			Index: item.index,
			ID:    firstNonEmpty(item.callID, item.itemID),
			Name:  item.name,
			Done:  true,
		}}, nil

	case "response.output_text.delta":
		acc.text.WriteString(env.Delta)
		return nil, nil, nil

	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		acc.reasoning.WriteString(env.Delta)
		return nil, nil, nil

	case "response.completed", "response.incomplete", "response.done":
		acc.Done = true
		if env.Response != nil && env.Response.Status != "" {
			acc.StopReason = env.Response.Status
		}
		var delta *UsageDelta
		if env.Response != nil && env.Response.Usage != nil {
			d := env.Response.Usage.delta()
			acc.applyUsageDelta(d)
			if d.Any() {
				delta = &d
			}
		}
		deltas, err := acc.ingestResponsesItems(env.Response)
		if err != nil {
			return nil, nil, err
		}
		return delta, deltas, nil

	case "response.failed":
		acc.Done = true
		if env.Response != nil {
			if len(env.Response.Error) > 0 {
				return nil, nil, upstreamError("responses", env.Response.Error)
			}
			if env.Response.Status != "" {
				return nil, nil, fmt.Errorf("%w: responses: status %s", ErrUpstreamError, env.Response.Status)
			}
		}
		return nil, nil, fmt.Errorf("%w: responses: response failed", ErrUpstreamError)

	case "error":
		raw := env.Error
		if len(raw) == 0 {
			raw = payload
		}
		return nil, nil, upstreamError("responses", raw)

	case "response.output_text.done", "response.content_part.added",
		"response.content_part.done", "response.reasoning_summary_part.added",
		"response.reasoning_summary_part.done", "response.reasoning_summary_text.done":
		return nil, nil, nil

	default:
		// Unknown events are tolerated: providers add lifecycle events often.
		return nil, nil, nil
	}
}

// ingestResponsesItems captures function_call items that only appear in the
// terminal response object. Some providers omit output_item.added/done.
func (a *StreamAcc) ingestResponsesItems(response *struct {
	ID     string                 `json:"id"`
	Status string                 `json:"status"`
	Usage  *responsesUsagePayload `json:"usage"`
	Output []json.RawMessage      `json:"output"`
	Error  json.RawMessage        `json:"error"`
}) ([]ToolCallDelta, error) {
	if response == nil || len(response.Output) == 0 {
		return nil, nil
	}
	var deltas []ToolCallDelta
	for i, raw := range response.Output {
		item, err := decodeJSONObject(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: terminal output item %d: %v", ErrMalformedStream, i, err)
		}
		typ, _ := asString(item["type"])
		if typ != "function_call" {
			continue
		}
		itemID, _ := asString(item["id"])
		callID, _ := asString(item["call_id"])
		name, _ := asString(item["name"])
		args := parseToolArguments(item["arguments"])
		existing := a.respItemByID(itemID)
		if existing == nil {
			existing = a.respItemFor(i, itemID)
		}
		if existing.done {
			continue
		}
		existing.itemID = firstNonEmpty(itemID, existing.itemID)
		existing.callID = firstNonEmpty(callID, existing.callID)
		if name != "" {
			existing.name = name
		}
		if args != "" {
			existing.full = args
		}
		existing.done = true
		deltas = append(deltas, ToolCallDelta{
			Index: existing.index,
			ID:    firstNonEmpty(existing.callID, existing.itemID),
			Name:  existing.name,
			Done:  true,
		})
	}
	return deltas, nil
}

// respItemFor returns the accumulator for an output index, registering the item
// id when known.
func (a *StreamAcc) respItemFor(index int, itemID string) *responsesStreamItem {
	if a.respItems == nil {
		a.respItems = make(map[int]*responsesStreamItem)
	}
	item := a.respItems[index]
	if item == nil {
		item = &responsesStreamItem{index: index, itemID: itemID}
		a.respItems[index] = item
	}
	if itemID != "" {
		item.itemID = itemID
		if a.respByItemID == nil {
			a.respByItemID = make(map[string]*responsesStreamItem)
		}
		a.respByItemID[itemID] = item
	}
	return item
}

// respItemByID finds an item by its output-item id.
func (a *StreamAcc) respItemByID(itemID string) *responsesStreamItem {
	if itemID == "" {
		return nil
	}
	if a.respByItemID == nil {
		return nil
	}
	return a.respByItemID[itemID]
}

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// nonEmptyStrings returns values with empty entries removed.
func nonEmptyStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	return out
}

// RenderToolResult appends a function_call_output item represented as a
// tool-result core message.
func (a responsesAdapter) RenderToolResult(call ToolCall, resultJSON []byte, messages []core.Message) ([]core.Message, error) {
	if call.ID == "" {
		return nil, fmt.Errorf("%w: %s", ErrEmptyToolCallID, call.Name)
	}
	out := append([]core.Message(nil), messages...)
	out = append(out, core.Message{
		Role:        "tool",
		ContentType: "tool-result",
		Text:        string(resultJSON),
		ToolCallID:  call.ID,
		ToolName:    call.Name,
		Meta:        map[string]string{MetaToolName: call.Name},
	})
	return out, nil
}

// compile-time assertions.
var (
	_ Adapter        = responsesAdapter{}
	_ ToolCallParser = responsesAdapter{}
)
