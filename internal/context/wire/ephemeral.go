package wire

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Ephemeral-tail placement (billion-context #5432/#5438).
//
// The compression surface of a request is wire-ephemeral: standing notes, the
// advisory nudge and the model-decided directive are re-injected from session
// state on every turn and never become part of the stable prefix. Their
// injection point is not simply "the end of the array" on Anthropic: a client
// may end its request with a run of role:"system" messages, which Anthropic
// accepts only at the array end or immediately before an assistant turn.
// Appending a user turn after that run 400s the whole request
// ("messages.N: role 'system' must precede an 'assistant' message or end the
// array"). billionaire-context routes every ephemeral addition through
// insertBeforeTrailingSystemRun; this file is that helper plus the placement
// policy the renderers use.

// TailPlacement selects where the renderer inserts its ephemeral additions.
type TailPlacement int

const (
	// TailAppend appends the additions after every rendered message. It is the
	// zero value and the Chat / Responses behavior (those wires allow a system
	// message only at the head, so a trailing system run cannot exist there).
	TailAppend TailPlacement = iota
	// TailBeforeTrailingSystemRun inserts the additions before a trailing run
	// of role:"system" messages, keeping that run at the array end. Without a
	// trailing run it is byte-identical to TailAppend.
	TailBeforeTrailingSystemRun
)

// InsertBeforeTrailingSystemRun inserts additions before any trailing run of
// role:"system" messages instead of after it (port of acp-kernel's
// insertBeforeTrailingSystemRun, billion-context #5432/#5438).
//
// Empty additions return the SAME slice: no allocation, no reordering, no
// prefix-cache churn for a request that needs no repair. Without a trailing
// system run the result is byte-identical to a plain append.
func InsertBeforeTrailingSystemRun(messages []any, additions []any) []any {
	if len(additions) == 0 {
		return messages
	}
	i := len(messages)
	for i > 0 && renderedRole(messages[i-1]) == "system" {
		i--
	}
	out := make([]any, 0, len(messages)+len(additions))
	out = append(out, messages[:i]...)
	out = append(out, additions...)
	out = append(out, messages[i:]...)
	return out
}

// PlaceEphemeralTail applies the requested placement policy to the ephemeral
// additions (standing notes first, then the nudge/directive), returning the
// rendered message array to marshal.
func PlaceEphemeralTail(messages []any, additions []any, placement TailPlacement) []any {
	if len(additions) == 0 {
		return messages
	}
	if placement == TailBeforeTrailingSystemRun {
		return InsertBeforeTrailingSystemRun(messages, additions)
	}
	out := make([]any, 0, len(messages)+len(additions))
	out = append(out, messages...)
	out = append(out, additions...)
	return out
}

// TailPosition describes where the message carrying a marker sits in a
// rendered request body.
type TailPosition struct {
	// Found reports that some rendered message carries the marker.
	Found bool
	// Index is that message's position in the rendered array.
	Index int
	// Total is the number of rendered messages (or Responses input items).
	Total int
	// Role is the marker message's role ("", "user", "system", …).
	Role string
	// After counts the rendered messages that follow the marker message.
	After int
	// AfterSystem counts how many of those are role:"system". Only those may
	// follow an ephemeral tail: Anthropic then sees the system run at the
	// array end, exactly the shape insertBeforeTrailingSystemRun preserves.
	AfterSystem int
}

// EphemeralTail reports whether the marker message is the last non-system
// message of the rendered body. A directive without that property is either
// missing or buried behind a note the model would read after it.
func (p TailPosition) EphemeralTail() bool {
	return p.Found && p.After == p.AfterSystem
}

// RenderedTailPosition locates the LAST message of a rendered request body
// whose content carries marker. It is the post-render assertion surface for
// the directive injection: the engine renders the main body, then verifies
// that the directive it assembled is actually in the body and at the
// ephemeral tail, instead of trusting the render.
//
// The scan is structural only: it never returns message text, so a caller
// cannot log prompt content through it.
func RenderedTailPosition(protocol core.Protocol, body []byte, marker string) (TailPosition, error) {
	if marker == "" {
		return TailPosition{}, fmt.Errorf("wire: empty tail marker")
	}
	elements, roleOf, err := renderedElements(protocol, body)
	if err != nil {
		return TailPosition{}, err
	}
	position := TailPosition{Total: len(elements), Index: -1}
	for index, element := range elements {
		if !renderedCarriesMarker(element, marker) {
			continue
		}
		position.Found = true
		position.Index = index
		position.Role = roleOf(element)
	}
	if !position.Found {
		position.Index = -1
		return position, nil
	}
	position.After = position.Total - position.Index - 1
	for _, element := range elements[position.Index+1:] {
		if roleOf(element) == "system" {
			position.AfterSystem++
		}
	}
	return position, nil
}

// renderedElements returns the per-message array of a rendered body plus a
// role accessor for its elements.
func renderedElements(protocol core.Protocol, body []byte) ([]any, func(any) string, error) {
	if len(body) == 0 {
		return nil, nil, fmt.Errorf("wire: empty request body")
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil, fmt.Errorf("wire: decode rendered body: %w", err)
	}
	if root == nil {
		return nil, nil, fmt.Errorf("wire: rendered body is not a JSON object")
	}
	var list any
	switch protocol {
	case core.ProtocolAnthropic, core.ProtocolOpenAIChat:
		list = root["messages"]
	case core.ProtocolOpenAIResponses:
		list = root["input"]
	default:
		return nil, nil, fmt.Errorf("%w: %q", ErrUnsupportedProtocol, protocol)
	}
	elements, _ := list.([]any)
	return elements, renderedRole, nil
}

// renderedRole extracts the role of one rendered message/item.
func renderedRole(element any) string {
	object, ok := element.(map[string]any)
	if !ok {
		return ""
	}
	role, _ := object["role"].(string)
	return role
}

// renderedCarriesMarker reports whether a rendered message's own text carries
// marker. Only text-bearing fields are scanned (never ids, cache_control or
// vendor metadata) so a marker match cannot come from an unrelated slot.
func renderedCarriesMarker(element any, marker string) bool {
	object, ok := element.(map[string]any)
	if !ok {
		return false
	}
	return jsonCarriesMarker(object, marker)
}

// jsonCarriesMarker walks a decoded JSON value looking for marker in text
// fields. Values inside cache_control, tool ids and other non-text slots are
// skipped by only descending into the shapes that can carry prompt text.
func jsonCarriesMarker(value any, marker string) bool {
	switch typed := value.(type) {
	case string:
		return strings.Contains(typed, marker)
	case []any:
		for _, entry := range typed {
			if jsonCarriesMarker(entry, marker) {
				return true
			}
		}
		return false
	case map[string]any:
		for key, entry := range typed {
			switch key {
			case "cache_control", "input", "arguments", "parameters", "id", "tool_use_id":
				// Tool input/arguments are model output, not the injected turn;
				// ids and cache marks can never carry the marker.
				continue
			case "content", "text", "output", "value":
				if jsonCarriesMarker(entry, marker) {
					return true
				}
			case "thinking", "reasoning":
				continue
			}
		}
		return false
	default:
		return false
	}
}
