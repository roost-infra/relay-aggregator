package acp

import "strings"

// This file ports kernel/src/wire/mirror.ts: mirror constructors rebuild the
// WIRE-SHAPE projection of a persisted conversation (the mirror of "what the
// host will put on the wire after a restart") for each protocol family, then
// fold it through the matching *ToCore codec so the projection lands in the
// same identity space as the live request.
//
// CALLER CONTRACT: map the persisted message shape into MirrorMessage first and
// normalize text there (ref-tag stripping is a host concern). Builders apply
// only host-encoder wire rules.

// MirrorBlock is one persisted content block.
type MirrorBlock struct {
	Type      string
	Text      string
	Thinking  string
	Signature *string
	ID        *string
	Name      string
	Arguments any
}

// MirrorMessage is one persisted conversation message. Role "meta" is anything
// the host sends as out-of-band/system-ish traffic.
type MirrorMessage struct {
	Role       string
	Blocks     []MirrorBlock
	ToolCallID *string
	Text       *string
}

func mirrorTextBlocks(blocks []MirrorBlock) []string {
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" {
			texts = append(texts, block.Text)
		}
	}
	return texts
}

// mirrorJoinText is the openai wire text: text blocks joined with "\n"
// (whitespace-only kept).
func mirrorJoinText(blocks []MirrorBlock) string {
	return strings.Join(mirrorTextBlocks(blocks), "\n")
}

func mirrorThinkingText(blocks []MirrorBlock) string {
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "thinking" && trimJSSpace(block.Thinking) != "" {
			texts = append(texts, block.Thinking)
		}
	}
	return strings.Join(texts, "\n")
}

func mirrorTextValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// MirrorOpenaiMessages mirrors mirrorOpenaiMessages: system message first, then
// the conversation with thinking as the `reasoning_content` field (issue #103).
func MirrorOpenaiMessages(view []MirrorMessage, systemText string) []any {
	messages := make([]any, 0, len(view)+1)
	messages = append(messages, wireObjectOf("role", "system", "content", systemText))
	for _, message := range view {
		switch message.Role {
		case "user":
			text := mirrorJoinText(message.Blocks)
			if text != "" {
				messages = append(messages, wireObjectOf("role", "user", "content", text))
			}
		case "assistant":
			calls := make([]MirrorBlock, 0, len(message.Blocks))
			for _, block := range message.Blocks {
				if block.Type == "toolCall" {
					calls = append(calls, block)
				}
			}
			reasoning := mirrorThinkingText(message.Blocks)
			text := mirrorJoinText(message.Blocks)
			if len(calls) > 0 {
				toolCalls := make([]any, 0, len(calls))
				for _, call := range calls {
					arguments := "{}"
					if call.Arguments != nil {
						arguments = stringifyJSJSON(call.Arguments)
					}
					function := wireObjectOf("name", call.Name, "arguments", arguments)
					toolCall := newJSObject()
					if call.ID != nil {
						toolCall.set("id", *call.ID)
					}
					toolCall.set("type", "function")
					toolCall.set("function", function)
					toolCalls = append(toolCalls, toolCall)
				}
				assistant := wireObjectOf("role", "assistant", "content", text)
				if reasoning != "" {
					assistant.set("reasoning_content", reasoning)
				}
				assistant.set("tool_calls", &jsArray{items: toolCalls})
				messages = append(messages, assistant)
			} else if text != "" || reasoning != "" {
				assistant := wireObjectOf("role", "assistant", "content", text)
				if reasoning != "" {
					assistant.set("reasoning_content", reasoning)
				}
				messages = append(messages, assistant)
			}
		case "toolResult":
			messages = append(messages, wireObjectOf(
				"role", "tool",
				"tool_call_id", mirrorTextValue(message.ToolCallID),
				"content", mirrorJoinText(message.Blocks),
			))
		default:
			text := mirrorTextValue(message.Text)
			if text != "" {
				messages = append(messages, wireObjectOf("role", "developer", "content", text))
			}
		}
	}
	return messages
}

// MirrorAnthropicMessages mirrors mirrorAnthropicMessages: no system message
// (the live request carries it as the top-level `system` field, out of the fold
// space), tool results folded into user messages, thinking as signed
// `{type:"thinking"}` blocks (issue #103).
func MirrorAnthropicMessages(view []MirrorMessage) []any {
	messages := make([]any, 0, len(view))
	for _, message := range view {
		switch message.Role {
		case "user":
			text := mirrorJoinText(message.Blocks)
			if text != "" {
				messages = append(messages, wireObjectOf("role", "user", "content", &jsArray{items: []any{
					wireObjectOf("type", "text", "text", text),
				}}))
			}
		case "assistant":
			content := make([]any, 0, len(message.Blocks))
			for _, block := range message.Blocks {
				switch {
				case block.Type == "thinking" && trimJSSpace(block.Thinking) != "":
					thinking := wireObjectOf("type", "thinking", "thinking", block.Thinking)
					if block.Signature != nil && *block.Signature != "" {
						thinking.set("signature", *block.Signature)
					}
					content = append(content, thinking)
				case block.Type == "text" && trimJSSpace(block.Text) != "":
					content = append(content, wireObjectOf("type", "text", "text", block.Text))
				case block.Type == "toolCall":
					var input any
					if block.Arguments != nil && wireIsObject(block.Arguments) {
						input = block.Arguments
					} else {
						serialized := "{}"
						if block.Arguments != nil {
							serialized = stringifyJSJSON(block.Arguments)
						}
						parsed, ok := parseJSJSON(serialized)
						if !ok {
							input = newJSObject()
						} else {
							input = parsed
						}
					}
					toolUse := newJSObject()
					toolUse.set("type", "tool_use")
					if block.ID != nil {
						toolUse.set("id", *block.ID)
					}
					toolUse.set("name", block.Name)
					toolUse.set("input", input)
					content = append(content, toolUse)
				}
			}
			if len(content) > 0 {
				messages = append(messages, wireObjectOf("role", "assistant", "content", &jsArray{items: content}))
			}
		case "toolResult":
			messages = append(messages, wireObjectOf("role", "user", "content", &jsArray{items: []any{
				wireObjectOf(
					"type", "tool_result",
					"tool_use_id", mirrorTextValue(message.ToolCallID),
					"content", mirrorJoinText(message.Blocks),
				),
			}}))
		default:
			text := mirrorTextValue(message.Text)
			if text != "" {
				messages = append(messages, wireObjectOf("role", "user", "content", &jsArray{items: []any{
					wireObjectOf("type", "text", "text", text),
				}}))
			}
		}
	}
	return messages
}

// MirrorResponsesInput mirrors mirrorResponsesInput: the conversation as an
// `input` item array; assistant blocks are emitted in content order so the core
// sequence matches the live wire (issue #103 parity).
func MirrorResponsesInput(view []MirrorMessage) []any {
	input := make([]any, 0, len(view))
	for _, message := range view {
		switch message.Role {
		case "user":
			text := mirrorJoinText(message.Blocks)
			if text != "" {
				input = append(input, wireObjectOf(
					"type", "message",
					"role", "user",
					"content", &jsArray{items: []any{wireObjectOf("type", "input_text", "text", text)}},
				))
			}
		case "assistant":
			for _, block := range message.Blocks {
				switch {
				case block.Type == "thinking" && trimJSSpace(block.Thinking) != "":
					input = append(input, wireObjectOf(
						"type", "reasoning",
						"summary", &jsArray{items: []any{wireObjectOf("type", "summary_text", "text", block.Thinking)}},
					))
				case block.Type == "text" && trimJSSpace(block.Text) != "":
					input = append(input, wireObjectOf(
						"type", "message",
						"role", "assistant",
						"content", &jsArray{items: []any{wireObjectOf("type", "output_text", "text", block.Text)}},
					))
				case block.Type == "toolCall":
					arguments := "{}"
					if block.Arguments != nil {
						arguments = stringifyJSJSON(block.Arguments)
					}
					callID := ""
					if block.ID != nil {
						callID = *block.ID
					}
					input = append(input, wireObjectOf(
						"type", "function_call",
						"call_id", callID,
						"name", block.Name,
						"arguments", arguments,
					))
				}
			}
		case "toolResult":
			input = append(input, wireObjectOf(
				"type", "function_call_output",
				"call_id", mirrorTextValue(message.ToolCallID),
				"output", mirrorJoinText(message.Blocks),
			))
		default:
			text := mirrorTextValue(message.Text)
			if text != "" {
				input = append(input, wireObjectOf(
					"type", "message",
					"role", "user",
					"content", &jsArray{items: []any{wireObjectOf("type", "input_text", "text", text)}},
				))
			}
		}
	}
	return input
}

// MirrorOpenaiToCore folds the openai mirror through OpenAIToCore.
func MirrorOpenaiToCore(view []MirrorMessage, systemText string) []CoreMessage {
	body := wireObjectOf(
		"model", "prime-fold",
		"messages", &jsArray{items: MirrorOpenaiMessages(view, systemText)},
	)
	return OpenAIToCore(body).Msgs
}

// MirrorAnthropicToCore folds the anthropic mirror through AnthropicToCore.
func MirrorAnthropicToCore(view []MirrorMessage) []CoreMessage {
	body := wireObjectOf(
		"model", "prime-fold",
		"messages", &jsArray{items: MirrorAnthropicMessages(view)},
	)
	return AnthropicToCore(body).Msgs
}

// MirrorResponsesToCore folds the responses mirror through ResponsesToCore.
func MirrorResponsesToCore(view []MirrorMessage, systemText string) []CoreMessage {
	body := wireObjectOf(
		"model", "prime-fold",
		"instructions", systemText,
		"input", &jsArray{items: MirrorResponsesInput(view)},
	)
	return ResponsesToCore(body).Msgs
}
