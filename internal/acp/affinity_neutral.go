package acp

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// This file ports the wire-neutral affinity projection from
// src/affinity-neutral.ts (#2791) plus the hash primitives of
// src/prefix-affinity.ts that session-resolve and the persistence layer need
// (canonicalForHash / chainHashes / neutralFingerprints / tail fingerprints).
// The full affinity resolver (adoption, sketches, lineage) is not ported; see
// doc.go.

// UserImagePlaceholder is USER_IMAGE_PLACEHOLDER (pi's non-vision placeholder).
const UserImagePlaceholder = "(image omitted: model does not support images)"

// MaxTurnFrags is MAX_TURN_FRAGS.
const MaxTurnFrags = 64

const minCanonicalBytes = 24

// maxStoredItems is MAX_STORED_ITEMS.
const maxStoredItems = 128

// NeutralTurn mirrors NeutralTurn. Text nil means the field is absent (a
// calls-only turn); Calls nil means no calls field.
type NeutralTurn struct {
	Kind  string
	Text  *string
	Calls []string
	Frags []string
}

var clientMarkerPattern = regexp.MustCompile(`^\[model changed: [^\]]*\]$`)

func stripLeadingSystemRun(messages []any) []any {
	index := 0
	for index < len(messages) {
		message, ok := messages[index].(map[string]any)
		if !ok {
			break
		}
		role, _ := message["role"].(string)
		if role != "system" && role != "developer" {
			break
		}
		index++
	}
	if index == 0 {
		return messages
	}
	return messages[index:]
}

// normalizeAffinityMessages mirrors normalizeAffinityMessages: strip the leading
// contiguous system/developer run (#1148).
func normalizeAffinityMessages(messages []any) []any {
	return stripLeadingSystemRun(messages)
}

func hasUserMessage(messages []any) bool {
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if ok && message["role"] == "user" {
			return true
		}
	}
	return false
}

// canon mirrors canon(value): deterministic JSON with recursively sorted keys.
// stringifyJSJSON already sorts map keys and emits JSON.stringify-compatible
// bytes, so it is the single stringifier here.
func canon(value any) string {
	return stringifyJSJSON(value)
}

func fragmentHash(kind, text string, calls []string) string {
	callValues := make([]any, len(calls))
	for index, call := range calls {
		callValues[index] = call
	}
	return sha256Hex("v2f\x00" + canon(map[string]any{
		"calls": callValues,
		"kind":  kind,
		"text":  text,
	}))
}

func canonicalCallArgs(args any) string {
	if text, ok := args.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(text), &parsed); err == nil {
			return canon(parsed)
		}
		return canon(text)
	}
	if args == nil {
		return canon(map[string]any{})
	}
	return canon(args)
}

func blockText(block map[string]any) *string {
	blockType, _ := block["type"].(string)
	switch blockType {
	case "text", "input_text", "output_text":
		text, _ := block["text"].(string)
		return &text
	case "thinking", "redacted_thinking":
		text, _ := block["thinking"].(string)
		return &text
	}
	return nil
}

func toolResultText(content any) string {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		parts := make([]string, 0, len(typed))
		for _, raw := range typed {
			block, ok := raw.(map[string]any)
			if ok {
				if text := blockText(block); text != nil {
					parts = append(parts, *text)
					continue
				}
			}
			parts = append(parts, canon(raw))
		}
		return strings.Join(parts, "")
	case nil:
		return ""
	}
	return canon(content)
}

func stringPointerValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// NeutralTurns mirrors neutralTurns: project a protocol message list onto
// wire-neutral turns. Pure: same input, same turns, on every wire.
func NeutralTurns(messages []any) []NeutralTurn {
	list := stripLeadingSystemRun(messages)
	turns := make([]NeutralTurn, 0, len(list))
	var assistant *NeutralTurn
	assistantFrags := []string{}

	flushAssistant := func() {
		if assistant == nil {
			return
		}
		if assistant.Calls != nil && len(assistant.Calls) == 0 {
			text := stringPointerValue(assistant.Text)
			assistant = &NeutralTurn{Kind: "assistant", Text: &text, Frags: append([]string{}, assistantFrags...)}
		} else if assistant.Calls != nil {
			assistant.Text = nil
			assistant.Frags = append([]string{}, assistantFrags...)
		}
		if len(assistant.Frags) > MaxTurnFrags {
			assistant.Frags = assistant.Frags[:MaxTurnFrags]
		}
		turns = append(turns, *assistant)
		assistant = nil
		assistantFrags = nil
	}
	pushTextTurn := func(kind, text string, frags []string) {
		if kind == "user" && clientMarkerPattern.MatchString(text) {
			return
		}
		turn := NeutralTurn{Kind: kind, Text: &text}
		if frags != nil {
			turn.Frags = frags
		}
		turns = append(turns, turn)
	}

	for _, raw := range list {
		message, ok := raw.(map[string]any)
		if !ok {
			text := canon(raw)
			turns = append(turns, NeutralTurn{Kind: "raw", Text: &text, Frags: []string{fragmentHash("raw", text, nil)}})
			continue
		}

		// google-generative contents[] items: {role, parts}
		if parts, ok := message["parts"].([]any); ok {
			role := "user"
			if value, ok := message["role"].(string); ok {
				if value == "model" {
					role = "assistant"
				} else {
					role = value
				}
			}
			texts := []string{}
			calls := []string{}
			toolBodies := []string{}
			for _, rawPart := range parts {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := part["text"].(string); ok && text != UserImagePlaceholder {
					texts = append(texts, text)
				}
				if functionCall, ok := part["functionCall"].(map[string]any); ok {
					name := jsNullableString(functionCall["name"])
					args := functionCall["args"]
					if args == nil {
						args = map[string]any{}
					}
					calls = append(calls, name+"\x00"+canon(args))
				}
				if functionResponse, ok := part["functionResponse"].(map[string]any); ok {
					response := functionResponse["response"]
					switch typed := response.(type) {
					case string:
						toolBodies = append(toolBodies, typed)
					case map[string]any:
						if len(typed) == 1 {
							for _, value := range typed {
								if text, ok := value.(string); ok {
									toolBodies = append(toolBodies, text)
								} else {
									toolBodies = append(toolBodies, canon(response))
								}
							}
						} else {
							toolBodies = append(toolBodies, canon(response))
						}
					default:
						if response == nil {
							toolBodies = append(toolBodies, canon(functionResponse))
						} else {
							toolBodies = append(toolBodies, canon(response))
						}
					}
				}
			}
			if role == "assistant" {
				if assistant == nil {
					empty := ""
					assistant = &NeutralTurn{Kind: "assistant", Text: &empty, Calls: []string{}}
				}
				joined := strings.Join(texts, "")
				assistant.Text = neutralStringPtr(assistant.TextText() + joined)
				assistant.Calls = append(append([]string{}, assistant.Calls...), calls...)
				assistantFrags = append(assistantFrags, fragmentHash("assistant", joined, calls))
				continue
			}
			flushAssistant()
			for _, body := range toolBodies {
				turns = append(turns, NeutralTurn{Kind: "tool", Text: neutralStringPtr(body), Frags: []string{fragmentHash("tool", body, nil)}})
			}
			if len(calls) > 0 && len(toolBodies) == 0 {
				turns = append(turns, NeutralTurn{Kind: "assistant", Calls: calls, Frags: []string{fragmentHash("assistant", "", calls)}})
			} else if len(texts) > 0 {
				joined := strings.Join(texts, "")
				pushTextTurn(role, joined, []string{fragmentHash(role, joined, nil)})
			}
			continue
		}

		// responses-protocol input items.
		if itemType, _ := message["type"].(string); itemType == "function_call" {
			if name, ok := message["name"].(string); ok {
				call := name + "\x00" + canonicalCallArgs(message["arguments"])
				if assistant == nil {
					empty := ""
					assistant = &NeutralTurn{Kind: "assistant", Text: &empty, Calls: []string{}}
				}
				assistant.Calls = append(append([]string{}, assistant.Calls...), call)
				assistantFrags = append(assistantFrags, fragmentHash("assistant", "", []string{call}))
				continue
			}
		}
		if itemType, _ := message["type"].(string); itemType == "function_call_output" || itemType == "local_shell_call_output" {
			flushAssistant()
			body := ""
			if text, ok := message["output"].(string); ok {
				body = text
			} else if output, exists := message["output"]; exists && output != nil {
				body = canon(output)
			} else {
				body = canon("")
			}
			turns = append(turns, NeutralTurn{Kind: "tool", Text: &body, Frags: []string{fragmentHash("tool", body, nil)}})
			continue
		}

		role := "?"
		if value, ok := message["role"].(string); ok {
			role = value
		}

		if role == "tool" {
			flushAssistant()
			content := message["content"]
			body := ""
			switch typed := content.(type) {
			case string:
				body = typed
			case []any:
				parts := make([]string, 0, len(typed))
				for _, rawBlock := range typed {
					if block, ok := rawBlock.(map[string]any); ok {
						if text := blockText(block); text != nil {
							parts = append(parts, *text)
							continue
						}
					}
					parts = append(parts, canon(rawBlock))
				}
				body = strings.Join(parts, "")
			case nil:
				body = ""
			default:
				body = canon(content)
			}
			turns = append(turns, NeutralTurn{Kind: "tool", Text: &body, Frags: []string{fragmentHash("tool", body, nil)}})
			continue
		}

		content := message["content"]
		_, hasToolCalls := message["tool_calls"].([]any)
		contentIsString := false
		if _, ok := content.(string); ok {
			contentIsString = true
		}
		if (contentIsString || content == nil) && !hasToolCalls {
			text := ""
			if contentIsString {
				text = content.(string)
			}
			if role == "assistant" {
				if assistant == nil {
					empty := ""
					assistant = &NeutralTurn{Kind: "assistant", Text: &empty, Calls: []string{}}
				}
				own := text
				if reasoning, ok := message["reasoning_content"].(string); ok {
					own += reasoning
				}
				assistant.Text = neutralStringPtr(assistant.TextText() + own)
				assistantFrags = append(assistantFrags, fragmentHash("assistant", own, nil))
				continue
			}
			flushAssistant()
			pushTextTurn(role, text, []string{fragmentHash(role, text, nil)})
			continue
		}

		// block-list content (anthropic; openai array content)
		if blocks, ok := content.([]any); ok {
			texts := []string{}
			calls := []string{}
			results := []string{}
			foreign := false
			for _, rawBlock := range blocks {
				block, ok := rawBlock.(map[string]any)
				if !ok {
					foreign = true
					continue
				}
				blockType, _ := block["type"].(string)
				if blockType == "tool_use" {
					calls = append(calls, jsNullableString(block["name"])+"\x00"+canonicalCallArgs(block["input"]))
				} else if blockType == "tool_result" {
					results = append(results, toolResultText(block["content"]))
				} else {
					text := blockText(block)
					if text != nil && *text == UserImagePlaceholder {
						continue
					}
					if text != nil {
						texts = append(texts, *text)
					} else {
						foreign = true
					}
				}
			}
			if role == "assistant" {
				if assistant == nil {
					empty := ""
					assistant = &NeutralTurn{Kind: "assistant", Text: &empty, Calls: []string{}}
				}
				ownText := strings.Join(texts, "")
				if foreign {
					ownText += "\x00foreign:" + canon(content)
				}
				assistant.Text = neutralStringPtr(assistant.TextText() + ownText)
				assistant.Calls = append(append([]string{}, assistant.Calls...), calls...)
				assistantFrags = append(assistantFrags, fragmentHash("assistant", ownText, calls))
				continue
			}
			flushAssistant()
			for _, result := range results {
				turns = append(turns, NeutralTurn{Kind: "tool", Text: neutralStringPtr(result), Frags: []string{fragmentHash("tool", result, nil)}})
			}
			if len(results) > 0 && len(texts) > 0 && role == "user" {
				joined := strings.Join(texts, "")
				pushTextTurn("user", joined, []string{fragmentHash("user", joined, nil)})
			} else if len(results) == 0 && len(texts) > 0 {
				joined := strings.Join(texts, "")
				pushTextTurn(role, joined, []string{fragmentHash(role, joined, nil)})
			} else if len(results) == 0 && len(texts) == 0 && role == "user" && foreign {
				rawContent := canon(content)
				pushTextTurn("user", rawContent, []string{fragmentHash("user", rawContent, nil)})
			}
			continue
		}

		// openai assistant with tool_calls and non-array content
		if toolCalls, ok := message["tool_calls"].([]any); ok && role == "assistant" {
			if assistant == nil {
				empty := ""
				assistant = &NeutralTurn{Kind: "assistant", Text: &empty, Calls: []string{}}
			}
			calls := []string{}
			for _, rawCall := range toolCalls {
				call, ok := rawCall.(map[string]any)
				if !ok {
					continue
				}
				name := ""
				arguments := any(nil)
				if function, ok := call["function"].(map[string]any); ok {
					name = jsNullableString(function["name"])
					arguments = function["arguments"]
				}
				calls = append(calls, name+"\x00"+canonicalCallArgs(arguments))
			}
			assistant.Calls = append(append([]string{}, assistant.Calls...), calls...)
			assistantFrags = append(assistantFrags, fragmentHash("assistant", "", calls))
			continue
		}

		// unrecognized shape — canonical JSON keeps same-wire replays stable.
		flushAssistant()
		rawMessage := canon(message)
		turns = append(turns, NeutralTurn{Kind: role, Text: &rawMessage, Frags: []string{fragmentHash(role, rawMessage, nil)}})
	}
	flushAssistant()
	return turns
}

func neutralStringPtr(value string) *string {
	return &value
}

// jsNullableString mirrors `String(v ?? "")`: nil/absent becomes "".
func jsNullableString(value any) string {
	if value == nil {
		return ""
	}
	return jsStringValue(value)
}

// TextText is a nil-safe accessor used while merging assistant runs.
func (turn *NeutralTurn) TextText() string {
	if turn == nil || turn.Text == nil {
		return ""
	}
	return *turn.Text
}

// NeutralTurnCanonical mirrors neutralTurnCanonical: the single hashing input
// for the identity chain.
func NeutralTurnCanonical(turn NeutralTurn) string {
	if turn.Calls != nil {
		calls := make([]any, len(turn.Calls))
		for index, call := range turn.Calls {
			calls[index] = call
		}
		return canon(map[string]any{"calls": calls, "role": turn.Kind})
	}
	return canon(map[string]any{"content": turn.TextText(), "role": turn.Kind})
}

// NeutralFingerprintsResult mirrors the neutralFingerprints return value.
type NeutralFingerprintsResult struct {
	Hashes     []string
	ItemHashes []string
	// Sketches is always empty: simhash sketches (affinity-simhash.ts) are not
	// ported; callers that need them get the hashes-only behavior (#2824).
	Sketches  []string
	UserFlags []bool
}

// NeutralFingerprints mirrors neutralFingerprints (sketches omitted).
func NeutralFingerprints(turns []NeutralTurn, sketchCap int) NeutralFingerprintsResult {
	hashes := []string{}
	itemHashes := []string{}
	userFlags := []bool{}
	prev := "v2"
	bytes := 0
	for _, turn := range turns {
		canonical := NeutralTurnCanonical(turn)
		bytes += utf16Length(canonical)
		itemHash := sha256Hex("v2i\x00" + canonical)
		prev = sha256Hex(prev + "\x00" + canonical)
		hashes = append(hashes, prev)
		itemHashes = append(itemHashes, itemHash)
		userFlags = append(userFlags, turn.Kind == "user")
	}
	result := NeutralFingerprintsResult{Hashes: hashes, ItemHashes: itemHashes, UserFlags: userFlags}
	if bytes < minCanonicalBytes {
		result.Hashes = []string{}
	}
	return result
}

// NormalizeMessageText ports billion-context normalizeMessageText: NFC, CRLF
// folded to LF, horizontal whitespace collapsed, blank-line runs collapsed,
// ends trimmed.
func NormalizeMessageText(text string) string {
	if text == "" {
		return ""
	}
	text = norm.NFC.String(text)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	var builder strings.Builder
	builder.Grow(len(text))
	pendingSpace := false
	for _, runeValue := range text {
		if runeValue == '\n' {
			builder.WriteByte('\n')
			pendingSpace = false
			continue
		}
		if isJSSpaceRune(runeValue) {
			if !pendingSpace {
				builder.WriteByte(' ')
				pendingSpace = true
			}
			continue
		}
		pendingSpace = false
		builder.WriteRune(runeValue)
	}
	lines := strings.Split(builder.String(), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Trim(line, " ")
		if line == "" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func neutralTailLines(text string) []string {
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if line == UserImagePlaceholder {
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

// NeutralTailHashOf mirrors neutralTailHashOf (#2601/#2791).
func NeutralTailHashOf(turns []NeutralTurn, depth int) *string {
	if depth > len(turns) {
		depth = len(turns)
	}
	if depth < 1 {
		return nil
	}
	tail := turns[depth-1]
	if tail.Calls != nil {
		if len(tail.Calls) == 0 {
			return nil
		}
		text := NormalizeMessageText(strings.Join(tail.Calls, "\n"))
		if text == "" {
			return nil
		}
		hash := sha256Hex("chain-norm2\x00" + text)
		return &hash
	}
	text := tail.TextText()
	if text == "" {
		return nil
	}
	normalized := NormalizeMessageText(strings.Join(neutralTailLines(text), "\n"))
	if normalized == "" {
		return nil
	}
	hash := sha256Hex("chain-norm2\x00" + tail.Kind + "\x00" + normalized)
	return &hash
}

// --- v1 raw-wire hash products -------------------------------------------

var normChurnKeys = map[string]struct{}{
	"signature": {}, "id": {}, "cache_control": {}, "tool_use_id": {},
	"server_tool_use_id": {}, "web_search_tool_result_id": {},
}

const minNormLeafLen = 32

func canonicalizeForHash(value any) any {
	switch typed := value.(type) {
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = canonicalizeForHash(item)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range typed {
			if key == "cache_control" {
				continue
			}
			out[key] = canonicalizeForHash(item)
		}
		return out
	}
	return value
}

// canonicalForHash mirrors canonicalForHash: JSON.stringify(canonicalize(value))
// with cache_control dropped at every object level.
func canonicalForHash(value any) string {
	return canon(canonicalizeForHash(value))
}

// ChainHashes mirrors chainHashes: hashes[i] covers messages[0..i]. Empty when
// the canonical payload is below MIN_CANONICAL_BYTES.
func ChainHashes(messages []any) []string {
	hashes := []string{}
	prev := ""
	bytes := 0
	for _, message := range messages {
		canonical := canonicalForHash(message)
		bytes += utf16Length(canonical)
		prev = sha256Hex(prev + "\x00" + canonical)
		hashes = append(hashes, prev)
	}
	if bytes < minCanonicalBytes {
		return []string{}
	}
	return hashes
}

// PerItemHashes mirrors perItemHashes.
func PerItemHashes(messages []any) []string {
	hashes := make([]string, len(messages))
	for index, message := range messages {
		hashes[index] = sha256Hex(canonicalForHash(message))
	}
	return hashes
}

// RawChainFingerprint mirrors rawChainFingerprint (#2791 diagnostics).
func RawChainFingerprint(messages []any) *AffinityFingerprint {
	msgs := normalizeAffinityMessages(messages)
	hashes := ChainHashes(msgs)
	if len(hashes) == 0 {
		return nil
	}
	items := PerItemHashes(msgs)
	if len(items) > maxStoredItems {
		items = items[len(items)-maxStoredItems:]
	}
	return &AffinityFingerprint{Depth: len(msgs), TailHash: hashes[len(hashes)-1], ItemHashes: items}
}

// AffinityFingerprint is the {depth, tailHash, itemHashes} product.
type AffinityFingerprint struct {
	Depth      int
	TailHash   string
	ItemHashes []string
}

// NormalizedTailHashOf mirrors normalizedTailHashOf (#2601): the v1 raw-wire
// normalized tail fingerprint.
func NormalizedTailHashOf(messages []any, depth int) *string {
	if depth > len(messages) {
		depth = len(messages)
	}
	if depth < 1 {
		return nil
	}
	tail, ok := messages[depth-1].(map[string]any)
	if !ok {
		return nil
	}
	leaves := []string{}
	var walk func(value any, key *string)
	walk = func(value any, key *string) {
		if text, ok := value.(string); ok {
			if key != nil && *key == "role" {
				leaves = append(leaves, "role\x00"+text)
				return
			}
			if key == nil {
				return
			}
			if _, churn := normChurnKeys[*key]; churn {
				return
			}
			if utf16Length(text) >= minNormLeafLen {
				leaves = append(leaves, text)
			}
			return
		}
		switch typed := value.(type) {
		case []any:
			for _, item := range typed {
				walk(item, nil)
			}
		case map[string]any:
			keys := make([]string, 0, len(typed))
			for name := range typed {
				keys = append(keys, name)
			}
			sort.Strings(keys)
			for _, name := range keys {
				walk(typed[name], &name)
			}
		}
	}
	walk(tail, nil)
	if len(leaves) == 0 {
		return nil
	}
	sort.Strings(leaves)
	joined := strings.Join(leaves, "\n")
	normalized := NormalizeMessageText(strings.Join(neutralTailLines(joined), "\n"))
	if normalized == "" {
		return nil
	}
	hash := sha256Hex("chain-norm\x00" + normalized)
	return &hash
}

// MaxTrackedSessions is MAX_TRACKED_SESSIONS.
const MaxTrackedSessions = 1024
