package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// anthropicAdapter implements the Anthropic Messages dialect.
type anthropicAdapter struct{}

// NewAnthropicAdapter returns the Anthropic Messages adapter.
func NewAnthropicAdapter() Adapter { return anthropicAdapter{} }

func (anthropicAdapter) Protocol() core.Protocol { return ProtocolAnthropic }

// anthropicEnvelope is the subset of POST /v1/messages the adapter inspects.
// RawMessage fields keep the exact client bytes available for preservation.
type anthropicEnvelope struct {
	Model     string            `json:"model"`
	MaxTokens *int64            `json:"max_tokens"`
	Stream    *bool             `json:"stream"`
	System    json.RawMessage   `json:"system"`
	Messages  []json.RawMessage `json:"messages"`
	Tools     []json.RawMessage `json:"tools"`
}

// anthropicMessageEnvelope is one entry of the messages array.
type anthropicMessageEnvelope struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	ID      string          `json:"id"`
}

// anthropicToolEnvelope is one entry of the tools array.
type anthropicToolEnvelope struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ParseRequest flattens an Anthropic Messages request.
func (anthropicAdapter) ParseRequest(body []byte) (*Request, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrMalformedRequest)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedRequest)
	}
	var env anthropicEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedRequest, err)
	}

	system, err := parseAnthropicSystem(env.System)
	if err != nil {
		return nil, err
	}
	systemValue, err := decodeAnthropicSystemValue(env.System)
	if err != nil {
		return nil, err
	}

	req := &Request{
		Protocol:    ProtocolAnthropic,
		Model:       env.Model,
		Stream:      env.Stream != nil && *env.Stream,
		Original:    append([]byte(nil), body...),
		System:      system,
		SystemValue: systemValue,
	}
	if env.MaxTokens != nil {
		req.MaxTokens = *env.MaxTokens
	}

	for i, raw := range env.Messages {
		msgs, err := parseAnthropicMessage(raw, i)
		if err != nil {
			return nil, err
		}
		req.Messages = append(req.Messages, msgs...)
	}

	for _, raw := range env.Tools {
		tool, ok, err := parseAnthropicTool(raw)
		if err != nil {
			return nil, err
		}
		if ok {
			req.Tools = append(req.Tools, tool)
		}
	}
	return req, nil
}

// parseAnthropicSystem flattens the string-or-block system prompt.
func parseAnthropicSystem(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", fmt.Errorf("%w: system: %v", ErrMalformedRequest, err)
		}
		return text, nil
	case '[':
		var blocks []json.RawMessage
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return "", fmt.Errorf("%w: system: %v", ErrMalformedRequest, err)
		}
		parts := make([]string, 0, len(blocks))
		for i, blockRaw := range blocks {
			block, err := decodeJSONObject(blockRaw)
			if err != nil {
				return "", fmt.Errorf("%w: system block %d: %v", ErrMalformedRequest, i, err)
			}
			if typ, _ := asString(block["type"]); typ != "" && typ != "text" {
				continue
			}
			if text, _ := asString(block["text"]); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n\n"), nil
	default:
		return "", fmt.Errorf("%w: system must be a string or an array of blocks", ErrMalformedRequest)
	}
}

// decodeAnthropicSystemValue keeps the exact decoded JSON value of the client
// system slot so an anchored render can forward it unchanged. Numbers are
// preserved as json.Number; absent and null both yield nil.
func decodeAnthropicSystemValue(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("%w: system: %v", ErrMalformedRequest, err)
	}
	return value, nil
}

// parseAnthropicMessage flattens one messages[] entry. A string content becomes
// one text message; an array becomes one core message per block.
func parseAnthropicMessage(raw json.RawMessage, msgIndex int) ([]core.Message, error) {
	var env anthropicMessageEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: message %d: %v", ErrMalformedRequest, msgIndex, err)
	}
	if env.Role == "" {
		return nil, fmt.Errorf("%w: message %d has no role", ErrMalformedRequest, msgIndex)
	}
	meta := map[string]string{MetaMsgIndex: strconv.Itoa(msgIndex)}
	if env.ID != "" {
		meta["raw_id"] = env.ID
	}
	content := bytes.TrimSpace(env.Content)
	if len(content) == 0 {
		return nil, fmt.Errorf("%w: message %d has no content", ErrMalformedRequest, msgIndex)
	}
	switch content[0] {
	case '"':
		var text string
		if err := json.Unmarshal(content, &text); err != nil {
			return nil, fmt.Errorf("%w: message %d content: %v", ErrMalformedRequest, msgIndex, err)
		}
		meta[MetaContentString] = "true"
		return []core.Message{{
			RawID:       env.ID,
			Role:        env.Role,
			ContentType: "text",
			Text:        text,
			Meta:        meta,
		}}, nil
	case '[':
		var blocks []json.RawMessage
		if err := json.Unmarshal(content, &blocks); err != nil {
			return nil, fmt.Errorf("%w: message %d content: %v", ErrMalformedRequest, msgIndex, err)
		}
		out := make([]core.Message, 0, len(blocks))
		for blockIndex, blockRaw := range blocks {
			msg, ok, err := parseAnthropicBlock(blockRaw, env.Role, env.ID, msgIndex, blockIndex)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, msg)
			}
		}
		return out, nil
	case 'n':
		return nil, fmt.Errorf("%w: message %d content is null", ErrMalformedRequest, msgIndex)
	default:
		return nil, fmt.Errorf("%w: message %d content must be a string or an array", ErrMalformedRequest, msgIndex)
	}
}

// parseAnthropicBlock converts one Anthropic content block into a core message.
// Unknown block types are preserved as opaque text messages: the raw block is
// kept in Meta and the renderer replays it unchanged, so a client extension
// survives a compression round-trip.
func parseAnthropicBlock(raw json.RawMessage, role, rawID string, msgIndex, blockIndex int) (core.Message, bool, error) {
	block, err := decodeJSONObject(raw)
	if err != nil {
		return core.Message{}, false, fmt.Errorf("%w: message %d block %d: %v", ErrMalformedRequest, msgIndex, blockIndex, err)
	}
	typ, _ := asString(block["type"])
	meta := map[string]string{
		MetaMsgIndex:   strconv.Itoa(msgIndex),
		MetaBlockIndex: strconv.Itoa(blockIndex),
		MetaRawBlock:   string(bytes.TrimSpace(raw)),
	}
	if rawID != "" {
		meta["raw_id"] = rawID
	}
	msg := core.Message{RawID: rawID, Role: role, Meta: meta}

	switch typ {
	case "text":
		text, _ := asString(block["text"])
		msg.ContentType = "text"
		msg.Text = text
	case "thinking":
		text, _ := asString(block["thinking"])
		msg.ContentType = "reasoning"
		msg.Text = text
	case "redacted_thinking":
		msg.ContentType = "reasoning"
	case "tool_use":
		id, _ := asString(block["id"])
		name, _ := asString(block["name"])
		msg.ContentType = "tool-call"
		msg.ToolCallID = id
		msg.ToolName = name
		msg.Text = parseToolArguments(block["input"])
	case "tool_result":
		id, _ := asString(block["tool_use_id"])
		msg.ContentType = "tool-result"
		msg.ToolCallID = id
		msg.Text = flattenAnthropicToolResult(block["content"])
		meta[MetaOriginalText] = msg.Text
		if isErr, ok := block["is_error"].(bool); ok && isErr {
			meta[MetaIsError] = "true"
		}
	case "image":
		msg.ContentType = "image"
		msg.Text = anthropicImageText(block)
	case "document", "search_result", "server_tool_use", "web_search_tool_result":
		// Recognized but not modeled: replay the raw block on render.
		msg.ContentType = "text"
	default:
		msg.ContentType = "text"
	}
	return msg, true, nil
}

// flattenAnthropicToolResult converts a tool_result content value (string or
// array of blocks) into plain text. The parameter is any because decoded JSON
// objects expose content as any.
func flattenAnthropicToolResult(raw any) string {
	switch value := raw.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.RawMessage:
		return flattenAnthropicToolResultRaw(value)
	case []byte:
		return flattenAnthropicToolResultRaw(value)
	case []any:
		parts := make([]string, 0, len(value))
		for _, entry := range value {
			block, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if text, _ := asString(block["text"]); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		encoded, err := marshalNoEscape(value)
		if err != nil {
			return ""
		}
		return flattenAnthropicToolResultRaw(encoded)
	}
}

// flattenAnthropicToolResultRaw flattens raw tool_result content JSON.
func flattenAnthropicToolResultRaw(raw []byte) string {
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
		var blocks []json.RawMessage
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return ""
		}
		var decoded []any
		for _, blockRaw := range blocks {
			block, err := decodeJSONObject(blockRaw)
			if err != nil {
				continue
			}
			decoded = append(decoded, block)
		}
		return flattenAnthropicToolResult(decoded)
	}
	return ""
}

// anthropicImageText extracts a useful text stand-in (URL / data URI) for an
// image block. The raw block remains authoritative on render.
func anthropicImageText(block map[string]any) string {
	source, ok := asObject(block["source"])
	if !ok {
		return ""
	}
	typ, _ := asString(source["type"])
	switch typ {
	case "url":
		url, _ := asString(source["url"])
		return url
	case "base64":
		media, _ := asString(source["media_type"])
		return "data:" + media + ";base64"
	default:
		return ""
	}
}

// AnthropicSystemGlobalScope reports whether any client system block pins
// cache_control.scope == "global" (billion-context #2648) in a raw request
// body. It is the byte-shaped entry point for callers that have not parsed the
// request; AnthropicSystemValueGlobalScope is the decoded-value form.
//
// Anthropic renders tools BEFORE system, so a compression tool injected by the
// relay (narrower scope) would land ahead of a global-scope block and the
// upstream rejects the request ("scope:global … found after content with a
// narrower cache scope"). The engine stands down for such requests and forwards
// them untouched.
func AnthropicSystemGlobalScope(body []byte) bool {
	system := anthropicSystemRaw(body)
	if len(system) == 0 || system[0] != '[' {
		return false
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(system, &blocks); err != nil {
		return false
	}
	decoded := make([]any, 0, len(blocks))
	for _, raw := range blocks {
		block, err := decodeJSONObject(raw)
		if err != nil {
			continue
		}
		decoded = append(decoded, block)
	}
	return AnthropicSystemValueGlobalScope(decoded)
}

// AnthropicSystemValueGlobalScope reports whether a decoded system-slot value
// (a string, a []any of blocks, or nil) carries one block whose
// cache_control.scope is "global" (#2648). This is the signal the engine uses
// to skip compression and forward the request untouched.
func AnthropicSystemValueGlobalScope(system any) bool {
	blocks, ok := system.([]any)
	if !ok {
		return false
	}
	for _, entry := range blocks {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		cacheControl, ok := asObject(block["cache_control"])
		if !ok {
			continue
		}
		if scope, _ := asString(cacheControl["scope"]); scope == "global" {
			return true
		}
	}
	return false
}

// AnthropicSystemValueCarriesCacheControl reports whether a decoded
// system-slot value already carries a cache_control breakpoint on any block.
// A string system cannot carry one. When this is true the client owns the
// system breakpoint and the relay must not stamp it.
func AnthropicSystemValueCarriesCacheControl(system any) bool {
	blocks, ok := system.([]any)
	if !ok {
		return false
	}
	for _, entry := range blocks {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if block["cache_control"] != nil {
			return true
		}
	}
	return false
}

// AnthropicToolsCarryCacheControl reports whether any client tools entry
// carries cache_control (billion-context WC-010). Anthropic's four-breakpoint
// budget spans system blocks + tools entries + message blocks combined, so a
// tools-only client mark must suppress the relay's own stamps or the fifth
// breakpoint fails upstream.
//
// Presence is checked the way the reference checks it (`!== undefined`), not
// truthiness: an explicit null cache_control still occupies the client's slot
// and still means the client owns the tools side of the budget.
func AnthropicToolsCarryCacheControl(body []byte) bool {
	var envelope struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return false
	}
	for _, raw := range envelope.Tools {
		tool, err := decodeJSONObject(raw)
		if err != nil {
			continue
		}
		if _, ok := tool["cache_control"]; ok {
			return true
		}
	}
	return false
}

// MessageCarriesCacheControl reports whether a parsed message retained a
// client-supplied cache_control: either an explicit MetaCacheControl value or a
// raw content block that carried one.
func MessageCarriesCacheControl(msg core.Message) bool {
	if strings.TrimSpace(msg.Meta[MetaCacheControl]) != "" {
		return true
	}
	raw := strings.TrimSpace(msg.Meta[MetaRawBlock])
	if raw == "" {
		return false
	}
	block, err := decodeJSONObject([]byte(raw))
	if err != nil {
		return false
	}
	return block["cache_control"] != nil
}

// MessagesCarryCacheControl reports whether any message of the parsed request
// carries a client-supplied cache_control. Client-managed caching wins: the
// engine then adds no marks of its own.
func MessagesCarryCacheControl(messages []core.Message) bool {
	for _, msg := range messages {
		if MessageCarriesCacheControl(msg) {
			return true
		}
	}
	return false
}

// anthropicSystemRaw extracts the raw system JSON from a request body.
func anthropicSystemRaw(body []byte) json.RawMessage {
	var envelope struct {
		System json.RawMessage `json:"system"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil
	}
	return bytes.TrimSpace(envelope.System)
}

// parseAnthropicTool converts one tools[] entry.
func parseAnthropicTool(raw json.RawMessage) (ToolDef, bool, error) {
	var env anthropicToolEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ToolDef{}, false, fmt.Errorf("%w: tool: %v", ErrMalformedRequest, err)
	}
	if env.Name == "" {
		return ToolDef{}, false, nil
	}
	var schema map[string]any
	if len(bytes.TrimSpace(env.InputSchema)) > 0 && !bytes.Equal(bytes.TrimSpace(env.InputSchema), []byte("null")) {
		if err := json.Unmarshal(env.InputSchema, &schema); err != nil {
			return ToolDef{}, false, fmt.Errorf("%w: tool %q input_schema: %v", ErrMalformedRequest, env.Name, err)
		}
	}
	return ToolDef{Name: env.Name, Description: env.Description, Schema: schema}, true, nil
}

// RenderRequest rebuilds an Anthropic Messages body. Only system, messages and
// tools are touched; every other field of req.Original is preserved.
//
// The cache-preserving path (billion-context #1085/#1637) is selected by
// opts.StableSystem: the client's own system value is forwarded byte-stably, the
// compression doctrine and any detected system-drift notes ride as trailing user
// turns, and cache_control breakpoints are stamped on the messages named by
// opts.CacheMarks and, when opts.CacheSystem is set, on the system head.
// Ephemeral tails never carry a breakpoint. Client-supplied cache_control maps
// on system blocks, message blocks and tools entries are preserved exactly; the
// caller suppresses opts.CacheMarks/opts.CacheSystem when the client manages
// caching (AnthropicMessagesCarryCacheControl / AnthropicToolsCarryCacheControl
// / AnthropicSystemValueGlobalScope). Rendering is deterministic: the same
// Request, messages and options produce identical bytes.
func (anthropicAdapter) RenderRequest(req *Request, messages []core.Message, opts RenderOptions) ([]byte, error) {
	if req == nil {
		return nil, ErrNilRequest
	}
	fields, err := baseRequestFields(req)
	if err != nil {
		return nil, err
	}

	// Anthropic has no system role inside messages. The client system prompt
	// lives in Request.System/Original; every core system message (compressed
	// section or emergency summary) is conversation-positioned and renders in
	// place as a user text block.
	var systemValue any
	var hasSystem bool
	if opts.StableSystem != nil {
		// Anchored head: forward the client's own value untouched. The doctrine
		// must NOT be appended here — it rides as a trailing note instead.
		systemValue = opts.StableSystem.Value
		hasSystem = !isEmptySystemValue(systemValue)
	} else {
		systemValue, hasSystem, err = renderAnthropicSystem(fields["system"], req.System, opts.SystemAppend)
		if err != nil {
			return nil, err
		}
	}
	if opts.CacheSystem {
		systemValue = StampAnthropicSystemCacheControl(systemValue, true)
	}
	if hasSystem {
		fields["system"] = systemValue
	} else {
		delete(fields, "system")
	}

	originals, err := originalMessageList(fields["messages"])
	if err != nil {
		return nil, err
	}
	rendered, err := renderAnthropicMessages(messages, originals, opts.CacheMarks)
	if err != nil {
		return nil, err
	}
	// Wire-ephemeral tail (#451): standing notes first, then the nudge or the
	// decided directive. One ephemeral user turn each, never part of the stable
	// prefix, re-injected from session state every turn. Both are placed with
	// opts.NudgePlacement: the engine asks for TailBeforeTrailingSystemRun on
	// Anthropic (billion-context #5432) so a client trailing system run stays at
	// the array end and the added user turns precede it. Without such a run the
	// bytes are identical to a plain append.
	additions := make([]any, 0, len(opts.SystemNotes)+1)
	for _, note := range opts.SystemNotes {
		text := strings.TrimSpace(note)
		if text == "" {
			continue
		}
		additions = append(additions, map[string]any{"role": "user", "content": text})
	}
	if nudge := strings.TrimSpace(opts.NudgeText); nudge != "" {
		// The nudge is an ephemeral trailing user turn, not part of the stable
		// system prompt, so the cached system/tool prefix is untouched.
		additions = append(additions, map[string]any{"role": "user", "content": nudge})
	}
	rendered = PlaceEphemeralTail(rendered, additions, opts.NudgePlacement)
	fields["messages"] = rendered

	if _, ok := fields["model"]; !ok && req.Model != "" {
		fields["model"] = req.Model
	}
	if _, ok := fields["max_tokens"]; !ok && req.MaxTokens > 0 {
		fields["max_tokens"] = req.MaxTokens
	}
	if _, ok := fields["stream"]; !ok && req.Stream {
		fields["stream"] = true
	}

	if tools := opts.Tools; tools != nil {
		updated, err := upsertAnthropicTools(fields["tools"], tools)
		if err != nil {
			return nil, err
		}
		fields["tools"] = updated
	}
	if choice := strings.TrimSpace(opts.ToolChoice); choice != "" {
		fields["tool_choice"] = map[string]any{"type": "tool", "name": choice}
	}

	out, err := marshalNoEscape(fields)
	if err != nil {
		return nil, fmt.Errorf("wire: render anthropic request: %w", err)
	}
	return out, nil
}

// isEmptySystemValue reports whether a system-slot value carries no prompt.
func isEmptySystemValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	default:
		return false
	}
}

// StampAnthropicSystemCacheControl ports billion-context
// stampAnthropicSystemCacheControl(systemOut, ours). When the relay manages
// caching (ours true), the system head carries the fourth breakpoint: the
// four-block budget is three message marks + one system breakpoint.
//
// Client-managed caching wins: ours=false returns the value untouched, and a
// client-supplied cache_control on ANY system block returns the value
// untouched. Only when no block carries one is the LAST block stamped, which
// is exactly where the reference puts the system breakpoint (the stable tail
// of the assembled head).
//
// A string system is converted to one text block deterministically —
// semantically identical for Anthropic and stable across turns, and a string
// system can carry no client cache_control, so the conversion never discards
// one. The last block is replaced, never mutated in place, because the array
// may share block references with the frozen client head (#1085).
func StampAnthropicSystemCacheControl(systemOut any, ours bool) any {
	if !ours {
		return systemOut
	}
	switch v := systemOut.(type) {
	case string:
		if v == "" {
			return systemOut
		}
		return []any{map[string]any{
			"type":          "text",
			"text":          v,
			"cache_control": cacheControlEphemeral(),
		}}
	case []any:
		if len(v) == 0 || AnthropicSystemValueCarriesCacheControl(v) {
			return systemOut
		}
		last := len(v) - 1
		out := append([]any(nil), v...)
		block, ok := out[last].(map[string]any)
		if !ok {
			return systemOut
		}
		marked := cloneMap(block)
		marked["cache_control"] = cacheControlEphemeral()
		out[last] = marked
		return out
	default:
		return systemOut
	}
}

// cacheControlEphemeral is a fresh ephemeral breakpoint value.
func cacheControlEphemeral() map[string]any {
	return map[string]any{"type": "ephemeral"}
}

// BuildAnthropicSystem ports billion-context buildSystem: it renders the
// anchored head text back into the client's original shape. A block-array
// system becomes ONE text block carrying the client's cache_control (the first
// one found); a string system stays a string. The renderer never mutates the
// original value.
func BuildAnthropicSystem(text string, original any) any {
	if blocks, ok := original.([]any); ok && len(blocks) > 0 {
		block := map[string]any{"type": "text", "text": text}
		for _, entry := range blocks {
			if obj, ok := entry.(map[string]any); ok && obj["cache_control"] != nil {
				block["cache_control"] = obj["cache_control"]
				break
			}
		}
		return []any{block}
	}
	return text
}

// renderAnthropicSystem appends the rendered system text to the original
// system value, preserving a string or block-array shape. Appending a new text
// block (rather than rewriting the last one) keeps any cache_control breakpoint
// on the original block intact.
func renderAnthropicSystem(orig any, fallback, appendText string) (any, bool, error) {
	switch value := orig.(type) {
	case nil:
		combined := appendSystemText(fallback, appendText)
		if combined == "" {
			return nil, false, nil
		}
		return combined, true, nil
	case string:
		combined := appendSystemText(value, appendText)
		return combined, true, nil
	case []any:
		blocks := append([]any(nil), value...)
		if strings.TrimSpace(appendText) != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": strings.TrimSpace(appendText)})
		}
		return blocks, true, nil
	default:
		return nil, false, fmt.Errorf("%w: system must be a string or an array of blocks", ErrMalformedRequest)
	}
}

// renderAnthropicMessages groups core messages back into Anthropic messages.
// Consecutive core messages from the same original message (or a synthetic run
// of the same wire role) are merged into one content array. A message named by
// marks receives an explicit cache_control breakpoint on its own block; marks
// are only ever computed over stable messages, so ephemeral tails are never
// marked. anthropicMarkTargets enforces the three-message mark cap per render
// and picks the last carrier of each marked identity, which keeps the total
// inside Anthropic's four-breakpoint budget even when several blocks share one
// host id.
func renderAnthropicMessages(messages []core.Message, originals []any, marks map[string]bool) ([]any, error) {
	out := make([]any, 0, len(messages))
	targets := anthropicMarkTargets(messages, marks)
	messageIndex := 0
	for _, group := range groupMessages(messages, anthropicWireRole) {
		if group.role == "system" {
			messageIndex += len(group.messages)
			continue
		}
		var base map[string]any
		var originalMsg map[string]any
		if group.msgIndex >= 0 {
			originalMsg = objectAt(originals, group.msgIndex)
		}
		if originalMsg != nil {
			base = cloneMap(originalMsg)
		} else {
			base = map[string]any{}
		}
		base["role"] = group.role

		blocks := make([]any, 0, len(group.messages))
		for _, msg := range group.messages {
			block, include, err := renderAnthropicBlock(msg)
			if err != nil {
				return nil, err
			}
			if include {
				if targets[messageIndex] {
					applyCacheMark(block)
				}
				blocks = append(blocks, block)
			}
			messageIndex++
		}

		// Preserve the client's bare-string content shape. The fast path is a
		// positional original (the normal request path); the fallback covers
		// snapshot/transcript rows, whose composite msg_index cannot address the
		// live request array but whose MetaContentString remembers the shape.
		// Keeping the shape is what makes a rendered prefix byte-identical
		// across turns instead of oscillating between "text" and [{type:text}].
		_, originalIsString := originalMsg["content"].(string)
		if !originalIsString && originalMsg == nil && len(group.messages) == 1 {
			originalIsString = group.messages[0].Meta[MetaContentString] == "true"
		}
		if originalIsString && len(blocks) == 1 {
			if block, ok := blocks[0].(map[string]any); ok {
				if typ, _ := asString(block["type"]); typ == "text" {
					text, _ := asString(block["text"])
					if _, hasCache := block["cache_control"]; !hasCache {
						base["content"] = text
						out = append(out, base)
						continue
					}
				}
			}
			// Keep the original string shape even if the block gained an
			// unexpected cache_control: a string is closer to the client's
			// original request and still valid.
		}
		base["content"] = blocks
		out = append(out, base)
	}
	return out, nil
}

// applyCacheMark stamps one ephemeral breakpoint on a rendered block. Only the
// block types Anthropic accepts a breakpoint on are marked; thinking-family and
// opaque vendor blocks keep their bytes. A block that already carries a
// client-supplied cache_control keeps it EXACTLY (map, ttl and scope included):
// the relay adds breakpoints, it never rewrites the client's.
func applyCacheMark(block map[string]any) {
	if block == nil {
		return
	}
	if block["cache_control"] != nil {
		return
	}
	typ, _ := asString(block["type"])
	switch typ {
	case "text", "tool_use", "tool_result":
		block["cache_control"] = cacheControlEphemeral()
	}
}

// renderAnthropicBlock renders one core message as an Anthropic content block,
// starting from the original raw block when one was retained.
func renderAnthropicBlock(msg core.Message) (map[string]any, bool, error) {
	raw, err := rawBlockObject(msg)
	if err != nil {
		return nil, false, err
	}

	switch msg.ContentType {
	case "", "text":
		rawType, _ := asString(raw["type"])
		if rawType != "" && rawType != "text" {
			// Unknown/opaque block parsed as text: replay it unchanged.
			return raw, true, nil
		}
		if raw == nil {
			raw = map[string]any{"type": "text"}
		}
		raw["type"] = "text"
		raw["text"] = msg.Text
		applyMetaExtras(raw, msg)
		return raw, true, nil

	case "tool-call":
		if raw == nil {
			raw = map[string]any{"type": "tool_use"}
		}
		raw["type"] = "tool_use"
		if msg.ToolCallID != "" {
			raw["id"] = msg.ToolCallID
		}
		if msg.ToolName != "" {
			raw["name"] = msg.ToolName
		}
		input, err := decodeToolInput(msg.Text)
		if err != nil {
			// A model can emit invalid tool arguments; the engine still needs a
			// follow-up request so it can return a tool error to the model. Fall
			// back to the retained raw input, then to an empty object.
			if existing, ok := raw["input"].(map[string]any); !ok || existing == nil {
				raw["input"] = map[string]any{}
			}
		} else {
			raw["input"] = input
		}
		applyMetaExtras(raw, msg)
		return raw, true, nil

	case "tool-result":
		if raw == nil {
			raw = map[string]any{"type": "tool_result"}
		}
		raw["type"] = "tool_result"
		if msg.ToolCallID != "" {
			raw["tool_use_id"] = msg.ToolCallID
		}
		resultText := structuredText(msg)
		switch {
		case resultText == "":
			if raw["content"] == nil {
				raw["content"] = ""
			}
		case resultText == msg.Meta[MetaOriginalText]:
			// The text was not edited; keep the original content shape so image
			// and document parts inside a tool_result survive.
			if _, isArray := raw["content"].([]any); !isArray {
				raw["content"] = resultText
			}
		default:
			raw["content"] = resultText
		}
		if msg.Meta[MetaIsError] == "true" {
			raw["is_error"] = true
		}
		applyMetaExtras(raw, msg)
		return raw, true, nil

	case "reasoning":
		if raw == nil {
			raw = map[string]any{"type": "thinking"}
		}
		rawType, _ := asString(raw["type"])
		if rawType == "redacted_thinking" {
			return raw, true, nil
		}
		raw["type"] = "thinking"
		raw["thinking"] = msg.Text
		if sig := strings.TrimSpace(msg.Meta[MetaSignature]); sig != "" {
			raw["signature"] = sig
		}
		applyMetaExtras(raw, msg)
		return raw, true, nil

	case "image":
		if raw != nil {
			return raw, true, nil
		}
		block, err := syntheticAnthropicImage(msg)
		if err != nil {
			return nil, false, err
		}
		return block, true, nil

	default:
		if raw != nil {
			return raw, true, nil
		}
		return map[string]any{"type": "text", "text": msg.Text}, true, nil
	}
}

// syntheticAnthropicImage builds an image block for a core message that has no
// retained raw block. Supported Meta spellings:
//
//	url          -> {"type":"image","source":{"type":"url","url":...}}
//	data+media_type -> base64 source
//
// A plain http(s) Text is treated as a URL; a data: URI is decoded into a
// base64 source.
func syntheticAnthropicImage(msg core.Message) (map[string]any, error) {
	if url := strings.TrimSpace(msg.Meta["url"]); url != "" {
		return map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "url", "url": url},
		}, nil
	}
	if data := strings.TrimSpace(msg.Meta["data"]); data != "" {
		media := strings.TrimSpace(msg.Meta["media_type"])
		if media == "" {
			media = "application/octet-stream"
		}
		return map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "base64", "media_type": media, "data": data},
		}, nil
	}
	text := strings.TrimSpace(structuredText(msg))
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
		return map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "url", "url": text},
		}, nil
	}
	if strings.HasPrefix(text, "data:") {
		media, data, ok := parseDataURI(text)
		if ok {
			return map[string]any{
				"type":   "image",
				"source": map[string]any{"type": "base64", "media_type": media, "data": data},
			}, nil
		}
	}
	return nil, fmt.Errorf("%w: image message has no raw source or usable url/data", ErrMalformedRequest)
}

// upsertAnthropicTools merges the requested tool definitions into the client's
// original tools array. Original entries keep their position and unknown fields
// (cache_control, vendor extensions); new tools are appended.
func upsertAnthropicTools(orig any, tools []ToolDef) ([]any, error) {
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
		if name, _ := asString(obj["name"]); name != "" {
			index[name] = i
		}
	}
	result := append([]any(nil), originals...)
	for _, tool := range tools {
		fresh := anthropicTool(tool)
		if pos, ok := index[tool.Name]; ok {
			base, _ := result[pos].(map[string]any)
			if base == nil {
				base = map[string]any{}
			}
			base["name"] = fresh["name"]
			base["description"] = fresh["description"]
			base["input_schema"] = fresh["input_schema"]
			result[pos] = base
			continue
		}
		index[tool.Name] = len(result)
		result = append(result, fresh)
	}
	return result, nil
}

// ParseResponse extracts usage and tool_use blocks from a non-stream Anthropic
// message.
func (anthropicAdapter) ParseResponse(body []byte) (*Usage, []ToolCall, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil, fmt.Errorf("%w: empty body", ErrMalformedResponse)
	}
	if trimmed[0] != '{' {
		return nil, nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedResponse)
	}
	var payload struct {
		Type    string                 `json:"type"`
		Content []json.RawMessage      `json:"content"`
		Usage   *anthropicUsagePayload `json:"usage"`
		Error   json.RawMessage        `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrMalformedResponse, err)
	}
	if len(payload.Error) > 0 && !bytes.Equal(bytes.TrimSpace(payload.Error), []byte("null")) {
		return nil, nil, upstreamError("anthropic", payload.Error)
	}
	var usage *Usage
	if payload.Usage != nil {
		u := payload.Usage.usage()
		usage = &u
	}
	tools, err := parseAnthropicToolUseBlocks(payload.Content)
	if err != nil {
		return nil, nil, err
	}
	return usage, tools, nil
}

// ParseToolCalls extracts complete tool_use blocks from a non-stream response.
func (a anthropicAdapter) ParseToolCalls(body []byte) ([]ToolCall, error) {
	_, tools, err := a.ParseResponse(body)
	return tools, err
}

// parseAnthropicToolUseBlocks walks response content blocks in order.
func parseAnthropicToolUseBlocks(blocks []json.RawMessage) ([]ToolCall, error) {
	var tools []ToolCall
	for i, raw := range blocks {
		block, err := decodeJSONObject(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: content block %d: %v", ErrMalformedResponse, i, err)
		}
		typ, _ := asString(block["type"])
		if typ != "tool_use" {
			continue
		}
		id, _ := asString(block["id"])
		name, _ := asString(block["name"])
		tools = append(tools, ToolCall{
			ID:        id,
			Name:      name,
			Arguments: parseToolArguments(block["input"]),
			Index:     i,
		})
	}
	return tools, nil
}

// ParseStreamLine consumes one Anthropic SSE line. The caller feeds every line
// (event:, data:, comments, blanks) unchanged.
func (a anthropicAdapter) ParseStreamLine(line []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error) {
	if err := ensureAccProtocol(acc, ProtocolAnthropic); err != nil {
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

// anthropicStreamEnvelope is the union of all Anthropic SSE data payloads.
type anthropicStreamEnvelope struct {
	Type    string `json:"type"`
	Message *struct {
		ID    string                 `json:"id"`
		Usage *anthropicUsagePayload `json:"usage"`
	} `json:"message"`
	Usage        *anthropicUsagePayload `json:"usage"`
	Index        *int                   `json:"index"`
	ContentBlock *struct {
		Type     string          `json:"type"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		Signature   string `json:"signature"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Error json.RawMessage `json:"error"`
}

func (a anthropicAdapter) parseStreamData(payload []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error) {
	var env anthropicStreamEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrMalformedStream, err)
	}
	typ := env.Type
	if typ == "" {
		typ = acc.LastEvent
	}

	switch typ {
	case "message_start":
		if env.Message != nil {
			if env.Message.ID != "" {
				acc.ResponseID = env.Message.ID
			}
			if env.Message.Usage != nil {
				delta := env.Message.Usage.delta()
				acc.anthropicStart = Usage{
					Input:      delta.Input,
					Output:     delta.Output,
					CacheRead:  delta.CacheRead,
					CacheWrite: delta.CacheWrite,
				}
				acc.startSeen = true
				acc.applyUsageDelta(delta)
				if delta.Any() {
					return &delta, nil, nil
				}
				return nil, nil, nil
			}
		}
		if env.Usage != nil {
			delta := env.Usage.delta()
			acc.applyUsageDelta(delta)
			if delta.Any() {
				return &delta, nil, nil
			}
		}
		return nil, nil, nil

	case "message_delta":
		if env.Delta != nil && env.Delta.StopReason != "" {
			acc.StopReason = env.Delta.StopReason
		}
		if env.Usage == nil {
			return nil, nil, nil
		}
		delta := env.Usage.delta()
		acc.applyUsageDelta(delta)
		if delta.Any() {
			return &delta, nil, nil
		}
		return nil, nil, nil

	case "content_block_start":
		block := acc.blockFor(indexOrZero(env.Index))
		if env.ContentBlock != nil {
			block.typ = env.ContentBlock.Type
			block.id = env.ContentBlock.ID
			block.name = env.ContentBlock.Name
			block.initial = parseToolArguments(env.ContentBlock.Input)
			block.text.WriteString(env.ContentBlock.Text)
			block.thinking.WriteString(env.ContentBlock.Thinking)
			if env.ContentBlock.Type == "text" && env.ContentBlock.Text != "" {
				acc.text.WriteString(env.ContentBlock.Text)
			}
			if env.ContentBlock.Type == "thinking" && env.ContentBlock.Thinking != "" {
				acc.reasoning.WriteString(env.ContentBlock.Thinking)
			}
			if env.ContentBlock.Type == "tool_use" {
				return nil, []ToolCallDelta{{
					Index: block.index,
					ID:    block.id,
					Name:  block.name,
				}}, nil
			}
		}
		return nil, nil, nil

	case "content_block_delta":
		block := acc.blockFor(indexOrZero(env.Index))
		if env.Delta == nil {
			return nil, nil, nil
		}
		deltaType := env.Delta.Type
		if deltaType == "" {
			switch {
			case env.Delta.PartialJSON != "":
				deltaType = "input_json_delta"
			case env.Delta.Thinking != "":
				deltaType = "thinking_delta"
			case env.Delta.Text != "":
				deltaType = "text_delta"
			}
		}
		switch deltaType {
		case "text_delta":
			block.text.WriteString(env.Delta.Text)
			acc.text.WriteString(env.Delta.Text)
		case "thinking_delta":
			block.thinking.WriteString(env.Delta.Thinking)
			acc.reasoning.WriteString(env.Delta.Thinking)
		case "input_json_delta":
			block.args.WriteString(env.Delta.PartialJSON)
			return nil, []ToolCallDelta{{
				Index:          block.index,
				ID:             block.id,
				Name:           block.name,
				ArgumentsDelta: env.Delta.PartialJSON,
			}}, nil
		case "signature_delta":
			// Signatures belong to the raw block; nothing to accumulate.
		default:
			// Unknown delta type: tolerate it rather than failing the stream.
		}
		return nil, nil, nil

	case "content_block_stop":
		index := indexOrZero(env.Index)
		block := acc.blockFor(index)
		block.stopped = true
		if block.typ == "tool_use" {
			return nil, []ToolCallDelta{{
				Index: block.index,
				ID:    block.id,
				Name:  block.name,
				Done:  true,
			}}, nil
		}
		return nil, nil, nil

	case "message_stop":
		acc.Done = true
		return nil, nil, nil

	case "ping":
		return nil, nil, nil

	case "error":
		if len(env.Error) > 0 {
			return nil, nil, upstreamError("anthropic", env.Error)
		}
		return nil, nil, fmt.Errorf("%w: anthropic: unknown error event", ErrUpstreamError)

	default:
		// Unknown event types (including provider keep-alives) are ignored.
		return nil, nil, nil
	}
}

// blockFor returns the accumulator for index, creating it with the correct
// protocol.
func (a *StreamAcc) blockFor(index int) *streamBlock {
	if a.blocks == nil {
		a.blocks = make(map[int]*streamBlock)
	}
	block := a.blocks[index]
	if block == nil {
		block = &streamBlock{index: index}
		a.blocks[index] = block
	}
	return block
}

// indexOrZero dereferences an optional JSON index.
func indexOrZero(index *int) int {
	if index == nil {
		return 0
	}
	return *index
}

// RenderToolResult appends an Anthropic user message carrying one tool_result
// block. Consecutive results from a multi-call turn are grouped by the message
// renderer into one user message with several tool_result blocks.
func (a anthropicAdapter) RenderToolResult(call ToolCall, resultJSON []byte, messages []core.Message) ([]core.Message, error) {
	if call.ID == "" {
		return nil, fmt.Errorf("%w: %s", ErrEmptyToolCallID, call.Name)
	}
	out := append([]core.Message(nil), messages...)
	out = append(out, core.Message{
		Role:        "user",
		ContentType: "tool-result",
		Text:        string(resultJSON),
		ToolCallID:  call.ID,
		ToolName:    call.Name,
		Meta:        map[string]string{MetaToolName: call.Name},
	})
	return out, nil
}

// baseRequestFields decodes req.Original as the preservation base. A nil or
// empty Original starts from the small set of fields the Request carries.
func baseRequestFields(req *Request) (map[string]any, error) {
	if req == nil {
		return nil, ErrNilRequest
	}
	if len(bytes.TrimSpace(req.Original)) > 0 {
		fields, err := decodeJSONObject(req.Original)
		if err != nil {
			return nil, err
		}
		return fields, nil
	}
	fields := map[string]any{}
	if req.Model != "" {
		fields["model"] = req.Model
	}
	if req.Stream {
		fields["stream"] = true
	}
	return fields, nil
}

// originalMessageList extracts the messages/input array from a decoded body.
func originalMessageList(value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	arr, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: messages must be an array", ErrMalformedRequest)
	}
	return arr, nil
}

// objectAt returns originals[index] when it is a JSON object.
func objectAt(originals []any, index int) map[string]any {
	if index < 0 || index >= len(originals) {
		return nil
	}
	obj, _ := originals[index].(map[string]any)
	return obj
}

// cloneMap makes a shallow copy; callers mutate the top level only.
func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// messageGroup is a run of core messages that render as one wire message.
type messageGroup struct {
	role     string
	msgIndex int
	messages []core.Message
}

// groupMessages groups consecutive core messages by wire role and original
// message index. A negative index means the message is synthetic (summary,
// nudge, injected reminder); consecutive synthetic messages of the same role
// are grouped, which is what a model turn with text plus tool calls needs.
func groupMessages(messages []core.Message, roleOf func(core.Message) string) []messageGroup {
	groups := make([]messageGroup, 0, len(messages))
	for _, msg := range messages {
		role := roleOf(msg)
		idx := metaInt(msg, MetaMsgIndex)
		key := idx
		if idx < 0 {
			key = -1
		}
		if n := len(groups); n > 0 {
			last := &groups[n-1]
			if last.role == role && last.msgIndex == key {
				last.messages = append(last.messages, msg)
				continue
			}
		}
		groups = append(groups, messageGroup{role: role, msgIndex: key, messages: []core.Message{msg}})
	}
	return groups
}

// anthropicWireRole maps core roles to Anthropic message roles.
func anthropicWireRole(msg core.Message) string {
	if msg.Role == "assistant" {
		return "assistant"
	}
	// system/developer/tool/user all map to Anthropic's user role; core system
	// messages are inline summary carriers, not the top-level system prompt.
	return "user"
}

// metaInt parses a Meta integer, returning -1 when absent or invalid.
func metaInt(msg core.Message, key string) int {
	raw := strings.TrimSpace(msg.Meta[key])
	if raw == "" {
		return -1
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return -1
	}
	return n
}

// rawBlockObject decodes Meta[raw_block]. A missing or invalid value yields a
// new empty map (invalid raw is a renderer error).
func rawBlockObject(msg core.Message) (map[string]any, error) {
	raw := strings.TrimSpace(msg.Meta[MetaRawBlock])
	if raw == "" {
		return nil, nil
	}
	obj, err := decodeJSONObject([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: retained raw block: %v", ErrMalformedRequest, err)
	}
	return obj, nil
}

// applyMetaExtras re-applies block-level fields the core may carry separately
// from the raw block (cache_control, is_error).
func applyMetaExtras(block map[string]any, msg core.Message) {
	if raw := strings.TrimSpace(msg.Meta[MetaCacheControl]); raw != "" {
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err == nil {
			block["cache_control"] = value
		}
	}
}

// decodeToolInput parses tool-call argument text into a JSON value. Empty text
// means an empty object, matching an Anthropic tool_use with no arguments.
func decodeToolInput(text string) (any, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	if err := ensureEOF(dec); err != nil {
		return nil, err
	}
	if value == nil {
		return map[string]any{}, nil
	}
	return value, nil
}

// parseDataURI splits a data: URI into media type and base64 payload.
func parseDataURI(uri string) (string, string, bool) {
	rest := strings.TrimPrefix(uri, "data:")
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", false
	}
	header := rest[:comma]
	payload := rest[comma+1:]
	if !strings.HasSuffix(header, ";base64") {
		return "", "", false
	}
	media := strings.TrimSuffix(header, ";base64")
	if media == "" {
		return "", "", false
	}
	return media, payload, true
}

// compile-time assertions that the concrete adapters satisfy the interfaces.
var (
	_ Adapter        = anthropicAdapter{}
	_ ToolCallParser = anthropicAdapter{}
)
