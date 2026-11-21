package acp

import (
	"strconv"
	"strings"
)

// This file ports kernel/src/wire/identity.ts and
// kernel/src/wire/message-id.ts.

// CanonicalImageText is the canonical placeholder for a media part
// (CANONICAL_IMAGE_TEXT). It matches the anthropic codec's historical text so
// image ids on the busiest lane do not re-mint on upgrade.
const CanonicalImageText = "[image]"

// CanonicalRedactedThinkingText is the canonical placeholder for an opaque
// redacted-thinking payload (CANONICAL_REDACTED_THINKING_TEXT).
const CanonicalRedactedThinkingText = "[redacted_thinking]"

// CanonicalToolArgs mirrors canonicalToolArgs: parse → recursively sort object
// keys → compact re-serialize. The same logical arguments then hash equal
// regardless of the host's key order or spacing. Non-JSON payloads are
// returned verbatim.
func CanonicalToolArgs(argsText string) string {
	trimmed := trimJSSpace(argsText)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return argsText
	}
	parsed, ok := parseJSJSON(trimmed)
	if !ok {
		return argsText
	}
	return stringifyJSJSON(canonicalizeValue(parsed))
}

func canonicalizeValue(value any) any {
	if items, ok := wireArrayItems(value); ok {
		canonicalized := &jsArray{items: make([]any, len(items))}
		for index, item := range items {
			canonicalized.items[index] = canonicalizeValue(item)
		}
		return canonicalized
	}
	object := wireOrderedObject(value)
	if object == nil {
		return value
	}
	keys := append([]string{}, object.keys...)
	jsSortStrings(keys)
	sorted := newJSObject()
	for _, key := range keys {
		sorted.set(key, canonicalizeValue(object.values[key]))
	}
	return sorted
}

// CanonicalMessageIDOptions is the optional tail of the canonical seed.
// MediaFingerprint nil means "no sixth slot"; a non-nil empty string still
// appends the slot, mirroring `mediaFingerprint !== undefined`.
type CanonicalMessageIDOptions struct {
	ToolName         *string
	MediaFingerprint *string
}

// messageIDSalt is TEST ONLY (#3756): it flips the id seed to simulate a
// codec/identity upgrade mid-session. Production code never sets it.
var messageIDSalt *string

// SetMessageIDSaltForTests mirrors __setMessageIdSaltForTests.
func SetMessageIDSaltForTests(salt *string) {
	messageIDSalt = salt
}

// DeriveCanonicalMessageID mirrors deriveCanonicalMessageId. The layout is the
// legacy 5-slot `role|contentType|toolCallId|toolName|text` shape with the
// toolCallId slot pinned empty, so plain-text ids stay byte-identical to
// pre-#3642 sessions.
func DeriveCanonicalMessageID(role string, contentType string, text string, options CanonicalMessageIDOptions) string {
	seed := ""
	if messageIDSalt != nil && *messageIDSalt != "" {
		seed = *messageIDSalt + "|"
	}
	toolName := ""
	if options.ToolName != nil {
		toolName = *options.ToolName
	}
	seed += role + "|" + contentType + "||" + toolName + "|" + text
	if options.MediaFingerprint != nil {
		seed += "|" + *options.MediaFingerprint
	}
	return "h_" + HashID(seed)
}

// ImageMediaFingerprint mirrors imageMediaFingerprint (#3751): payload-addressed
// ids. Data images hash their base64 payload; URL-referenced images degrade to
// the URL string.
func ImageMediaFingerprint(base64OrURL string) string {
	return HashID(base64OrURL)
}

// CanonicalOpaqueSeed mirrors canonicalOpaqueSeed: hash an opaque wire item
// with the volatile lifecycle fields `id` and `status` stripped.
func CanonicalOpaqueSeed(item any) string {
	if items, ok := wireArrayItems(item); ok {
		// JS treats an array as an object: Object.keys yields the index keys,
		// so the canonical seed serializes {"0":...,"1":...}, not an array.
		indexed := newJSObject()
		for index, value := range items {
			indexed.set(strconv.Itoa(index), value)
		}
		return HashID(stringifyJSJSON(indexed))
	}
	if !wireIsJSONObject(item) {
		return HashID(jsStringValue(item))
	}
	object := wireOrderedObject(item)
	stripped := newJSObject()
	for _, key := range object.keys {
		if key == "id" || key == "status" {
			continue
		}
		stripped.set(key, object.values[key])
	}
	return HashID(stringifyJSJSON(stripped))
}

// MessageIDOptions is the optional seed tail of deriveMessageId.
type MessageIDOptions struct {
	ToolCallID *string
	ToolName   *string
}

// DeriveMessageID mirrors deriveMessageId: the pre-#3642 5-slot seed. Kept for
// callers that pin legacy ids.
func DeriveMessageID(role string, contentType string, text string, options MessageIDOptions) string {
	toolCallID := ""
	if options.ToolCallID != nil {
		toolCallID = *options.ToolCallID
	}
	toolName := ""
	if options.ToolName != nil {
		toolName = *options.ToolName
	}
	seed := role + "|" + contentType + "|" + toolCallID + "|" + toolName + "|" + text
	return "h_" + HashID(seed)
}

// ClusterCounter mirrors ClusterCounter: the Nth duplicate of one base identity
// gets a `_N` suffix so duplicates stay distinct without position dependence.
// One instance per conversion pass; the zero value is ready to use.
type ClusterCounter struct {
	counts map[string]int
}

// NewClusterCounter returns an empty counter.
func NewClusterCounter() *ClusterCounter {
	return &ClusterCounter{counts: make(map[string]int)}
}

// Next returns the next id for a base identity.
func (counter *ClusterCounter) Next(baseID string) string {
	if counter.counts == nil {
		counter.counts = make(map[string]int)
	}
	count := counter.counts[baseID]
	counter.counts[baseID] = count + 1
	if count == 0 {
		return baseID
	}
	return baseID + "_" + strconv.Itoa(count)
}
