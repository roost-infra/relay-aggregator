package tools

import (
	"encoding/json"
	"fmt"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// ParseResponseToolCalls extracts the complete tool calls from a non-stream
// upstream response in the given protocol dialect.
func ParseResponseToolCalls(protocol wire.Protocol, body []byte) ([]wire.ToolCall, error) {
	return wire.ParseToolCalls(protocol, body)
}

// ParseStreamToolCalls reconstructs the complete tool calls from the buffered
// SSE lines of one completed upstream stream. A terminal stream may omit the
// per-call completion marker, so a stream with no finished calls falls back to
// every accumulated call: over-detecting here only means the relay re-checks a
// call it will not execute.
func ParseStreamToolCalls(protocol wire.Protocol, lines [][]byte) ([]wire.ToolCall, error) {
	adapter, err := wire.NewAdapter(protocol)
	if err != nil {
		return nil, err
	}
	acc := wire.NewStreamAcc(protocol)
	for _, line := range lines {
		if _, _, err := adapter.ParseStreamLine(line, acc); err != nil {
			return nil, err
		}
	}
	calls := acc.FinishedToolCalls()
	if len(calls) == 0 {
		calls = acc.ToolCalls()
	}
	return calls, nil
}

// BuildFollowup renders the next upstream request body after executing calls:
// it appends the assistant tool_use item for every call and one tool_result per
// call, then re-renders the request with its current tool surface.
//
// When removeTools is non-nil, the named Roost tool definitions are stripped
// first. That is how the loop's final round stops the model from calling a tool
// whose per-request budget is exhausted.
func BuildFollowup(protocol wire.Protocol, body []byte, calls []wire.ToolCall, results [][]byte, removeTools map[string]bool) ([]byte, error) {
	if len(calls) == 0 {
		return body, nil
	}
	if len(removeTools) > 0 {
		stripped, err := removeToolDefinitions(body, protocol, removeTools)
		if err != nil {
			return nil, err
		}
		body = stripped
	}
	adapter, err := wire.NewAdapter(protocol)
	if err != nil {
		return nil, err
	}
	request, err := adapter.ParseRequest(body)
	if err != nil {
		return nil, fmt.Errorf("tools: parse follow-up request: %w", err)
	}
	messages := append([]core.Message(nil), request.Messages...)
	for _, call := range calls {
		messages = append(messages, toolCallMessage(protocol, call))
	}
	for i, call := range calls {
		result := []byte(nil)
		if i < len(results) {
			result = results[i]
		}
		if len(result) == 0 {
			result = ErrorContent(call.Name, ErrorCodeProviderError, "tool produced no result")
		}
		messages, err = adapter.RenderToolResult(call, result, messages)
		if err != nil {
			return nil, fmt.Errorf("tools: render tool result: %w", err)
		}
	}
	rendered, err := adapter.RenderRequest(request, messages, wire.RenderOptions{Tools: request.Tools})
	if err != nil {
		return nil, fmt.Errorf("tools: render follow-up request: %w", err)
	}
	return rendered, nil
}

// toolCallMessage builds the protocol-neutral assistant tool-call message. It
// mirrors the compression engine's rendering so both loops produce byte-shaped
// equivalents on every wire.
func toolCallMessage(protocol wire.Protocol, call wire.ToolCall) core.Message {
	message := core.Message{
		Role:        "assistant",
		ContentType: "tool-call",
		ToolName:    call.Name,
		ToolCallID:  call.ID,
		Text:        call.Arguments,
	}
	var raw map[string]any
	switch protocol {
	case wire.ProtocolAnthropic:
		input, inputErr := call.Input()
		if inputErr != nil {
			input = map[string]any{}
		}
		raw = map[string]any{
			"type":  "tool_use",
			"id":    call.ID,
			"name":  call.Name,
			"input": input,
		}
	case wire.ProtocolOpenAIResponses:
		raw = map[string]any{
			"type":      "function_call",
			"call_id":   call.ID,
			"id":        call.ID,
			"name":      call.Name,
			"arguments": call.Arguments,
		}
		message.Meta = map[string]string{wire.MetaItemID: call.ID}
	default:
		raw = map[string]any{
			"type": "function",
			"id":   call.ID,
			"function": map[string]any{
				"name":      call.Name,
				"arguments": call.Arguments,
			},
		}
	}
	if encoded, err := json.Marshal(raw); err == nil {
		if message.Meta == nil {
			message.Meta = map[string]string{}
		}
		message.Meta[wire.MetaRawBlock] = string(encoded)
	}
	return message
}
