package wire

import (
	"bytes"
	"sort"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// StreamAcc accumulates the state of one upstream SSE stream. Callers create
// one with NewStreamAcc and feed every upstream line to the adapter's
// ParseStreamLine. The adapter both mutates the accumulator and returns the
// delta carried by the line; using either view is correct, using both is
// idempotent because returned deltas are not applied twice by the adapter.
//
// A StreamAcc is not safe for concurrent use; one stream must be consumed by
// one goroutine (the relay's stream pump).
type StreamAcc struct {
	// Protocol is the dialect being consumed. ParseStreamLine fills it in when
	// it is empty and refuses a line for a different dialect.
	Protocol core.Protocol
	// Done reports that the provider's terminal event was observed
	// (Anthropic message_stop, Chat [DONE], Responses completed/incomplete/done).
	Done bool
	// StopReason is the provider's finish/stop reason when one was reported.
	StopReason string
	// ResponseID is the provider response/message id when one was reported.
	ResponseID string
	// LastEvent is the most recent SSE "event:" name. Anthropic and Responses
	// streams carry it, and some compatible proxies omit the JSON "type" field.
	LastEvent string

	usage     Usage
	usageSeen bool

	// Anthropic content blocks by index.
	blocks map[int]*streamBlock
	// Chat tool calls by tool index.
	chatCalls map[int]*streamToolCall
	// Responses function-call items by output index.
	respItems map[int]*responsesStreamItem
	// Responses function-call items by output-item id.
	respByItemID map[string]*responsesStreamItem

	text      strings.Builder
	reasoning strings.Builder

	// anthropicStart is the message_start usage patch, used only for tests and
	// diagnostics that need to distinguish the two usage events.
	anthropicStart Usage
	startSeen      bool
}

// streamBlock is the per-content-block accumulator used by the Anthropic
// adapter.
type streamBlock struct {
	typ      string
	index    int
	id       string
	name     string
	initial  string
	args     strings.Builder
	text     strings.Builder
	thinking strings.Builder
	stopped  bool
}

// streamToolCall is the Chat tool-call accumulator.
type streamToolCall struct {
	index int
	id    string
	name  string
	typ   string
	args  strings.Builder
	done  bool
}

// responsesStreamItem is the Responses function-call item accumulator.
type responsesStreamItem struct {
	index   int
	itemID  string
	callID  string
	name    string
	args    strings.Builder
	full    string
	done    bool
	started bool
}

// NewStreamAcc returns an empty accumulator for p.
func NewStreamAcc(p core.Protocol) *StreamAcc {
	acc := &StreamAcc{Protocol: p}
	acc.resetCollections()
	return acc
}

// Reset clears the accumulator and switches it to p. It exists so a caller can
// pool accumulators between streams.
func (a *StreamAcc) Reset(p core.Protocol) {
	if a == nil {
		return
	}
	*a = StreamAcc{Protocol: p}
	a.resetCollections()
}

func (a *StreamAcc) resetCollections() {
	a.blocks = make(map[int]*streamBlock)
	a.chatCalls = make(map[int]*streamToolCall)
	a.respItems = make(map[int]*responsesStreamItem)
	a.respByItemID = make(map[string]*responsesStreamItem)
	a.text.Reset()
	a.reasoning.Reset()
}

// Usage returns the accumulated provider usage. For Anthropic, omitted fields
// in message_delta retain their message_start values, and a present field in
// message_delta (including an explicit zero) wins. That is exactly the
// "prefer final message_delta; fall back to message_start input" rule.
func (a *StreamAcc) Usage() Usage {
	if a == nil {
		return Usage{}
	}
	return a.usage
}

// HasUsage reports whether at least one usage event was observed.
func (a *StreamAcc) HasUsage() bool {
	return a != nil && a.usageSeen
}

// AnthropicStartUsage returns the usage carried by message_start (Anthropic
// only). It is zero when no message_start was seen.
func (a *StreamAcc) AnthropicStartUsage() (Usage, bool) {
	if a == nil {
		return Usage{}, false
	}
	return a.anthropicStart, a.startSeen
}

// Text returns the accumulated assistant text (text_delta / output_text /
// choices[].delta.content). Reasoning text is excluded.
func (a *StreamAcc) Text() string {
	if a == nil {
		return ""
	}
	return a.text.String()
}

// Reasoning returns the accumulated reasoning/thinking text (Anthropic
// thinking_delta, Chat reasoning_content, Responses reasoning summary deltas).
func (a *StreamAcc) Reasoning() string {
	if a == nil {
		return ""
	}
	return a.reasoning.String()
}

// ToolCalls returns every accumulated tool call in index order. Calls whose
// arguments are still streaming are returned with the partial argument text so
// a diagnostic caller can inspect progress; callers acting on a call should
// check Done (via FinishedToolCalls) or the stream's Done flag first.
func (a *StreamAcc) ToolCalls() []ToolCall {
	if a == nil {
		return nil
	}
	calls := make([]ToolCall, 0, len(a.blocks)+len(a.chatCalls)+len(a.respItems))
	switch a.Protocol {
	case ProtocolAnthropic:
		indexes := make([]int, 0, len(a.blocks))
		for idx, block := range a.blocks {
			if block.typ == "tool_use" {
				indexes = append(indexes, idx)
			}
		}
		sort.Ints(indexes)
		for _, idx := range indexes {
			block := a.blocks[idx]
			calls = append(calls, ToolCall{
				ID:        block.id,
				Name:      block.name,
				Arguments: blockArguments(block.initial, block.args.String()),
				Index:     idx,
			})
		}
	case ProtocolOpenAIChat:
		indexes := make([]int, 0, len(a.chatCalls))
		for idx := range a.chatCalls {
			indexes = append(indexes, idx)
		}
		sort.Ints(indexes)
		for _, idx := range indexes {
			call := a.chatCalls[idx]
			calls = append(calls, ToolCall{
				ID:        call.id,
				Name:      call.name,
				Arguments: call.args.String(),
				Index:     idx,
			})
		}
	case ProtocolOpenAIResponses:
		indexes := make([]int, 0, len(a.respItems))
		for idx := range a.respItems {
			indexes = append(indexes, idx)
		}
		sort.Ints(indexes)
		for _, idx := range indexes {
			item := a.respItems[idx]
			if item.name == "" && item.callID == "" && item.args.Len() == 0 {
				continue
			}
			args := item.full
			if args == "" {
				args = item.args.String()
			}
			id := item.callID
			if id == "" {
				id = item.itemID
			}
			calls = append(calls, ToolCall{
				ID:        id,
				Name:      item.name,
				Arguments: args,
				Index:     idx,
			})
		}
	}
	return calls
}

// FinishedToolCalls returns only tool calls whose provider marked them
// complete. It is the safe view for a tool loop that runs after the stream
// ends.
func (a *StreamAcc) FinishedToolCalls() []ToolCall {
	if a == nil {
		return nil
	}
	all := a.ToolCalls()
	if len(all) == 0 {
		return nil
	}
	switch a.Protocol {
	case ProtocolAnthropic:
		out := all[:0]
		for _, call := range all {
			if a.blocks[call.Index] != nil && a.blocks[call.Index].stopped {
				out = append(out, call)
			}
		}
		return out
	case ProtocolOpenAIChat:
		out := all[:0]
		for _, call := range all {
			if a.chatCalls[call.Index] != nil && a.chatCalls[call.Index].done {
				out = append(out, call)
			}
		}
		return out
	case ProtocolOpenAIResponses:
		out := all[:0]
		for _, call := range all {
			if a.respItems[call.Index] != nil && a.respItems[call.Index].done {
				out = append(out, call)
			}
		}
		return out
	default:
		return nil
	}
}

// blockArguments picks between an Anthropic content_block_start input object
// and streamed input_json_delta fragments. Start input is normally "{}"; when
// the provider sent a non-empty object there and no deltas followed, that
// object is the whole argument value.
func blockArguments(initial, streamed string) string {
	if streamed != "" {
		return streamed
	}
	initial = strings.TrimSpace(initial)
	if initial == "" || initial == "{}" {
		return ""
	}
	return initial
}

// sseLine is one parsed SSE field line.
type sseLine struct {
	field string
	value []byte
	ok    bool
}

// parseSSELine splits one SSE line into field and value. It accepts both
// "data: value" and "data:value", strips a trailing CR and ignores comments and
// unknown fields. Blank lines and comments return ok=false. Lines without a
// colon are legal SSE fields with an empty value (for example "data"), but this
// parser ignores them because every supported event carries a value.
func parseSSELine(line []byte) sseLine {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		return sseLine{}
	}
	if line[0] == ':' {
		return sseLine{}
	}
	colon := bytes.IndexByte(line, ':')
	if colon < 0 {
		return sseLine{}
	}
	field := string(line[:colon])
	switch field {
	case "event", "data", "id", "retry":
	default:
		return sseLine{}
	}
	value := line[colon+1:]
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	return sseLine{field: field, value: value, ok: true}
}

// streamDoneMarker is the OpenAI terminal data payload.
var streamDoneMarker = []byte("[DONE]")

// isDonePayload reports whether value is the "[DONE]" sentinel.
func isDonePayload(value []byte) bool {
	return bytes.Equal(bytes.TrimSpace(value), streamDoneMarker)
}

// ensureAccProtocol sets acc.Protocol when the caller constructed the
// accumulator as a zero value, and rejects a line for a different adapter.
func ensureAccProtocol(acc *StreamAcc, p core.Protocol) error {
	if acc == nil {
		return ErrNilAccumulator
	}
	if acc.Protocol == "" {
		acc.Protocol = p
	}
	if acc.blocks == nil {
		acc.resetCollections()
	}
	if acc.Protocol != p {
		return &ProtocolMismatchError{Accumulator: acc.Protocol, Adapter: p}
	}
	return nil
}

// ProtocolMismatchError reports feeding an SSE line to the wrong accumulator.
type ProtocolMismatchError struct {
	Accumulator core.Protocol
	Adapter     core.Protocol
}

func (e *ProtocolMismatchError) Error() string {
	return "wire: stream accumulator is " + string(e.Accumulator) + " but adapter is " + string(e.Adapter)
}

// applyUsageDelta merges d into acc and marks usage seen when d carries
// anything.
func (a *StreamAcc) applyUsageDelta(d UsageDelta) {
	if !d.Any() {
		return
	}
	d.Apply(&a.usage)
	a.usageSeen = true
}
