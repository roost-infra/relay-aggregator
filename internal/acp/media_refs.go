package acp

import (
	"regexp"
	"strings"
)

// This file ports kernel/src/media-refs.ts: ref-recoverable media
// classification plus the mechanical MEDIA REFS section helpers.

// MediaRefsMarker is media-refs.ts MEDIA_REFS_MARKER. Exact match is the
// parse boundary for the mechanically-appended summary section.
const MediaRefsMarker = "MEDIA REFS (verbatim re-access handles — preserve when distilling):"

// ephemeralQueryParam mirrors EPHEMERAL_QUERY_PARAM.
var ephemeralQueryParam = regexp.MustCompile(`(?i)^(?:x-(?:amz|goog|ms|cf|r2|oss|azure|obs|cos|bce)-.*|(?:expires?|expiry|exp|ttl|signature|sig|session-token|security-token|token|auth))$`)

// inlineDataURLPattern mirrors isInlineDataUrl's shape test.
var inlineDataURLPattern = regexp.MustCompile(`(?i)^data:[^;,]+(?:;base64)?,.+$`)

func asObj(value any) map[string]any {
	record, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return record
}

func isInlineDataURL(value any) bool {
	text, ok := value.(string)
	return ok && inlineDataURLPattern.MatchString(text)
}

func isObjWith(value any, key string, want any) bool {
	record := asObj(value)
	if record == nil {
		return false
	}
	return record[key] == want
}

// LooksEphemeralSignedURL mirrors looksEphemeralSignedUrl: an HTTP(S) URL whose
// query carries a signed/expiring marker is time-bounded and therefore not a
// durable re-access handle.
func LooksEphemeralSignedURL(ref string) bool {
	lower := strings.ToLower(ref)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return false
	}
	query := strings.Index(ref, "?")
	if query == -1 {
		return false
	}
	for _, pair := range strings.Split(ref[query+1:], "&") {
		name := pair
		if eq := strings.Index(pair, "="); eq != -1 {
			name = pair[:eq]
		}
		if name != "" && ephemeralQueryParam.MatchString(name) {
			return true
		}
	}
	return false
}

func pushMediaRef(refs []string, ref any) []string {
	text, ok := ref.(string)
	if !ok || text == "" || isInlineDataURL(text) {
		return refs
	}
	if LooksEphemeralSignedURL(text) {
		return refs
	}
	return append(refs, text)
}

// ExtractMediaRefs mirrors extractMediaRefs: every re-access handle a message
// exposes across the five wire sidecar families, in stable sidecar-then-part
// order, deduplicated.
func ExtractMediaRefs(message CoreMessage) []string {
	refs := make([]string, 0, 2)

	if roc := asObj(message.RawOpenAIContent); roc != nil {
		switch roc["type"] {
		case "image_url":
			refs = pushMediaRef(refs, asObj(roc["image_url"])["url"])
		case "file":
			refs = pushMediaRef(refs, roc["file_id"])
			refs = pushMediaRef(refs, roc["url"])
		}
	}
	for _, p := range message.RawOpenAIContentPart {
		part := asObj(p)
		if part == nil {
			continue
		}
		switch part["type"] {
		case "image_url":
			refs = pushMediaRef(refs, asObj(part["image_url"])["url"])
		case "file":
			refs = pushMediaRef(refs, part["file_id"])
			refs = pushMediaRef(refs, part["url"])
		}
	}

	if ab := asObj(message.RawAnthropicBlock); ab != nil {
		switch ab["type"] {
		case "image":
			source := asObj(ab["source"])
			if source != nil && source["type"] == "url" {
				refs = pushMediaRef(refs, source["url"])
			}
		case "tool_result":
			if content, ok := ab["content"].([]any); ok {
				for _, b := range content {
					block := asObj(b)
					if block == nil || block["type"] != "image" {
						continue
					}
					source := asObj(block["source"])
					if source != nil && source["type"] == "url" {
						refs = pushMediaRef(refs, source["url"])
					}
				}
			}
		}
	}

	if item := asObj(message.RawResponsesItem); item != nil {
		parts := make([]map[string]any, 0)
		if item["type"] == "input_image" {
			parts = append(parts, item)
		}
		for _, key := range []string{"content", "output"} {
			if arr, ok := item[key].([]any); ok {
				for _, p := range arr {
					record := asObj(p)
					if record != nil && record["type"] == "input_image" {
						parts = append(parts, record)
					}
				}
			}
		}
		for _, p := range parts {
			refs = pushMediaRef(refs, p["image_url"])
		}
	}

	if len(message.RawGoogleParts) > 0 {
		var walk func(parts []any)
		walk = func(parts []any) {
			for _, p := range parts {
				part := asObj(p)
				if part == nil {
					continue
				}
				refs = pushMediaRef(refs, asObj(part["fileData"])["fileUri"])
				if fr := asObj(part["functionResponse"]); fr != nil {
					if frParts, ok := fr["parts"].([]any); ok {
						walk(frParts)
					}
				}
			}
		}
		walk(message.RawGoogleParts)
	}

	// Deduplicate, keeping first occurrence order (upstream [...new Set(refs)]
	// preserves insertion order).
	seen := make(map[string]struct{}, len(refs))
	unique := refs[:0]
	for _, ref := range refs {
		if _, exists := seen[ref]; exists {
			continue
		}
		seen[ref] = struct{}{}
		unique = append(unique, ref)
	}
	return unique
}

// HasRefRecoverableMediaPayload mirrors hasRefRecoverableMediaPayload.
func HasRefRecoverableMediaPayload(message CoreMessage) bool {
	return len(ExtractMediaRefs(message)) > 0
}

func stripMediaRefsSection(summary string) string {
	lines := strings.Split(summary, "\n")
	idx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == MediaRefsMarker {
			idx = i
			break
		}
	}
	if idx == -1 {
		return summary
	}
	end := idx + 1
	for end < len(lines) && strings.HasPrefix(lines[end], "- ") {
		end++
	}
	lines = append(lines[:idx], lines[end:]...)
	return strings.Join(lines, "\n")
}

// ParseMediaRefsSection mirrors parseMediaRefsSection: empty when absent.
func ParseMediaRefsSection(summary string) []string {
	lines := strings.Split(summary, "\n")
	idx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == MediaRefsMarker {
			idx = i
			break
		}
	}
	if idx == -1 {
		return nil
	}
	out := make([]string, 0)
	for i := idx + 1; i < len(lines) && strings.HasPrefix(lines[i], "- "); i++ {
		out = append(out, strings.TrimSpace(lines[i][2:]))
	}
	return out
}

// AppendMediaRefsSection mirrors appendMediaRefsSection: it replaces any
// model-written twin so a re-applied fold never double-lists.
func AppendMediaRefsSection(summary string, refs []string) string {
	if len(refs) == 0 {
		return summary
	}
	base := strings.TrimRight(stripMediaRefsSection(summary), "\n")
	quoted := make([]string, len(refs))
	for i, ref := range refs {
		quoted[i] = "- " + ref
	}
	section := MediaRefsMarker + "\n" + strings.Join(quoted, "\n")
	if base != "" {
		return base + "\n\n" + section
	}
	return section
}

// CollectFoldMediaRefs mirrors collectFoldMediaRefs: direct-message order, then
// consumed-block order, deduplicated, with the ephemeral-URL filter applied to
// carried-forward block refs exactly as upstream does.
func CollectFoldMediaRefs(directMessages []*CoreMessage, consumedBlocks []*CompressionBlock) []string {
	seen := make(map[string]struct{})
	refs := make([]string, 0)
	add := func(ref string) {
		if _, exists := seen[ref]; exists {
			return
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	for _, message := range directMessages {
		if message == nil {
			continue
		}
		for _, ref := range ExtractMediaRefs(*message) {
			add(ref)
		}
	}
	for _, block := range consumedBlocks {
		if block == nil {
			continue
		}
		for _, ref := range ParseMediaRefsSection(block.Summary) {
			if LooksEphemeralSignedURL(ref) {
				continue
			}
			add(ref)
		}
	}
	return refs
}
