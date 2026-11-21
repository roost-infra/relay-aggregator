package affinity

import (
	"fmt"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// ExtractMessages pulls the conversation message list out of a request body
// without going through an adapter's flattened model. The projection needs the
// client's own per-message shape (tool_calls arrays, nested tool_result blocks,
// multi-block user messages) to neutralize it correctly.
//
// The dialect's out-of-band system slot is NOT included: Anthropic `system` and
// Responses `instructions` live outside the message list, and the OpenAI leading
// system run is stripped by ProjectMessages. Missing/non-array slots yield
// (nil, nil): a request with no conversation is not an error, it simply has no
// affinity signal.
func ExtractMessages(protocol core.Protocol, body []byte) ([]any, error) {
	if len(body) == 0 {
		return nil, nil
	}
	decoded, err := decodeJSONValue(body)
	if err != nil {
		return nil, fmt.Errorf("affinity: decode request body: %w", err)
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("affinity: request body is not an object")
	}
	switch protocol {
	case core.ProtocolOpenAIChat, core.ProtocolAnthropic:
		messages, ok := asArray(root["messages"])
		if !ok {
			return nil, nil
		}
		return messages, nil
	case core.ProtocolOpenAIResponses:
		// Responses accepts either a plain string input or a list of typed
		// items (messages, function_call, function_call_output, …).
		if input, ok := asString(root["input"]); ok {
			return []any{map[string]any{"role": "user", "content": input}}, nil
		}
		if input, ok := asArray(root["input"]); ok {
			return input, nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("affinity: unsupported protocol %q", protocol)
	}
}
