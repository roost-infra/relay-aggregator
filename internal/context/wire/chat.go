package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// chatAdapter implements the OpenAI Chat Completions dialect.
type chatAdapter struct{}

// NewChatAdapter returns the OpenAI Chat Completions adapter.
func NewChatAdapter() Adapter { return chatAdapter{} }

func (chatAdapter) Protocol() core.Protocol { return ProtocolOpenAIChat }

// chatEnvelope is the subset of POST /v1/chat/completions the adapter
// inspects. max_completion_tokens and max_tokens are both parsed because
// different OpenAI-compatible providers accept different spellings.
type chatEnvelope struct {
	Model               string            `json:"model"`
	MaxTokens           *int64            `json:"max_tokens"`
	MaxCompletionTokens *int64            `json:"max_completion_tokens"`
	Stream              *bool             `json:"stream"`
	Messages            []json.RawMessage `json:"messages"`
	Tools               []json.RawMessage `json:"tools"`
}

// chatMessageEnvelope is one messages[] entry.
type chatMessageEnvelope struct {
	Role         string            `json:"role"`
	Content      json.RawMessage   `json:"content"`
	Name         string            `json:"name"`
	ToolCallID   string            `json:"tool_call_id"`
	ToolCalls    []json.RawMessage `json:"tool_calls"`
	FunctionCall *struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function_call"`
	ReasoningContent *string `json:"reasoning_content"`
	Reasoning        *string `json:"reasoning"`
}

// chatToolCallEnvelope is one tool_calls[] entry in a request or response.
type chatToolCallEnvelope struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function *struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
	// Flat fallback used by a few compatible gateways.
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// chatToolEnvelope is one tools[] entry.
type chatToolEnvelope struct {
	Type     string `json:"type"`
	Function *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
	// Flat fallback.
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ParseRequest flattens an OpenAI Chat Completions request.
func (chatAdapter) ParseRequest(body []byte) (*Request, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrMalformedRequest)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedRequest)
	}
	var env chatEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedRequest, err)
	}
	req := &Request{
		Protocol: ProtocolOpenAIChat,
		Model:    env.Model,
		Stream:   env.Stream != nil && *env.Stream,
		Original: append([]byte(nil), body...),
	}
	switch {
	case env.MaxTokens != nil:
		req.MaxTokens = *env.MaxTokens
	case env.MaxCompletionTokens != nil:
		req.MaxTokens = *env.MaxCompletionTokens
	}

	var systemParts []string
	for i, raw := range env.Messages {
		msgs, sys, err := parseChatMessage(raw, i)
		if err != nil {
			return nil, err
		}
		if sys != "" {
			systemParts = append(systemParts, sys)
		}
		req.Messages = append(req.Messages, msgs...)
	}
	req.System = strings.Join(systemParts, "\n\n")

	for _, raw := range env.Tools {
		tool, ok, err := parseChatTool(raw)
		if err != nil {
			return nil, err
		}
		if ok {
			req.Tools = append(req.Tools, tool)
		}
	}
	return req, nil
}

// parseChatMessage flattens one Chat message. System/developer messages are
// returned as system text (they are re-inserted by RenderRequest); all other
// roles become core messages.
func parseChatMessage(raw json.RawMessage, msgIndex int) ([]core.Message, string, error) {
	var env chatMessageEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("%w: message %d: %v", ErrMalformedRequest, msgIndex, err)
	}
	if env.Role == "" {
		return nil, "", fmt.Errorf("%w: message %d has no role", ErrMalformedRequest, msgIndex)
	}
	switch env.Role {
	case "system", "developer":
		text, err := chatContentText(env.Content)
		if err != nil {
			return nil, "", fmt.Errorf("%w: message %d: %v", ErrMalformedRequest, msgIndex, err)
		}
		return nil, text, nil
	case "tool":
		text, err := chatContentText(env.Content)
		if err != nil {
			return nil, "", fmt.Errorf("%w: message %d: %v", ErrMalformedRequest, msgIndex, err)
		}
		meta := chatMessageMeta(msgIndex, env)
		meta[MetaOriginalText] = text
		msg := core.Message{
			Role:        "tool",
			ContentType: "tool-result",
			Text:        text,
			ToolCallID:  env.ToolCallID,
			ToolName:    env.Name,
			Meta:        meta,
		}
		return []core.Message{msg}, "", nil
	case "assistant":
		return parseChatAssistantMessage(raw, env, msgIndex)
	default:
		// user and any vendor-specific role (e.g. "function") follow the user
		// path so their content is never dropped.
		return parseChatUserMessage(raw, env, msgIndex)
	}
}

// chatMessageMeta builds the common Meta for a message.
func chatMessageMeta(msgIndex int, env chatMessageEnvelope) map[string]string {
	meta := map[string]string{MetaMsgIndex: strconv.Itoa(msgIndex)}
	if env.Name != "" {
		meta[MetaToolName] = env.Name
	}
	if env.ToolCallID != "" {
		meta["tool_call_id"] = env.ToolCallID
	}
	return meta
}

// parseChatUserMessage flattens a user/vendor message.
func parseChatUserMessage(raw json.RawMessage, env chatMessageEnvelope, msgIndex int) ([]core.Message, string, error) {
	_ = raw
	meta := chatMessageMeta(msgIndex, env)
	msgs, err := parseChatContentParts(env.Content, "user", meta)
	if err != nil {
		return nil, "", fmt.Errorf("%w: message %d: %v", ErrMalformedRequest, msgIndex, err)
	}
	if len(msgs) == 0 {
		msgs = []core.Message{{Role: "user", ContentType: "text", Text: "", Meta: meta}}
	}
	return msgs, "", nil
}

// parseChatAssistantMessage flattens an assistant message into text, reasoning
// and tool-call core messages. All three carry the same msg_index so the
// renderer can recombine them into one wire message.
func parseChatAssistantMessage(raw json.RawMessage, env chatMessageEnvelope, msgIndex int) ([]core.Message, string, error) {
	_ = raw
	meta := chatMessageMeta(msgIndex, env)
	var out []core.Message

	reasoning := ""
	if env.ReasoningContent != nil {
		reasoning = *env.ReasoningContent
	} else if env.Reasoning != nil {
		reasoning = *env.Reasoning
	}
	if reasoning != "" {
		out = append(out, core.Message{
			Role:        "assistant",
			ContentType: "reasoning",
			Text:        reasoning,
			Meta:        cloneStringMap(meta),
		})
	}

	msgs, err := parseChatContentParts(env.Content, "assistant", meta)
	if err != nil {
		return nil, "", fmt.Errorf("%w: message %d: %v", ErrMalformedRequest, msgIndex, err)
	}
	out = append(out, msgs...)

	for callIndex, callRaw := range env.ToolCalls {
		call, err := decodeJSONObject(callRaw)
		if err != nil {
			return nil, "", fmt.Errorf("%w: message %d tool_call %d: %v", ErrMalformedRequest, msgIndex, callIndex, err)
		}
		callMeta := cloneStringMap(meta)
		callMeta[MetaBlockIndex] = strconv.Itoa(callIndex)
		callMeta[MetaRawBlock] = string(bytes.TrimSpace(callRaw))
		id, _ := asString(call["id"])
		name := ""
		args := ""
		if fn, ok := asObject(call["function"]); ok {
			name, _ = asString(fn["name"])
			args = parseToolArguments(fn["arguments"])
		} else {
			name, _ = asString(call["name"])
			args = parseToolArguments(call["arguments"])
		}
		out = append(out, core.Message{
			Role:        "assistant",
			ContentType: "tool-call",
			Text:        args,
			ToolName:    name,
			ToolCallID:  id,
			Meta:        callMeta,
		})
	}
	if env.FunctionCall != nil {
		callMeta := cloneStringMap(meta)
		callMeta[MetaRawBlock] = string(bytes.TrimSpace(rawFunctionCall(env.FunctionCall.Name, env.FunctionCall.Arguments)))
		out = append(out, core.Message{
			Role:        "assistant",
			ContentType: "tool-call",
			Text:        parseToolArguments(env.FunctionCall.Arguments),
			ToolName:    env.FunctionCall.Name,
			Meta:        callMeta,
		})
	}
	if len(out) == 0 {
		out = append(out, core.Message{
			Role:        "assistant",
			ContentType: "text",
			Text:        "",
			Meta:        meta,
		})
	}
	return out, "", nil
}

// rawFunctionCall rebuilds the legacy function_call object for raw retention.
func rawFunctionCall(name string, arguments json.RawMessage) json.RawMessage {
	args := arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`""`)
	}
	encoded, err := marshalNoEscape(map[string]any{
		"name":      name,
		"arguments": json.RawMessage(args),
	})
	if err != nil {
		return nil
	}
	return encoded
}

// parseChatContentParts converts string-or-array content into core messages.
func parseChatContentParts(raw json.RawMessage, role string, baseMeta map[string]string) ([]core.Message, error) {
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
			case "text":
				text, _ := asString(part["text"])
				meta[MetaOriginalText] = text
				out = append(out, core.Message{
					Role:        role,
					ContentType: "text",
					Text:        text,
					Meta:        meta,
				})
			case "image_url":
				url := ""
				detail := ""
				switch value := part["image_url"].(type) {
				case string:
					url = value
				case map[string]any:
					url, _ = asString(value["url"])
					detail, _ = asString(value["detail"])
				}
				if detail != "" {
					meta[MetaImageDetail] = detail
				}
				out = append(out, core.Message{
					Role:        role,
					ContentType: "image",
					Text:        url,
					Meta:        meta,
				})
			default:
				// input_audio, file, refusal and vendor parts are opaque: the raw
				// part is replayed unchanged.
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

// chatContentText flattens content for system/tool messages.
func chatContentText(raw json.RawMessage) (string, error) {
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

// parseChatTool converts one tools[] entry, accepting both the nested and flat
// function shapes.
func parseChatTool(raw json.RawMessage) (ToolDef, bool, error) {
	var env chatToolEnvelope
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

// RenderRequest rebuilds a Chat Completions request.
func (chatAdapter) RenderRequest(req *Request, messages []core.Message, opts RenderOptions) ([]byte, error) {
	if req == nil {
		return nil, ErrNilRequest
	}
	fields, err := baseRequestFields(req)
	if err != nil {
		return nil, err
	}

	// The client's system prompt is re-emitted from req.Original below. Core
	// system messages (compressed sections, emergency summaries) are
	// conversation-positioned and render inline via chatWireRole.
	extra := strings.TrimSpace(opts.SystemAppend)

	originals, err := originalMessageList(fields["messages"])
	if err != nil {
		return nil, err
	}
	rendered, err := renderChatMessages(messages, originals, req.System, extra)
	if err != nil {
		return nil, err
	}
	if nudge := strings.TrimSpace(opts.NudgeText); nudge != "" {
		// Trailing ephemeral user turn; the system prefix stays cache-stable.
		rendered = append(rendered, map[string]any{"role": "user", "content": nudge})
	}
	fields["messages"] = rendered

	if _, ok := fields["model"]; !ok && req.Model != "" {
		fields["model"] = req.Model
	}
	if _, ok := fields["max_tokens"]; !ok {
		if _, hasCompletion := fields["max_completion_tokens"]; !hasCompletion && req.MaxTokens > 0 {
			fields["max_tokens"] = req.MaxTokens
		}
	}
	if _, ok := fields["stream"]; !ok && req.Stream {
		fields["stream"] = true
	}

	if tools := opts.Tools; tools != nil {
		updated, err := upsertChatTools(fields["tools"], tools)
		if err != nil {
			return nil, err
		}
		fields["tools"] = updated
	}

	out, err := marshalNoEscape(fields)
	if err != nil {
		return nil, fmt.Errorf("wire: render chat request: %w", err)
	}
	return out, nil
}

// renderChatMessages rebuilds the messages array. Original system/developer
// messages are emitted first (they lead a Chat request in practice); the
// renderer appends extra system text to the last one so the original role and
// unknown fields survive.
func renderChatMessages(messages []core.Message, originals []any, fallbackSystem, extra string) ([]any, error) {
	out := make([]any, 0, len(messages)+2)

	var systemIndexes []int
	for i, entry := range originals {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		role, _ := asString(obj["role"])
		if role == "system" || role == "developer" {
			systemIndexes = append(systemIndexes, i)
		}
	}

	// Emit the original system/developer messages, applying extra text to the
	// last one (or synthesizing a message when none exists).
	systemEmitted := false
	for n, idx := range systemIndexes {
		base := cloneMap(objectAt(originals, idx))
		if n == len(systemIndexes)-1 && strings.TrimSpace(extra) != "" {
			appendChatSystemContent(base, extra)
		}
		out = append(out, base)
		systemEmitted = true
	}
	if !systemEmitted {
		text := appendSystemText(fallbackSystem, extra)
		if text != "" {
			out = append(out, map[string]any{"role": "system", "content": text})
		}
	}

	groups := groupMessages(messages, chatWireRole)
	for _, group := range groups {
		switch group.role {
		case "system":
			continue
		case "summary":
			out = append(out, renderChatSummaryGroup(group))
			continue
		}
		if group.role == "tool" {
			for _, msg := range group.messages {
				rendered, err := renderChatToolMessage(msg, originals)
				if err != nil {
					return nil, err
				}
				out = append(out, rendered)
			}
			continue
		}
		rendered, err := renderChatGroup(group, originals)
		if err != nil {
			return nil, err
		}
		if rendered != nil {
			out = append(out, rendered)
		}
	}
	return out, nil
}

// appendChatSystemContent appends text to a system/developer message while
// preserving its string-or-array content shape.
func appendChatSystemContent(message map[string]any, extra string) {
	switch content := message["content"].(type) {
	case string:
		message["content"] = appendSystemText(content, extra)
	case []any:
		message["content"] = append(content, map[string]any{"type": "text", "text": strings.TrimSpace(extra)})
	case nil:
		message["content"] = strings.TrimSpace(extra)
	default:
		message["content"] = strings.TrimSpace(extra)
	}
}

// chatWireRole maps core roles to Chat roles.
func chatWireRole(msg core.Message) string {
	switch msg.Role {
	case "assistant":
		return "assistant"
	case "tool":
		return "tool"
	case "system", "developer":
		// Render inline rather than hoisting: the core emits system messages at
		// a specific conversation position (compressed/emergency summaries).
		return "summary"
	default:
		return "user"
	}
}

// renderChatSummaryGroup renders compressed-section summaries as an inline
// system message at the conversation position chosen by the core.
func renderChatSummaryGroup(group messageGroup) map[string]any {
	texts := make([]string, 0, len(group.messages))
	for _, msg := range group.messages {
		if strings.TrimSpace(msg.Text) != "" {
			texts = append(texts, msg.Text)
		}
	}
	return map[string]any{"role": "system", "content": strings.Join(texts, "\n\n")}
}

// renderChatGroup renders one user or assistant message from a group of core
// messages that share an original message index.
func renderChatGroup(group messageGroup, originals []any) (map[string]any, error) {
	var base map[string]any
	originalMsg := objectAt(originals, group.msgIndex)
	if originalMsg != nil {
		base = cloneMap(originalMsg)
	} else {
		base = map[string]any{}
	}
	base["role"] = group.role

	var (
		texts     []string
		reasoning []string
		parts     []any
		toolCalls []any
		hasImage  bool
	)
	for _, msg := range group.messages {
		switch msg.ContentType {
		case "", "text":
			raw, err := rawBlockObject(msg)
			if err != nil {
				return nil, err
			}
			rawType, _ := asString(raw["type"])
			if rawType != "" && rawType != "text" {
				parts = append(parts, raw)
				continue
			}
			texts = append(texts, msg.Text)
			if raw != nil {
				// Preserve unknown per-part fields (cache_control, vendor
				// extensions) while applying the core's text.
				raw["type"] = "text"
				raw["text"] = msg.Text
				parts = append(parts, raw)
				continue
			}
			parts = append(parts, map[string]any{"type": "text", "text": msg.Text})
		case "image":
			part, err := renderChatImagePart(msg)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
			hasImage = true
		case "reasoning":
			reasoning = append(reasoning, msg.Text)
		case "tool-call":
			call, err := renderChatToolCall(msg)
			if err != nil {
				return nil, err
			}
			toolCalls = append(toolCalls, call)
		case "tool-result":
			// Tool results are rendered as role=tool messages; a stray one in an
			// assistant/user group is appended as text so it is not lost.
			texts = append(texts, msg.Text)
			parts = append(parts, map[string]any{"type": "text", "text": msg.Text})
		default:
			texts = append(texts, msg.Text)
			parts = append(parts, map[string]any{"type": "text", "text": msg.Text})
		}
	}

	// A legacy assistant turn may declare its single call with function_call
	// instead of tool_calls. Keep that shape (and avoid emitting both).
	legacyFunctionCall := false
	if originalMsg != nil {
		_, hasLegacy := originalMsg["function_call"]
		modern, hasModern := originalMsg["tool_calls"]
		legacyFunctionCall = hasLegacy && (!hasModern || modern == nil)
	}

	// Content shape: preserve a bare string when the client used one and the
	// group is a single text part; otherwise use an array of parts.
	_, contentWasString := originalMsg["content"].(string)
	switch {
	case len(parts) == 0:
		base["content"] = nil
	case !hasImage && len(parts) == 1:
		if contentWasString || originalMsg == nil {
			base["content"] = texts[0]
		} else {
			base["content"] = parts
		}
	case contentWasString && !hasImage:
		base["content"] = strings.Join(texts, "\n")
	default:
		base["content"] = parts
	}

	if len(reasoning) > 0 {
		joined := strings.Join(reasoning, "")
		if _, ok := base["reasoning_content"]; ok {
			base["reasoning_content"] = joined
		} else if _, ok := base["reasoning"]; ok {
			base["reasoning"] = joined
		} else {
			base["reasoning_content"] = joined
		}
	}
	switch {
	case legacyFunctionCall && len(toolCalls) == 1:
		base["function_call"] = toolCalls[0]
		delete(base, "tool_calls")
	case len(toolCalls) > 0:
		base["tool_calls"] = toolCalls
		delete(base, "function_call")
	case originalMsg == nil:
		// Avoid an explicit null tool_calls key on fresh messages.
		delete(base, "tool_calls")
	}
	return base, nil
}

// renderChatToolCall renders one tool-call core message as a Chat tool_calls
// entry, starting from the retained raw entry when available.
func renderChatToolCall(msg core.Message) (map[string]any, error) {
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, err
	}
	args := strings.TrimSpace(msg.Text)
	if raw == nil {
		raw = map[string]any{"type": "function", "function": map[string]any{}}
	}
	// Legacy function_call entries are flat; keep that shape instead of
	// inventing a nested object the client never sent.
	if _, flat := raw["name"]; flat && raw["function"] == nil {
		if msg.ToolCallID != "" {
			raw["id"] = msg.ToolCallID
		}
		raw["name"] = msg.ToolName
		if args != "" {
			raw["arguments"] = args
		} else if _, ok := raw["arguments"]; !ok {
			raw["arguments"] = "{}"
		}
		return raw, nil
	}
	raw["type"] = "function"
	if msg.ToolCallID != "" {
		raw["id"] = msg.ToolCallID
	}
	fn, _ := asObject(raw["function"])
	if fn == nil {
		fn = map[string]any{}
	}
	fn["name"] = msg.ToolName
	if args != "" {
		fn["arguments"] = args
	} else if _, ok := fn["arguments"]; !ok {
		fn["arguments"] = "{}"
	}
	raw["function"] = fn
	if raw["id"] == nil {
		delete(raw, "id")
	}
	return raw, nil
}

// renderChatImagePart renders one image part, preserving the raw part when one
// was retained.
func renderChatImagePart(msg core.Message) (any, error) {
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		return raw, nil
	}
	imageURL := map[string]any{"url": structuredText(msg)}
	if detail := strings.TrimSpace(msg.Meta[MetaImageDetail]); detail != "" {
		imageURL["detail"] = detail
	}
	return map[string]any{"type": "image_url", "image_url": imageURL}, nil
}

// renderChatToolMessage renders one role=tool message.
func renderChatToolMessage(msg core.Message, originals []any) (map[string]any, error) {
	var base map[string]any
	if original := objectAt(originals, metaInt(msg, MetaMsgIndex)); original != nil {
		base = cloneMap(original)
	} else {
		base = map[string]any{}
	}
	base["role"] = "tool"
	if msg.ToolCallID != "" {
		base["tool_call_id"] = msg.ToolCallID
	}
	resultText := structuredText(msg)
	// Keep a multimodal tool-result array when the extracted text was not
	// edited; otherwise the caller deliberately replaced the content.
	if _, isArray := base["content"].([]any); !isArray || resultText != msg.Meta[MetaOriginalText] {
		base["content"] = resultText
	}
	if name := strings.TrimSpace(msg.ToolName); name != "" {
		base["name"] = name
	}
	return base, nil
}

// upsertChatTools merges tool definitions into the original tools array.
func upsertChatTools(orig any, tools []ToolDef) ([]any, error) {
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
		name := ""
		if fn, ok := asObject(obj["function"]); ok {
			name, _ = asString(fn["name"])
		}
		if name == "" {
			name, _ = asString(obj["name"])
		}
		if name != "" {
			index[name] = i
		}
	}
	result := append([]any(nil), originals...)
	for _, tool := range tools {
		fresh := chatTool(tool)
		if pos, ok := index[tool.Name]; ok {
			base, _ := result[pos].(map[string]any)
			if base == nil {
				base = map[string]any{}
			}
			base["type"] = "function"
			fn, _ := asObject(base["function"])
			if fn == nil {
				fn = map[string]any{}
			}
			fn["name"] = tool.Name
			fn["description"] = tool.Description
			fn["parameters"] = apiToolSchema(tool)
			base["function"] = fn
			result[pos] = base
			continue
		}
		index[tool.Name] = len(result)
		result = append(result, fresh)
	}
	return result, nil
}

// ParseResponse extracts usage and tool calls from a non-stream Chat
// completion.
func (chatAdapter) ParseResponse(body []byte) (*Usage, []ToolCall, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil, fmt.Errorf("%w: empty body", ErrMalformedResponse)
	}
	if trimmed[0] != '{' {
		return nil, nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedResponse)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				Content   json.RawMessage   `json:"content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *chatUsagePayload `json:"usage"`
		Error json.RawMessage   `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrMalformedResponse, err)
	}
	if len(payload.Error) > 0 && !bytes.Equal(bytes.TrimSpace(payload.Error), []byte("null")) {
		return nil, nil, upstreamError("chat", payload.Error)
	}
	var usage *Usage
	if payload.Usage != nil {
		u := payload.Usage.usage()
		usage = &u
	}
	var tools []ToolCall
	for choiceIndex, choice := range payload.Choices {
		for callIndex, raw := range choice.Message.ToolCalls {
			call, err := parseChatToolCall(raw, choiceIndex*1000+callIndex)
			if err != nil {
				return nil, nil, err
			}
			tools = append(tools, call)
		}
	}
	return usage, tools, nil
}

// ParseToolCalls extracts complete tool calls from a non-stream response.
func (a chatAdapter) ParseToolCalls(body []byte) ([]ToolCall, error) {
	_, tools, err := a.ParseResponse(body)
	return tools, err
}

// parseChatToolCall parses one complete tool call object.
func parseChatToolCall(raw json.RawMessage, fallbackIndex int) (ToolCall, error) {
	obj, err := decodeJSONObject(raw)
	if err != nil {
		return ToolCall{}, fmt.Errorf("%w: tool call %d: %v", ErrMalformedResponse, fallbackIndex, err)
	}
	id, _ := asString(obj["id"])
	index := fallbackIndex
	if value, ok := asInt64(obj["index"]); ok {
		index = int(value)
	}
	name := ""
	var args string
	if fn, ok := asObject(obj["function"]); ok {
		name, _ = asString(fn["name"])
		args = parseToolArguments(fn["arguments"])
	} else {
		name, _ = asString(obj["name"])
		args = parseToolArguments(obj["arguments"])
	}
	return ToolCall{ID: id, Name: name, Arguments: args, Index: index}, nil
}

// ParseStreamLine consumes one Chat SSE line ("data: {...}" plus "[DONE]").
func (a chatAdapter) ParseStreamLine(line []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error) {
	if err := ensureAccProtocol(acc, ProtocolOpenAIChat); err != nil {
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
			return nil, markChatCallsDone(acc), nil
		}
		return a.parseStreamData(payload, acc)
	default:
		return nil, nil, nil
	}
}

// chatStreamEnvelope is the union of Chat streaming chunks.
type chatStreamEnvelope struct {
	ID      string `json:"id"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent *string         `json:"reasoning_content"`
			Reasoning        *string         `json:"reasoning"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function *struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"tool_calls"`
			FunctionCall *struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function_call"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsagePayload `json:"usage"`
	Error json.RawMessage   `json:"error"`
}

func (a chatAdapter) parseStreamData(payload []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error) {
	var env chatStreamEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrMalformedStream, err)
	}
	if len(env.Error) > 0 && !bytes.Equal(bytes.TrimSpace(env.Error), []byte("null")) {
		return nil, nil, upstreamError("chat", env.Error)
	}
	if acc.LastEvent == "error" {
		return nil, nil, upstreamError("chat", payload)
	}
	if env.ID != "" {
		acc.ResponseID = env.ID
	}

	var deltas []ToolCallDelta
	for _, choice := range env.Choices {
		if text, ok := chatStreamText(choice.Delta.Content); ok && text != "" {
			acc.text.WriteString(text)
		}
		if choice.Delta.ReasoningContent != nil {
			acc.reasoning.WriteString(*choice.Delta.ReasoningContent)
		} else if choice.Delta.Reasoning != nil {
			acc.reasoning.WriteString(*choice.Delta.Reasoning)
		}
		base := choice.Index * 1000
		for callPos, call := range choice.Delta.ToolCalls {
			index := base + callPos
			if call.Index != nil {
				index = base + *call.Index
			}
			tool := acc.chatCallFor(index)
			if call.ID != "" {
				tool.id = call.ID
			}
			if call.Type != "" {
				tool.typ = call.Type
			}
			name, args := "", ""
			if call.Function != nil {
				name = call.Function.Name
				args = parseToolArguments(call.Function.Arguments)
			} else {
				name = call.Name
				args = parseToolArguments(call.Arguments)
			}
			if name != "" {
				tool.name = name
			}
			if args != "" {
				tool.args.WriteString(args)
			}
			deltas = append(deltas, ToolCallDelta{
				Index:          index,
				ID:             tool.id,
				Name:           tool.name,
				ArgumentsDelta: args,
			})
		}
		if choice.Delta.FunctionCall != nil {
			tool := acc.chatCallFor(base)
			if choice.Delta.FunctionCall.Name != "" {
				tool.name = choice.Delta.FunctionCall.Name
			}
			args := parseToolArguments(choice.Delta.FunctionCall.Arguments)
			if args != "" {
				tool.args.WriteString(args)
			}
			deltas = append(deltas, ToolCallDelta{
				Index:          base,
				Name:           tool.name,
				ArgumentsDelta: args,
			})
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			acc.StopReason = *choice.FinishReason
			deltas = append(deltas, markChatCallsDone(acc)...)
		}
	}

	if env.Usage != nil {
		delta := env.Usage.delta()
		acc.applyUsageDelta(delta)
		if delta.Any() {
			return &delta, deltas, nil
		}
	}
	return nil, deltas, nil
}

// chatStreamText extracts text from a streaming delta.content value, which may
// be a string or an array of text parts.
func chatStreamText(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", false
		}
		return text, true
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", false
		}
		var builder strings.Builder
		for _, partRaw := range parts {
			part, err := decodeJSONObject(partRaw)
			if err != nil {
				continue
			}
			if text, _ := asString(part["text"]); text != "" {
				builder.WriteString(text)
			}
		}
		return builder.String(), true
	default:
		return "", false
	}
}

// chatCallFor returns the accumulator for a Chat tool-call index.
func (a *StreamAcc) chatCallFor(index int) *streamToolCall {
	if a.chatCalls == nil {
		a.chatCalls = make(map[int]*streamToolCall)
	}
	call := a.chatCalls[index]
	if call == nil {
		call = &streamToolCall{index: index}
		a.chatCalls[index] = call
	}
	return call
}

// markChatCallsDone marks every accumulated Chat call complete and returns the
// done deltas exactly once.
func markChatCallsDone(acc *StreamAcc) []ToolCallDelta {
	if acc == nil || len(acc.chatCalls) == 0 {
		return nil
	}
	indexes := sortedIntKeys(acc.chatCalls)
	deltas := make([]ToolCallDelta, 0, len(indexes))
	for _, index := range indexes {
		call := acc.chatCalls[index]
		if call.done {
			continue
		}
		call.done = true
		deltas = append(deltas, ToolCallDelta{
			Index: index,
			ID:    call.id,
			Name:  call.name,
			Done:  true,
		})
	}
	return deltas
}

// RenderToolResult appends a role=tool message carrying the tool output.
func (a chatAdapter) RenderToolResult(call ToolCall, resultJSON []byte, messages []core.Message) ([]core.Message, error) {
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

// cloneStringMap copies a Meta map so per-message edits do not alias.
func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// sortedIntKeys returns map keys in ascending order.
func sortedIntKeys[T any](m map[int]T) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortInts(keys)
	return keys
}

// sortInts is a tiny insertion sort; maps here hold a handful of entries and
// avoiding an import keeps the hot path allocation-free.
func sortInts(values []int) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// compile-time assertions.
var (
	_ Adapter        = chatAdapter{}
	_ ToolCallParser = chatAdapter{}
)
