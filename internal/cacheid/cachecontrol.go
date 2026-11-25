package cacheid

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// cacheControlKey is the Anthropic transport field the injector adds. Its
// presence anywhere in the original body disables injection completely: the
// client owns its breakpoint strategy and the relay must never move, duplicate
// or reorder an existing marker.
const cacheControlKey = "cache_control"

// InjectAnthropicCacheControl adds ephemeral cache breakpoints to an Anthropic
// Messages request body that carries none:
//
//   - the system prompt (string form is converted to a single text block),
//   - the last tool definition,
//   - the last cacheable content block of the last message.
//
// The function is conservative by construction:
//   - any pre-existing cache_control key anywhere returns the original bytes
//     unchanged (changed=false),
//   - only system/tools/last-message are touched; earlier messages, thinking
//     signatures and every other field are preserved value-for-value,
//   - a target without a cacheable block is skipped rather than forced.
//
// The returned body is only valid on the wire; callers must not reuse it as the
// client's logical conversation (memory and echo paths keep the original body).
func InjectAnthropicCacheControl(body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, errors.New("cacheid: empty request body")
	}
	root, err := decodeObject(body)
	if err != nil {
		return body, false, err
	}
	if containsCacheControl(root) {
		return body, false, nil
	}

	changed := false
	if injectSystem(root) {
		changed = true
	}
	if injectTools(root) {
		changed = true
	}
	if injectLastMessage(root) {
		changed = true
	}
	if !changed {
		return body, false, nil
	}
	out, err := encodeJSON(root)
	if err != nil {
		return body, false, err
	}
	return out, true, nil
}

// containsCacheControl reports whether any decoded JSON value carries the key.
func containsCacheControl(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			if key == cacheControlKey {
				return true
			}
			if containsCacheControl(item) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if containsCacheControl(item) {
				return true
			}
		}
	}
	return false
}

func ephemeral() map[string]any {
	return map[string]any{"type": "ephemeral"}
}

func textBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

// injectSystem marks the system prompt. A string is converted to Anthropic's
// block-array form; an existing block array gets the marker on its last object
// block.
func injectSystem(root map[string]any) bool {
	value, ok := root["system"]
	if !ok || value == nil {
		return false
	}
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return false
		}
		block := textBlock(typed)
		block[cacheControlKey] = ephemeral()
		root["system"] = []any{block}
		return true
	case []any:
		for i := len(typed) - 1; i >= 0; i-- {
			switch item := typed[i].(type) {
			case map[string]any:
				item[cacheControlKey] = ephemeral()
				return true
			case string:
				if strings.TrimSpace(item) == "" {
					continue
				}
				block := textBlock(item)
				block[cacheControlKey] = ephemeral()
				typed[i] = block
				return true
			}
		}
	}
	return false
}

// injectTools marks the last tool definition.
func injectTools(root map[string]any) bool {
	tools, ok := root["tools"].([]any)
	if !ok || len(tools) == 0 {
		return false
	}
	for i := len(tools) - 1; i >= 0; i-- {
		block, ok := tools[i].(map[string]any)
		if !ok {
			continue
		}
		block[cacheControlKey] = ephemeral()
		return true
	}
	return false
}

// cacheableBlockTypes are the Anthropic content block types that accept a
// cache_control marker. Thinking/redacted_thinking blocks are signatures and
// are deliberately not touched.
var cacheableBlockTypes = map[string]struct{}{
	"text":        {},
	"image":       {},
	"tool_use":    {},
	"tool_result": {},
	"document":    {},
}

// injectLastMessage marks the last cacheable block of the final message. A
// string content is converted to a text block array first.
func injectLastMessage(root map[string]any) bool {
	messages, ok := root["messages"].([]any)
	if !ok || len(messages) == 0 {
		return false
	}
	last, ok := messages[len(messages)-1].(map[string]any)
	if !ok {
		return false
	}
	content, ok := last["content"]
	if !ok || content == nil {
		return false
	}
	switch typed := content.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return false
		}
		last["content"] = []any{map[string]any{
			"type":          "text",
			"text":          typed,
			cacheControlKey: ephemeral(),
		}}
		return true
	case []any:
		for i := len(typed) - 1; i >= 0; i-- {
			block, ok := typed[i].(map[string]any)
			if !ok {
				continue
			}
			kind, _ := block["type"].(string)
			if _, allowed := cacheableBlockTypes[kind]; !allowed {
				continue
			}
			if kind == "text" {
				if text, _ := block["text"].(string); strings.TrimSpace(text) == "" {
					continue
				}
			}
			block[cacheControlKey] = ephemeral()
			return true
		}
	}
	return false
}

// encodeJSON marshals a decoded request without HTML escaping, preserving
// provider signatures and prompt text as closely as possible.
func encodeJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
