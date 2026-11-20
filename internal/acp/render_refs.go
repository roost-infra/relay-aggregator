package acp

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// This file ports kernel/src/render-refs.ts: the <acp> ref tag annotation pass.

// RenderStrategy mirrors RenderStrategy.
type RenderStrategy string

const (
	RenderStrategyAll      RenderStrategy = "all"
	RenderStrategyTextOnly RenderStrategy = "text-only"
	RenderStrategyNone     RenderStrategy = "none"
)

func formatTokens(tokens int) string {
	if tokens < 1000 {
		return strconv.Itoa(tokens)
	}
	if tokens < 10000 {
		return strconv.FormatFloat(float64(tokens)/1000, 'f', 1, 64) + "K"
	}
	return strconv.Itoa(int(float64(tokens)/1000+0.5)) + "K"
}

// FormatTagTime mirrors formatTagTime: epoch ms -> LOCAL wall-clock
// "yyyy-mm-dd hh:mm:ss".
func FormatTagTime(ms int64) string {
	value := time.UnixMilli(ms).Local()
	return fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d",
		value.Year(), int(value.Month()), value.Day(),
		value.Hour(), value.Minute(), value.Second())
}

func renderClassifyType(message CoreMessage) string {
	if message.ContentType == ContentTypeToolCall || message.ContentType == ContentTypeToolResult {
		if message.ToolName != nil && *message.ToolName != "" {
			return *message.ToolName
		}
		return "tool"
	}
	return string(message.ContentType)
}

// leadingACPTag matches one ref annotation that renderMessage prepends to text.
// The tag is an annotation, not part of a tool argument or a signed thinking
// payload, so wire rebuild strips exactly one leading tag from those fields.
var leadingACPTag = regexp.MustCompile(`^<acp [^>\n]*>[^<\n]*</acp>\n?`)
var embeddedACPTag = regexp.MustCompile(`<acp [^>]*>[^<]*</acp>(?:\\n|\n)?`)

// StripEmbeddedACPTags removes ref annotations anywhere in a rendered document
// so a later decode hashes the same message identity as the untagged source.
func StripEmbeddedACPTags(text string) string {
	if text == "" {
		return text
	}
	return embeddedACPTag.ReplaceAllString(text, "")
}

// StripLeadingACPTag removes one leading <acp …>ref</acp> annotation. Text
// without that prefix is returned unchanged.
func StripLeadingACPTag(text string) string {
	if text == "" {
		return text
	}
	if loc := leadingACPTag.FindStringIndex(text); loc != nil && loc[0] == 0 {
		return text[loc[1]:]
	}
	return text
}

// ProtocolPayloadText is the text a provider protocol field must carry.
// Tool arguments, tool results and reasoning are returned without a leading
// ref tag so JSON arguments stay valid and signed thinking bytes stay the
// bytes the signature was computed over. Ordinary text keeps its tag.
func ProtocolPayloadText(message CoreMessage) string {
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	switch message.ContentType {
	case ContentTypeToolCall, ContentTypeToolResult, ContentTypeReasoning:
		return StripLeadingACPTag(text)
	default:
		if message.ThinkingSignature != nil || message.GoogleThoughtSignature != nil {
			return StripLeadingACPTag(text)
		}
		return text
	}
}

func renderACPTag(ref string, tokens int, kind string, ts *int64) string {
	tag := TagOpen + `tokens="` + formatTokens(tokens) + `" type="` + kind + `"`
	if ts != nil {
		tag += ` time="` + FormatTagTime(*ts) + `"`
	}
	return tag + TagClose + ref + TagCloseTag
}

// TagOpen/TagCloseTag are the wire delimiters of an <acp …> tag (kept as
// constants so the ACP-tag XML never appears literally in source).
const (
	TagOpen     = "\x3cacp "
	TagClose    = "\x3e"
	TagCloseTag = "\x3c/acp\x3e"
)

func renderMessage(message CoreMessage, refMap MessageRefMap, countTokens TokenCountFn, strategy RenderStrategy, snapshot map[string]int, deferred map[string]struct{}, timestamps bool) CoreMessage {
	ref, ok := RefForRaw(refMap, message.ID)
	if !ok || ref == BlockedRef {
		return message
	}
	if deferred != nil {
		if _, isDeferred := deferred[ref]; isDeferred {
			return message
		}
	}
	if strategy == RenderStrategyNone {
		return message
	}
	if strategy == RenderStrategyTextOnly && message.ContentType != ContentTypeText {
		return message
	}
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	ownTag := regexp.MustCompile("^" + regexp.QuoteMeta(TagOpen) + "[^>]*" + regexp.QuoteMeta(TagClose) +
		regexp.QuoteMeta(ref) + regexp.QuoteMeta(TagCloseTag) + "\n?")
	cleanText := text
	if loc := ownTag.FindStringIndex(text); loc != nil {
		cleanText = text[:loc[0]] + text[loc[1]:]
	}
	var textTokens int
	if snapshot != nil {
		if cached, ok := snapshot[ref]; ok {
			textTokens = cached
		} else {
			textTokens = countTokens(cleanText)
			snapshot[ref] = textTokens
		}
	} else {
		textTokens = countTokens(cleanText)
	}
	tokens := textTokens + ThinkingTokenValue(message.ThinkingTokens)
	kind := renderClassifyType(message)
	prefix := renderACPTag(ref, tokens, kind, timestampsPtr(message, timestamps)) + "\n"
	copied := message
	if cleanText == "" {
		copied.Text = stringPtr(prefix)
		return copied
	}
	copied.Text = stringPtr(prefix + cleanText)
	return copied
}

func timestampsPtr(message CoreMessage, timestamps bool) *int64 {
	if !timestamps {
		return nil
	}
	return message.TS
}

// RenderVisibleRefs mirrors renderVisibleRefs (live token counts).
func RenderVisibleRefs(messages []CoreMessage, state *CompressionState, countTokens TokenCountFn, strategy RenderStrategy, timestamps bool) []CoreMessage {
	if countTokens == nil {
		countTokens = func(text string) int { return (utf16Units(text) + 3) / 4 }
	}
	var deferred map[string]struct{}
	if state.RenderDeferredRefs != nil {
		deferred = make(map[string]struct{}, len(state.RenderDeferredRefs))
		for _, ref := range state.RenderDeferredRefs {
			deferred[ref] = struct{}{}
		}
	}
	out := make([]CoreMessage, len(messages))
	for i, message := range messages {
		out[i] = renderMessage(message, state.MessageRefs, countTokens, strategy, nil, deferred, timestamps)
	}
	return out
}

// RenderWithSnapshotResult mirrors RenderWithSnapshotResult.
type RenderWithSnapshotResult struct {
	Messages      []CoreMessage
	TokenSnapshot map[string]int
}

// RenderWithSnapshot mirrors renderWithSnapshot (stable token snapshot).
func RenderWithSnapshot(messages []CoreMessage, state *CompressionState, countTokens TokenCountFn, strategy RenderStrategy, timestamps bool) RenderWithSnapshotResult {
	if countTokens == nil {
		countTokens = func(text string) int { return (utf16Units(text) + 3) / 4 }
	}
	snapshot := make(map[string]int, len(state.TokenSnapshot))
	for ref, tokens := range state.TokenSnapshot {
		snapshot[ref] = tokens
	}
	var deferred map[string]struct{}
	if state.RenderDeferredRefs != nil {
		deferred = make(map[string]struct{}, len(state.RenderDeferredRefs))
		for _, ref := range state.RenderDeferredRefs {
			deferred[ref] = struct{}{}
		}
	}
	out := make([]CoreMessage, len(messages))
	for i, message := range messages {
		out[i] = renderMessage(message, state.MessageRefs, countTokens, strategy, snapshot, deferred, timestamps)
	}
	return RenderWithSnapshotResult{Messages: out, TokenSnapshot: snapshot}
}

// CreateRenderRefsNode mirrors createRenderRefsNode.
func CreateRenderRefsNode(strategy RenderStrategy, timestamps bool) *PipelineNode {
	return &PipelineNode{
		Name: "render-refs",
		Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
			rendered := RenderWithSnapshot(io.Messages, io.State, ctx.CountTokens, strategy, timestamps)
			previous := io.State.TokenSnapshot
			changed := previous == nil || len(rendered.TokenSnapshot) != len(previous)
			if !changed {
				next := *io
				next.Messages = rendered.Messages
				return &next
			}
			nextState := *io.State
			nextState.TokenSnapshot = rendered.TokenSnapshot
			next := *io
			next.Messages = rendered.Messages
			next.State = &nextState
			return &next
		},
	}
}

// RenderRefsNode is the default render-refs node (strategy "all").
var RenderRefsNode = CreateRenderRefsNode(RenderStrategyAll, false)
