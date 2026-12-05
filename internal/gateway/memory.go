package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// Causal-memory bounds. They are deliberately independent of the model context
// window: retrieval is an additive hint, never the main context.
const (
	maxMemoryQueryChars      = 2000
	maxMemoryResponseChars   = 16000
	maxMemoryConversation    = 4000
	maxMemoryRememberMessage = 2000
	maxMemoryRememberCount   = 20
)

// memoryStats is the content-free outcome of one retrieval attempt.
type memoryStats struct {
	RetrievedCount int64
	InjectedChars  int64
	InjectedTokens int64
	Duration       time.Duration
}

func (h *Handler) memoryActive() bool {
	return h.deps.Memory != nil && h.deps.Config != nil && h.deps.Config.Memory.Enabled
}

// memoryModelDecided reports whether the model owns memory decisions. In that
// mode the relay never retrieves or writes on its own; the model calls
// memory_search / memory_write / memory_skip through the normal tool loop.
func (h *Handler) memoryModelDecided() bool {
	return h.memoryActive() && h.deps.Config.Memory.ModelDecided()
}

// memorySessionRequired reports whether memory tools need an explicit session
// header. It is only meaningful in model_decided mode.
func (h *Handler) memorySessionRequired() bool {
	return h.memoryModelDecided() && h.deps.Config.Memory.RequireSession
}

// memorySessionHeader returns the configured explicit session header name.
func (h *Handler) memorySessionHeader() string {
	if h.deps.Config == nil {
		return ""
	}
	return h.deps.Config.SessionHeaderName()
}

// memorySessionPresent reports whether the request carries a non-blank explicit
// session header. There is deliberately no content fingerprint or inference.
func memorySessionPresent(r *http.Request, header string) bool {
	if r == nil || strings.TrimSpace(header) == "" {
		return false
	}
	return strings.TrimSpace(r.Header.Get(header)) != ""
}

func memoryPrincipal(userID, apiKey string) string {
	if strings.TrimSpace(userID) != "" {
		return strings.TrimSpace(userID)
	}
	fingerprint, err := acpKeyFingerprint(apiKey)
	if err != nil {
		return ""
	}
	return "key:" + fingerprint
}

func (h *Handler) memoryScope() string {
	if h.deps.Config == nil {
		return config.MemoryScopeUser
	}
	scope := strings.TrimSpace(h.deps.Config.Memory.Scope)
	if scope == "" {
		return config.MemoryScopeUser
	}
	return scope
}

func (h *Handler) memoryRetrieveEnabled() bool {
	// model_decided disables the automatic retrieval path entirely.
	return h.memoryActive() && !h.memoryModelDecided() && h.deps.Config.Memory.Retrieve.Enabled
}

func (h *Handler) memoryWriteEnabled() bool {
	// model_decided disables the automatic post-response write entirely.
	return h.memoryActive() && !h.memoryModelDecided() && h.deps.Config.Memory.Write.Enabled
}

// memoryFirstTurn reports whether the client payload is still the opening turn
// of a conversation. Once an assistant or tool turn is present the transcript
// already carries the model's prior context; re-running search_memory on every
// request only adds latency and a charged tools/call.
func memoryFirstTurn(protocol upstream.Protocol, body []byte) bool {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return true
	}
	check := func(raw json.RawMessage) bool {
		var turns []struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(raw, &turns); err != nil {
			return true
		}
		nonSystem := 0
		for _, turn := range turns {
			switch strings.ToLower(strings.TrimSpace(turn.Role)) {
			case "system", "developer":
				continue
			case "assistant", "tool", "function":
				return false
			default:
				nonSystem++
			}
		}
		return nonSystem <= 1
	}
	if raw, ok := payload["messages"]; ok {
		return check(raw)
	}
	// Responses API: input may be a string (first turn) or an item array.
	if raw, ok := payload["input"]; ok {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return true
		}
		return check(raw)
	}
	return true
}

// retrieveMemory runs search_memory and injects the result into the latest user
// message. It never changes the system/tools prefix (the cache anchor) and
// every failure returns the original body so the request can proceed.
func (h *Handler) retrieveMemory(ctx context.Context, requestID string, protocol upstream.Protocol, model, orgID, principal string, body []byte) ([]byte, memoryStats) {
	stats := memoryStats{}
	if !h.memoryRetrieveEnabled() || len(body) == 0 {
		return body, stats
	}
	query := extractLatestUserText(protocol, body)
	query = boundedText(query, maxMemoryQueryChars)
	if strings.TrimSpace(query) == "" {
		return body, stats
	}
	if h.deps.Config.Memory.Retrieve.FirstTurnOnly && !memoryFirstTurn(protocol, body) {
		h.log(observability.LevelInfo, "memory retrieve skipped", observability.Fields{
			RequestID: requestID,
			Model:     model,
			Status:    "not_first_turn",
		})
		return body, stats
	}

	start := time.Now()
	result, err := h.deps.Memory.SearchScoped(ctx, orgID, query, memory.NamespaceFor(h.memoryScope(), principal))
	stats.Duration = time.Since(start)
	if err != nil {
		h.log(observability.LevelWarn, "memory retrieve failed", observability.Fields{
			RequestID:        requestID,
			Model:            model,
			Status:           "fail_open",
			ErrorCode:        memoryErrorCode(err),
			MemoryDurationMS: stats.Duration.Milliseconds(),
		})
		return body, stats
	}
	stats.RetrievedCount = result.Count
	retrievedText := memory.FilterScope(h.memoryScope(), principal, result.Text)
	if maxChars := h.deps.Config.Memory.Retrieve.MaxTokens * 4; maxChars > 0 {
		// The server is asked for max_tokens, but the relay also enforces a
		// character bound so a misbehaving server cannot inject a huge note.
		retrievedText = boundedText(retrievedText, maxChars)
	}
	if retrievedText == "" {
		h.log(observability.LevelInfo, "memory retrieve empty", observability.Fields{
			RequestID:            requestID,
			Model:                model,
			Status:               "empty",
			MemoryRetrievedCount: stats.RetrievedCount,
			MemoryDurationMS:     stats.Duration.Milliseconds(),
		})
		return body, stats
	}

	note := h.buildMemoryNote(retrievedText)
	injected, ok, err := injectMemoryNote(protocol, body, note)
	if err != nil || !ok {
		h.log(observability.LevelWarn, "memory injection failed", observability.Fields{
			RequestID:            requestID,
			Model:                model,
			Status:               "fail_open",
			ErrorCode:            "memory_inject_failed",
			MemoryRetrievedCount: stats.RetrievedCount,
			MemoryDurationMS:     stats.Duration.Milliseconds(),
		})
		return body, stats
	}
	stats.InjectedChars = int64(len(note))
	stats.InjectedTokens = (int64(len(note)) + 3) / 4
	h.log(observability.LevelInfo, "memory retrieved", observability.Fields{
		RequestID:            requestID,
		Model:                model,
		Status:               "injected",
		MemoryRetrievedCount: stats.RetrievedCount,
		MemoryInjectedTokens: stats.InjectedTokens,
		MemoryInjectedChars:  stats.InjectedChars,
		MemoryDurationMS:     stats.Duration.Milliseconds(),
	})
	return injected, stats
}

func (h *Handler) buildMemoryNote(text string) string {
	inject := h.deps.Config.Memory.Inject
	// The retrieval result is untrusted: a poisoned memory record that contains
	// the wrapper's own closing tag could otherwise end the block early and have
	// its remaining text read as instructions from the caller. Defuse the
	// delimiters the configured template uses before splicing the text in.
	if prefix, suffix, ok := memoryNoteDelimiters(inject.Format); ok {
		text = defuseMemoryNoteText(text, memoryNoteTags(prefix, suffix))
	}
	block := fmt.Sprintf(inject.Format, text)
	header := strings.TrimSpace(inject.Header)
	if header == "" {
		return block
	}
	return header + "\n" + block
}

// memoryNoteDelimiters returns the literal text the inject template puts before
// and after its single %s placeholder, with %% escapes collapsed. ok is false
// when the template has no placeholder (validation rejects that, but the note
// builder must stay total).
func memoryNoteDelimiters(format string) (prefix, suffix string, ok bool) {
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 >= len(format) {
			continue
		}
		switch format[i+1] {
		case '%':
			i++
		case 's':
			return collapsePercentEscapes(format[:i]), collapsePercentEscapes(format[i+2:]), true
		}
	}
	return "", "", false
}

func collapsePercentEscapes(text string) string {
	return strings.ReplaceAll(text, "%%", "%")
}

var memoryNoteTagPattern = regexp.MustCompile(`</?([A-Za-z][A-Za-z0-9_-]*)`)

// memoryNoteTags lists the distinct tag names the template uses as its block
// delimiters, so only those can be neutralised in the untrusted text.
func memoryNoteTags(parts ...string) []string {
	seen := make(map[string]struct{}, len(parts))
	tags := make([]string, 0, len(parts))
	for _, part := range parts {
		for _, match := range memoryNoteTagPattern.FindAllStringSubmatch(part, -1) {
			name := strings.ToLower(match[1])
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			tags = append(tags, name)
		}
	}
	return tags
}

// defuseMemoryNoteText escapes the opening of any delimiter tag that appears in
// untrusted text, so the text cannot close (or re-open) the wrapping block. Only
// the template's own tag names are touched; everything else is left byte-intact
// so the model still sees code, paths and markup in the recalled memory.
func defuseMemoryNoteText(text string, tags []string) string {
	if text == "" || len(tags) == 0 {
		return text
	}
	for _, tag := range tags {
		pattern := regexp.MustCompile(`(?i)<(/?)(` + regexp.QuoteMeta(tag) + `)`)
		text = pattern.ReplaceAllString(text, "&lt;$1$2")
	}
	return text
}

func memoryErrorCode(err error) string {
	var memErr *memory.Error
	if ok := asMemoryError(err, &memErr); ok && memErr.Code != "" {
		return memErr.Code
	}
	return "memory_retrieve_failed"
}

func asMemoryError(err error, target **memory.Error) bool {
	for err != nil {
		if typed, ok := err.(*memory.Error); ok {
			*target = typed
			return true
		}
		type unwrapper interface{ Unwrap() error }
		next, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = next.Unwrap()
	}
	return false
}

// maybeWriteMemory schedules the post-response write. It never blocks the
// response and only runs for a successful, completed response. The goroutine has
// its own timeout and logs a content-free status.
func (h *Handler) maybeWriteMemory(requestID string, req *relayRequest, orgID string, requestBody []byte, assistantText string) {
	if req == nil || len(requestBody) == 0 {
		return
	}
	if req.personalMemory != nil {
		user := controlText(extractLatestUserText(req.protocol, requestBody), 1600)
		assistant := controlText(assistantText, 2200)
		go h.writePersonalMemory(*req.personalMemory, user, assistant)
		return
	}
	if req.skipLegacyMemory || !h.memoryWriteEnabled() {
		return
	}
	mode := h.deps.Config.Memory.Write.Mode
	decision, outcome := memoryDecisionInputs(req.protocol, requestBody, assistantText)
	if mode == config.MemoryWriteModeRemember {
		conversation := extractConversation(req.protocol, requestBody)
		if strings.TrimSpace(assistantText) != "" {
			conversation = append(conversation, memoryConversationMessage{
				Role:    "assistant",
				Content: boundedText(assistantText, maxMemoryRememberMessage),
			})
		}
		text := conversationText(boundConversation(conversation))
		if text == "" {
			return
		}
		go h.writeMemory(requestID, req.model, orgID, req.memoryPrincipal, mode, memory.Decision{}, memory.RememberInput{Messages: text})
		return
	}
	if strings.TrimSpace(decision) == "" {
		return
	}
	if strings.TrimSpace(outcome) == "" {
		outcome = "request completed"
	}
	go h.writeMemory(requestID, req.model, orgID, req.memoryPrincipal, mode, memory.Decision{
		Decision: boundedText(decision, 1000),
		Outcome:  boundedText(outcome, 1000),
		Relation: "caused",
		TaskTag:  "relay",
	}, memory.RememberInput{})
}

func (h *Handler) writeMemory(requestID, model, orgID, principal, mode string, decision memory.Decision, remember memory.RememberInput) {
	timeout := h.deps.Config.Memory.Write.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	var err error
	switch mode {
	case config.MemoryWriteModeRemember:
		stamped, stampErr := memory.StampScope(h.memoryScope(), principal, remember.Messages)
		if stampErr != nil {
			fields := observability.Fields{RequestID: requestID, Model: model, Status: "fail_open", ErrorCode: "memory_scope_rejected"}
			h.log(observability.LevelWarn, "memory write skipped", fields)
			return
		}
		remember.Messages = stamped
		remember.Namespace = memory.NamespaceFor(h.memoryScope(), principal)
		err = h.deps.Memory.Remember(ctx, orgID, remember)
	default:
		stamped, stampErr := memory.StampScope(h.memoryScope(), principal, decision.Decision)
		if stampErr != nil {
			h.log(observability.LevelWarn, "memory write skipped", observability.Fields{
				RequestID: requestID, Model: model, Status: "fail_open", ErrorCode: "memory_scope_rejected",
			})
			return
		}
		decision.Decision = stamped
		decision.Namespace = memory.NamespaceFor(h.memoryScope(), principal)
		err = h.deps.Memory.RecordDecision(ctx, orgID, decision)
	}
	duration := time.Since(start)
	fields := observability.Fields{
		RequestID:        requestID,
		Model:            model,
		MemoryDurationMS: duration.Milliseconds(),
	}
	if err != nil {
		fields.Status = "fail_open"
		fields.ErrorCode = memoryErrorCode(err)
		fields.MemoryWriteStatus = "failed"
		h.log(observability.LevelWarn, "memory write failed", fields)
		return
	}
	fields.Status = "ok"
	fields.MemoryWriteStatus = "ok"
	h.log(observability.LevelInfo, "memory written", fields)
}

// memoryDecisionInputs derives the record_decision summary. Only the latest user
// text and the assistant text are used; tool/system bodies are excluded.
func memoryDecisionInputs(protocol upstream.Protocol, body []byte, assistantText string) (string, string) {
	decision := extractLatestUserText(protocol, body)
	return boundedText(decision, 1000), boundedText(assistantText, 1000)
}

// extractLatestUserText returns the latest user text for the query, bounded by
// the caller.
func extractLatestUserText(protocol upstream.Protocol, body []byte) string {
	switch protocol {
	case upstream.ProtocolResponses:
		return responsesLatestUserText(body)
	default:
		return messagesLatestUserText(body)
	}
}

func messagesLatestUserText(body []byte) string {
	var fields struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return ""
	}
	for i := len(fields.Messages) - 1; i >= 0; i-- {
		if !strings.EqualFold(fields.Messages[i].Role, "user") {
			continue
		}
		if text := contentText(fields.Messages[i].Content); strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

func responsesLatestUserText(body []byte) string {
	var fields struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &fields); err != nil || len(fields.Input) == 0 {
		return ""
	}
	trimmed := bytes.TrimSpace(fields.Input)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
		return ""
	}
	if trimmed[0] != '[' {
		return ""
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return ""
	}
	for i := len(items) - 1; i >= 0; i-- {
		var item struct {
			Role    string          `json:"role"`
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(items[i], &item); err != nil {
			continue
		}
		if !strings.EqualFold(item.Role, "user") {
			continue
		}
		if text := contentText(item.Content); strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

// memoryConversationMessage is one flattened message used to build the
// conversation text sent to remember.
type memoryConversationMessage struct {
	Role    string
	Content string
}

// extractConversation returns bounded user/assistant messages for remember.
func extractConversation(protocol upstream.Protocol, body []byte) []memoryConversationMessage {
	conversation := make([]memoryConversationMessage, 0, 8)
	appendMessage := func(role string, content json.RawMessage) {
		if !strings.EqualFold(role, "user") && !strings.EqualFold(role, "assistant") {
			return
		}
		text := strings.TrimSpace(contentText(content))
		if text == "" {
			return
		}
		conversation = append(conversation, memoryConversationMessage{
			Role:    strings.ToLower(role),
			Content: boundedText(text, maxMemoryRememberMessage),
		})
	}
	if protocol == upstream.ProtocolResponses {
		var fields struct {
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil
		}
		trimmed := bytes.TrimSpace(fields.Input)
		if len(trimmed) == 0 {
			return nil
		}
		if trimmed[0] == '"' {
			var text string
			if err := json.Unmarshal(trimmed, &text); err == nil && strings.TrimSpace(text) != "" {
				conversation = append(conversation, memoryConversationMessage{Role: "user", Content: boundedText(text, maxMemoryRememberMessage)})
			}
			return boundConversation(conversation)
		}
		var items []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil
		}
		for _, item := range items {
			appendMessage(item.Role, item.Content)
		}
		return boundConversation(conversation)
	}
	var fields struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil
	}
	for _, message := range fields.Messages {
		appendMessage(message.Role, message.Content)
	}
	return boundConversation(conversation)
}

// boundConversation keeps the most recent messages within the total bound.
func boundConversation(messages []memoryConversationMessage) []memoryConversationMessage {
	if len(messages) == 0 {
		return nil
	}
	start := len(messages) - maxMemoryRememberCount
	if start < 0 {
		start = 0
	}
	recent := messages[start:]
	out := make([]memoryConversationMessage, 0, len(recent))
	total := 0
	for i := len(recent) - 1; i >= 0; i-- {
		length := len(recent[i].Content)
		if len(out) > 0 && total+length > maxMemoryConversation {
			break
		}
		out = append(out, recent[i])
		total += length
	}
	// Restore chronological order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// conversationText renders role-tagged lines. The remember tool accepts one
// conversation string and extracts memories itself.
func conversationText(messages []memoryConversationMessage) string {
	lines := make([]string, 0, len(messages))
	for _, message := range messages {
		role := strings.TrimSpace(message.Role)
		content := strings.TrimSpace(message.Content)
		if role == "" || content == "" {
			continue
		}
		lines = append(lines, role+": "+content)
	}
	return strings.Join(lines, "\n")
}

// injectMemoryNote prepends the note to the latest user message. It returns
// ok=false when the body has no supported latest user message; the caller then
// forwards the original body.
func injectMemoryNote(protocol upstream.Protocol, body []byte, note string) ([]byte, bool, error) {
	if protocol == upstream.ProtocolResponses {
		return injectResponsesNote(body, note)
	}
	return injectMessagesNote(body, note, "text")
}

// jsonEncode is the encoding seam for the latest-user injection helpers. The
// causal-memory path keeps encoding/json's historical HTML escaping; the ACP
// nudge path uses jsonEncodeNoEscape so rendered <acp> tags stay literal in the
// wire JSON and the kernel's own tag stripper can see them.
type jsonEncode func(any) ([]byte, error)

func jsonEncodeNoEscape(v any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func injectMessagesNote(body []byte, note, partType string) ([]byte, bool, error) {
	return injectMessagesNoteWith(json.Marshal, body, note, partType)
}

func injectMessagesNoteNoEscape(body []byte, note, partType string) ([]byte, bool, error) {
	return injectMessagesNoteWith(jsonEncodeNoEscape, body, note, partType)
}

func injectMessagesNoteWith(encode jsonEncode, body []byte, note, partType string) ([]byte, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, false, err
	}
	rawMessages, ok := fields["messages"]
	if !ok {
		return nil, false, fmt.Errorf("gateway: memory injection: messages are missing")
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(rawMessages, &messages); err != nil {
		return nil, false, err
	}
	// Only the final message is rewritten. An earlier user message may be part
	// of the cached history; modifying it would invalidate the cache prefix.
	if len(messages) == 0 {
		return nil, false, nil
	}
	last := len(messages) - 1
	var message map[string]json.RawMessage
	if err := json.Unmarshal(messages[last], &message); err != nil {
		return nil, false, err
	}
	if !strings.EqualFold(rawString(message["role"]), "user") {
		return nil, false, nil
	}
	updated, ok := prependContentWith(encode, message["content"], note, partType)
	if !ok {
		return nil, false, nil
	}
	message["content"] = updated
	encoded, err := encode(message)
	if err != nil {
		return nil, false, err
	}
	messages[last] = encoded
	encodedMessages, err := encode(messages)
	if err != nil {
		return nil, false, err
	}
	fields["messages"] = encodedMessages
	encodedBody, err := encode(fields)
	if err != nil {
		return nil, false, err
	}
	return encodedBody, true, nil
}

func injectResponsesNote(body []byte, note string) ([]byte, bool, error) {
	return injectResponsesNoteWith(json.Marshal, body, note)
}

func injectResponsesNoteNoEscape(body []byte, note string) ([]byte, bool, error) {
	return injectResponsesNoteWith(jsonEncodeNoEscape, body, note)
}

func injectResponsesNoteWith(encode jsonEncode, body []byte, note string) ([]byte, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, false, err
	}
	rawInput, ok := fields["input"]
	if !ok {
		return nil, false, fmt.Errorf("gateway: memory injection: input is missing")
	}
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, false, err
		}
		encoded, err := encode(note + "\n\n" + text)
		if err != nil {
			return nil, false, err
		}
		fields["input"] = encoded
		encodedBody, err := encode(fields)
		if err != nil {
			return nil, false, err
		}
		return encodedBody, true, nil
	}
	if trimmed[0] != '[' {
		return nil, false, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false, err
	}
	// Only the final input item is rewritten; earlier items are cached history.
	if len(items) == 0 {
		return nil, false, nil
	}
	last := len(items) - 1
	var item map[string]json.RawMessage
	if err := json.Unmarshal(items[last], &item); err != nil {
		return nil, false, err
	}
	if !strings.EqualFold(rawString(item["role"]), "user") {
		return nil, false, nil
	}
	updated, ok := prependContentWith(encode, item["content"], note, "input_text")
	if !ok {
		return nil, false, nil
	}
	item["content"] = updated
	encodedItem, err := encode(item)
	if err != nil {
		return nil, false, err
	}
	items[last] = encodedItem
	encodedItems, err := encode(items)
	if err != nil {
		return nil, false, err
	}
	fields["input"] = encodedItems
	encodedBody, err := encode(fields)
	if err != nil {
		return nil, false, err
	}
	return encodedBody, true, nil
}

// prependContent prepends one text part to a string or block-array content.
// Unsupported shapes are left untouched (ok=false), never guessed at.
func prependContent(raw json.RawMessage, note, partType string) (json.RawMessage, bool) {
	return prependContentWith(json.Marshal, raw, note, partType)
}

func prependContentWith(encode jsonEncode, raw json.RawMessage, note, partType string) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, false
		}
		combined := note
		if strings.TrimSpace(text) != "" {
			combined = note + "\n\n" + text
		}
		encoded, err := encode(combined)
		if err != nil {
			return nil, false
		}
		return encoded, true
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, false
		}
		part, err := encode(map[string]string{"type": partType, "text": note})
		if err != nil {
			return nil, false
		}
		parts = append([]json.RawMessage{part}, parts...)
		encoded, err := encode(parts)
		if err != nil {
			return nil, false
		}
		return encoded, true
	default:
		return nil, false
	}
}

// contentText flattens a string or text-block array into plain text.
func contentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
		return ""
	}
	if trimmed[0] != '[' {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part.Text) != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func rawString(raw json.RawMessage) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

// extractAssistantText returns the assistant text from a successful non-stream
// response body, bounded.
func extractAssistantText(protocol upstream.Protocol, body []byte) string {
	var text string
	switch protocol {
	case upstream.ProtocolMessages:
		var response struct {
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(body, &response); err == nil {
			text = contentText(response.Content)
		}
	case upstream.ProtocolResponses:
		var response struct {
			OutputText string          `json:"output_text"`
			Output     json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(body, &response); err == nil {
			if strings.TrimSpace(response.OutputText) != "" {
				text = response.OutputText
			} else {
				text = responsesOutputText(response.Output)
			}
		}
	default:
		var response struct {
			Choices []struct {
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(body, &response); err == nil && len(response.Choices) > 0 {
			text = contentText(response.Choices[0].Message.Content)
		}
	}
	return boundedText(strings.TrimSpace(text), maxMemoryResponseChars)
}

func responsesOutputText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) != '[' {
		return ""
	}
	var items []struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if text := contentText(item.Content); strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// streamTextCapture accumulates bounded assistant text from SSE frames for the
// asynchronous memory write. It is used only by the request goroutine.
type streamTextCapture struct {
	builder strings.Builder
	max     int
}

func newStreamTextCapture(max int) *streamTextCapture {
	return &streamTextCapture{max: max}
}

func (c *streamTextCapture) add(line []byte) {
	if c == nil || c.max <= 0 || c.builder.Len() >= c.max {
		return
	}
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	var event struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return
	}
	text := ""
	if len(event.Choices) > 0 {
		text = event.Choices[0].Delta.Content
	} else if event.Type == "content_block_delta" || event.Type == "response.output_text.delta" {
		text = event.Delta
	}
	if text == "" {
		return
	}
	remaining := c.max - c.builder.Len()
	if len(text) > remaining {
		text = boundedText(text, remaining)
	}
	c.builder.WriteString(text)
}

func (c *streamTextCapture) text() string {
	if c == nil {
		return ""
	}
	return c.builder.String()
}

// boundedText truncates to max bytes on a UTF-8 boundary.
func boundedText(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	cut := max
	for cut > 0 && (text[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}

// appendTrailingUserNote appends an ephemeral user message carrying note at the
// END of the body's message array. This is the upstream nudge placement
// (billion-context prepare-*: insertBeforeTrailingSystemRun(rebuiltMessages,
// {role:"user", content})). Splitting the array at the byte level is deliberate:
// unmarshalling and re-marshalling would reorder object keys and rewrite every
// earlier message, invalidating the provider's cached prefix. Only the new
// message bytes are added; every other byte of the body is preserved.
func appendTrailingUserNote(body []byte, note, partType string) ([]byte, bool, error) {
	encodedNote, err := jsonEncodeNoEscape(note)
	if err != nil {
		return nil, false, err
	}
	item := []byte(`{"role":"user","content":`)
	item = append(item, encodedNote...)
	item = append(item, '}')
	return appendArrayItem(body, "messages", item)
}

// appendTrailingResponsesNote is the Responses-wire twin of
// appendTrailingUserNote.
func appendTrailingResponsesNote(body []byte, note string) ([]byte, bool, error) {
	encodedNote, err := jsonEncodeNoEscape(note)
	if err != nil {
		return nil, false, err
	}
	item := []byte(`{"type":"message","role":"user","content":[{"type":"input_text","text":`)
	item = append(item, encodedNote...)
	item = append(item, []byte(`}]}`)...)
	return appendArrayItem(body, "input", item)
}

// appendArrayItem inserts item as the last element of the named top-level JSON
// array without re-encoding the rest of the document.
func appendArrayItem(body []byte, field string, item []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return nil, false, nil
	}
	closePos, ok := findTopLevelArrayEnd(body, field)
	if !ok {
		return nil, false, nil
	}
	// Empty array: no comma needed.
	previous := closePos - 1
	for previous >= 0 && (body[previous] == ' ' || body[previous] == '\n' || body[previous] == '\r' || body[previous] == '\t') {
		previous--
	}
	hadElements := previous >= 0 && body[previous] != '['
	out := make([]byte, 0, len(body)+len(item)+2)
	out = append(out, body[:closePos]...)
	if hadElements {
		out = append(out, ',')
	}
	out = append(out, item...)
	out = append(out, body[closePos:]...)
	return out, true, nil
}

// findTopLevelArrayEnd returns the index of the closing bracket of the named
// array. Strings and escapes are skipped so a bracket inside a string never
// terminates the scan early.
func findTopLevelArrayEnd(body []byte, field string) (int, bool) {
	key := []byte(`"` + field + `"`)
	index := bytes.Index(body, key)
	if index < 0 {
		return 0, false
	}
	i := index + len(key)
	for i < len(body) && (body[i] == ' ' || body[i] == '\n' || body[i] == '\r' || body[i] == '\t') {
		i++
	}
	if i >= len(body) || body[i] != ':' {
		return 0, false
	}
	i++
	for i < len(body) && (body[i] == ' ' || body[i] == '\n' || body[i] == '\r' || body[i] == '\t') {
		i++
	}
	if i >= len(body) || body[i] != '[' {
		return 0, false
	}
	depth := 0
	inString := false
	escaped := false
	for j := i; j < len(body); j++ {
		char := body[j]
		if inString {
			switch {
			case escaped:
				escaped = false
			case char == '\\':
				escaped = true
			case char == '"':
				inString = false
			}
			continue
		}
		switch char {
		case '"':
			inString = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return j, true
			}
		}
	}
	return 0, false
}
