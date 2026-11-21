package affinity

import (
	"encoding/json"
	"regexp"
	"strings"
)

// clientMarkerRE matches the synthetic notice some harnesses inject when the
// user switches model mid-session ("[model changed: …]"). It is client
// machinery, not conversation content, and it renders at different positions on
// different wires; hashing it would fork identity.
var clientMarkerRE = regexp.MustCompile(`^\[model changed: [^\]]*\]$`)

// Turn is one wire-neutral conversation turn. Text-only turns canonicalize to
// {"content":…,"role":…}; turns carrying tool calls canonicalize to
// {"calls":[…],"role":…} with the prose dropped (the two wires disagree on
// whether thinking accompanies a tool call).
//
// HasCalls distinguishes "assistant turn with no calls" (a text turn) from "turn
// whose call list happens to be empty" — the reference flushes an empty call
// list as a plain text turn.
type Turn struct {
	Kind     string
	Text     string
	Calls    []string
	HasCalls bool
}

// Canonical returns the exact string hashed for this turn. The shape is
// deliberately the v1 raw-wire shape for text turns ({"content","role"}), so
// matching stays byte-compatible with pre-upgrade chains.
func (t Turn) Canonical() string {
	if t.HasCalls {
		return canonicalJSON(map[string]any{"calls": t.Calls, "role": t.Kind}, false)
	}
	return canonicalJSON(map[string]any{"content": t.Text, "role": t.Kind}, false)
}

// stripLeadingSystemRun removes the leading contiguous system/developer run
// (the OpenAI-style in-list system prompt). System/tools/model never enter
// identity, and harnesses inject per-turn state (date, cwd, budget) into that
// run. Only the LEADING run is dropped: a mid-conversation system item is data.
func stripLeadingSystemRun(messages []any) []any {
	i := 0
	for i < len(messages) {
		message, ok := messages[i].(map[string]any)
		if !ok {
			break
		}
		role, _ := asString(message["role"])
		if role != "system" && role != "developer" {
			break
		}
		i++
	}
	return messages[i:]
}

// ProjectMessage projects ONE conversation message onto its neutral turns (a
// multi-tool_result message yields several). It accepts a decoded JSON value or
// raw JSON bytes; a leading system/developer message projects to zero turns.
func ProjectMessage(message any) []Turn {
	if raw, ok := message.(json.RawMessage); ok {
		if decoded, err := decodeJSONValue(raw); err == nil {
			message = decoded
		}
	}
	return ProjectMessages([]any{message})
}

// ProjectMessages projects a protocol message list onto wire-neutral turns.
// It is a pure function: the same list always yields the same turns, and the
// same logical conversation yields the same turns on OpenAI Chat, Anthropic
// Messages and OpenAI Responses.
func ProjectMessages(messages []any) []Turn {
	list := stripLeadingSystemRun(messages)
	turns := make([]Turn, 0, len(list))

	var asst *assistantAccumulator
	ensureAssistant := func() *assistantAccumulator {
		if asst == nil {
			asst = &assistantAccumulator{}
		}
		return asst
	}
	flushAssistant := func() {
		if asst == nil {
			return
		}
		text := asst.text.String()
		if len(asst.calls) == 0 {
			turns = append(turns, Turn{Kind: "assistant", Text: text})
		} else {
			turns = append(turns, Turn{Kind: "assistant", Calls: asst.calls, HasCalls: true})
		}
		asst = nil
	}
	pushText := func(kind, text string) {
		if kind == "user" && clientMarkerRE.MatchString(text) {
			return // client machinery
		}
		turns = append(turns, Turn{Kind: kind, Text: text})
	}

	for _, raw := range list {
		message, ok := raw.(map[string]any)
		if !ok {
			turns = append(turns, Turn{Kind: "raw", Text: canonicalJSON(raw, true)})
			continue
		}

		// google-generative contents[] items: {role, parts:[…]}.
		if parts, ok := asArray(message["parts"]); ok {
			projectGoogleParts(message, parts, &turns, ensureAssistant, flushAssistant, pushText)
			continue
		}

		// responses-protocol input items: sibling typed items.
		if typ, _ := asString(message["type"]); typ != "" {
			switch typ {
			case "function_call":
				name, _ := asString(message["name"])
				call := name + "\x00" + canonicalToolArgs(message["arguments"])
				ensureAssistant().addCalls([]string{call})
				continue
			case "function_call_output", "local_shell_call_output":
				flushAssistant()
				turns = append(turns, Turn{Kind: "tool", Text: responsesOutputText(message["output"])})
				continue
			}
		}

		role, _ := asString(message["role"])
		if role == "" {
			role = "?"
		}

		// openai tool result message: {role:"tool", tool_call_id, content}.
		if role == "tool" {
			flushAssistant()
			turns = append(turns, Turn{Kind: "tool", Text: toolResultText(message["content"])})
			continue
		}

		content := message["content"]
		toolCalls, hasToolCalls := asArray(message["tool_calls"])
		functionCall, hasFunctionCall := asObject(message["function_call"])

		// string (or absent/null) content with no calls. An openai tool-call
		// turn carries content:null WITH tool_calls; it must fall through to the
		// call branch below, not be treated as an empty text turn.
		if !hasToolCalls && !hasFunctionCall {
			if text, ok := asString(content); ok || content == nil {
				if role == "assistant" {
					ensureAssistant().addText(text)
					if reasoning, ok := asString(message["reasoning_content"]); ok && reasoning != "" {
						ensureAssistant().addText(reasoning)
					}
					continue
				}
				flushAssistant()
				pushText(role, text)
				continue
			}
		}

		// block-list content (Anthropic; openai array content).
		if blocks, ok := asArray(content); ok {
			texts, calls, results, foreign := projectBlocks(blocks)
			if role == "assistant" {
				own := strings.Join(texts, "")
				if foreign {
					// Unknown blocks (image/document/…) are kept verbatim in the
					// turn text so same-wire replays stay byte-stable.
					own += "\x00foreign:" + canonicalJSON(content, true)
				}
				ensureAssistant().addText(own)
				ensureAssistant().addCalls(calls)
				continue
			}
			flushAssistant()
			for _, result := range results {
				turns = append(turns, Turn{Kind: "tool", Text: result}) // split multi-result messages
			}
			if len(results) > 0 && len(texts) > 0 && role == "user" {
				pushText("user", strings.Join(texts, ""))
			} else if len(results) == 0 && len(texts) > 0 {
				pushText(role, strings.Join(texts, ""))
			} else if len(results) == 0 && len(texts) == 0 && role == "user" && foreign {
				pushText("user", canonicalJSON(content, true))
			}
			continue
		}

		// openai assistant with tool_calls (and legacy function_call).
		if role == "assistant" && (hasToolCalls || hasFunctionCall) {
			own := ensureAssistant()
			if hasToolCalls {
				own.addCalls(openAIToolCalls(toolCalls))
			}
			if hasFunctionCall {
				name, _ := asString(functionCall["name"])
				own.addCalls([]string{name + "\x00" + canonicalToolArgs(functionCall["arguments"])})
			}
			continue
		}

		// Unrecognized shape: canonical JSON of the raw message keeps same-wire
		// replays stable and different content distinct — it never falls into a
		// shared placeholder that could false-match.
		flushAssistant()
		turns = append(turns, Turn{Kind: role, Text: canonicalJSON(message, true)})
	}
	flushAssistant()
	return turns
}

type assistantAccumulator struct {
	text  strings.Builder
	calls []string
}

func (a *assistantAccumulator) addText(text string) { a.text.WriteString(text) }

func (a *assistantAccumulator) addCalls(calls []string) {
	a.calls = append(a.calls, calls...)
}

// projectBlocks extracts text, tool calls and tool results from a content block
// list. foreign reports that at least one block had no recognized text shape.
func projectBlocks(blocks []any) (texts, calls, results []string, foreign bool) {
	for _, entry := range blocks {
		block, ok := entry.(map[string]any)
		if !ok {
			foreign = true
			continue
		}
		typ, _ := asString(block["type"])
		switch typ {
		case "tool_use":
			name, _ := asString(block["name"])
			calls = append(calls, name+"\x00"+canonicalToolArgs(block["input"]))
		case "tool_result":
			results = append(results, toolResultText(block["content"]))
		default:
			if text, ok := blockText(block); ok {
				texts = append(texts, text)
			} else {
				foreign = true
			}
		}
	}
	return texts, calls, results, foreign
}

func projectGoogleParts(
	message map[string]any,
	parts []any,
	turns *[]Turn,
	ensureAssistant func() *assistantAccumulator,
	flushAssistant func(),
	pushText func(kind, text string),
) {
	role, _ := asString(message["role"])
	if role == "model" {
		role = "assistant"
	} else if role == "" {
		role = "user"
	}
	var texts, calls, toolBodies []string
	for _, entry := range parts {
		part, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if text, ok := asString(part["text"]); ok {
			texts = append(texts, text)
		}
		if fc, ok := asObject(part["functionCall"]); ok {
			name, _ := asString(fc["name"])
			calls = append(calls, name+"\x00"+canonicalToolArgs(fc["args"]))
		}
		if fr, ok := asObject(part["functionResponse"]); ok {
			toolBodies = append(toolBodies, googleToolBody(fr["response"]))
		}
	}
	if role == "assistant" {
		own := ensureAssistant()
		own.addText(strings.Join(texts, ""))
		own.addCalls(calls)
		return
	}
	flushAssistant()
	for _, body := range toolBodies {
		*turns = append(*turns, Turn{Kind: "tool", Text: body})
	}
	if len(calls) > 0 && len(toolBodies) == 0 {
		*turns = append(*turns, Turn{Kind: "assistant", Calls: calls, HasCalls: true})
	} else if len(texts) > 0 {
		pushText(role, strings.Join(texts, ""))
	}
}

// googleToolBody unwraps gemini's single-string-valued response object so it
// equals the openai tool body.
func googleToolBody(response any) string {
	switch v := response.(type) {
	case nil:
		return ""
	case string:
		return v
	case map[string]any:
		if len(v) == 1 {
			for _, value := range v {
				if text, ok := asString(value); ok {
					return text
				}
			}
		}
		return canonicalJSON(v, true)
	default:
		return canonicalJSON(v, true)
	}
}

func responsesOutputText(output any) string {
	if text, ok := asString(output); ok {
		return text
	}
	if output == nil {
		return ""
	}
	return canonicalJSON(output, true)
}

// blockText returns the text a text/thinking block carries. The boolean
// distinguishes "recognized block with empty text" from "not a text block".
func blockText(block map[string]any) (string, bool) {
	typ, _ := asString(block["type"])
	switch typ {
	case "text", "input_text", "output_text":
		text, _ := asString(block["text"])
		return text, true
	case "thinking", "redacted_thinking":
		text, _ := asString(block["thinking"])
		return text, true
	default:
		return "", false
	}
}

// toolResultText reduces an anthropic tool_result.content (string or block
// list) and an openai tool message content to one textual body.
func toolResultText(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, entry := range v {
			if block, ok := entry.(map[string]any); ok {
				if text, ok := blockText(block); ok {
					b.WriteString(text)
					continue
				}
			}
			b.WriteString(canonicalJSON(entry, true))
		}
		return b.String()
	default:
		return canonicalJSON(content, true)
	}
}

// openAIToolCalls extracts `name\x00canonicalArgs` from openai tool_calls[].
func openAIToolCalls(raw []any) []string {
	calls := make([]string, 0, len(raw))
	for _, entry := range raw {
		call, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name := ""
		var args any
		if fn, ok := asObject(call["function"]); ok {
			name, _ = asString(fn["name"])
			args = fn["arguments"]
		} else {
			name, _ = asString(call["name"])
			args = call["arguments"]
		}
		calls = append(calls, name+"\x00"+canonicalToolArgs(args))
	}
	return calls
}

// canonicalToolArgs canonicalizes openai's JSON-string arguments and
// anthropic's object input to the same parsed sorted-key JSON. Unparseable
// argument strings fall back to their raw string form (deterministic per
// input).
func canonicalToolArgs(args any) string {
	switch v := args.(type) {
	case nil:
		return canonicalJSON(map[string]any{}, false)
	case string:
		parsed, err := decodeJSONValue([]byte(v))
		if err != nil {
			return canonicalJSON(v, false)
		}
		return canonicalJSON(parsed, false)
	default:
		return canonicalJSON(v, false)
	}
}

func asString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

func asArray(value any) ([]any, bool) {
	arr, ok := value.([]any)
	return arr, ok
}

func asObject(value any) (map[string]any, bool) {
	obj, ok := value.(map[string]any)
	return obj, ok
}
