// Package wire adapts the relay's three wire protocols to the protocol-neutral
// message model used by internal/context/core.
//
// The package is deliberately transport-free: it has no HTTP client, no
// tokenizer and no session state. Callers hand it request or response bytes and
// receive either parsed values or re-rendered bytes. Token counting is injected
// by the engine; the Usage.RawInput field is reserved for that caller-supplied
// count and is never populated by an adapter.
//
// The three supported dialects are:
//
//   - Anthropic Messages (POST /v1/messages, SSE "event:" + "data:" frames)
//   - OpenAI Chat Completions (POST /v1/chat/completions, "data:" frames)
//   - OpenAI Responses (POST /v1/responses, typed SSE events)
//
// Request rendering is intentionally loss-preserving. Every adapter decodes the
// original body into a generic map, keeps every top-level field it does not own
// and only rewrites the dialect's system/messages/tools slots. Within messages,
// the raw content block (including cache_control and vendor extensions) is kept
// in core.Message.Meta so a re-render can start from the original block and
// override only the fields the core changed.
//
// Compression tools (compress, decompress, search_context, acp_status) are
// advertised to the upstream model but hidden from the downstream client. Wire
// only parses them; the engine decides which calls to intercept, execute and
// suppress. IsCompressionTool and the ToolCall values returned by the adapters
// are the interception surface.
package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Protocol is a re-export of core.Protocol so callers can speak in wire terms
// without importing core for the protocol constants.
type Protocol = core.Protocol

const (
	ProtocolAnthropic       Protocol = core.ProtocolAnthropic
	ProtocolOpenAIChat      Protocol = core.ProtocolOpenAIChat
	ProtocolOpenAIResponses Protocol = core.ProtocolOpenAIResponses
)

// Sentinel errors. Adapters wrap them with %w so callers can use errors.Is
// without parsing messages. None of them indicate a programming fault: the
// engine is expected to fail open (forward the original body) on any of them.
var (
	// ErrUnsupportedProtocol reports a protocol value without an adapter.
	ErrUnsupportedProtocol = errors.New("wire: unsupported protocol")
	// ErrMalformedRequest reports a body that is not valid JSON of the
	// expected top-level shape.
	ErrMalformedRequest = errors.New("wire: malformed request")
	// ErrMalformedResponse reports a response body that cannot be parsed.
	ErrMalformedResponse = errors.New("wire: malformed response")
	// ErrMalformedStream reports an SSE data payload that is not valid JSON.
	ErrMalformedStream = errors.New("wire: malformed stream event")
	// ErrNilRequest reports a nil *Request passed to RenderRequest.
	ErrNilRequest = errors.New("wire: nil request")
	// ErrNilAccumulator reports a nil *StreamAcc passed to ParseStreamLine.
	ErrNilAccumulator = errors.New("wire: nil stream accumulator")
	// ErrEmptyToolCallID reports a tool result rendered for a call without an
	// id. Anthropic, Chat and Responses all need the id to pair the result.
	ErrEmptyToolCallID = errors.New("wire: tool call has no id")
	// ErrUpstreamError reports an upstream error envelope embedded in a 2xx
	// body or SSE event. The message carries the upstream text.
	ErrUpstreamError = errors.New("wire: upstream error")
)

// Request is the protocol-neutral view of one downstream request.
//
// Messages never contains the dialect's out-of-band system prompt: Anthropic
// "system", Chat system/developer messages and Responses "instructions" are
// flattened into System. RenderRequest puts them back into the protocol-native
// slot.
type Request struct {
	// Protocol identifies the dialect the request came from.
	Protocol core.Protocol
	// Model is the requested model id.
	Model string
	// MaxTokens is max_tokens (Anthropic), max_completion_tokens or max_tokens
	// (Chat) or max_output_tokens (Responses). Zero means the client omitted it.
	MaxTokens int64
	// Stream mirrors the client's stream flag.
	Stream bool
	// Original is the exact downstream body. RenderRequest uses it as the
	// preservation base; keeping it lets callers render without re-reading the
	// request.
	Original []byte
	// Messages is the flattened conversation, one core.Message per content
	// block, in wire order.
	Messages []core.Message
	// System is the flattened system prompt / instructions text.
	System string
	// SystemValue is the exact decoded JSON value of the dialect's out-of-band
	// system slot: a string for Chat/Responses-style prompts, a string or
	// []any of blocks for Anthropic, nil when absent. It is kept so the
	// renderer can forward the client's own system bytes unchanged (the
	// sticky head-system anchor of billion-context #1085) instead of rebuilding
	// them from the flattened text.
	SystemValue any
	// Tools is the client-declared function tool surface.
	Tools []ToolDef
	// ToolChoice forces one tool on this render (Anthropic tool_choice). Empty
	// leaves the client/model choice untouched.
	ToolChoice string
}

// RenderOptions carries the inputs of one request render.
//
// The first three fields are the historical render surface shared by every
// dialect. The remaining fields implement the Anthropic cache-preserving render
// path ported from billion-context (#1085 sticky system anchor, #1637 explicit
// cache_control marks). Adapters other than Anthropic ignore them; their
// behavior is unchanged.
type RenderOptions struct {
	// SystemAppend is stable text appended to the system prompt (the
	// compression doctrine). It is ignored when StableSystem is set: an
	// anchored request must not mutate the client's system bytes.
	SystemAppend string
	// Tools is an upsert of the advertised tool surface. Original entries keep
	// their position and unknown fields (cache_control, vendor extensions).
	Tools []ToolDef
	// ToolChoice forces one tool on this render (Anthropic tool_choice). Empty
	// leaves the client/model choice untouched.
	ToolChoice string
	// NudgeText is an ephemeral trailing user turn. It is never part of the
	// stable prefix and never carries a cache breakpoint.
	NudgeText string

	// StableSystem, when non-nil, replaces the request's system slot with the
	// exact client value it carries. The renderer forwards it byte-stably and
	// does not append SystemAppend.
	StableSystem *SystemOverride
	// SystemNotes are ephemeral trailing user turns carrying detected client
	// system drift and other standing notes. They are appended after every
	// stable message, before NudgeText, and never carry cache_control.
	SystemNotes []string
	// NudgePlacement selects where the ephemeral tail (SystemNotes plus
	// NudgeText) is inserted. The zero value appends after every rendered
	// message. Anthropic is rendered with TailBeforeTrailingSystemRun — the
	// reference's insertBeforeTrailingSystemRun position — so a client
	// trailing system run stays at the array end; with no trailing run the
	// bytes are identical to a plain append. Chat/Responses keep the append
	// behavior the reference uses on those wires.
	NudgePlacement TailPlacement
	// CacheMarks names the stable messages (core.MessageKey: host RawID, core
	// Ref or the deterministic content hash) that must carry a
	// cache_control: {type: ephemeral} breakpoint. Compute it with
	// ComputeAnthropicMessageMarks. Ephemeral tails are never marked, and a
	// block that already carries a client cache_control keeps it unchanged.
	CacheMarks map[string]bool
	// CacheSystem stamps one cache_control breakpoint on the last system block
	// when no system block carries one yet. Client-managed caching wins: an
	// existing cache_control (including cache_control.scope:"global") is
	// forwarded untouched.
	CacheSystem bool
}

// SystemTextValue flattens a decoded system-slot JSON value (a string, or a
// []any of Anthropic text blocks) into its text. Unknown shapes yield "".
func SystemTextValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, entry := range v {
			block, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if typ, _ := asString(block["type"]); typ != "" && typ != "text" {
				continue
			}
			if text, _ := asString(block["text"]); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

// SystemOverride is an exact system-slot JSON value (a string, a []any of
// blocks, or nil for "no system prompt").
type SystemOverride struct {
	Value any
}

// ToolDef is the protocol-neutral function tool definition.
type ToolDef struct {
	Name        string
	Description string
	Schema      map[string]any
}

// Usage is the provider-reported usage of one upstream response.
//
// The fields mirror the upstream accounting rather than a single normalized
// total, because providers disagree about whether cached input is included in
// the input count:
//
//   - Anthropic: Input excludes cache reads and cache writes; CacheRead and
//     CacheWrite are separate components. Total prompt tokens are the sum.
//   - Chat: Input is prompt_tokens and already includes cached tokens;
//     CacheRead is the cached subset and must not be added again.
//   - Responses: Input is input_tokens and already includes cached tokens;
//     CacheRead is the input_tokens_details.cached_tokens subset.
//
// RawInput is reserved for the engine's client-side tokenizer count and is
// never set by an adapter.
type Usage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	RawInput   int64 `json:"raw_input"`
}

// ToolCall is one complete function/tool call extracted from an upstream
// response.
type ToolCall struct {
	// ID is the provider call id used to pair the result: Anthropic tool_use.id,
	// Chat tool_calls[].id or Responses function_call.call_id.
	ID string
	// Name is the function name.
	Name string
	// Arguments is the raw JSON argument text as produced by the provider. It is
	// not validated or re-encoded so callers see exactly what the model sent
	// (some providers stream a final object while others send a JSON string).
	Arguments string
	// Index is the position of the call in the response (block index for
	// Anthropic, tool_calls index for Chat, output index for Responses).
	Index int
}

// Input decodes Arguments as a JSON object. A missing or empty argument string
// is treated as an empty object, matching the providers' default.
func (c ToolCall) Input() (map[string]any, error) {
	args := strings.TrimSpace(c.Arguments)
	if args == "" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(args), &out); err != nil {
		return nil, fmt.Errorf("wire: tool call %q (%s) arguments: %w", c.Name, c.ID, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// UsageDelta is one partial usage patch from a stream event. Has* reports
// whether the provider actually carried the field; a reported zero is distinct
// from an omitted value, which matters for Anthropic message_delta events that
// update only output_tokens.
type UsageDelta struct {
	Input         int64
	Output        int64
	CacheRead     int64
	CacheWrite    int64
	HasInput      bool
	HasOutput     bool
	HasCacheRead  bool
	HasCacheWrite bool
}

// Any reports whether the delta carries at least one usage field.
func (d UsageDelta) Any() bool {
	return d.HasInput || d.HasOutput || d.HasCacheRead || d.HasCacheWrite
}

// Apply merges the patch into u. Omitted fields are left untouched.
func (d UsageDelta) Apply(u *Usage) {
	if u == nil {
		return
	}
	if d.HasInput {
		u.Input = d.Input
	}
	if d.HasOutput {
		u.Output = d.Output
	}
	if d.HasCacheRead {
		u.CacheRead = d.CacheRead
	}
	if d.HasCacheWrite {
		u.CacheWrite = d.CacheWrite
	}
}

// ToolCallDelta is one incremental piece of a streamed tool call. The id and
// name may arrive on the first event only; ArgumentsDelta is the appended
// fragment. Done marks the call complete (Anthropic content_block_stop,
// Responses output_item.done, Chat finish_reason/[DONE]).
type ToolCallDelta struct {
	Index          int
	ID             string
	Name           string
	ArgumentsDelta string
	Done           bool
}

// Adapter is the per-protocol wire implementation. All methods are safe for
// concurrent use with distinct Request/StreamAcc values; adapters hold no
// mutable state.
type Adapter interface {
	// Protocol reports the dialect the adapter speaks.
	Protocol() core.Protocol
	// ParseRequest flattens a downstream request body.
	ParseRequest(body []byte) (*Request, error)
	// RenderRequest rebuilds a request body from the core's message view. All
	// fields the adapter does not own are preserved from req.Original.
	//
	// The render options carry the stable doctrine text appended to the system
	// prompt, an upsert of the advertised tool surface and an ephemeral nudge
	// turn. The Anthropic adapter additionally honors the anchored-system and
	// cache_control fields so the client's stable head stays byte-identical
	// across turns (billion-context #1085/#1637).
	RenderRequest(req *Request, messages []core.Message, opts RenderOptions) ([]byte, error)
	// ParseResponse extracts usage and complete tool calls from a non-stream
	// upstream response.
	ParseResponse(body []byte) (*Usage, []ToolCall, error)
	// ParseStreamLine consumes one SSE line. It accumulates into acc and
	// returns the usage/tool-call delta carried by that line. The original bytes
	// are never consumed or rewritten.
	ParseStreamLine(line []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error)
	// RenderToolResult appends the protocol-native result of call to messages
	// and returns the extended slice. It does not mutate the input slice.
	RenderToolResult(call ToolCall, resultJSON []byte, messages []core.Message) ([]core.Message, error)
}

// ToolCallParser is implemented by every concrete adapter. It exposes complete
// tool calls without requiring the caller to also take the usage result. The
// Adapter interface keeps the contract shape; engines that need tool-only
// extraction use the package-level ParseToolCalls or this assertion.
type ToolCallParser interface {
	ParseToolCalls(body []byte) ([]ToolCall, error)
}

// NewAdapter returns the adapter for p.
func NewAdapter(p core.Protocol) (Adapter, error) {
	switch p {
	case ProtocolAnthropic:
		return anthropicAdapter{}, nil
	case ProtocolOpenAIChat:
		return chatAdapter{}, nil
	case ProtocolOpenAIResponses:
		return responsesAdapter{}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProtocol, string(p))
	}
}

// ParseToolCalls extracts complete tool calls from a non-stream response body
// for p. It is a convenience for engines that need only the tool surface.
func ParseToolCalls(p core.Protocol, body []byte) ([]ToolCall, error) {
	adapter, err := NewAdapter(p)
	if err != nil {
		return nil, err
	}
	parser, ok := adapter.(ToolCallParser)
	if !ok {
		return nil, fmt.Errorf("%w: %q has no tool parser", ErrUnsupportedProtocol, string(p))
	}
	return parser.ParseToolCalls(body)
}

// Compression tool names. The engine intercepts these and never forwards them
// to the downstream client.
const (
	ToolCompress      = "compress"
	ToolDecompress    = "decompress"
	ToolSearchContext = "search_context"
	ToolACPStatus     = "acp_status"
)

// compressionToolNames is the complete hidden tool set.
var compressionToolNames = map[string]struct{}{
	ToolCompress:      {},
	ToolDecompress:    {},
	ToolSearchContext: {},
	ToolACPStatus:     {},
}

// IsCompressionTool reports whether name belongs to the hidden ACP tool set.
// Matching is case-sensitive: all providers preserve the advertised spelling.
func IsCompressionTool(name string) bool {
	_, ok := compressionToolNames[name]
	return ok
}

// CompressionToolNames returns the hidden tool names in stable order.
func CompressionToolNames() []string {
	return []string{ToolCompress, ToolDecompress, ToolSearchContext, ToolACPStatus}
}

// CompressionToolDefs returns fresh definitions for the four hidden tools. The
// returned slice and every nested map are newly allocated, so callers may adapt
// them per protocol without mutating package state.
//
// The compress schema follows plan §4.8: an object with a "ranges" array of
// {startRef, endRef, summary, topic}. The top level intentionally has no
// "required" and no combinators: Anthropic rejects top-level oneOf/anyOf/allOf
// in input_schema and a permissive object maximizes provider compatibility.
func CompressionToolDefs() []ToolDef {
	return []ToolDef{
		{
			Name:        ToolCompress,
			Description: "Replace consumed conversation ranges with self-contained summaries you write, identified by their refs. content = ONE plain string holding ALL ranges — each block starts with its 'm00150–m00220 optional topic' header line followed by that block's summary (a valid JSON string; a JSON-encoded array as that string is also accepted). Batch multiple ranges into ONE call — do not split into one call per range. Use when content is genuinely consumed.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{
						"type":        "string",
						"description": "ONE plain string holding ALL ranges to compress — each block starts with its 'm00150–m00220 optional topic' header line followed by that block's summary markdown (a valid JSON string: internal quotes \" and newlines \n; a JSON-encoded array as that string is also accepted). Batch multiple ranges into ONE call — do not split into one call per range.",
					},
				},
			},
		},
		{
			Name:        ToolDecompress,
			Description: "Restore the original messages covered by a compressed block when exact details are needed again.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"blockId": map[string]any{
						"type":        "string",
						"description": "Compressed block id, for example b3.",
					},
				},
				"required": []any{"blockId"},
			},
		},
		{
			Name:        ToolSearchContext,
			Description: "Search compressed block summaries and recent messages for keywords, paths or identifiers.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Keywords, path, symbol or error text to find.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of hits to return. Optional.",
					},
				},
				"required": []any{"query"},
			},
		},
		{
			Name:        ToolACPStatus,
			Description: "Report the current context composition, active compressed blocks and compressible ranges.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

// apiToolSchema is the shared function schema used by every protocol renderer.
func apiToolSchema(t ToolDef) map[string]any {
	schema := t.Schema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return schema
}

// anthropicTool renders t in the Anthropic messages tool shape.
func anthropicTool(t ToolDef) map[string]any {
	return map[string]any{
		"name":         t.Name,
		"description":  t.Description,
		"input_schema": apiToolSchema(t),
	}
}

// chatTool renders t in the OpenAI Chat tool shape.
func chatTool(t ToolDef) map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"parameters":  apiToolSchema(t),
		},
	}
}

// responsesTool renders t in the flat OpenAI Responses function tool shape.
func responsesTool(t ToolDef) map[string]any {
	return map[string]any{
		"type":        "function",
		"name":        t.Name,
		"description": t.Description,
		"parameters":  apiToolSchema(t),
	}
}

// marshalNoEscape marshals v like json.Marshal but without HTML escaping. This
// keeps text such as "<system-reminder>" and "a<b" byte-for-byte readable in the
// rebuilt prompt; encoding/json's default would rewrite it to \u003c.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// decodeJSONObject decodes a JSON object with numbers preserved as
// json.Number. It rejects empty bodies, non-object roots and trailing tokens so
// malformed input fails loudly instead of being half-parsed.
func decodeJSONObject(body []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrMalformedRequest)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedRequest)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedRequest, err)
	}
	if obj == nil {
		return nil, fmt.Errorf("%w: body must be a JSON object", ErrMalformedRequest)
	}
	if err := ensureEOF(dec); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedRequest, err)
	}
	return obj, nil
}

// ensureEOF verifies the decoder consumed the whole input.
func ensureEOF(dec *json.Decoder) error {
	var trailing any
	err := dec.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("trailing data after JSON value")
}

// asObject returns v as a JSON object when possible.
func asObject(v any) (map[string]any, bool) {
	obj, ok := v.(map[string]any)
	return obj, ok
}

// asString returns v as a string when possible.
func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

// asInt64 converts a decoded JSON number to int64. Strings and booleans are not
// coerced: a string where a number belongs is a client error.
func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return i, true
		}
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		return int64(f), true
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

// nonNegative clamps provider usage to zero. Providers occasionally report -1
// for "unknown"; billing must never go negative.
func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// stripLeadingRefTag removes the core's leading "[ref=mNNNNN]" citation tag.
// The core tags every non-assistant visible message, including tool results;
// wire must not write that tag into structured tool output or image sources.
// The tag is only stripped from positions where it would corrupt content.
func stripLeadingRefTag(text string) string {
	if !strings.HasPrefix(text, "[ref=") {
		return text
	}
	end := strings.IndexByte(text, ']')
	if end < 0 {
		return text
	}
	return strings.TrimPrefix(text[end+1:], " ")
}

// structuredText returns a tool-result or image text with the core's citation
// tag removed. MetaOriginalText makes the removal exact when the core merely
// prefixed the original text.
func structuredText(msg core.Message) string {
	text := msg.Text
	original, hasOriginal := msg.Meta[MetaOriginalText]
	if hasOriginal && original != "" && strings.HasSuffix(text, original) && len(text) > len(original) {
		prefix := text[:len(text)-len(original)]
		if strings.HasPrefix(prefix, "[ref=") && strings.HasSuffix(prefix, "] ") {
			return original
		}
	}
	return stripLeadingRefTag(text)
}

// joinNonEmpty joins the non-empty, whitespace-trimmed parts with sep.
func joinNonEmpty(sep string, parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

// appendSystemText appends extra system text to an existing string, keeping a
// blank line between the original and the addition.
func appendSystemText(base, extra string) string {
	base = strings.TrimRight(base, " \t\r\n")
	extra = strings.TrimSpace(extra)
	switch {
	case extra == "":
		return base
	case base == "":
		return extra
	default:
		return base + "\n\n" + extra
	}
}

// sortedKeys returns the sorted keys of m; a small helper used to keep error
// messages and tests deterministic.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
