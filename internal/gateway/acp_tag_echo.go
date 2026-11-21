package gateway

// ACP render-tag echo filter (billion-context src/loop/tag-echo-filter.ts).
//
// Compressed history reaches the model with <acp …>ref</acp> annotations in its
// prose. Models sometimes imitate that markup in their visible output; the
// client quotes it back on the next turn and the imitation amplifies. Strip
// the render form from PROSE fields only — never from tool-call arguments, which
// are user intent (bash/file content) and must be forwarded byte-exact.
//
// The filter is streaming-safe: a tag may be split across SSE chunks, so an
// unterminated render-tag tail is held back and prefixed to the next text
// fragment. An unterminated tail at [DONE]/end of stream is dropped (the same
// bounded swallow the upstream performs).

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

const (
	acpEchoHoldLimit = 512
	acpEchoTagOpen   = "\x3cacp"
	acpEchoTagClose  = "\x3c/acp\x3e"
)

// acpTagEchoFilter transforms one SSE line or one complete JSON body.
type acpTagEchoFilter struct {
	protocol upstream.Protocol
	// carry is an unterminated render-tag prefix held back until the next
	// fragment decides whether it is markup or plain text.
	carry string
}

func newACPTagEchoFilter(protocol upstream.Protocol) *acpTagEchoFilter {
	return &acpTagEchoFilter{protocol: protocol}
}

// line filters one raw upstream SSE line. Framing lines pass through; a held
// text tail is dropped at [DONE] (an unterminated echo is swallowed).
func (f *acpTagEchoFilter) line(line []byte) []byte {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || !bytes.HasPrefix(trimmed, []byte("data:")) {
		return line
	}
	if bytes.Contains(trimmed, []byte("[DONE]")) {
		f.carry = ""
		return line
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if len(payload) == 0 || payload[0] != '{' {
		return line
	}
	updated, changed := f.jsonText(payload)
	if !changed {
		return line
	}
	index := bytes.Index(line, []byte("data:"))
	prefix := line[:index]
	out := make([]byte, 0, len(prefix)+len("data: ")+len(updated))
	out = append(out, prefix...)
	out = append(out, []byte("data: ")...)
	out = append(out, updated...)
	return out
}

// body filters a complete (non-streaming) response body and drops any held
// tail: a partial tag at the end of a finished response is not prose.
func (f *acpTagEchoFilter) body(body []byte) []byte {
	updated, changed := f.jsonText(body)
	f.carry = ""
	if !changed {
		return body
	}
	return updated
}

// jsonText walks the protocol-specific prose fields and strips echo tags from
// them. Streaming and non-streaming shapes are handled together; only string
// fields that carry model prose are touched.
func (f *acpTagEchoFilter) jsonText(payload []byte) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		return payload, false
	}
	changed := false
	strip := func(text string) string {
		filtered, carried := f.filterText(text)
		f.carry = carried
		if filtered != text {
			changed = true
		}
		return filtered
	}
	switch f.protocol {
	case upstream.ProtocolChat:
		f.walkChat(document, strip)
	case upstream.ProtocolMessages:
		f.walkAnthropic(document, strip)
	case upstream.ProtocolResponses:
		f.walkResponses(document, strip)
	}
	if !changed {
		return payload, false
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return payload, false
	}
	return encoded, true
}

func (f *acpTagEchoFilter) walkChat(document map[string]any, strip func(string) string) {
	holders := []map[string]any{document, asMap(document["message"])}
	if choices, ok := document["choices"].([]any); ok {
		for _, rawChoice := range choices {
			choice := asMap(rawChoice)
			if choice == nil {
				continue
			}
			holders = append(holders, choice, asMap(choice["delta"]), asMap(choice["message"]))
		}
	}
	for _, holder := range holders {
		if holder == nil {
			continue
		}
		for _, field := range []string{"content", "reasoning_content"} {
			if text, ok := holder[field].(string); ok {
				holder[field] = strip(text)
			}
		}
	}
}

func (f *acpTagEchoFilter) walkAnthropic(document map[string]any, strip func(string) string) {
	if eventType, _ := document["type"].(string); strings.HasSuffix(eventType, "_delta") {
		if delta := asMap(document["delta"]); delta != nil {
			for _, field := range []string{"text", "thinking"} {
				if text, ok := delta[field].(string); ok {
					delta[field] = strip(text)
				}
			}
		}
	}
	if blocks, ok := document["content"].([]any); ok {
		for _, rawBlock := range blocks {
			block := asMap(rawBlock)
			if block == nil {
				continue
			}
			for _, field := range []string{"text", "thinking"} {
				if text, ok := block[field].(string); ok {
					block[field] = strip(text)
				}
			}
		}
	}
}

func (f *acpTagEchoFilter) walkResponses(document map[string]any, strip func(string) string) {
	eventType, _ := document["type"].(string)
	if strings.HasSuffix(eventType, ".delta") &&
		(strings.Contains(eventType, "text") || strings.Contains(eventType, "reasoning")) {
		if text, ok := document["delta"].(string); ok {
			document["delta"] = strip(text)
		}
	}
	if text, ok := document["text"].(string); ok && strings.Contains(eventType, "text.done") {
		document["text"] = strip(text)
	}
	if output, ok := document["output"].([]any); ok {
		for _, rawItem := range output {
			item := asMap(rawItem)
			if item == nil {
				continue
			}
			content, _ := item["content"].([]any)
			for _, rawPart := range content {
				part := asMap(rawPart)
				if part == nil {
					continue
				}
				if text, ok := part["text"].(string); ok {
					part["text"] = strip(text)
				}
			}
		}
	}
}

func asMap(value any) map[string]any {
	mapped, _ := value.(map[string]any)
	return mapped
}

// filterText strips complete render tags from one prose fragment and returns
// the text plus any unterminated tag tail to carry into the next fragment.
func (f *acpTagEchoFilter) filterText(text string) (string, string) {
	if text == "" && f.carry == "" {
		return text, ""
	}
	combined := f.carry + text
	f.carry = ""
	// A fragment may end in the first letters of "<acp" before the tag is
	// complete. Hold that tail instead of emitting it as prose.
	held := ""
	lower := strings.ToLower(combined)
	canonical := strings.ToLower(acpEchoTagOpen)
	for k := len(canonical) - 1; k >= 1; k-- {
		if strings.HasSuffix(lower, canonical[:k]) {
			held = combined[len(combined)-k:]
			combined = combined[:len(combined)-k]
			break
		}
	}
	var builder strings.Builder
	i := 0
	for i < len(combined) {
		open := indexFold(combined[i:], acpEchoTagOpen)
		if open < 0 {
			builder.WriteString(combined[i:])
			break
		}
		builder.WriteString(combined[i : i+open])
		rest := combined[i+open:]
		afterName := len(acpEchoTagOpen)
		if afterName < len(rest) && rest[afterName] == '/' {
			// Closing form: </acp>.
			if closeAt := indexFold(rest, acpEchoTagClose); closeAt >= 0 {
				i += open + closeAt + len(acpEchoTagClose)
				continue
			}
			return builder.String(), holdTail(rest)
		}
		attrEnd := strings.IndexByte(rest, '>')
		if attrEnd < 0 {
			return builder.String(), holdTail(rest)
		}
		if attrEnd > 0 && rest[attrEnd-1] == '/' {
			// Self-closing anchor: <acp …/>.
			i += open + attrEnd + 1
			continue
		}
		body := rest[attrEnd+1:]
		closeAt := indexFold(body, acpEchoTagClose)
		if closeAt < 0 {
			if indexFold(body, acpEchoTagOpen) >= 0 {
				// Broken opening without a close followed by another opening:
				// drop only the markup and keep the body text.
				i += open + attrEnd + 1
				continue
			}
			// Unterminated echo: swallow the rest of this fragment and hold it
			// so a close that arrives in the next chunk is removed too.
			return builder.String(), holdTail(rest)
		}
		i += open + attrEnd + 1 + closeAt + len(acpEchoTagClose)
	}
	return builder.String(), held
}

func holdTail(text string) string {
	if len(text) > acpEchoHoldLimit {
		return text[len(text)-acpEchoHoldLimit:]
	}
	return text
}

func indexFold(haystack, needle string) int {
	return strings.Index(strings.ToLower(haystack), strings.ToLower(needle))
}
