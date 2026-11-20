package acp

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file ports kernel/src/parse-compress-input.ts: the single lenient parser
// for compress tool arguments, with structured diagnostics.

// CompressParseKind mirrors CompressParseKind.
type CompressParseKind string

const (
	CompressParseOK              CompressParseKind = "ok"
	CompressParseEmptyInput      CompressParseKind = "empty-input"
	CompressParseNotObject       CompressParseKind = "not-object"
	CompressParseMissingContent  CompressParseKind = "missing-content"
	CompressParseContentNotArray CompressParseKind = "content-not-array"
	CompressParseMalformedJSON   CompressParseKind = "malformed-json"
	CompressParseTruncated       CompressParseKind = "truncated"
	CompressParseNoValidRanges   CompressParseKind = "no-valid-ranges"
)

// CompressParseDiagnostics mirrors CompressParseDiagnostics. Optional fields
// use pointers so absence is preserved.
type CompressParseDiagnostics struct {
	OK                 bool              `json:"ok"`
	Kind               CompressParseKind `json:"kind"`
	QuoteSalvage       *bool             `json:"quoteSalvage,omitempty"`
	FlatSummarySalvage *bool             `json:"flatSummarySalvage,omitempty"`
	ContentSalvage     *bool             `json:"contentSalvage,omitempty"`
	RawPrefix          *string           `json:"rawPrefix,omitempty"`
	Length             *int              `json:"length,omitempty"`
	Keys               []string          `json:"keys,omitempty"`
	InvalidItems       int               `json:"invalidItems"`
	InvalidReasons     []string          `json:"invalidReasons,omitempty"`
}

// ParsedCompressInput mirrors ParsedCompressInput.
type ParsedCompressInput struct {
	Ranges      []CompressRangeSpec      `json:"ranges"`
	Diagnostics CompressParseDiagnostics `json:"diagnostics"`
}

// ParseCompressArgs mirrors parseCompressArgs. callID nil means absent.
func ParseCompressArgs(input any, callID *string) ParsedCompressInput {
	diag := &CompressParseDiagnostics{Kind: CompressParseOK}
	if input == nil {
		diag.Kind = CompressParseEmptyInput
		return compressFinish(nil, diag)
	}
	if text, ok := input.(string); ok {
		return parseStringInput(text, callID, diag)
	}
	if !isPlainObject(input) {
		diag.Kind = CompressParseNotObject
		return compressFinish(nil, diag)
	}
	return parseObjectValue(input, callID, diag)
}

func parseStringInput(raw string, callID *string, diag *CompressParseDiagnostics) ParsedCompressInput {
	prefix := ClampPrefix(raw, 800)
	length := utf16Units(raw)
	diag.RawPrefix = &prefix
	diag.Length = &length
	cleaned := stripFence(trimJSSpace(raw))
	first := parseStringCore(cleaned, callID, diag)
	if len(first.Ranges) == 0 || first.Diagnostics.InvalidItems > 0 {
		if normalized, ok := normalizeSingleQuotes(cleaned); ok {
			retryDiag := &CompressParseDiagnostics{Kind: CompressParseOK, RawPrefix: diag.RawPrefix, Length: diag.Length}
			retry := parseStringCore(normalized, callID, retryDiag)
			if len(retry.Ranges) > len(first.Ranges) {
				flag := true
				retry.Diagnostics.QuoteSalvage = &flag
				return retry
			}
		}
	}
	return first
}

func parseStringCore(cleaned string, callID *string, diag *CompressParseDiagnostics) ParsedCompressInput {
	if cleaned == "" {
		diag.Kind = CompressParseEmptyInput
		return compressFinish(nil, diag)
	}
	value, parsed := tryParseLenient(cleaned)
	if parsed && value != nil {
		if text, ok := value.(string); ok {
			if inner, innerOK := tryParseLenient(stripFence(text)); innerOK {
				value, parsed = inner, true
			}
			_ = text
		}
	}
	if parsed {
		if isPlainObject(value) {
			return parseObjectValue(value, callID, diag)
		}
		diag.Kind = CompressParseNotObject
		return compressFinish(nil, diag)
	}
	entries := salvageContentEntries(cleaned)
	return finishSalvage(entries, callID, diag, looksTruncated(cleaned))
}

func parseObjectValue(value any, callID *string, diag *CompressParseDiagnostics) ParsedCompressInput {
	diag.Keys = objectKeys(value)
	content, hasContent := objectGet(value, "content")
	if !hasContent {
		outcome := validateEntry(value, callID)
		if outcome.Range != nil {
			diag.Kind = CompressParseOK
			return compressFinish([]CompressRangeSpec{*outcome.Range}, diag)
		}
		diag.Kind = CompressParseMissingContent
		return compressFinish(nil, diag)
	}

	var entries []any
	salvaged := false

	if items, ok := arrayItems(content); ok {
		entries = items
	} else if text, ok := content.(string); ok {
		parsed := parseContentArray(text)
		if parsed == nil || (len(parsed.Entries) == 0 && len(trimJSSpace(text)) > 0) {
			bare := stripJSONWrapperResidue(text)
			lineEntries := splitLineEntries(bare)
			validated := validateEntries(lineEntries, callID)
			if len(validated.Ranges) > 0 {
				diag.InvalidItems = validated.Invalid
				if len(validated.Reasons) > 0 {
					diag.InvalidReasons = validated.Reasons
				}
				diag.Kind = CompressParseOK
				return compressFinish(validated.Ranges, diag)
			}
			allHeaderless := true
			for _, entry := range lineEntries {
				if !isHeaderlessLineEntry(entry) {
					allHeaderless = false
					break
				}
			}
			if len(lineEntries) == 0 || allHeaderless {
				if flat, ok := flatSingleRangeFromContent(value, text, callID); ok {
					flag := true
					diag.FlatSummarySalvage = &flag
					diag.Kind = CompressParseOK
					return compressFinish([]CompressRangeSpec{flat}, diag)
				}
				if single, ok := stringifiedEntryFromContent(text, callID); ok {
					flag := true
					diag.ContentSalvage = &flag
					diag.Kind = CompressParseOK
					return compressFinish([]CompressRangeSpec{single}, diag)
				}
			}
			diag.InvalidItems = validated.Invalid
			if len(validated.Reasons) > 0 {
				diag.InvalidReasons = validated.Reasons
			}
			anyRefs := false
			for _, entry := range lineEntries {
				if !isHeaderlessLineEntry(entry) {
					anyRefs = true
					break
				}
			}
			if anyRefs {
				diag.Kind = CompressParseNoValidRanges
			} else {
				diag.Kind = CompressParseContentNotArray
			}
			return compressFinish(nil, diag)
		}
		entries = parsed.Entries
		salvaged = parsed.Salvaged
		if parsed.QuoteRepaired {
			flag := true
			diag.QuoteSalvage = &flag
		}
	} else if content != nil && isPlainObject(content) {
		nested, hasNested := objectGet(content, "ranges")
		if hasNested {
			if items, ok := arrayItems(nested); ok {
				entries = items
			} else {
				entries = []any{content}
			}
		} else {
			entries = []any{content}
		}
		flag := true
		diag.ContentSalvage = &flag
	} else {
		diag.Kind = CompressParseContentNotArray
		return compressFinish(nil, diag)
	}

	validated := validateEntries(entries, callID)
	topTopic, hasTopTopic := stringOr(objectValue(value, "topic"))
	topMax, hasTopMax := numericOr(objectValue(value, "summaryMaxChars"))
	if hasTopTopic || hasTopMax {
		for i := range validated.Ranges {
			if validated.Ranges[i].Topic == nil && hasTopTopic {
				topic := topTopic
				validated.Ranges[i].Topic = &topic
			}
			if validated.Ranges[i].SummaryMaxChars == nil && hasTopMax {
				value := int(topMax)
				validated.Ranges[i].SummaryMaxChars = &value
			}
		}
	}
	diag.InvalidItems = validated.Invalid
	if len(validated.Reasons) > 0 {
		diag.InvalidReasons = validated.Reasons
	}
	switch {
	case salvaged:
		diag.Kind = CompressParseTruncated
	case len(validated.Ranges) > 0:
		diag.Kind = CompressParseOK
	default:
		diag.Kind = CompressParseNoValidRanges
	}
	return compressFinish(validated.Ranges, diag)
}

func isHeaderlessLineEntry(entry any) bool {
	text, ok := entry.(string)
	if !ok {
		return false
	}
	nl := strings.Index(text, "\n")
	head := text
	if nl != -1 {
		head = text[:nl]
	}
	head = trimJSSpace(head)
	return !refPairInLine.MatchString(head) && !singleRefInLine.MatchString(head)
}

func stringifiedEntryFromContent(content string, callID *string) (CompressRangeSpec, bool) {
	parsed, ok := tryParseLenient(stripFence(trimJSSpace(content)))
	if !ok || parsed == nil || !isPlainObject(parsed) {
		return CompressRangeSpec{}, false
	}
	outcome := validateEntry(parsed, callID)
	if outcome.Range == nil {
		return CompressRangeSpec{}, false
	}
	return *outcome.Range, true
}

func flatSingleRangeFromContent(value any, content string, callID *string) (CompressRangeSpec, bool) {
	start, hasStart := firstStringOr(value, "startRef", "startId", "messageId")
	end, hasEnd := firstStringOr(value, "endRef", "endId", "messageId")
	if !hasStart || !hasEnd {
		return CompressRangeSpec{}, false
	}
	summary, hasSummary := stringOr(objectValue(value, "summary"))
	topic, hasTopic := stringOr(objectValue(value, "topic"))
	if !hasSummary {
		inner, ok := tryParseLenient(stripFence(trimJSSpace(content)))
		if ok && inner != nil && isPlainObject(inner) {
			summary, hasSummary = stringOr(objectValue(inner, "summary"))
			if !hasTopic {
				topic, hasTopic = stringOr(objectValue(inner, "topic"))
			}
		}
		if !hasSummary {
			text := trimJSSpace(content)
			if len(text) > 0 {
				summary, hasSummary = text, true
			}
		}
	}
	if !hasSummary {
		return CompressRangeSpec{}, false
	}
	entry := newJSObject()
	entry.set("startRef", start)
	entry.set("endRef", end)
	entry.set("summary", summary)
	if hasTopic {
		entry.set("topic", topic)
	}
	outcome := validateEntry(entry, callID)
	if outcome.Range == nil {
		return CompressRangeSpec{}, false
	}
	return *outcome.Range, true
}

type parsedContentArray struct {
	Entries       []any
	Salvaged      bool
	QuoteRepaired bool
}

func parseContentArray(text string) *parsedContentArray {
	cleaned := stripFence(trimJSSpace(text))
	direct := parseContentArrayCore(cleaned)
	if direct != nil && len(direct.Entries) > 0 {
		return direct
	}
	if normalized, ok := normalizeSingleQuotes(cleaned); ok {
		retry := parseContentArrayCore(normalized)
		if retry != nil && len(retry.Entries) > 0 {
			retry.QuoteRepaired = true
			return retry
		}
	}
	return direct
}

func parseContentArrayCore(text string) *parsedContentArray {
	var value any
	parsed := false
	if text != "" {
		value, parsed = tryParseLenient(text)
	}
	if parsed {
		if text, ok := value.(string); ok {
			if inner, innerOK := tryParseLenient(stripFence(text)); innerOK {
				value, parsed = inner, true
			} else {
				parsed = false
			}
		}
	}
	if parsed {
		if items, ok := arrayItems(value); ok {
			return &parsedContentArray{Entries: items}
		}
		return nil
	}
	entries := salvageContentEntries(`{"content": ` + text)
	return &parsedContentArray{Entries: entries, Salvaged: len(entries) > 0}
}

func compressFinish(ranges []CompressRangeSpec, diag *CompressParseDiagnostics) ParsedCompressInput {
	if ranges == nil {
		ranges = []CompressRangeSpec{}
	}
	diag.OK = len(ranges) > 0
	return ParsedCompressInput{Ranges: ranges, Diagnostics: *diag}
}

func finishSalvage(entries []any, callID *string, diag *CompressParseDiagnostics, truncatedShape bool) ParsedCompressInput {
	validated := validateEntries(entries, callID)
	diag.InvalidItems = validated.Invalid
	if len(validated.Reasons) > 0 {
		diag.InvalidReasons = validated.Reasons
	}
	if len(entries) > 0 || truncatedShape {
		diag.Kind = CompressParseTruncated
	} else {
		diag.Kind = CompressParseMalformedJSON
	}
	return compressFinish(validated.Ranges, diag)
}

func coalesceLineEntries(entries []any) []any {
	out := make([]any, 0, len(entries))
	headerOnlyIdx := -1
	for _, entry := range entries {
		if text, ok := entry.(string); ok {
			nl := strings.Index(text, "\n")
			head := text
			if nl != -1 {
				head = text[:nl]
			}
			head = trimJSSpace(head)
			hasRef := refPairInLine.MatchString(head) || singleRefInLine.MatchString(head)
			if !hasRef && headerOnlyIdx >= 0 {
				out[headerOnlyIdx] = out[headerOnlyIdx].(string) + "\n" + text
				continue
			}
			out = append(out, text)
			if hasRef && nl == -1 {
				headerOnlyIdx = len(out) - 1
			} else {
				headerOnlyIdx = -1
			}
			continue
		}
		out = append(out, entry)
		headerOnlyIdx = -1
	}
	return out
}

type entryOutcome struct {
	Range  *CompressRangeSpec
	Reason string
}

func validateEntries(entries []any, callID *string) struct {
	Ranges  []CompressRangeSpec
	Invalid int
	Reasons []string
} {
	ranges := make([]CompressRangeSpec, 0)
	reasons := make([]string, 0)
	invalid := 0
	items := coalesceLineEntries(entries)
	for i, item := range items {
		outcome := validateEntry(item, callID)
		if outcome.Range != nil {
			ranges = append(ranges, *outcome.Range)
			continue
		}
		invalid++
		reasons = append(reasons, "entry "+strconv.Itoa(i)+": "+outcome.Reason)
	}
	return struct {
		Ranges  []CompressRangeSpec
		Invalid int
		Reasons []string
	}{Ranges: ranges, Invalid: invalid, Reasons: reasons}
}

var (
	refPairInLine         = regexp.MustCompile(`(?i)^([mb]\d{1,7})\s*(?:[-\x{2013}\x{2014}\x{2026}~\x{2212}\x{FF0D}]|\.{2,3}|to)\s*([mb]\d{1,7})\b`)
	singleRefInLine       = regexp.MustCompile(`(?i)^([mb]\d{1,7})\b`)
	unrecognizedRefSep    = regexp.MustCompile(`(?i)^\s*[^\p{L}\p{N}\s]{1,3}\s*[mb]\d{1,7}\b`)
	lineEntryRefsPattern  = regexp.MustCompile(`^[mb]\d{1,7}\s*(?:[-\x{2013}\x{2014}\x{2026}~\x{2212}\x{FF0D}]|\.{2,3}|to)\s*[mb]\d{1,7}\b`)
	summaryHeadingPattern = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)
)

func normalizeLineRef(raw string) string {
	lower := strings.ToLower(raw)
	digits := lower[1:]
	if lower[0] == 'b' {
		return "b" + digits
	}
	for len(digits) < 5 {
		digits = "0" + digits
	}
	return "m" + digits
}

func parseLineEntry(entry string, callID *string) entryOutcome {
	nl := strings.Index(entry, "\n")
	head := entry
	summary := ""
	if nl == -1 {
		head = entry
	} else {
		head = entry[:nl]
		summary = entry[nl+1:]
	}
	head = trimJSSpace(head)
	summary = trimJSSpace(summary)
	pair := refPairInLine.FindStringSubmatchIndex(head)
	var startRef, endRef string
	afterRefs := 0
	if pair != nil {
		startRef = normalizeLineRef(head[pair[2]:pair[3]])
		endRef = normalizeLineRef(head[pair[4]:pair[5]])
		afterRefs = pair[1]
	} else {
		single := singleRefInLine.FindStringSubmatchIndex(head)
		if single == nil {
			return entryOutcome{Reason: "line entry: no mNNNNN/bN refs in header"}
		}
		rest := head[single[1]:]
		if unrecognizedRefSep.MatchString(rest) {
			return entryOutcome{Reason: "line entry: refs separator not recognized — refusing to narrow a ref pair to its first ref (use -, –, —, …, ~, .., or to)"}
		}
		startRef = normalizeLineRef(head[single[2]:single[3]])
		endRef = startRef
		afterRefs = single[1]
	}
	if len(summary) == 0 {
		return entryOutcome{Reason: "line entry: missing summary after the refs header line (every entry needs refs THEN its summary text on the same or the next line; a note about an already-folded range does not belong in the batch — drop it; to rewrite an existing block use a bN..bM block-id header entry)"}
	}
	explicitTopic := trimJSSpace(head[afterRefs:])
	var topic *string
	if len(explicitTopic) > 0 {
		topic = &explicitTopic
	} else {
		topic = deriveTopicFromSummaryPointer(summary)
	}
	rangeSpec := CompressRangeSpec{StartRef: startRef, EndRef: endRef, Summary: summary, Topic: topic}
	if callID != nil {
		value := *callID
		rangeSpec.CompressCallID = &value
	}
	return entryOutcome{Range: &rangeSpec}
}

// DeriveTopicFromSummary mirrors deriveTopicFromSummary. The bool reports
// upstream undefined.
func DeriveTopicFromSummary(summary string) (string, bool) {
	heading := summaryHeadingPattern.FindStringSubmatch(summary)
	source := ""
	if heading != nil {
		source = heading[1]
	} else {
		for _, line := range strings.Split(summary, "\n") {
			if len(trimJSSpace(line)) > 0 {
				source = line
				break
			}
		}
	}
	text := trimJSSpace(source)
	text = bulletPrefixPattern.ReplaceAllString(text, "")
	if len(text) == 0 {
		return "", false
	}
	if utf16Units(text) > 60 {
		return strings.TrimRight(ClampPrefix(text, 60), " \t\n\r\v\f"), true
	}
	return text, true
}

var bulletPrefixPattern = regexp.MustCompile(`^[\x{2022}\-*]\s+`)

func deriveTopicFromSummaryPointer(summary string) *string {
	value, ok := DeriveTopicFromSummary(summary)
	if !ok {
		return nil
	}
	return &value
}

func jsWhitespaceAt(text string, index int) bool {
	if index < 0 || index >= len(text) {
		return false
	}
	r := rune(text[index])
	if r < 0x80 {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v'
	}
	decoded, size := decodeRune(text[index:])
	return isJSSpaceRune(decoded) && size > 0
}

func skipJSWhitespace(text string, index int) int {
	for index < len(text) && jsWhitespaceAt(text, index) {
		_, size := decodeRune(text[index:])
		index += size
	}
	return index
}

func isQuoteChar(text string, index int) bool {
	if index < 0 || index >= len(text) {
		return false
	}
	return text[index] == '"' || text[index] == '\''
}

func refsHeaderAt(text string, index int) bool {
	if index < 0 || index > len(text) {
		return false
	}
	return lineEntryRefsPattern.MatchString(text[index:])
}

func startsLineEntry(text string, index int) bool {
	if !isQuoteChar(text, index) {
		return refsHeaderAt(text, index)
	}
	afterQuote := skipJSWhitespace(text, index+1)
	if afterQuote >= len(text) || text[afterQuote] != ',' {
		return refsHeaderAt(text, afterQuote)
	}
	afterComma := skipJSWhitespace(text, afterQuote+1)
	if !isQuoteChar(text, afterComma) {
		return refsHeaderAt(text, afterComma)
	}
	return refsHeaderAt(text, skipJSWhitespace(text, afterComma+1))
}

func splitLineEntries(content string) []any {
	chunks := make([]string, 0)
	chunkStart := 0
	nl := strings.Index(content, "\n")
	for nl != -1 {
		runEnd := skipJSWhitespace(content, nl+1)
		if startsLineEntry(content, runEnd) {
			for p := nl; p < runEnd; p++ {
				if content[p] != '\n' {
					continue
				}
				chunks = append(chunks, content[chunkStart:p])
				chunkStart = p + 1
			}
		}
		next := strings.Index(content[runEnd:], "\n")
		if next == -1 {
			nl = -1
		} else {
			nl = runEnd + next
		}
	}
	chunks = append(chunks, content[chunkStart:])
	parts := make([]any, 0, len(chunks))
	for _, chunk := range chunks {
		value := trimJSSpace(chunk)
		value = leadingQuoteResidue.ReplaceAllString(value, "")
		value = trailingQuoteResidue.ReplaceAllString(value, "")
		if len(value) > 0 {
			parts = append(parts, value)
		}
	}
	if len(parts) > 0 {
		return parts
	}
	return []any{trimJSSpace(content)}
}

var (
	leadingQuoteResidue  = regexp.MustCompile(`^(?:["']\s*,?\s*)+`)
	trailingQuoteResidue = regexp.MustCompile(`(?:"|')\s*$`)
)

func stripJSONWrapperResidue(text string) string {
	t := trimJSSpace(text)
	if strings.HasPrefix(t, "[") {
		trimmed := strings.TrimLeft(t, "[")
		t = trimJSSpace(trimmed)
	}
	if strings.HasPrefix(t, `"`) {
		t = t[1:]
	}
	if strings.HasSuffix(t, "]") {
		end := len(t)
		for end > 0 && t[end-1] == ']' {
			end--
		}
		t = strings.TrimRight(t[:end], " \t\n\r\v\f")
	}
	if strings.HasSuffix(t, `"`) {
		t = t[:len(t)-1]
	}
	return trimJSSpace(t)
}

func validateEntry(entry any, callID *string) entryOutcome {
	if text, ok := entry.(string); ok {
		return parseLineEntry(text, callID)
	}
	if entry == nil || !isPlainObject(entry) {
		return entryOutcome{Reason: "not an object"}
	}
	start := ""
	hasStart := false
	if value, ok := stringOr(objectValue(entry, "startRef")); ok {
		start, hasStart = value, true
	} else if value, ok := stringOr(objectValue(entry, "startId")); ok {
		start, hasStart = value, true
	} else if value, ok := stringOr(objectValue(entry, "messageId")); ok {
		start, hasStart = value, true
	}
	end := ""
	hasEnd := false
	if value, ok := stringOr(objectValue(entry, "endRef")); ok {
		end, hasEnd = value, true
	} else if value, ok := stringOr(objectValue(entry, "endId")); ok {
		end, hasEnd = value, true
	} else if value, ok := stringOr(objectValue(entry, "messageId")); ok {
		end, hasEnd = value, true
	}
	if !hasStart || !hasEnd {
		return entryOutcome{Reason: "missing range bounds (need startRef/startId and endRef/endId)"}
	}
	summary, hasSummary := stringOr(objectValue(entry, "summary"))
	if !hasSummary {
		return entryOutcome{Reason: "missing summary"}
	}
	rangeSpec := CompressRangeSpec{StartRef: start, EndRef: end, Summary: summary}
	if topic, ok := stringOr(objectValue(entry, "topic")); ok {
		rangeSpec.Topic = &topic
	}
	if maxChars, ok := numericOr(objectValue(entry, "summaryMaxChars")); ok {
		value := int(maxChars)
		rangeSpec.SummaryMaxChars = &value
	}
	if callID != nil {
		value := *callID
		rangeSpec.CompressCallID = &value
	}
	return entryOutcome{Range: &rangeSpec}
}

func stringOr(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || len(text) == 0 {
		return "", false
	}
	return text, true
}

func firstStringOr(object any, keys ...string) (string, bool) {
	for _, key := range keys {
		if value, ok := stringOr(objectValue(object, key)); ok {
			return value, true
		}
	}
	return "", false
}

func numericOr(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case int:
		return float64(number), true
	case json.Number:
		parsed, err := strconv.ParseFloat(string(number), 64)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func isPlainObject(value any) bool {
	switch value.(type) {
	case *jsObject:
		return true
	case map[string]any:
		return true
	}
	return false
}

func objectGet(value any, key string) (any, bool) {
	switch object := value.(type) {
	case *jsObject:
		return object.get(key)
	case map[string]any:
		item, ok := object[key]
		return item, ok
	}
	return nil, false
}

func objectValue(value any, key string) any {
	item, _ := objectGet(value, key)
	return item
}

func objectKeys(value any) []string {
	switch object := value.(type) {
	case *jsObject:
		return append([]string(nil), object.keys...)
	case map[string]any:
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, key)
		}
		sortStrings(keys)
		return keys
	}
	return nil
}

func arrayItems(value any) ([]any, bool) {
	switch array := value.(type) {
	case *jsArray:
		return array.items, true
	case []any:
		return array, true
	}
	return nil, false
}

// --- tolerant JSON parsing -------------------------------------------------

func tryParseLenient(text string) (any, bool) {
	if text == "" {
		return nil, false
	}
	if value, ok := parseJSJSON(text); ok {
		return value, true
	}
	noTrailingCommas := stripTrailingCommas(text)
	if noTrailingCommas != text {
		if value, ok := parseJSJSON(noTrailingCommas); ok {
			return value, true
		}
	}
	fixed := escapeRawNewlinesInStrings(noTrailingCommas)
	if fixed != noTrailingCommas {
		if value, ok := parseJSJSON(fixed); ok {
			return value, true
		}
	}
	ctrlFixed := repairAtParserPositions(noTrailingCommas)
	if ctrlFixed != noTrailingCommas {
		if value, ok := parseJSJSON(ctrlFixed); ok {
			return value, true
		}
	}
	return nil, false
}

func normalizeSingleQuotes(raw string) (string, bool) {
	if !strings.Contains(raw, "'") || (!strings.Contains(raw, "{") && !strings.Contains(raw, "[")) {
		return "", false
	}
	var out strings.Builder
	changed := false
	inDouble := false
	inSingle := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inDouble {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(raw) {
				out.WriteByte(raw[i+1])
				i++
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\\' && i+1 < len(raw) {
				next := raw[i+1]
				if next == '\'' {
					out.WriteByte('\'')
				} else {
					out.WriteByte('\\')
					out.WriteByte(next)
				}
				i++
				continue
			}
			switch ch {
			case '\'':
				out.WriteByte('"')
				inSingle = false
				changed = true
			case '"':
				out.WriteString(`\"`)
			case '\n':
				out.WriteString(`\n`)
			case '\r':
				out.WriteString(`\r`)
			case '\t':
				out.WriteString(`\t`)
			default:
				out.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
			out.WriteByte(ch)
		case '\'':
			inSingle = true
			out.WriteByte('"')
			changed = true
		default:
			out.WriteByte(ch)
		}
	}
	if !changed {
		return "", false
	}
	return out.String(), true
}

func stripFence(text string) string {
	if !strings.HasPrefix(text, "```") {
		return text
	}
	firstNewline := strings.Index(text, "\n")
	if firstNewline == -1 {
		return text
	}
	bodyStart := firstNewline + 1
	end := strings.LastIndex(text, "```")
	if end > bodyStart {
		return trimJSSpace(text[bodyStart:end])
	}
	return trimJSSpace(text[bodyStart:])
}

func stripTrailingCommas(text string) string {
	var out strings.Builder
	inString := false
	escaped := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inString {
			out.WriteByte(ch)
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
			out.WriteByte(ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(text) && (text[j] == ' ' || text[j] == '\t' || text[j] == '\n' || text[j] == '\r') {
				j++
			}
			if j < len(text) && (text[j] == '}' || text[j] == ']') {
				continue
			}
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func escapeRawNewlinesInStrings(text string) string {
	var out strings.Builder
	inString := false
	escaped := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if !inString {
			if ch == '"' {
				inString = true
			}
			out.WriteByte(ch)
			continue
		}
		if escaped {
			out.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			out.WriteByte(ch)
			escaped = true
			continue
		}
		switch ch {
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if ch == '"' {
				inString = false
			}
			out.WriteByte(ch)
		}
	}
	return out.String()
}

func repairAtParserPositions(text string) string {
	current := text
	for i := 0; i < 500; i++ {
		var probe any
		err := json.Unmarshal([]byte(current), &probe)
		if err == nil {
			return current
		}
		var syntaxError *json.SyntaxError
		if !isSyntaxError(err, &syntaxError) {
			return current
		}
		offset := int(syntaxError.Offset) - 1
		if offset < 0 || offset >= len(current) {
			return current
		}
		message := syntaxError.Error()
		if strings.Contains(message, "in string literal") {
			ch := current[offset]
			var escaped string
			switch ch {
			case '\n':
				escaped = `\n`
			case '\r':
				escaped = `\r`
			case '\t':
				escaped = `\t`
			default:
				if ch < 32 {
					escaped = `\u` + paddedHex(int(ch))
				}
			}
			if escaped == "" {
				return current
			}
			current = current[:offset] + escaped + current[offset+1:]
			continue
		}
		if strings.Contains(message, "in string escape code") {
			b := -1
			if offset-1 >= 0 && current[offset-1] == '\\' {
				b = offset - 1
			} else if current[offset] == '\\' {
				b = offset
			}
			if b < 0 {
				return current
			}
			current = current[:b] + `\\` + current[b+1:]
			continue
		}
		return current
	}
	return current
}

func isSyntaxError(err error, target **json.SyntaxError) bool {
	syntaxError, ok := err.(*json.SyntaxError)
	if ok {
		*target = syntaxError
	}
	return ok
}

func decodeRune(text string) (rune, int) {
	return utf8.DecodeRuneInString(text)
}

func paddedHex(value int) string {
	digits := strconv.FormatInt(int64(value), 16)
	for len(digits) < 4 {
		digits = "0" + digits
	}
	return digits
}

func looksTruncated(text string) bool {
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inString {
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
			continue
		}
		if ch == '{' || ch == '[' {
			depth++
		} else if ch == '}' || ch == ']' {
			depth--
		}
	}
	return depth > 0 || inString
}

func salvageContentEntries(raw string) []any {
	match := contentArrayPattern.FindStringIndex(raw)
	if match == nil {
		return []any{}
	}
	arrayStart := match[1] - 1
	entries := make([]any, 0)
	depth := 0
	inString := false
	escaped := false
	entryStart := -1
	for i := arrayStart + 1; i < len(raw); i++ {
		ch := raw[i]
		if inString {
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
			continue
		}
		if ch == '{' || ch == '[' {
			if depth == 0 && ch == '{' && entryStart == -1 {
				entryStart = i
			}
			depth++
			continue
		}
		if ch == '}' || ch == ']' {
			depth--
			if depth < 0 {
				break
			}
			if depth == 0 && entryStart != -1 {
				slice := raw[entryStart : i+1]
				entryStart = -1
				if parsed, ok := tryParseLenient(slice); ok {
					entries = append(entries, parsed)
				}
			}
		}
	}
	return entries
}

var contentArrayPattern = regexp.MustCompile(`"content"\s*:\s*\[`)
