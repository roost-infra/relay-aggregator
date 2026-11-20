package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Parse diagnostics kinds. They are data, not logs: adapters decide whether to
// surface them in a tool receipt.
const (
	ParseOK              = "ok"
	ParseEmptyInput      = "empty-input"
	ParseNotObject       = "not-object"
	ParseMissingContent  = "missing-content"
	ParseContentNotArray = "content-not-array"
	ParseMalformedJSON   = "malformed-json"
	ParseTruncated       = "truncated"
	ParseNoValidRanges   = "no-valid-ranges"
)

// ParseDiagnostics describes how a compress argument payload was interpreted.
type ParseDiagnostics struct {
	OK             bool     `json:"ok"`
	Kind           string   `json:"kind"`
	InvalidItems   int      `json:"invalid_items"`
	InvalidReasons []string `json:"invalid_reasons,omitempty"`
	RawPrefix      string   `json:"raw_prefix,omitempty"`
	Length         int      `json:"length,omitempty"`
	Keys           []string `json:"keys,omitempty"`
}

// ParseError is returned when no range could be recovered.
type ParseError struct {
	Kind    string
	Message string
}

func (e *ParseError) Error() string {
	if e == nil {
		return "core: nil parse error"
	}
	if e.Message != "" {
		return e.Message
	}
	return "core: compress arguments could not be parsed (" + e.Kind + ")"
}

// ParseCompressRanges parses a raw compress argument string. It returns the
// recovered ranges and only reports an error when nothing usable was found;
// partial salvage is a success.
func ParseCompressRanges(raw string) ([]Range, error) {
	ranges, diag := ParseCompressArgs(raw)
	if len(ranges) > 0 {
		return ranges, nil
	}
	return nil, &ParseError{Kind: diag.Kind, Message: fmt.Sprintf("core: no compress range could be recovered (kind=%s)", diag.Kind)}
}

// ParseCompressArgs accepts any decoded shape a host may hand over: a JSON
// string, a decoded object, a decoded array, []byte, or a Range value. It never
// panics and always returns a non-empty diagnostic kind when nothing parses.
func ParseCompressArgs(input any) (ranges []Range, diag ParseDiagnostics) {
	diag.Kind = ParseOK
	defer func() {
		if recovered := recover(); recovered != nil {
			ranges = nil
			diag.OK = false
			diag.Kind = ParseMalformedJSON
			diag.InvalidReasons = append(diag.InvalidReasons, fmt.Sprintf("parser recovered from malformed input: %v", recovered))
			return
		}
		if len(ranges) > 0 {
			diag.OK = true
			if diag.Kind == "" {
				diag.Kind = ParseOK
			}
		} else {
			diag.OK = false
		}
	}()

	switch v := input.(type) {
	case nil:
		diag.Kind = ParseEmptyInput
		return nil, diag
	case string:
		return parseRawString(v, diag)
	case []byte:
		return parseRawString(string(v), diag)
	case *Range:
		if v == nil || strings.TrimSpace(v.Summary) == "" {
			diag.Kind = ParseNoValidRanges
			diag.InvalidItems = 1
			return nil, diag
		}
		return []Range{normalizeParsedRange(*v)}, diag
	case Range:
		if strings.TrimSpace(v.Summary) == "" {
			diag.Kind = ParseNoValidRanges
			diag.InvalidItems = 1
			return nil, diag
		}
		return []Range{normalizeParsedRange(v)}, diag
	case []Range:
		out := make([]Range, 0, len(v))
		for _, r := range v {
			if strings.TrimSpace(r.Summary) != "" {
				out = append(out, normalizeParsedRange(r))
			}
		}
		if len(out) == 0 {
			diag.Kind = ParseNoValidRanges
			return nil, diag
		}
		return out, diag
	case []any:
		return parseEntries(v, diag)
	case []map[string]any:
		converted := make([]any, len(v))
		for i := range v {
			converted[i] = v[i]
		}
		return parseEntries(converted, diag)
	case []string:
		converted := make([]any, len(v))
		for i := range v {
			converted[i] = v[i]
		}
		return parseEntries(converted, diag)
	case map[string]any:
		return parseObjectValue(v, diag)
	case map[string]string:
		converted := make(map[string]any, len(v))
		for k, val := range v {
			converted[k] = val
		}
		return parseObjectValue(converted, diag)
	default:
		diag.Kind = ParseNotObject
		return nil, diag
	}
}

func parseRawString(raw string, diag ParseDiagnostics) ([]Range, ParseDiagnostics) {
	diag.RawPrefix = clampTextRunes(raw, 800)
	diag.Length = len(raw)
	cleaned := strings.TrimSpace(stripFence(raw))
	if cleaned == "" {
		diag.Kind = ParseEmptyInput
		return nil, diag
	}

	if value, ok := parseLenientJSON(cleaned); ok {
		switch v := value.(type) {
		case map[string]any:
			return parseObjectValue(v, diag)
		case []any:
			return parseEntries(v, diag)
		case string:
			inner := strings.TrimSpace(stripFence(v))
			if nested, ok := parseLenientJSON(inner); ok {
				switch nv := nested.(type) {
				case map[string]any:
					return parseObjectValue(nv, diag)
				case []any:
					return parseEntries(nv, diag)
				}
			}
			diag.Kind = ParseNotObject
			return nil, diag
		default:
			diag.Kind = ParseNotObject
			return nil, diag
		}
	}

	// Salvage complete objects from a truncated content array.
	entries := salvageContentEntries(cleaned)
	if len(entries) > 0 {
		ranges, d := parseEntries(entries, diag)
		if len(ranges) > 0 {
			d.Kind = ParseTruncated
			return ranges, d
		}
		diag = d
	}
	// A truncated object whose content is a string: recover the string value
	// even when its closing quote or the surrounding object never arrived.
	if content, ok := salvageContentString(cleaned); ok {
		if ranges, d := parseObjectValue(map[string]any{"content": content}, diag); len(ranges) > 0 {
			d.Kind = ParseTruncated
			return ranges, d
		}
	}
	// Line-form payloads survive a missing closing quote/bracket.
	lineEntries := splitLineEntries(cleaned)
	if len(lineEntries) > 0 {
		ranges, d := parseEntries(stringsToAny(lineEntries), diag)
		if len(ranges) > 0 {
			d.Kind = ParseTruncated
			return ranges, d
		}
	}
	diag.Kind = ParseMalformedJSON
	return nil, diag
}

func parseObjectValue(value map[string]any, diag ParseDiagnostics) ([]Range, ParseDiagnostics) {
	return parseObjectValueDepth(value, diag, 0)
}

func parseObjectValueDepth(value map[string]any, diag ParseDiagnostics, depth int) ([]Range, ParseDiagnostics) {
	if depth > 8 {
		diag.Kind = ParseMalformedJSON
		diag.InvalidReasons = append(diag.InvalidReasons, "compress arguments are nested too deeply")
		return nil, diag
	}
	diag.Keys = sortedKeys(value)
	content, hasContent := lookupKey(value, "content", "ranges", "items", "range")
	if !hasContent {
		if r, ok, reason := validateEntry(value); ok {
			diag.Kind = ParseOK
			return []Range{r}, diag
		} else {
			diag.Kind = ParseMissingContent
			if reason != "" {
				diag.InvalidItems = 1
				diag.InvalidReasons = append(diag.InvalidReasons, reason)
			}
			return nil, diag
		}
	}

	switch v := content.(type) {
	case []any:
		return parseEntriesWithTopTopic(v, value, diag)
	case []map[string]any:
		converted := make([]any, len(v))
		for i := range v {
			converted[i] = v[i]
		}
		return parseEntriesWithTopTopic(converted, value, diag)
	case []string:
		converted := make([]any, len(v))
		for i := range v {
			converted[i] = v[i]
		}
		return parseEntriesWithTopTopic(converted, value, diag)
	case map[string]any:
		if nested, ok := lookupKey(v, "content", "ranges", "items"); ok {
			if arr, ok := nested.([]any); ok {
				return parseEntriesWithTopTopic(arr, value, diag)
			}
			if obj, ok := nested.(map[string]any); ok {
				return parseObjectValueDepth(obj, diag, depth+1)
			}
		}
		if r, ok, _ := validateEntry(v); ok {
			return []Range{applyTopTopic(r, value)}, diag
		}
		diag.Kind = ParseContentNotArray
		return nil, diag
	case string:
		text := strings.TrimSpace(stripFence(v))
		if text == "" {
			diag.Kind = ParseEmptyInput
			return nil, diag
		}
		if parsed, ok := parseLenientJSON(text); ok {
			switch pv := parsed.(type) {
			case []any:
				return parseEntriesWithTopTopic(pv, value, diag)
			case map[string]any:
				if nested, ok := lookupKey(pv, "content", "ranges", "items"); ok {
					if arr, ok := nested.([]any); ok {
						return parseEntriesWithTopTopic(arr, value, diag)
					}
				}
				if r, ok, _ := validateEntry(pv); ok {
					return []Range{applyTopTopic(r, value)}, diag
				}
			}
		}
		// Line form embedded in the content string.
		lineEntries := splitLineEntries(text)
		if ranges, d := parseEntriesWithTopTopic(stringsToAny(lineEntries), value, diag); len(ranges) > 0 {
			return ranges, d
		}
		// Flat single range: bounds at top level, summary in content.
		flat := map[string]any{
			"startRef": stringFor(value, "startRef", "start_ref", "startId", "start_id", "messageId", "message_id", "from", "start"),
			"endRef":   stringFor(value, "endRef", "end_ref", "endId", "end_id", "messageId", "message_id", "to", "end"),
			"summary":  text,
			"topic":    stringFor(value, "topic", "title", "label"),
		}
		if strings.TrimSpace(stringFor(flat, "startRef")) != "" && strings.TrimSpace(stringFor(flat, "endRef")) != "" {
			if r, ok, _ := validateEntry(flat); ok {
				return []Range{r}, diag
			}
		}
		// Single stringified entry object.
		if parsed, ok := parseLenientJSON(text); ok {
			if obj, ok := parsed.(map[string]any); ok {
				if r, ok, _ := validateEntry(obj); ok {
					return []Range{applyTopTopic(r, value)}, diag
				}
			}
		}
		diag.Kind = ParseContentNotArray
		return nil, diag
	default:
		diag.Kind = ParseContentNotArray
		return nil, diag
	}
}

func parseEntriesWithTopTopic(entries []any, top map[string]any, diag ParseDiagnostics) ([]Range, ParseDiagnostics) {
	ranges, d := parseEntries(entries, diag)
	for i := range ranges {
		ranges[i] = applyTopTopic(ranges[i], top)
	}
	return ranges, d
}

func applyTopTopic(r Range, top map[string]any) Range {
	topic := stringFor(top, "topic", "title", "label")
	if topic == "" {
		return r
	}
	if strings.TrimSpace(r.Topic) == "" || r.Topic == deriveTopic(r.Summary) {
		r.Topic = topic
	}
	return r
}

// salvageContentString extracts a possibly-unterminated `"content": "..."` value
// from a truncated JSON prefix.
func salvageContentString(raw string) (string, bool) {
	idx := strings.Index(raw, `"content"`)
	if idx < 0 {
		return "", false
	}
	rest := raw[idx+len(`"content"`):]
	colon := strings.IndexByte(rest, ':')
	if colon < 0 {
		return "", false
	}
	rest = rest[colon+1:]
	rest = strings.TrimLeft(rest, " \t\r\n")
	if rest == "" || rest[0] != '"' {
		return "", false
	}
	// Find the closing quote, honoring escapes.
	var b strings.Builder
	escaped := false
	closed := false
	for i := 1; i < len(rest); i++ {
		ch := rest[i]
		if escaped {
			switch ch {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"', '\\':
				b.WriteByte(ch)
			default:
				b.WriteByte('\\')
				b.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			closed = true
			break
		}
		b.WriteByte(ch)
	}
	if !closed && b.Len() == 0 {
		return "", false
	}
	return b.String(), true
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func parseEntries(entries []any, diag ParseDiagnostics) ([]Range, ParseDiagnostics) {
	items := coalesceLineEntries(entries)
	var out []Range
	var reasons []string
	invalid := 0
	for i, entry := range items {
		r, ok, reason := validateEntry(entry)
		if !ok {
			invalid++
			reasons = append(reasons, fmt.Sprintf("entry %d: %s", i, reason))
			continue
		}
		out = append(out, normalizeParsedRange(r))
	}
	diag.InvalidItems = invalid
	diag.InvalidReasons = append(diag.InvalidReasons, reasons...)
	if len(out) > 0 {
		diag.OK = true
		diag.Kind = ParseOK
		return out, diag
	}
	if invalid > 0 {
		diag.Kind = ParseNoValidRanges
	} else {
		diag.Kind = ParseNoValidRanges
	}
	return nil, diag
}

func normalizeParsedRange(r Range) Range {
	r.StartRef = normalizeRangeRef(r.StartRef)
	r.EndRef = normalizeRangeRef(r.EndRef)
	r.Summary = strings.TrimSpace(r.Summary)
	r.Topic = strings.TrimSpace(r.Topic)
	if r.Topic == "" {
		r.Topic = deriveTopic(r.Summary)
	}
	return r
}

func normalizeRangeRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if n, ok := RefIndex(ref); ok {
		return fmt.Sprintf("m%05d", n)
	}
	if n, ok := blockRefIndex(ref); ok {
		return fmt.Sprintf("b%d", n)
	}
	return ref
}

func validateEntry(entry any) (Range, bool, string) {
	switch v := entry.(type) {
	case string:
		return parseLineEntry(v)
	case map[string]any:
		return validateObjectEntry(v, 0)
	case map[string]string:
		converted := make(map[string]any, len(v))
		for k, val := range v {
			converted[k] = val
		}
		return validateObjectEntry(converted, 0)
	case nil:
		return Range{}, false, "entry is null"
	default:
		return Range{}, false, "entry is not an object or line-form string"
	}
}

func validateObjectEntry(e map[string]any, depth int) (Range, bool, string) {
	if depth > 4 {
		return Range{}, false, "entry nesting is too deep"
	}
	if nested, ok := lookupKey(e, "range"); ok {
		if obj, ok := nested.(map[string]any); ok {
			return validateObjectEntry(obj, depth+1)
		}
	}
	start := stringFor(e, "startRef", "start_ref", "startId", "start_id", "messageId", "message_id", "from", "start", "start_ref_id")
	end := stringFor(e, "endRef", "end_ref", "endId", "end_id", "messageId", "message_id", "to", "end", "end_ref_id")
	if strings.TrimSpace(start) == "" || strings.TrimSpace(end) == "" {
		return Range{}, false, "missing range bounds (need startRef/startId and endRef/endId)"
	}
	summary := stringFor(e, "summary", "summary_text", "text", "body")
	topic := stringFor(e, "topic", "title", "label")
	if summary == "" {
		// Some models put the whole text in `topic`; accept it as a summary
		// rather than losing a valid fold request.
		if topic != "" {
			summary = topic
		}
	}
	if summary == "" {
		return Range{}, false, "missing summary"
	}
	r := Range{
		StartRef: normalizeRangeRef(start),
		EndRef:   normalizeRangeRef(end),
		Summary:  strings.TrimSpace(summary),
		Topic:    strings.TrimSpace(topic),
	}
	if r.Topic == "" {
		r.Topic = deriveTopic(r.Summary)
	}
	return r, true, ""
}

var (
	linePairRE   = regexp.MustCompile(`^([mb]\d{1,7})\s*(?:[-–—…~−]|\.{2,3}|to)\s*([mb]\d{1,7})\b`)
	lineSingleRE = regexp.MustCompile(`^([mb]\d{1,7})\b`)
)

func parseLineEntry(entry string) (Range, bool, string) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return Range{}, false, "line entry is empty"
	}
	head, body := entry, ""
	if idx := strings.IndexByte(entry, '\n'); idx >= 0 {
		head = entry[:idx]
		body = entry[idx+1:]
	}
	head = strings.TrimSpace(head)
	summary := strings.TrimSpace(body)
	var start, end, rest string
	if m := linePairRE.FindStringSubmatch(head); m != nil {
		start, end = m[1], m[2]
		rest = head[len(m[0]):]
	} else if m := lineSingleRE.FindStringSubmatch(head); m != nil {
		start, end = m[1], m[1]
		rest = head[len(m[0]):]
	} else {
		return Range{}, false, "line entry has no mNNNNN/bN refs at the start of its first line"
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return Range{}, false, "line entry is missing the summary after its refs header"
	}
	r := Range{
		StartRef: normalizeRangeRef(start),
		EndRef:   normalizeRangeRef(end),
		Summary:  summary,
		Topic:    strings.TrimSpace(rest),
	}
	if r.Topic == "" {
		r.Topic = deriveTopic(summary)
	}
	return r, true, ""
}

func coalesceLineEntries(entries []any) []any {
	out := make([]any, 0, len(entries))
	headerOnly := -1
	for _, entry := range entries {
		s, ok := entry.(string)
		if !ok {
			out = append(out, entry)
			headerOnly = -1
			continue
		}
		trimmed := strings.TrimSpace(s)
		hasHeader := linePairRE.MatchString(trimmed) || lineSingleRE.MatchString(trimmed)
		hasNewline := strings.Contains(s, "\n")
		if !hasHeader && headerOnly >= 0 {
			out[headerOnly] = fmt.Sprintf("%v\n%s", out[headerOnly], s)
			continue
		}
		out = append(out, entry)
		if hasHeader && !hasNewline {
			headerOnly = len(out) - 1
		} else {
			headerOnly = -1
		}
	}
	return out
}

func splitLineEntries(content string) []string {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	var chunks []string
	var current []string
	flush := func() {
		if len(current) == 0 {
			return
		}
		chunk := strings.TrimSpace(strings.Join(current, "\n"))
		chunk = strings.Trim(chunk, `"'`)
		chunk = strings.TrimSpace(chunk)
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
		current = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if len(current) > 0 {
				current = append(current, line)
			}
			continue
		}
		clean := strings.TrimLeft(trimmed, `"',[] `)
		if linePairRE.MatchString(clean) || lineSingleRE.MatchString(clean) {
			flush()
			current = append(current, clean)
			continue
		}
		current = append(current, line)
	}
	flush()
	return chunks
}

func stripFence(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "```"); idx > 0 {
		s = s[idx:]
	} else if idx := strings.Index(s, "~~~"); idx > 0 {
		s = s[idx:]
	}
	if strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~") {
		marker := s[:3]
		rest := s[3:]
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			rest = rest[idx+1:]
		} else {
			return ""
		}
		if end := strings.LastIndex(rest, marker); end >= 0 {
			rest = rest[:end]
		}
		return strings.TrimSpace(rest)
	}
	return s
}

func parseLenientJSON(s string) (any, bool) {
	if s == "" {
		return nil, false
	}
	candidates := make([]string, 0, 6)
	add := func(v string) {
		if v == "" {
			return
		}
		for _, existing := range candidates {
			if existing == v {
				return
			}
		}
		candidates = append(candidates, v)
	}
	add(s)
	noTrailing := stripTrailingCommas(s)
	add(noTrailing)
	escaped := escapeRawNewlines(noTrailing)
	add(escaped)
	add(escapeRawNewlines(s))
	if single := normalizeSingleQuotes(s); single != "" {
		add(single)
		add(stripTrailingCommas(single))
		add(escapeRawNewlines(stripTrailingCommas(single)))
	}
	for _, candidate := range candidates {
		var value any
		dec := json.NewDecoder(strings.NewReader(candidate))
		if err := dec.Decode(&value); err != nil {
			continue
		}
		// Reject a decoded scalar when the text clearly starts as a structure;
		// trailing garbage after a complete structure is tolerated by Decoder.
		return value, true
	}
	return nil, false
}

func stripTrailingCommas(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			b.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			b.WriteByte(ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				continue
			}
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func escapeRawNewlines(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inString {
			if ch == '"' {
				inString = true
			}
			b.WriteByte(ch)
			continue
		}
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		switch ch {
		case '\\':
			b.WriteByte(ch)
			escaped = true
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(ch)
		}
		if ch == '"' {
			inString = false
		}
	}
	return b.String()
}

func normalizeSingleQuotes(raw string) string {
	if !strings.Contains(raw, "'") || (!strings.Contains(raw, "{") && !strings.Contains(raw, "[")) {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	inDouble, inSingle, changed := false, false, false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inDouble {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(raw) {
				b.WriteByte(raw[i+1])
				i++
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			switch {
			case ch == '\\' && i+1 < len(raw):
				next := raw[i+1]
				if next == '\'' {
					b.WriteByte('\'')
				} else {
					b.WriteByte('\\')
					b.WriteByte(next)
				}
				i++
			case ch == '\'':
				b.WriteByte('"')
				inSingle = false
				changed = true
			case ch == '"':
				b.WriteString(`\"`)
			case ch == '\n':
				b.WriteString(`\n`)
			case ch == '\r':
				b.WriteString(`\r`)
			case ch == '\t':
				b.WriteString(`\t`)
			default:
				b.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
			b.WriteByte(ch)
		case '\'':
			inSingle = true
			b.WriteByte('"')
			changed = true
		default:
			b.WriteByte(ch)
		}
	}
	if !changed {
		return ""
	}
	return b.String()
}

// salvageContentEntries recovers complete entries from a truncated JSON
// prefix. It never invents values: only slices that parse on their own are
// returned.
func salvageContentEntries(raw string) []any {
	start := -1
	if idx := strings.Index(raw, `"content"`); idx >= 0 {
		if bracket := strings.IndexByte(raw[idx:], '['); bracket >= 0 {
			start = idx + bracket
		}
	}
	if start < 0 {
		start = strings.IndexByte(raw, '[')
	}
	if start < 0 {
		return nil
	}
	entries := make([]any, 0)
	depth := 0
	inString, escaped := false, false
	entryStart := -1
	stringStart := -1
	for i := start + 1; i < len(raw); i++ {
		ch := raw[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
				if stringStart >= 0 && depth == 0 {
					var val any
					if err := json.Unmarshal([]byte(raw[stringStart:i+1]), &val); err == nil {
						entries = append(entries, val)
					}
					stringStart = -1
				}
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
			if depth == 0 {
				stringStart = i
			}
		case '{', '[':
			if depth == 0 && ch == '{' {
				entryStart = i
			}
			if depth == 0 && ch == '[' {
				// A nested array at top level is not an entry; scan through it.
				entryStart = i
			}
			depth++
		case '}', ']':
			depth--
			if depth < 0 {
				return entries
			}
			if depth == 0 && entryStart >= 0 {
				slice := raw[entryStart : i+1]
				if val, ok := parseLenientJSON(slice); ok {
					entries = append(entries, val)
				}
				entryStart = -1
			}
		}
	}
	return entries
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Small insertion sort keeps this dependency-free and deterministic.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func lookupKey(m map[string]any, keys ...string) (any, bool) {
	for _, wanted := range keys {
		wanted = strings.ToLower(wanted)
		for k, v := range m {
			if strings.ToLower(k) == wanted {
				return v, true
			}
		}
	}
	return nil, false
}

func stringFor(m map[string]any, keys ...string) string {
	for _, wanted := range keys {
		wanted = strings.ToLower(wanted)
		for k, v := range m {
			if strings.ToLower(k) != wanted {
				continue
			}
			switch s := v.(type) {
			case string:
				if strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			case json.Number:
				return s.String()
			case float64:
				return strconv.FormatFloat(s, 'f', -1, 64)
			}
		}
	}
	return ""
}
