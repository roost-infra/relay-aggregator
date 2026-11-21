package acp

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// This file ports kernel/src/crush.ts: the deterministic tool-result crushers
// (#354), the plugin registry, and the two-tier absorb gate
// (evaluateToolResult / applyCrushToMessages).
//
// Everything here is a pure function of (payload, config): identical bytes on
// every turn a result is re-sent (prefix-cache stable), no kernel state is
// mutated. Plugin runs fail open, the minReduction floor is enforced by the
// kernel (not by plugins), and a lossy log result whose output drops any
// ERROR/FAIL line of the input is rejected and the payload passes through.
//
// The strategies are dispatched by content sniffing:
//   - json-fold: field-variance folding (lossless by construction; the
//     __acp_crush annotation vocabulary is documented in crush.ts).
//   - code-trim: structural comment/docstring/blank-run trimmer for Python and
//     JavaScript/TypeScript (lossy).
//   - log-select: build/test log condenser with the error/fail survival
//     invariant, warning dedupe, bounded stack traces and ±3 context (lossy).

const (
	crushMaxInputChars = 2_000_000
	crushMaxDepth      = 12
	crushMaxFolds      = 1000
	crushRunMin        = 4
	crushHoistMin      = 4
	crushCodeKeepRatio = 0.97
	crushKey           = "__acp_crush"
)

// CrushKind mirrors the CrushKind union.
type CrushKind string

const (
	CrushKindJSON CrushKind = "json"
	CrushKindCode CrushKind = "code"
	CrushKindLog  CrushKind = "log"
)

// CrushMeta mirrors CrushMeta (tool identity handed to every plugin run).
type CrushMeta struct {
	ToolName string
}

// CrushOutput mirrors CrushOutput.
type CrushOutput struct {
	Text     string
	Strategy string
	Lossy    bool
	Stats    map[string]any
}

// CrushPluginResult is the Go form of Omit<CrushOutput, "strategy">: what a
// plugin run returns. A nil pointer means pass-through.
type CrushPluginResult struct {
	Text  string
	Lossy bool
	Stats map[string]any
}

// CrushPluginDef mirrors CrushPluginDef. Run must be pure and deterministic.
type CrushPluginDef struct {
	ID    string
	Kinds []CrushKind
	Run   func(text string, meta CrushMeta) *CrushPluginResult
}

// CrushPluginInfo mirrors Pick<CrushPluginDef, "id" | "kinds">.
type CrushPluginInfo struct {
	ID    string      `json:"id"`
	Kinds []CrushKind `json:"kinds"`
}

// CrushOptions mirrors CrushOptions. MinReduction nil = DEFAULT minReduction;
// Plugins nil = every registered plugin in registry order.
type CrushOptions struct {
	MinReduction *float64
	CountTokens  TokenCountFn
	Meta         CrushMeta
	Plugins      []CrushPluginDef
}

// CrushDecisionKind mirrors CrushDecisionKind.
type CrushDecisionKind string

const (
	CrushDecisionSkip    CrushDecisionKind = "skip"
	CrushDecisionCrushed CrushDecisionKind = "crushed"
	CrushDecisionDistill CrushDecisionKind = "distill"
)

// CrushEvaluation mirrors CrushEvaluation.
type CrushEvaluation struct {
	Kind      CrushDecisionKind `json:"kind"`
	Text      string            `json:"text"`
	RawTokens int               `json:"rawTokens"`
	NewTokens *int              `json:"newTokens,omitempty"`
	Reduction *float64          `json:"reduction,omitempty"`
	Strategy  *string           `json:"strategy,omitempty"`
	Lossy     *bool             `json:"lossy,omitempty"`
}

// EvaluateCrushInput mirrors EvaluateCrushInput.
type EvaluateCrushInput struct {
	Text              string
	Absorb            AbsorbConfig
	Crush             CrushConfig
	TokenCount        int
	ModelContextLimit int
	Meta              CrushMeta
	CountTokens       TokenCountFn
}

// ClassifyCrushText mirrors ClassifyCrushText.
func ClassifyCrushText(text string) CrushKind {
	trimmed := trimJSSpace(text)
	if (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
		return CrushKindJSON
	}
	if detectLanguage(text) != nil {
		return CrushKindCode
	}
	return CrushKindLog
}

// crushText mirrors crushText: classify, then dispatch in order to the first
// kind-matched plugin that produces an accepted result. nil = pass-through.
func CrushText(text string, options CrushOptions) *CrushOutput {
	countTokens := options.CountTokens
	if countTokens == nil {
		countTokens = DefaultCountTokens
	}
	minReduction := DefaultCrushConfig.MinReduction
	if options.MinReduction != nil {
		minReduction = *options.MinReduction
	}
	if jsStringLength(text) == 0 || jsStringLength(text) > crushMaxInputChars {
		return nil
	}
	rawTokens := countTokens(text)
	if rawTokens <= 0 {
		return nil
	}
	kind := ClassifyCrushText(text)
	wanted := options.Plugins
	if wanted == nil {
		wanted = registeredCrushPlugins()
	}
	for _, plugin := range wanted {
		if !crushKindsInclude(plugin.Kinds, kind) {
			continue
		}
		res := safePluginRun(plugin, text, options.Meta)
		if res == nil || res.Text == "" || res.Text == text {
			continue
		}
		newTokens := countTokens(res.Text)
		reduction := float64(rawTokens-newTokens) / float64(rawTokens)
		if reduction < minReduction {
			continue
		}
		if kind == CrushKindLog && res.Lossy && !errorLinesSurvive(text, res.Text) {
			continue
		}
		out := &CrushOutput{Text: res.Text, Strategy: plugin.ID, Lossy: res.Lossy}
		if res.Stats != nil {
			out.Stats = res.Stats
		}
		return out
	}
	return nil
}

func crushKindsInclude(kinds []CrushKind, kind CrushKind) bool {
	for _, candidate := range kinds {
		if candidate == kind {
			return true
		}
	}
	return false
}

// safePluginRun mirrors the try/catch around plugin.run: a panicking host
// plugin fails open like any other anomaly instead of breaking the pipeline.
func safePluginRun(plugin CrushPluginDef, text string, meta CrushMeta) (result *CrushPluginResult) {
	defer func() {
		if recover() != nil {
			result = nil
		}
	}()
	if plugin.Run == nil {
		return nil
	}
	return plugin.Run(text, meta)
}

// --- json strategy --------------------------------------------------------

type foldStats struct {
	folds int
}

func isCrushPlainObject(value any) bool {
	_, ok := value.(*jsObject)
	return ok
}

func isJSONArray(value any) bool {
	_, ok := value.(*jsArray)
	return ok
}

// canonOf mirrors canonOf: a stable canonical string for a JSON value, with a
// per-call identity cache for container values.
func canonOf(value any, cache map[any]string) string {
	switch typed := value.(type) {
	case *jsObject:
		if hit, ok := cache[typed]; ok {
			return hit
		}
		entries := make([]string, 0, len(typed.keys))
		for _, key := range typed.keys {
			entries = append(entries, stringifyJSJSON(key)+":"+canonOf(typed.values[key], cache))
		}
		sort.Strings(entries)
		canonical := "{" + strings.Join(entries, ",") + "}"
		cache[typed] = canonical
		return canonical
	case *jsArray:
		if hit, ok := cache[typed]; ok {
			return hit
		}
		parts := make([]string, 0, len(typed.items))
		for _, item := range typed.items {
			parts = append(parts, canonOf(item, cache))
		}
		canonical := "[" + strings.Join(parts, ",") + "]"
		cache[typed] = canonical
		return canonical
	default:
		return stringifyJSJSON(value)
	}
}

// crushStrLen mirrors strLen: JavaScript string length of JSON.stringify(v).
func crushStrLen(value any) int {
	return jsStringLength(crushJSONString(value))
}

// jsArrayIndexKey reports whether a key is a JavaScript array-index property
// name ("0", "17", …), which Object.keys enumerates first in numeric order.
func jsArrayIndexKey(key string) (uint64, bool) {
	if key == "" {
		return 0, false
	}
	if len(key) > 1 && key[0] == '0' {
		return 0, false
	}
	number, err := strconv.ParseUint(key, 10, 64)
	if err != nil || number >= 4294967295 {
		return 0, false
	}
	return number, true
}

// crushOrderedKeys mirrors Object.keys: array-index keys ascending first, then
// the remaining keys in insertion order.
func crushOrderedKeys(object *jsObject) []string {
	indices := make([]string, 0)
	others := make([]string, 0, len(object.keys))
	for _, key := range object.keys {
		if _, ok := jsArrayIndexKey(key); ok {
			indices = append(indices, key)
		} else {
			others = append(others, key)
		}
	}
	sort.SliceStable(indices, func(a, b int) bool {
		left, _ := jsArrayIndexKey(indices[a])
		right, _ := jsArrayIndexKey(indices[b])
		return left < right
	})
	return append(indices, others...)
}

// crushJSONString renders the ordered JSON model exactly as JSON.stringify
// would, including JavaScript's array-index-first property order.
func crushJSONString(value any) string {
	var builder strings.Builder
	writeCrushJSONValue(&builder, value)
	return builder.String()
}

func writeCrushJSONValue(builder *strings.Builder, value any) {
	switch typed := value.(type) {
	case *jsObject:
		builder.WriteByte('{')
		for index, key := range crushOrderedKeys(typed) {
			if index > 0 {
				builder.WriteByte(',')
			}
			writeJSString(builder, key)
			builder.WriteByte(':')
			writeCrushJSONValue(builder, typed.values[key])
		}
		builder.WriteByte('}')
	case *jsArray:
		builder.WriteByte('[')
		for index, item := range typed.items {
			if index > 0 {
				builder.WriteByte(',')
			}
			writeCrushJSONValue(builder, item)
		}
		builder.WriteByte(']')
	default:
		builder.WriteString(stringifyJSJSON(value))
	}
}

func compactValue(value any, depth int, stats *foldStats, cache map[any]string) any {
	if depth > crushMaxDepth || stats.folds >= crushMaxFolds {
		return value
	}
	switch typed := value.(type) {
	case *jsArray:
		return compactArray(typed, depth, stats, cache)
	case *jsObject:
		changed := false
		out := newJSObject()
		for _, key := range typed.keys {
			original := typed.values[key]
			next := compactValue(original, depth+1, stats, cache)
			out.set(key, next)
			if !jsonValueSameReference(next, original) {
				changed = true
			}
		}
		if changed {
			return out
		}
		return value
	default:
		return value
	}
}

// jsonValueSameReference mirrors JS !== for the values compactValue returns:
// primitives are returned unchanged, containers by identity.
func jsonValueSameReference(next, original any) bool {
	switch original.(type) {
	case *jsObject, *jsArray:
		return next == original
	default:
		return true
	}
}

type foldCandidate struct {
	value  any
	length int
	folds  int
}

func compactArray(array *jsArray, depth int, stats *foldStats, cache map[any]string) any {
	n := len(array.items)
	if n < crushRunMin && n < crushHoistMin {
		items := make([]any, 0, n)
		for _, item := range array.items {
			items = append(items, compactValue(item, depth+1, stats, cache))
		}
		return &jsArray{items: items}
	}
	if stats.folds >= crushMaxFolds {
		return array
	}

	plainStats := &foldStats{}
	plainItems := make([]any, 0, n)
	for _, item := range array.items {
		plainItems = append(plainItems, compactValue(item, depth+1, plainStats, cache))
	}
	plain := &jsArray{items: plainItems}
	winner := any(plain)
	winnerLength := crushStrLen(plain)
	winnerFolds := plainStats.folds

	if n >= crushRunMin {
		if candidate := buildRunFold(array, depth, cache); candidate != nil && candidate.length < winnerLength {
			winner = candidate.value
			winnerLength = candidate.length
			winnerFolds = candidate.folds
		}
	}
	if n >= crushHoistMin && allPlainObjects(array.items) {
		if candidate := buildConstHoist(array, depth, cache); candidate != nil && candidate.length < winnerLength {
			winner = candidate.value
			winnerLength = candidate.length
			winnerFolds = candidate.folds
		}
	}
	stats.folds += winnerFolds
	return winner
}

func allPlainObjects(items []any) bool {
	for _, item := range items {
		if !isCrushPlainObject(item) {
			return false
		}
	}
	return true
}

func isRunMarker(value any) bool {
	object, ok := value.(*jsObject)
	if !ok {
		return false
	}
	marker, ok := object.get(crushKey)
	if !ok {
		return false
	}
	return marker == "identical-run"
}

func buildRunFold(array *jsArray, depth int, cache map[any]string) *foldCandidate {
	n := len(array.items)
	canon := make([]string, n)
	for i, item := range array.items {
		canon[i] = canonOf(item, cache)
	}
	segs := make([]any, 0, n)
	runs := 0
	i := 0
	for i < n {
		j := i
		for j+1 < n && canon[j+1] == canon[i] {
			j++
		}
		runLength := j - i + 1
		if runLength >= crushRunMin {
			marker := newJSObject()
			marker.set(crushKey, "identical-run")
			marker.set("count", float64(runLength))
			marker.set("item", array.items[i])
			segs = append(segs, marker)
			runs++
		} else {
			for k := i; k <= j; k++ {
				segs = append(segs, array.items[k])
			}
		}
		i = j + 1
	}
	if runs == 0 {
		return nil
	}
	inner := &foldStats{}
	final := make([]any, 0, len(segs))
	for _, seg := range segs {
		if marker, ok := seg.(*jsObject); ok && isRunMarker(marker) {
			clone := marker.clone()
			item, _ := clone.get("item")
			clone.set("item", compactValue(item, depth+1, inner, cache))
			final = append(final, clone)
			continue
		}
		final = append(final, compactValue(seg, depth+1, inner, cache))
	}
	value := &jsArray{items: final}
	return &foldCandidate{value: value, length: crushStrLen(value), folds: runs + inner.folds}
}

func buildConstHoist(array *jsArray, depth int, cache map[any]string) *foldCandidate {
	n := len(array.items)
	keys := make([]string, 0)
	seen := make(map[string]struct{})
	for _, item := range array.items {
		object := item.(*jsObject)
		for _, key := range crushOrderedKeys(object) {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	if n == 0 {
		return nil
	}
	first := array.items[0].(*jsObject)
	constKeys := make([]string, 0)
	for _, key := range keys {
		// A key absent from row 0 must not be hoisted: canonOf(undefined) ===
		// canonOf(null), so "absent in row 0, null elsewhere" would pass the
		// const check, then JSON.stringify drops the undefined constObj value
		// and the field vanishes from every decoded row (losslessness
		// violation).
		if _, present := first.get(key); !present {
			continue
		}
		constant := true
		c0 := canonOf(first.values[key], cache)
		for i := 1; i < n; i++ {
			row := array.items[i].(*jsObject)
			value, present := row.get(key)
			if !present || canonOf(value, cache) != c0 {
				constant = false
				break
			}
		}
		if constant {
			constKeys = append(constKeys, key)
		}
	}
	if len(constKeys) == 0 {
		return nil
	}
	constSet := make(map[string]struct{}, len(constKeys))
	for _, key := range constKeys {
		constSet[key] = struct{}{}
	}
	constObj := newJSObject()
	for _, key := range constKeys {
		constObj.set(key, first.values[key])
	}
	items := make([]any, 0, n)
	hasVarying := false
	for _, item := range array.items {
		object := item.(*jsObject)
		out := newJSObject()
		for _, key := range crushOrderedKeys(object) {
			if _, isConst := constSet[key]; isConst {
				continue
			}
			out.set(key, object.values[key])
		}
		if out.size() > 0 {
			hasVarying = true
		}
		items = append(items, out)
	}
	inner := &foldStats{}
	env := newJSObject()
	env.set(crushKey, "rows")
	env.set("rows", float64(n))
	env.set("const", compactValue(constObj, depth+1, inner, cache))
	if hasVarying {
		compacted := make([]any, 0, len(items))
		for _, item := range items {
			compacted = append(compacted, compactValue(item, depth+1, inner, cache))
		}
		env.set("items", &jsArray{items: compacted})
	}
	length := crushStrLen(env)
	if length >= crushStrLen(array) {
		return nil
	}
	return &foldCandidate{value: env, length: length, folds: 1 + inner.folds}
}

// crushJSON mirrors crushJson: fold a JSON payload, returning nil when nothing
// folded or the folded form is not strictly smaller.
func CrushJSON(text string) *string {
	parsed, ok := parseJSJSON(text)
	if !ok {
		return nil
	}
	cache := make(map[any]string)
	stats := &foldStats{}
	out := compactValue(parsed, 0, stats, cache)
	if stats.folds == 0 {
		return nil
	}
	s := crushJSONString(out)
	if jsStringLength(s) < jsStringLength(text) {
		return &s
	}
	return nil
}

func (object *jsObject) size() int {
	return len(object.keys)
}

// --- code strategy --------------------------------------------------------

type crushLang string

const (
	crushLangPython crushLang = "python"
	crushLangJS     crushLang = "js"
)

const (
	jsSpaceClass = `[\t\n\v\f\r \x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`
	jsDotClass   = `[^\n\r\x{2028}\x{2029}]`
)

var (
	crushPyShebang     = regexp.MustCompile(`^` + jsSpaceClass + `*#!` + jsDotClass + `*python`)
	crushPyDef         = regexp.MustCompile(`^` + jsSpaceClass + `*(async` + jsSpaceClass + `+)?def` + jsSpaceClass + `+\w`)
	crushPyClass       = regexp.MustCompile(`^` + jsSpaceClass + `*class` + jsSpaceClass + `+\w`)
	crushJsFromQuote   = regexp.MustCompile(`\bfrom` + jsSpaceClass + `+['"]`)
	crushJsImportQuote = regexp.MustCompile(`^` + jsSpaceClass + `*import` + jsSpaceClass + `+['"]`)
	crushPyImport      = regexp.MustCompile(`^` + jsSpaceClass + `*(import|from)` + jsSpaceClass + `+[A-Za-z_]\w*`)
	crushJsDecl        = regexp.MustCompile(`^` + jsSpaceClass + `*(function\b|const` + jsSpaceClass + `|let` + jsSpaceClass + `|var` + jsSpaceClass + `)`)
	crushJsArrow       = regexp.MustCompile(`=>`)
	crushJsKeyword     = regexp.MustCompile(`^` + jsSpaceClass + `*(public|private|protected|static|final|void|return)\b`)
	crushJsSemicolon   = regexp.MustCompile(`;` + jsSpaceClass + `*$`)
	crushPySelf        = regexp.MustCompile(`\bself\.`)
	crushPyKeyword     = regexp.MustCompile(`^` + jsSpaceClass + `*(elif|except|yield)\b`)
	crushJsRuntime     = regexp.MustCompile(`\bconsole\.log\b|\brequire` + jsSpaceClass + `*\(|module\.exports|\bawait` + jsSpaceClass + `+`)
	crushPyTripleStart = regexp.MustCompile(`^` + jsSpaceClass + `*("""|''')`)
)

// detectLanguage mirrors detectLanguage: score the first 300 lines and accept
// a language only with a 1.5x margin over the other.
func detectLanguage(text string) *crushLang {
	lines := jsLines(text)
	if len(lines) > 300 {
		lines = lines[:300]
	}
	py := 0
	js := 0
	for _, line := range lines {
		if crushPyShebang.MatchString(line) {
			py += 4
		}
		if crushPyDef.MatchString(line) || crushPyClass.MatchString(line) {
			py += 2
		}
		if crushJsFromQuote.MatchString(line) || crushJsImportQuote.MatchString(line) {
			js += 2
		} else if crushPyImport.MatchString(line) {
			py++
		}
		if crushJsDecl.MatchString(line) {
			js += 2
		}
		if crushJsArrow.MatchString(line) {
			js++
		}
		if crushJsKeyword.MatchString(line) {
			js++
		}
		if crushJsSemicolon.MatchString(line) && len(trimJSSpace(line)) > 0 {
			js++
		}
		if crushPySelf.MatchString(line) || crushPyKeyword.MatchString(line) {
			py++
		}
		if crushJsRuntime.MatchString(line) {
			js++
		}
	}
	const margin = 1.5
	if py >= 3 && float64(py) > float64(js)*margin {
		lang := crushLangPython
		return &lang
	}
	if js >= 4 && float64(js) > float64(py)*margin {
		lang := crushLangJS
		return &lang
	}
	return nil
}

func pluralLines(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

func finalizeTrimmed(original string, emitted []string) *string {
	if len(emitted) >= len(jsLines(original)) {
		return nil
	}
	out := strings.Join(emitted, "\n")
	if strings.HasSuffix(original, "\n") {
		out += "\n"
	}
	if float64(jsStringLength(out)) < float64(jsStringLength(original))*crushCodeKeepRatio {
		return &out
	}
	return nil
}

func trimPython(text string) *string {
	lines := jsLines(text)
	emitted := make([]string, 0, len(lines))
	pending := 0
	flush := func() {
		if pending > 0 {
			emitted = append(emitted, "# [acp-crush: elided "+strconv.Itoa(pending)+" line"+pluralLines(pending)+"]")
			pending = 0
		}
	}
	state := "code"
	quote := ""
	isDocstring := false
	blankRun := 0
	atModuleStart := true
	pendingDefClass := false
	docstringSlot := false
	classifySig := func(codePart string) {
		t := trimJSSpace(codePart)
		if crushPyDef.MatchString(t) || crushPyClass.MatchString(t) {
			pendingDefClass = true
		}
		if strings.HasSuffix(t, ":") {
			docstringSlot = pendingDefClass
			pendingDefClass = false
		} else if len(t) > 0 && !strings.HasPrefix(t, "@") {
			docstringSlot = false
		}
		atModuleStart = false
	}

	for li := 0; li < len(lines); li++ {
		line := lines[li]
		if state == "triple" {
			close := findTripleClose(line, quote)
			if close == -1 {
				if isDocstring {
					pending++
				} else {
					emitted = append(emitted, line)
				}
				continue
			}
			state = "code"
			rest := trimJSSpace(line[close+3:])
			if len(rest) > 0 {
				flush()
				emitted = append(emitted, line)
				classifySig(rest)
			} else {
				if isDocstring {
					pending++
				} else {
					emitted = append(emitted, line)
				}
			}
			isDocstring = false
			docstringSlot = false
			pendingDefClass = false
			atModuleStart = false
			blankRun = 0
			continue
		}
		if len(trimJSSpace(line)) == 0 {
			blankRun++
			if blankRun >= 3 {
				flush()
				emitted = append(emitted, "")
				blankRun = 1
			}
			continue
		}
		if li == 0 && strings.HasPrefix(line, "#!") {
			flush()
			emitted = append(emitted, line)
			blankRun = 0
			continue
		}
		if match := crushPyTripleStart.FindStringSubmatch(line); match != nil {
			flush()
			// The regex's leading whitespace must not be used as the triple's
			// start: line.indexOf(q) locates the triple itself.
			q := match[1]
			opensHere := strings.Index(line, q)
			closeOnSameLine := findTripleClose(line[opensHere+3:], q)
			if closeOnSameLine != -1 {
				restAfter := trimJSSpace(line[opensHere+3+closeOnSameLine+3:])
				if len(restAfter) > 0 {
					emitted = append(emitted, line)
					classifySig(restAfter)
				} else if atModuleStart || docstringSlot {
					pending++
					atModuleStart = false
					docstringSlot = false
					pendingDefClass = false
				} else {
					emitted = append(emitted, line)
				}
				blankRun = 0
				continue
			}
			state = "triple"
			quote = q
			isDocstring = atModuleStart || docstringSlot
			atModuleStart = false
			docstringSlot = false
			if !isDocstring {
				emitted = append(emitted, line)
			}
			blankRun = 0
			continue
		}
		probe := findCommentOrTriple(line)
		if probe.kind == "comment-full" {
			pending++
			continue
		}
		if probe.kind == "triple-mid" {
			flush()
			state = "triple"
			quote = probe.quote
			isDocstring = false
			emitted = append(emitted, line)
			classifySig(line[:probe.idx])
			blankRun = 0
			continue
		}
		flush()
		emitted = append(emitted, line)
		classifySig(line)
		blankRun = 0
	}
	if state == "triple" {
		return nil
	}
	flush()
	return finalizeTrimmed(text, emitted)
}

func findTripleClose(line string, quote string) int {
	i := 0
	for i < len(line) {
		if line[i] == '\\' {
			i += 2
			continue
		}
		if strings.HasPrefix(line[i:], quote) {
			return i
		}
		i++
	}
	return -1
}

type commentProbe struct {
	kind  string
	idx   int
	quote string
}

// findCommentOrTriple mirrors findCommentOrTriple, including its exact
// string-state machine (a closing quote is re-read as an opening quote, which
// is how upstream behaves).
func findCommentOrTriple(line string) commentProbe {
	var inStr byte
	i := 0
	for i < len(line) {
		c := line[i]
		if inStr != 0 {
			if c == '\\' {
				i += 2
			} else if c == inStr {
				inStr = 0
			} else {
				i++
			}
			continue
		}
		if c == '\'' || c == '"' {
			inStr = c
			i++
			continue
		}
		if c == '#' {
			kind := "none"
			if len(trimJSSpace(line[:i])) == 0 {
				kind = "comment-full"
			}
			return commentProbe{kind: kind, idx: i}
		}
		if strings.HasPrefix(line[i:], `"""`) || strings.HasPrefix(line[i:], "'''") {
			return commentProbe{kind: "triple-mid", idx: i, quote: line[i : i+3]}
		}
		i++
	}
	return commentProbe{kind: "none", idx: -1}
}

type tmplState struct {
	mode  string // "tpl" | "expr" | "str"
	quote byte
	depth int
}

type templateScan struct {
	tmplState
	closed   bool
	bail     bool
	consumed int
}

// scanTemplateRest mirrors scanTemplateRest.
func scanTemplateRest(line string, from int, st tmplState) templateScan {
	mode := st.mode
	quote := st.quote
	depth := st.depth
	i := from
	for i < len(line) {
		c := line[i]
		if mode == "str" {
			if c == '\\' {
				i += 2
			} else if c == quote {
				mode = "expr"
			} else {
				i++
			}
			continue
		}
		if mode == "expr" {
			if c == '\'' || c == '"' {
				quote = c
				mode = "str"
				i++
				continue
			}
			if c == '`' {
				return templateScan{tmplState: tmplState{mode: mode, quote: quote, depth: depth}, bail: true}
			}
			if c == '{' {
				depth++
			} else if c == '}' {
				depth--
				if depth == 0 {
					mode = "tpl"
				}
			}
			i++
			continue
		}
		if c == '\\' {
			i += 2
			continue
		}
		if c == '`' {
			return templateScan{
				tmplState: tmplState{mode: "tpl"},
				closed:    true,
				consumed:  i - from + 1,
			}
		}
		if c == '$' && i+1 < len(line) && line[i+1] == '{' {
			mode = "expr"
			depth = 1
			i += 2
			continue
		}
		i++
	}
	return templateScan{tmplState: tmplState{mode: mode, quote: quote, depth: depth}}
}

type jsLineKind string

const (
	jsLineCode          jsLineKind = "code"
	jsLineCommentFull   jsLineKind = "comment-full"
	jsLineBlockOpenOnly jsLineKind = "block-open-only"
	jsLineBlockOpenMid  jsLineKind = "block-open-mid"
	jsLineTemplateOpen  jsLineKind = "template-open"
)

var jsIdentifierChar = regexp.MustCompile(`[A-Za-z0-9_]`)

// regexAllowedAfter mirrors regexAllowedAfter.
func regexAllowedAfter(prev byte, hasPrev bool) bool {
	if !hasPrev {
		return true
	}
	if jsIdentifierChar.Match([]byte{prev}) {
		return false
	}
	return !strings.ContainsRune(".'\"`)]", rune(prev))
}

func prevSigChar(line string, i int) (byte, bool) {
	for j := i - 1; j >= 0; j-- {
		c := line[j]
		if c == ' ' || c == '\t' {
			continue
		}
		return c, true
	}
	return 0, false
}

// scanRegexLiteral mirrors scanRegexLiteral.
func scanRegexLiteral(line string, i int) *int {
	j := i + 1
	inClass := false
	for j < len(line) {
		c := line[j]
		if c == '\\' {
			j += 2
			continue
		}
		if inClass {
			if c == ']' {
				inClass = false
			}
		} else if c == '[' {
			inClass = true
		} else if c == '/' {
			f := j + 1
			for f < len(line) && isASCIILetter(line[f]) {
				f++
			}
			value := f
			return &value
		}
		j++
	}
	return nil
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

type jsLineScan struct {
	kind jsLineKind
	tmpl tmplState
	bail bool
}

// scanJsCodeLine mirrors scanJsCodeLine.
func scanJsCodeLine(line string) jsLineScan {
	var inStr byte
	i := 0
	for i < len(line) {
		c := line[i]
		if inStr != 0 {
			if c == '\\' {
				i += 2
			} else if c == inStr {
				inStr = 0
			} else {
				i++
			}
			continue
		}
		if c == '\'' || c == '"' {
			inStr = c
			i++
			continue
		}
		if c == '`' {
			r := scanTemplateRest(line, i, tmplState{mode: "tpl"})
			if r.bail {
				return jsLineScan{kind: jsLineCode, bail: true}
			}
			if !r.closed {
				return jsLineScan{kind: jsLineTemplateOpen, tmpl: r.tmplState}
			}
			i += r.consumed
			continue
		}
		if c == '/' {
			var next byte
			hasNext := i+1 < len(line)
			if hasNext {
				next = line[i+1]
			}
			if hasNext && next == '/' {
				kind := jsLineCode
				if len(trimJSSpace(line[:i])) == 0 {
					kind = jsLineCommentFull
				}
				return jsLineScan{kind: kind}
			}
			if !hasNext || next != '*' {
				// A regex pattern may not start with `*`, so `/*` is
				// unambiguously a comment open. Other `/` where an expression
				// is expected may start a regex literal.
				prev, hasPrev := prevSigChar(line, i)
				if regexAllowedAfter(prev, hasPrev) {
					if end := scanRegexLiteral(line, i); end != nil {
						i = *end
						continue
					}
				}
				i++
				continue
			}
			close := strings.Index(line[i+2:], "*/")
			if close >= 0 {
				close += i + 2
			}
			before := len(trimJSSpace(line[:i])) > 0
			if close == -1 {
				if before {
					return jsLineScan{kind: jsLineBlockOpenMid}
				}
				return jsLineScan{kind: jsLineBlockOpenOnly}
			}
			rest := trimJSSpace(line[close+2:])
			if len(rest) == 0 {
				if before {
					return jsLineScan{kind: jsLineCode}
				}
				return jsLineScan{kind: jsLineCommentFull}
			}
			i = close + 2
			continue
		}
		i++
	}
	return jsLineScan{kind: jsLineCode}
}

func trimJSAndTS(text string) *string {
	lines := jsLines(text)
	emitted := make([]string, 0, len(lines))
	pending := 0
	flush := func() {
		if pending > 0 {
			emitted = append(emitted, "// [acp-crush: elided "+strconv.Itoa(pending)+" line"+pluralLines(pending)+"]")
			pending = 0
		}
	}
	state := "code"
	tmpl := tmplState{mode: "tpl"}
	blankRun := 0

	for _, line := range lines {
		if state == "block" {
			close := strings.Index(line, "*/")
			if close == -1 {
				pending++
				continue
			}
			state = "code"
			if len(trimJSSpace(line[close+2:])) == 0 {
				pending++
			} else {
				flush()
				emitted = append(emitted, line)
			}
			blankRun = 0
			continue
		}
		if state == "template" {
			r := scanTemplateRest(line, 0, tmpl)
			if r.bail {
				return nil
			}
			tmpl = r.tmplState
			if r.closed {
				state = "code"
			}
			emitted = append(emitted, line)
			blankRun = 0
			continue
		}
		if len(trimJSSpace(line)) == 0 {
			blankRun++
			if blankRun >= 3 {
				flush()
				emitted = append(emitted, "")
				blankRun = 1
			}
			continue
		}
		scan := scanJsCodeLine(line)
		if scan.bail {
			return nil
		}
		switch scan.kind {
		case jsLineCommentFull:
			pending++
			continue
		case jsLineBlockOpenOnly:
			pending++
			state = "block"
			continue
		case jsLineBlockOpenMid:
			flush()
			state = "block"
			emitted = append(emitted, line)
			blankRun = 0
			continue
		case jsLineTemplateOpen:
			flush()
			state = "template"
			tmpl = scan.tmpl
			emitted = append(emitted, line)
			blankRun = 0
			continue
		}
		flush()
		emitted = append(emitted, line)
		blankRun = 0
	}
	if state != "code" {
		return nil
	}
	flush()
	return finalizeTrimmed(text, emitted)
}

// crushCode mirrors crushCode.
func CrushCode(text string) *string {
	lang := detectLanguage(text)
	if lang == nil {
		return nil
	}
	if *lang == crushLangPython {
		return trimPython(text)
	}
	return trimJSAndTS(text)
}

// --- log strategy ---------------------------------------------------------

const (
	logMinLines        = 50
	logMaxTotalLines   = 100
	logMaxErrors       = 20
	logErrorContext    = 3
	logMaxWarnings     = 5
	logMaxStackTraces  = 3
	logStackMaxLines   = 20
	logTraceHeadFrames = 3
	logTraceAppFrames  = 5
	logClassifiedGate  = 5
	logSummaryGate     = 3
)

type logLevelName string

const (
	logLevelError   logLevelName = "error"
	logLevelFail    logLevelName = "fail"
	logLevelWarn    logLevelName = "warn"
	logLevelInfo    logLevelName = "info"
	logLevelDebug   logLevelName = "debug"
	logLevelTrace   logLevelName = "trace"
	logLevelUnknown logLevelName = "unknown"
)

var logLevelPatterns = []struct {
	level logLevelName
	re    *regexp.Regexp
}{
	{logLevelError, regexp.MustCompile(`(?i)\b(ERROR|FATAL|CRITICAL)\b`)},
	{logLevelFail, regexp.MustCompile(`(?i)\b(FAIL|FAILED)\b`)},
	{logLevelWarn, regexp.MustCompile(`(?i)\b(WARN|WARNING)\b`)},
	{logLevelInfo, regexp.MustCompile(`(?i)\bINFO\b`)},
	{logLevelDebug, regexp.MustCompile(`(?i)\bDEBUG\b`)},
	{logLevelTrace, regexp.MustCompile(`(?i)\bTRACE\b`)},
}

// logLine mirrors the internal LogLine record.
type logLine struct {
	I         int
	Content   string
	Level     logLevelName
	IsStack   bool
	IsSummary bool
	Score     float64
}

func classifyLevel(line string) logLevelName {
	for _, pattern := range logLevelPatterns {
		if pattern.re.MatchString(line) {
			return pattern.level
		}
	}
	return logLevelUnknown
}

func isDigitByte(c byte) bool {
	return c >= '0' && c <= '9'
}

func isASCIIAlnum(c byte) bool {
	return isDigitByte(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isLogSummaryLine(line string) bool {
	if strings.HasPrefix(line, "===") || strings.HasPrefix(line, "---") {
		return true
	}
	d := 0
	for d < len(line) && isDigitByte(line[d]) {
		d++
	}
	if d > 0 && d < len(line) && line[d] == ' ' {
		rest := line[d+1:]
		if strings.HasPrefix(rest, "passed") || strings.HasPrefix(rest, "failed") ||
			strings.HasPrefix(rest, "skipped") || strings.HasPrefix(rest, "error") ||
			strings.HasPrefix(rest, "warning") {
			return true
		}
	}
	for _, prefix := range []string{"Test ", "Tests ", "Tests:", "Test:", "Suite ", "Suites ", "Suites:", "Suite:"} {
		if strings.HasPrefix(line, prefix) {
			for _, r := range line[len(prefix):] {
				if isJSSpaceRune(r) {
					continue
				}
				if r >= '0' && r <= '9' {
					return true
				}
				break
			}
		}
	}
	if strings.HasPrefix(line, "TOTAL") || strings.HasPrefix(line, "Total") || strings.HasPrefix(line, "Summary") {
		return true
	}
	for _, prefix := range []string{"Build", "Compile", "Test"} {
		if strings.HasPrefix(line, prefix) &&
			(strings.Contains(line, "succeeded") || strings.Contains(line, "failed") || strings.Contains(line, "complete")) {
			return true
		}
	}
	return false
}

func hasLineColSuffix(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] != ':' || !isDigitByte(s[i+1]) {
			continue
		}
		j := i + 1
		for j < len(s) && isDigitByte(s[j]) {
			j++
		}
		if j+1 < len(s) && s[j] == ':' && isDigitByte(s[j+1]) {
			return true
		}
	}
	return false
}

type traceFlavor string

const (
	traceFlavorPython        traceFlavor = "py"
	traceFlavorJS            traceFlavor = "js"
	traceFlavorJava          traceFlavor = "java"
	traceFlavorDotnet        traceFlavor = "dotnet"
	traceFlavorRustError     traceFlavor = "rust-error"
	traceFlavorRustBacktrace traceFlavor = "rust-backtrace"
	traceFlavorGoPanic       traceFlavor = "go-panic"
)

func isPythonFileFrame(s string) bool {
	return strings.HasPrefix(s, `File "`) && strings.Contains(s, `", line `) && len(s) > 0 && isDigitByte(s[len(s)-1])
}

func isJSAtFrame(s string) bool {
	return strings.HasPrefix(s, "at ") && strings.Contains(s, "(") && strings.Contains(s, ")") && hasLineColSuffix(s)
}

func isJavaAtFrame(s string) bool {
	if !strings.HasPrefix(s, "at ") || !strings.Contains(s, "(") {
		return false
	}
	open := strings.Index(s, "(")
	if open < 3 {
		return false
	}
	body := s[3:open]
	if len(body) == 0 {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !(isASCIIAlnum(c) || c == '.' || c == '_' || c == '$' || c == '/') {
			return false
		}
	}
	return true
}

func isRustPanicOpener(s string) bool {
	return strings.HasPrefix(s, "thread '") && strings.Contains(s, "panicked at")
}

func isGoroutineHeader(line string) bool {
	if !strings.HasPrefix(line, "goroutine ") {
		return false
	}
	rest := line[10:]
	d := 0
	for d < len(rest) && isDigitByte(rest[d]) {
		d++
	}
	return d > 0 && strings.HasPrefix(rest[d:], " [")
}

func isGoPanicOpener(line string) bool {
	return strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ") || isGoroutineHeader(line)
}

func isGoFileFrame(line string) bool {
	return strings.HasPrefix(line, "\t") && strings.Contains(line, ".go:") && strings.Contains(line, " +0x")
}

func isGoCallFrame(line string) bool {
	if strings.HasPrefix(line, "created by ") {
		return true
	}
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || !strings.HasSuffix(line, ")") {
		return false
	}
	open := strings.Index(line, "(")
	if open == -1 {
		return false
	}
	symbol := line[:open]
	if len(symbol) == 0 || !strings.Contains(symbol, ".") {
		return false
	}
	for i := 0; i < len(symbol); i++ {
		c := symbol[i]
		if !(isASCIIAlnum(c) || c == '.' || c == '_' || c == '/' || c == '*') {
			return false
		}
	}
	return true
}

func isDotnetFrame(s string) bool {
	return strings.HasPrefix(s, "at ") && strings.Contains(s, ") in ") && strings.Contains(s, ":line ")
}

func isDotnetExceptionHead(trimmed string) bool {
	colon := strings.Index(trimmed, ":")
	if colon == -1 {
		return false
	}
	head := trimmed[:colon]
	if !strings.HasSuffix(head, "Exception") || !strings.Contains(head, ".") {
		return false
	}
	for i := 0; i < len(head); i++ {
		c := head[i]
		if !(isASCIIAlnum(c) || c == '.' || c == '_' || c == '`' || c == '+') {
			return false
		}
	}
	return true
}

func isRustBacktraceFrame(s string) bool {
	t := strings.TrimLeftFunc(s, isJSSpaceRune)
	i := 0
	for i < len(t) && isDigitByte(t[i]) {
		i++
	}
	if i == 0 || i >= len(t) || t[i] != ':' {
		return false
	}
	i++
	for i < len(t) && t[i] == ' ' {
		i++
	}
	rest := t[i:]
	if !strings.HasPrefix(rest, "0x") {
		return false
	}
	h := 0
	for _, c := range []byte(rest[2:]) {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			h++
		} else {
			break
		}
	}
	return h > 0
}

func isJavaMoreSummary(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "... ") {
		return false
	}
	rest := trimmed[4:]
	d := 0
	for d < len(rest) && isDigitByte(rest[d]) {
		d++
	}
	return d > 0 && len(trimJSSpace(rest[d:])) == 0
}

func traceFlavorFor(line string) *traceFlavor {
	t := strings.TrimLeftFunc(line, isJSSpaceRune)
	flavor := func(value traceFlavor) *traceFlavor { return &value }
	if strings.HasPrefix(t, "Traceback (most recent call last)") || isPythonFileFrame(t) {
		return flavor(traceFlavorPython)
	}
	// Before js/java: .NET `at Ns.Class.Method(...) in File.cs:line N` also
	// satisfies the Java `at <dotted>(` shape.
	if strings.HasPrefix(t, "Unhandled exception.") || isDotnetFrame(t) {
		return flavor(traceFlavorDotnet)
	}
	if isJSAtFrame(t) {
		return flavor(traceFlavorJS)
	}
	if isJavaAtFrame(t) {
		return flavor(traceFlavorJava)
	}
	if strings.HasPrefix(t, "--> ") && hasLineColSuffix(t) {
		return flavor(traceFlavorRustError)
	}
	if isRustPanicOpener(t) || strings.HasPrefix(t, "stack backtrace:") || isRustBacktraceFrame(line) {
		return flavor(traceFlavorRustBacktrace)
	}
	if isGoPanicOpener(line) {
		return flavor(traceFlavorGoPanic)
	}
	return nil
}

func traceTerminates(flavor traceFlavor, line string, linesSoFar int) bool {
	t := strings.TrimLeftFunc(line, isJSSpaceRune)
	switch flavor {
	case traceFlavorPython:
		indentedOrBlank := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || len(line) == 0
		continuation := strings.HasPrefix(t, "Traceback") || strings.HasPrefix(t, "File ") ||
			strings.HasPrefix(t, "During handling") || strings.HasPrefix(t, "The above exception")
		if indentedOrBlank || continuation {
			return false
		}
		return !(len(t) > 0 && t[0] >= 'A' && t[0] <= 'Z')
	case traceFlavorJS:
		return !strings.HasPrefix(t, "at ") && len(line) != 0
	case traceFlavorJava:
		chain := strings.HasPrefix(t, "Caused by:") || strings.HasPrefix(t, "Suppressed:") || isJavaMoreSummary(t)
		return !strings.HasPrefix(t, "at ") && !chain && len(line) != 0
	case traceFlavorDotnet:
		if len(line) == 0 {
			return false
		}
		continues := strings.HasPrefix(t, "at ") || strings.HasPrefix(t, "--->") ||
			strings.HasPrefix(t, "--- End of") || isDotnetExceptionHead(t)
		return !continues
	case traceFlavorRustError:
		return !strings.HasPrefix(t, "--> ") && len(line) != 0
	case traceFlavorRustBacktrace:
		if len(line) == 0 || linesSoFar == 1 {
			return false
		}
		isFrame := len(t) > 0 && isDigitByte(t[0])
		continuation := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") ||
			strings.HasPrefix(t, "stack backtrace:") || strings.HasPrefix(t, "note: run with")
		return !isFrame && !continuation
	case traceFlavorGoPanic:
		if len(line) == 0 {
			return false
		}
		continues := strings.HasPrefix(line, "\t") || isGoroutineHeader(line) || isGoCallFrame(line) ||
			strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ") ||
			strings.HasPrefix(line, "[signal ")
		return !continues
	}
	return false
}

func scoreLogLine(line *logLine) float64 {
	var base float64
	switch line.Level {
	case logLevelError, logLevelFail:
		base = 1.0
	case logLevelWarn:
		base = 0.5
	case logLevelInfo, logLevelUnknown:
		base = 0.1
	case logLevelDebug:
		base = 0.05
	default:
		base = 0.02
	}
	score := base
	if line.IsStack {
		score += 0.3
	}
	if line.IsSummary {
		score += 0.4
	}
	if score > 1.0 {
		return 1.0
	}
	return score
}

func parseLogLines(lines []string) []*logLine {
	out := make([]*logLine, len(lines))
	active := traceFlavor("")
	hasActive := false
	traceLines := 0
	for i, line := range lines {
		entry := &logLine{
			I:         i,
			Content:   line,
			Level:     classifyLevel(line),
			IsSummary: isLogSummaryLine(line),
		}
		if hasActive {
			flavor := active
			if traceLines >= logStackMaxLines || traceTerminates(flavor, line, traceLines) {
				capHit := traceLines >= logStackMaxLines
				hasActive = false
				traceLines = 0
				if nf := traceFlavorFor(line); nf != nil {
					active = *nf
					hasActive = true
					traceLines = 1
					entry.IsStack = true
				} else if capHit && !traceTerminates(flavor, line, 2) {
					// A capped trace does not end at its own cap line: chained
					// traces reopen on the same line.
					active = flavor
					hasActive = true
					traceLines = 1
					entry.IsStack = true
				}
			} else {
				entry.IsStack = true
				traceLines++
			}
		} else {
			if f := traceFlavorFor(line); f != nil {
				active = *f
				hasActive = true
				traceLines = 1
				entry.IsStack = true
			}
		}
		entry.Score = scoreLogLine(entry)
		out[i] = entry
	}
	return out
}

func selectWithFirstLast(arr []*logLine, maxCount int) []*logLine {
	if len(arr) <= maxCount {
		return append([]*logLine(nil), arr...)
	}
	out := make([]*logLine, 0, maxCount)
	seen := make(map[int]struct{})
	push := func(line *logLine) {
		if _, exists := seen[line.I]; exists {
			return
		}
		seen[line.I] = struct{}{}
		out = append(out, line)
	}
	push(arr[0])
	push(arr[len(arr)-1])
	if len(out) < maxCount {
		byScore := append([]*logLine(nil), arr...)
		sort.SliceStable(byScore, func(a, b int) bool {
			if byScore[a].Score != byScore[b].Score {
				return byScore[a].Score > byScore[b].Score
			}
			return byScore[a].I < byScore[b].I
		})
		for _, line := range byScore {
			if _, exists := seen[line.I]; exists {
				continue
			}
			push(line)
			if len(out) >= maxCount {
				break
			}
		}
	}
	return out
}

var (
	dedupeDigits = regexp.MustCompile(`\d+`)
	dedupeAddr   = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	dedupePath   = regexp.MustCompile(`/[\w/]+/`)
)

// normalizeForDedupe mirrors normalizeForDedupe.
func normalizeForDedupe(content string) string {
	splitAt := len(content)
	for i := 0; i < len(content); i++ {
		if content[i] == ':' || content[i] == '=' {
			splitAt = i
			break
		}
	}
	suffix := content[splitAt:]
	suffix = dedupeDigits.ReplaceAllString(suffix, "N")
	suffix = dedupeAddr.ReplaceAllString(suffix, "ADDR")
	suffix = dedupePath.ReplaceAllString(suffix, "/PATH/")
	return content[:splitAt] + suffix
}

var (
	runtimeFramePrefixes = []string{
		"at java.", "at jdk.", "at sun.", "at javax.", "at scala.", "at System.",
		"at Microsoft.", "runtime.", "created by runtime.",
	}
	runtimeFrameMarkers = []string{
		"site-packages/", "/usr/lib/python", "lib/python3.", "node:internal/",
		"node_modules/", "(internal/", "core::", "std::", "alloc::",
		"rust_begin_unwind", "__rust_", "/rustc/", "/usr/local/go/src/",
		"/libexec/src/runtime/",
	}
)

func isFrameLine(content string) bool {
	t := strings.TrimLeftFunc(content, isJSSpaceRune)
	return strings.HasPrefix(t, "at ") ||
		(strings.HasPrefix(t, `File "`) && strings.Contains(t, `", line `)) ||
		isRustBacktraceFrame(content) || isGoFileFrame(content) || isGoCallFrame(content)
}

func isChainHeadLine(content string) bool {
	t := strings.TrimLeftFunc(content, isJSSpaceRune)
	return strings.HasPrefix(t, "Caused by:") || strings.HasPrefix(t, "Suppressed:") ||
		strings.HasPrefix(t, "... ") || strings.HasPrefix(t, "--->") ||
		strings.HasPrefix(t, "--- End of") || strings.HasPrefix(t, "During handling") ||
		strings.HasPrefix(t, "The above exception")
}

func isRuntimeFrame(content string) bool {
	t := strings.TrimLeftFunc(content, isJSSpaceRune)
	for _, prefix := range runtimeFramePrefixes {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	for _, marker := range runtimeFrameMarkers {
		if strings.Contains(content, marker) {
			return true
		}
	}
	return false
}

type collapsedTrace struct {
	kept    []*logLine
	dropped map[int]struct{}
}

func collapseTraceFrames(stack []*logLine, headFrames, appFrames int) collapsedTrace {
	kept := make([]*logLine, 0, len(stack))
	dropped := make(map[int]struct{})
	framesSeen := 0
	appKept := 0
	runStart := -1
	runLen := 0
	prevDropped := false
	flushRun := func() {
		if runStart != -1 {
			kept = append(kept, &logLine{
				I:       runStart,
				Content: "      [... " + strconv.Itoa(runLen) + " frames collapsed]",
				Level:   logLevelUnknown,
				IsStack: true,
				Score:   0.8,
			})
			runStart = -1
			runLen = 0
		}
	}
	for _, line := range stack {
		if isFrameLine(line.Content) && !isChainHeadLine(line.Content) {
			framesSeen++
			runtime := isRuntimeFrame(line.Content)
			keep := framesSeen <= headFrames || (!runtime && appKept < appFrames)
			if keep {
				if !runtime {
					appKept++
				}
				flushRun()
				kept = append(kept, line)
				prevDropped = false
			} else {
				if runStart == -1 {
					runStart = line.I
				}
				runLen++
				dropped[line.I] = struct{}{}
				prevDropped = true
			}
		} else if prevDropped && (strings.HasPrefix(line.Content, " ") || strings.HasPrefix(line.Content, "\t")) && !isChainHeadLine(line.Content) {
			runLen++
			dropped[line.I] = struct{}{}
		} else {
			flushRun()
			kept = append(kept, line)
			prevDropped = false
		}
	}
	flushRun()
	return collapsedTrace{kept: kept, dropped: dropped}
}

// logSelection mirrors JavaScript Map<int, LogLine> insertion order.
type logSelection struct {
	order []int
	items map[int]*logLine
}

func newLogSelection() *logSelection {
	return &logSelection{items: make(map[int]*logLine)}
}

func (s *logSelection) set(line *logLine) {
	if _, exists := s.items[line.I]; !exists {
		s.order = append(s.order, line.I)
	}
	s.items[line.I] = line
}

func (s *logSelection) has(index int) bool {
	_, exists := s.items[index]
	return exists
}

func (s *logSelection) delete(index int) {
	if _, exists := s.items[index]; !exists {
		return
	}
	delete(s.items, index)
	for i, value := range s.order {
		if value == index {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

func (s *logSelection) values() []*logLine {
	out := make([]*logLine, 0, len(s.order))
	for _, index := range s.order {
		out = append(out, s.items[index])
	}
	return out
}

func selectLogLines(all []*logLine) []*logLine {
	errors := make([]*logLine, 0)
	fails := make([]*logLine, 0)
	warnings := make([]*logLine, 0)
	summaries := make([]*logLine, 0)
	stacks := make([][]*logLine, 0)
	current := make([]*logLine, 0)
	for _, line := range all {
		if line.Level == logLevelError {
			errors = append(errors, line)
		} else if line.Level == logLevelFail {
			fails = append(fails, line)
		} else if line.Level == logLevelWarn {
			warnings = append(warnings, line)
		}
		if line.IsStack {
			current = append(current, line)
		} else if len(current) > 0 {
			stacks = append(stacks, current)
			current = make([]*logLine, 0)
		}
		if line.IsSummary {
			summaries = append(summaries, line)
		}
	}
	if len(current) > 0 {
		stacks = append(stacks, current)
	}

	selected := newLogSelection()
	for _, line := range selectWithFirstLast(errors, logMaxErrors) {
		selected.set(line)
	}
	for _, line := range selectWithFirstLast(fails, logMaxErrors) {
		selected.set(line)
	}
	seenWarn := make(map[string]struct{})
	dedupedWarnings := make([]*logLine, 0, len(warnings))
	for _, warning := range warnings {
		key := normalizeForDedupe(warning.Content)
		if _, exists := seenWarn[key]; exists {
			continue
		}
		seenWarn[key] = struct{}{}
		dedupedWarnings = append(dedupedWarnings, warning)
	}
	for _, warning := range dedupedWarnings[:min(logMaxWarnings, len(dedupedWarnings))] {
		selected.set(warning)
	}
	for _, stack := range stacks[:min(logMaxStackTraces, len(stacks))] {
		if len(stack) > logStackMaxLines {
			collapsed := collapseTraceFrames(stack, logTraceHeadFrames, logTraceAppFrames)
			for index := range collapsed.dropped {
				selected.delete(index)
			}
			for _, line := range collapsed.kept[:min(logStackMaxLines, len(collapsed.kept))] {
				selected.set(line)
			}
		} else {
			for _, line := range stack {
				selected.set(line)
			}
		}
	}
	for _, summary := range summaries {
		selected.set(summary)
	}

	snapshot := append([]int(nil), selected.order...)
	for _, index := range snapshot {
		lo := index - logErrorContext
		if lo < 0 {
			lo = 0
		}
		hi := index + logErrorContext + 1
		if hi > len(all) {
			hi = len(all)
		}
		for i := lo; i < hi; i++ {
			if i != index && !selected.has(i) {
				selected.set(all[i])
			}
		}
	}

	ordered := selected.values()
	if len(ordered) > logMaxTotalLines {
		sort.SliceStable(ordered, func(a, b int) bool {
			if ordered[a].Score != ordered[b].Score {
				return ordered[a].Score > ordered[b].Score
			}
			return ordered[a].I < ordered[b].I
		})
		ordered = ordered[:logMaxTotalLines]
		sort.SliceStable(ordered, func(a, b int) bool {
			return ordered[a].I < ordered[b].I
		})
	}
	return ordered
}

func formatLogOutput(selected []*logLine, all []*logLine) string {
	count := func(level logLevelName) int {
		n := 0
		for _, line := range all {
			if line.Level == level {
				n++
			}
		}
		return n
	}
	output := make([]string, 0, len(selected)+1)
	for _, line := range selected {
		output = append(output, line.Content)
	}
	omitted := len(all) - len(selected)
	if omitted > 0 {
		parts := make([]string, 0, 4)
		if e := count(logLevelError); e > 0 {
			parts = append(parts, strconv.Itoa(e)+" ERROR")
		}
		if f := count(logLevelFail); f > 0 {
			parts = append(parts, strconv.Itoa(f)+" FAIL")
		}
		if w := count(logLevelWarn); w > 0 {
			parts = append(parts, strconv.Itoa(w)+" WARN")
		}
		if inf := count(logLevelInfo); inf > 0 {
			parts = append(parts, strconv.Itoa(inf)+" INFO")
		}
		if len(parts) > 0 {
			output = append(output, "["+strconv.Itoa(omitted)+" lines omitted: "+strings.Join(parts, ", ")+"]")
		}
	}
	return strings.Join(output, "\n")
}

var logFormatTable = []struct {
	name     string
	patterns []string
}{
	{"pytest", []string{"=== FAILURES", "=== ERRORS", "=== test session", "=== short test summary", "PASSED [", "FAILED [", "ERROR [", "SKIPPED [", "collected "}},
	{"npm", []string{"npm ERR!", "npm WARN", "npm info", "npm http"}},
	{"cargo", []string{"Compiling ", "Finished ", "Running ", "warning: ", "error[E"}},
	{"jest", []string{"PASS ", "FAIL ", "Test Suites:"}},
	{"make", []string{"make[", "make:", "gcc ", "g++ ", "clang "}},
}

func detectLogFormat(lines []string) string {
	sample := lines
	if len(sample) > 100 {
		sample = sample[:100]
	}
	best := "generic"
	bestScore := 0
	for _, format := range logFormatTable {
		score := 0
		for _, line := range sample {
			for _, pattern := range format.patterns {
				if strings.Contains(line, pattern) {
					score++
					break
				}
			}
		}
		if score > bestScore {
			bestScore = score
			best = format.name
		}
	}
	return best
}

// crushLog mirrors crushLog.
func CrushLog(text string) *string {
	lines := jsLines(text)
	if len(lines) < logMinLines {
		return nil
	}
	classified := 0
	summaries := 0
	traces := 0
	for _, line := range lines {
		if classifyLevel(line) != logLevelUnknown {
			classified++
		}
		if isLogSummaryLine(line) {
			summaries++
		}
		if traceFlavorFor(line) != nil {
			traces++
		}
	}
	// Gate: require positive log structure before any line may be dropped.
	if !(classified >= logClassifiedGate || traces >= 1 || summaries >= logSummaryGate || detectLogFormat(lines) != "generic") {
		return nil
	}
	parsed := parseLogLines(lines)
	selected := selectLogLines(parsed)
	if len(selected) >= len(lines) {
		return nil
	}
	out := formatLogOutput(selected, parsed)
	if jsStringLength(out) >= jsStringLength(text) {
		return nil
	}
	return &out
}

func errorLinesSurvive(input, output string) bool {
	kept := make(map[string]struct{})
	for _, line := range jsLines(output) {
		trimmed := trimJSSpace(line)
		if len(trimmed) > 0 {
			kept[trimmed] = struct{}{}
		}
	}
	for _, line := range jsLines(input) {
		level := classifyLevel(line)
		if level != logLevelError && level != logLevelFail {
			continue
		}
		trimmed := trimJSSpace(line)
		if len(trimmed) > 0 {
			if _, ok := kept[trimmed]; !ok {
				return false
			}
		}
	}
	return true
}

// --- plugin registry ------------------------------------------------------

var JSONFoldPlugin = CrushPluginDef{
	ID:    "json-fold",
	Kinds: []CrushKind{CrushKindJSON},
	Run: func(text string, _ CrushMeta) *CrushPluginResult {
		if out := CrushJSON(text); out != nil {
			return &CrushPluginResult{Text: *out}
		}
		return nil
	},
}

var CodeTrimPlugin = CrushPluginDef{
	ID:    "code-trim",
	Kinds: []CrushKind{CrushKindCode},
	Run: func(text string, _ CrushMeta) *CrushPluginResult {
		if out := CrushCode(text); out != nil {
			return &CrushPluginResult{Text: *out, Lossy: true}
		}
		return nil
	},
}

var LogSelectPlugin = CrushPluginDef{
	ID:    "log-select",
	Kinds: []CrushKind{CrushKindLog},
	Run: func(text string, _ CrushMeta) *CrushPluginResult {
		if out := CrushLog(text); out != nil {
			return &CrushPluginResult{Text: *out, Lossy: true}
		}
		return nil
	},
}

var builtinCrushPlugins = []CrushPluginDef{JSONFoldPlugin, CodeTrimPlugin, LogSelectPlugin}

// Registry mirrors the insertion-ordered Map upstream: re-registering an id
// replaces its value in place, unregistering removes it, and reset restores
// the built-in set in built-in order.
var (
	crushRegistryOrder []string
	crushRegistry      = make(map[string]CrushPluginDef)
)

func init() {
	ResetCrushPlugins()
}

// RegisterCrushPlugin mirrors registerCrushPlugin.
func RegisterCrushPlugin(def CrushPluginDef) {
	if _, exists := crushRegistry[def.ID]; !exists {
		crushRegistryOrder = append(crushRegistryOrder, def.ID)
	}
	crushRegistry[def.ID] = def
}

// UnregisterCrushPlugin mirrors unregisterCrushPlugin.
func UnregisterCrushPlugin(id string) {
	if _, exists := crushRegistry[id]; !exists {
		return
	}
	delete(crushRegistry, id)
	for i, candidate := range crushRegistryOrder {
		if candidate == id {
			crushRegistryOrder = append(crushRegistryOrder[:i], crushRegistryOrder[i+1:]...)
			break
		}
	}
}

// ListCrushPlugins mirrors listCrushPlugins.
func ListCrushPlugins() []CrushPluginInfo {
	out := make([]CrushPluginInfo, 0, len(crushRegistryOrder))
	for _, id := range crushRegistryOrder {
		def := crushRegistry[id]
		out = append(out, CrushPluginInfo{ID: def.ID, Kinds: append([]CrushKind(nil), def.Kinds...)})
	}
	return out
}

// ResetCrushPlugins mirrors resetCrushPlugins: restore the built-in set
// exactly, in built-in order.
func ResetCrushPlugins() {
	crushRegistry = make(map[string]CrushPluginDef, len(builtinCrushPlugins))
	crushRegistryOrder = make([]string, 0, len(builtinCrushPlugins))
	for _, def := range builtinCrushPlugins {
		crushRegistryOrder = append(crushRegistryOrder, def.ID)
		crushRegistry[def.ID] = def
	}
}

func registeredCrushPlugins() []CrushPluginDef {
	out := make([]CrushPluginDef, 0, len(crushRegistryOrder))
	for _, id := range crushRegistryOrder {
		out = append(out, crushRegistry[id])
	}
	return out
}

// effectivePlugins mirrors effectivePlugins: per-strategy disable and
// excludeTools overrides.
func effectivePlugins(crush CrushConfig, meta CrushMeta) []CrushPluginDef {
	toolName := meta.ToolName
	out := make([]CrushPluginDef, 0, len(crushRegistryOrder))
	for _, plugin := range registeredCrushPlugins() {
		override, hasOverride := crush.Strategies[plugin.ID]
		if hasOverride {
			if override.Enabled != nil && !*override.Enabled {
				continue
			}
			if toolName != "" {
				excluded := false
				for _, pattern := range override.ExcludeTools {
					if matchToolPattern(toolName, pattern) {
						excluded = true
						break
					}
				}
				if excluded {
					continue
				}
			}
		}
		out = append(out, plugin)
	}
	return out
}

// EvaluateToolResult mirrors evaluateToolResult: the two-tier gate decision
// for one tool-result payload.
func EvaluateToolResult(input EvaluateCrushInput) CrushEvaluation {
	countTokens := input.CountTokens
	if countTokens == nil {
		countTokens = DefaultCountTokens
	}
	text := input.Text
	rawTokens := countTokens(text)
	if input.Absorb.ContextThresholdPct > 0 && input.ModelContextLimit > 0 &&
		float64(input.TokenCount) < input.Absorb.ContextThresholdPct*float64(input.ModelContextLimit) {
		return CrushEvaluation{Kind: CrushDecisionSkip, Text: text, RawTokens: rawTokens}
	}
	if rawTokens < input.Absorb.MinToolTokens {
		return CrushEvaluation{Kind: CrushDecisionSkip, Text: text, RawTokens: rawTokens}
	}
	minReduction := input.Crush.MinReduction
	out := CrushText(text, CrushOptions{
		MinReduction: &minReduction,
		CountTokens:  countTokens,
		Meta:         input.Meta,
		Plugins:      effectivePlugins(input.Crush, input.Meta),
	})
	if out == nil {
		return CrushEvaluation{Kind: CrushDecisionDistill, Text: text, RawTokens: rawTokens}
	}
	newTokens := countTokens(out.Text)
	kind := CrushDecisionDistill
	if newTokens < input.Absorb.MinToolTokens {
		kind = CrushDecisionCrushed
	}
	reduction := float64(rawTokens-newTokens) / float64(rawTokens)
	strategy := out.Strategy
	lossy := out.Lossy
	return CrushEvaluation{
		Kind:      kind,
		Text:      out.Text,
		RawTokens: rawTokens,
		NewTokens: &newTokens,
		Reduction: &reduction,
		Strategy:  &strategy,
		Lossy:     &lossy,
	}
}

// --- applyCrushToMessages -------------------------------------------------

// ApplyCrushResult mirrors ApplyCrushResult.
type ApplyCrushResult struct {
	Messages       []CoreMessage `json:"messages"`
	CrushedCount   int           `json:"crushedCount"`
	DistilledCount int           `json:"distilledCount"`
}

// ApplyCrushToMessages mirrors applyCrushToMessages: view-only, deterministic
// per turn, run between absorb-hide and absorb-prompt so the prompt node
// re-decides on post-crush sizes in the same turn (atomic two-tier gate).
// Returns the input slice unchanged when nothing qualifies.
func ApplyCrushToMessages(messages []CoreMessage, config Config, tokenCount int, countTokens TokenCountFn) ApplyCrushResult {
	absorb := ResolveAbsorbConfig(config)
	crush := ResolveCrushConfig(config)
	protectedCallIDs := collectProtectedToolCallIDs(messages, config)
	crushedCount := 0
	distilledCount := 0
	changed := false
	out := make([]CoreMessage, 0, len(messages))
	for _, message := range messages {
		if !IsAbsorbCandidate(message, config, nil, protectedCallIDs, nil) {
			out = append(out, message)
			continue
		}
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		// If a marker is present anyway (host-resent rendered text), crush the
		// payload only and drop the stale marker — AppendAbsorbPrompts
		// re-decides on the post-crush size later in this turn.
		markerAt := strings.Index(text, AbsorbPromptMarker)
		payload := text
		if markerAt >= 0 {
			payload = text[:markerAt]
		}
		toolName := ""
		if message.ToolName != nil {
			toolName = *message.ToolName
		}
		ev := EvaluateToolResult(EvaluateCrushInput{
			Text:              payload,
			Absorb:            absorb,
			Crush:             crush,
			TokenCount:        tokenCount,
			ModelContextLimit: config.ModelContextLimit,
			Meta:              CrushMeta{ToolName: toolName},
			CountTokens:       countTokens,
		})
		if ev.Kind == CrushDecisionSkip {
			out = append(out, message)
			continue
		}
		changed = true
		if ev.Kind == CrushDecisionCrushed {
			crushedCount++
		} else {
			distilledCount++
		}
		copied := message
		copiedText := ev.Text
		copied.Text = &copiedText
		out = append(out, copied)
	}
	if !changed {
		return ApplyCrushResult{Messages: messages, CrushedCount: 0, DistilledCount: 0}
	}
	return ApplyCrushResult{Messages: out, CrushedCount: crushedCount, DistilledCount: distilledCount}
}
