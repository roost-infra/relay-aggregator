package acp

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file ports the host-facing lane of kernel/src/absorb.ts: the lenient
// absorb tool-call parser (parseAbsorbInput) and applyAbsorb, which validates
// a model-issued absorb call, records the absorption in state, and reports.
// The pipeline face (config resolution, prompt append, absorbed-pair hide) is
// in absorb.go.

// ParsedAbsorb mirrors ParsedAbsorb.
type ParsedAbsorb struct {
	Ref          string  `json:"ref"`
	Summary      string  `json:"summary"`
	AbsorbCallID *string `json:"absorbCallId,omitempty"`
}

// ParseAbsorbInput mirrors parseAbsorbInput: a lenient parse of an absorb
// tool-call argument object. Accepts `ref` spellings ref/messageId/of and
// summary spellings summary/content, plus a JSON-encoded string payload
// (stringifying providers).
func ParseAbsorbInput(input any, callID *string, onWarn func(message string)) *ParsedAbsorb {
	var obj any
	if text, ok := input.(string); ok {
		parsed, parsedOK := parseJSJSON(text)
		if parsedOK && parsed != nil && isJSONObjectLike(parsed) {
			obj = parsed
		}
	} else if input != nil && isJSONObjectLike(input) {
		obj = input
	}
	if obj == nil {
		if onWarn != nil {
			onWarn("[acp-absorb-input] rejected: not an object (" + jsTypeof(input) + ")")
		}
		return nil
	}
	ref, refOK := pickString(obj, "ref", "messageId", "of")
	summary, summaryOK := pickString(obj, "summary", "content")
	if !refOK || !summaryOK {
		if onWarn != nil {
			onWarn("[acp-absorb-input] rejected: need ref (string) + summary (string); keys: " +
				strings.Join(jsonObjectKeys(obj), ","))
		}
		return nil
	}
	parsed := &ParsedAbsorb{Ref: trimJSSpace(ref), Summary: summary}
	if callID != nil && *callID != "" {
		value := *callID
		parsed.AbsorbCallID = &value
	}
	return parsed
}

func isJSONObjectLike(value any) bool {
	switch value.(type) {
	case *jsObject, *jsArray, map[string]any, []any:
		return true
	}
	return false
}

func pickString(obj any, keys ...string) (string, bool) {
	for _, key := range keys {
		switch typed := obj.(type) {
		case *jsObject:
			if value, ok := typed.get(key); ok {
				if text, ok := value.(string); ok {
					return text, true
				}
			}
		case map[string]any:
			if value, ok := typed[key]; ok {
				if text, ok := value.(string); ok {
					return text, true
				}
			}
		}
	}
	return "", false
}

// jsonObjectKeys mirrors Object.keys for the parse's warning message. Go maps
// have no insertion order, so map keys are reported sorted (documented in
// doc.go); ordered JSON objects keep parse order.
func jsonObjectKeys(obj any) []string {
	switch typed := obj.(type) {
	case *jsObject:
		return append([]string(nil), typed.keys...)
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return keys
	case *jsArray:
		keys := make([]string, len(typed.items))
		for i := range typed.items {
			keys[i] = strconv.Itoa(i)
		}
		return keys
	case []any:
		keys := make([]string, len(typed))
		for i := range typed {
			keys[i] = strconv.Itoa(i)
		}
		return keys
	}
	return nil
}

// AbsorbInput mirrors AbsorbInput. Now is a Go-only addition (like
// RewriteBlockSummaryAt): nil reads the wall clock, and fixtures pass a pinned
// epoch millisecond so createdAt is comparable.
type AbsorbInput struct {
	Ref          string
	Summary      string
	AbsorbCallID *string
	Messages     []CoreMessage
	State        *CompressionState
	Config       Config
	CountTokens  TokenCountFn
	Now          func() int64
}

// AbsorbOutcome mirrors AbsorbOutcome.
type AbsorbOutcome struct {
	State      *CompressionState `json:"state"`
	OK         bool              `json:"ok"`
	ResultText string            `json:"resultText"`
}

// ApplyAbsorb mirrors applyAbsorb: validate the target tool-result, record the
// absorption in state, and report. The pair is hidden on the NEXT processTurn
// (HideAbsorbedMessages), never mid-turn.
func ApplyAbsorb(input AbsorbInput) AbsorbOutcome {
	countTokens := input.CountTokens
	if countTokens == nil {
		countTokens = func(text string) int { return (len(text) + 3) / 4 }
	}
	summary := trimJSSpace(input.Summary)
	if summary == "" {
		return AbsorbOutcome{
			State:      input.State,
			OK:         false,
			ResultText: "absorb failed: summary is empty — provide the distilled key info of the tool result.",
		}
	}

	cfg := ResolveAbsorbConfig(input.Config)
	rawID, ok := RawForRef(input.State.MessageRefs, trimJSSpace(input.Ref))
	if !ok {
		return AbsorbOutcome{
			State: input.State,
			OK:    false,
			ResultText: "absorb failed: ref " + input.Ref +
				" does not exist in this session (it may be hidden, already compressed, or stale).",
		}
	}
	for _, record := range input.State.Absorbed {
		if record.ResultMessageID == rawID {
			return AbsorbOutcome{
				State:      input.State,
				OK:         true,
				ResultText: "already absorbed (" + input.Ref + ") — no change.",
			}
		}
	}
	target, found := findMessageByID(input.Messages, rawID)
	if !found {
		return AbsorbOutcome{
			State: input.State,
			OK:    false,
			ResultText: "absorb failed: ref " + input.Ref +
				" is not visible in this session (hidden or compressed).",
		}
	}
	if target.ContentType != ContentTypeToolResult {
		return AbsorbOutcome{
			State:      input.State,
			OK:         false,
			ResultText: "absorb failed: ref " + input.Ref + " is a " + string(target.ContentType) + ", not a tool result.",
		}
	}
	// #3371 discipline: screening and execution must share one judgment — a
	// mediaOnly session never absorbs a target IsAbsorbCandidate would skip.
	if cfg.MediaOnly != nil && *cfg.MediaOnly && !HasMediaPayload(*target) {
		return AbsorbOutcome{
			State: input.State,
			OK:    false,
			ResultText: "absorb failed: " + input.Ref +
				" carries no media payload — absorb is scoped to image-bearing results (compress.absorb.mediaOnly).",
		}
	}
	targetToolName := ""
	if target.ToolName != nil {
		targetToolName = *target.ToolName
	}
	if isAcpOrConfiguredTool(targetToolName, cfg) {
		return AbsorbOutcome{
			State:      input.State,
			OK:         false,
			ResultText: "absorb failed: " + targetToolName + " is an ACP-managed tool result — it is not absorbable.",
		}
	}
	latest := CollectLatestProtected(input.Messages, input.Config)
	if isMessageProtectedWithPairing(*target, input.Config,
		collectProtectedToolCallIDs(input.Messages, input.Config),
		collectFailedCompressCallIDs(input.Messages, input.Config)) ||
		IsMessageLatestProtected(*target, latest) {
		return AbsorbOutcome{
			State:      input.State,
			OK:         false,
			ResultText: "absorb failed: " + targetToolName + " is a protected tool — its results must stay visible.",
		}
	}
	if target.ToolCallID == nil || *target.ToolCallID == "" {
		return AbsorbOutcome{
			State:      input.State,
			OK:         false,
			ResultText: "absorb failed: ref " + input.Ref + " has no tool-call id — cannot pair it for hiding.",
		}
	}

	var call *CoreMessage
	for i := range input.Messages {
		message := &input.Messages[i]
		if message.ContentType == ContentTypeToolCall && message.ToolCallID != nil &&
			*message.ToolCallID == *target.ToolCallID {
			call = message
			break
		}
	}
	targetText := ""
	if target.Text != nil {
		targetText = *target.Text
	}
	tokens := countTokens(targetText)
	summaryTokens := countTokens(summary)

	callMessageID := ""
	if call != nil {
		callMessageID = call.ID
	}
	createdAt := time.Now().UnixMilli()
	if input.Now != nil {
		createdAt = input.Now()
	}
	record := AbsorbRecord{
		ToolCallID:      *target.ToolCallID,
		CallMessageID:   callMessageID,
		ResultMessageID: target.ID,
		Summary:         summary,
		TokensReclaimed: tokens,
		CreatedAt:       createdAt,
	}
	if input.AbsorbCallID != nil && *input.AbsorbCallID != "" {
		value := *input.AbsorbCallID
		record.AbsorbCallID = &value
	}
	next := *input.State
	absorbed := make([]AbsorbRecord, 0, len(input.State.Absorbed)+1)
	absorbed = append(absorbed, input.State.Absorbed...)
	absorbed = append(absorbed, record)
	next.Absorbed = absorbed
	stats := input.State.Stats
	stats.AbsorbedTokens += tokens
	next.Stats = stats
	// #3939 ⑤: the absorb call is a deliberate history-rewriting action (a
	// fold-class boundary, same family as applyCompression) — release the
	// view latch here so the hide lands THIS turn, not at some later fold.
	next.ViewLatches = nil

	bloat := ""
	if summaryTokens >= tokens && tokens > 0 {
		bloat = " WARNING: your summary (~" + formatAbsorbTokenCount(summaryTokens) +
			" tokens) is not smaller than the original (~" + formatAbsorbTokenCount(tokens) +
			" tokens) — distill harder next time."
	}
	return AbsorbOutcome{
		State: &next,
		OK:    true,
		ResultText: "absorbed " + input.Ref + " (~" + formatAbsorbTokenCount(tokens) +
			" tokens → summary ~" + formatAbsorbTokenCount(summaryTokens) +
			"). The original tool output is now hidden; your summary is the durable record." + bloat,
	}
}

func findMessageByID(messages []CoreMessage, id string) (*CoreMessage, bool) {
	for i := range messages {
		if messages[i].ID == id {
			return &messages[i], true
		}
	}
	return nil, false
}
