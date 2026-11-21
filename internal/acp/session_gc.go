package acp

import (
	"math"
	"os"
	"sort"
	"strings"
)

// This file ports the pure decision core of src/session-gc.ts (#1082/#1180):
// the opt-in GC configuration resolution, the parsed-record view, the
// companion content-store footprint, the age/size eligibility gate, the
// suffix lookup that pairs namespaced session files, and the per-candidate
// remove/keep decisions.
//
// The filesystem sweep itself (readdir/stat/rm, image-spill directories,
// audit log lines) is host code and stays out of this package: callers walk
// their store and feed the decisions here. `sessionSuffixLookup` is ported as
// a pure function over the discovered path list, and `gcSessionFiles`'s
// per-file rules are expressed by DecideSessionGc / DecideOrphanCompanion.

// GCSettings is the config-file `sessions.gc` tier.
type GCSettings struct {
	Enabled    *bool
	MaxAgeDays *float64
	MaxTokens  *float64
	IntervalMs *float64
}

// GCConfig mirrors GcConfig.
type GCConfig struct {
	Enabled    bool
	MaxAgeMs   int64
	MaxTokens  float64
	IntervalMs int64
}

// GCDayMs is DAY_MS.
const GCDayMs int64 = 86_400_000

// parseJSIntPrefix mirrors Number.parseInt(text, 10): optional leading
// whitespace and sign, then the longest digit prefix; NaN when none.
func parseJSIntPrefix(text string) (float64, bool) {
	trimmed := strings.TrimLeftFunc(text, isJSSpaceRune)
	index := 0
	sign := 1.0
	if index < len(trimmed) && (trimmed[index] == '+' || trimmed[index] == '-') {
		if trimmed[index] == '-' {
			sign = -1
		}
		index++
	}
	start := index
	for index < len(trimmed) && trimmed[index] >= '0' && trimmed[index] <= '9' {
		index++
	}
	if index == start {
		return 0, false
	}
	number, ok := parseJSNumber(trimmed[start:index])
	if !ok {
		return 0, false
	}
	return sign * number, true
}

// ResolveGCConfig mirrors gcSettings(): env > config-file > default.
// BILI_SESSION_GC=1/true/on arms the sweep; age defaults to 7 days, the size
// gate to 1M tokens, the sweep interval to one hour.
func ResolveGCConfig(lookup func(string) (string, bool), settings *GCSettings) GCConfig {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	enabled := false
	if raw, present := lookup("BILI_SESSION_GC"); present {
		switch strings.ToLower(raw) {
		case "1", "true", "on":
			enabled = true
		}
	} else if settings != nil && settings.Enabled != nil {
		enabled = *settings.Enabled
	}
	loose := func(envName string, fileValue *float64) float64 {
		if raw, present := lookup(envName); present && raw != "" {
			number, ok := parseJSIntPrefix(raw)
			if ok {
				return number
			}
			return math.NaN()
		}
		if fileValue != nil && isFiniteFloat(*fileValue) {
			return *fileValue
		}
		return math.NaN()
	}
	ageDays := loose("BILI_SESSION_GC_MAX_AGE_DAYS", settingsMaxAgeDays(settings))
	maxTokens := loose("BILI_SESSION_GC_MAX_TOKENS", settingsMaxTokens(settings))
	intervalMs := loose("BILI_SESSION_GC_INTERVAL_MS", settingsIntervalMs(settings))
	age := int64(7)
	if isFiniteFloat(ageDays) && ageDays > 0 {
		age = int64(jsFloor(ageDays))
	}
	tokens := 1_000_000.0
	if isFiniteFloat(maxTokens) && maxTokens > 0 {
		tokens = jsFloor(maxTokens)
	}
	interval := int64(3_600_000)
	if isFiniteFloat(intervalMs) && intervalMs > 0 {
		interval = int64(jsFloor(intervalMs))
	}
	return GCConfig{
		Enabled:    enabled,
		MaxAgeMs:   age * GCDayMs,
		MaxTokens:  tokens,
		IntervalMs: interval,
	}
}

func settingsMaxAgeDays(settings *GCSettings) *float64 {
	if settings == nil {
		return nil
	}
	return settings.MaxAgeDays
}

func settingsMaxTokens(settings *GCSettings) *float64 {
	if settings == nil {
		return nil
	}
	return settings.MaxTokens
}

func settingsIntervalMs(settings *GCSettings) *float64 {
	if settings == nil {
		return nil
	}
	return settings.IntervalMs
}

// GCConfigFromEnv mirrors gcConfigFromEnv(): process env only (the host layers
// the config-file tier through ResolveGCConfig).
func GCConfigFromEnv() GCConfig {
	return GCConfigFromLookupEnv(nil)
}

// GCConfigFromLookupEnv is GCConfigFromEnv with os.LookupEnv semantics, so an
// explicitly empty variable is treated as unset exactly like upstream.
func GCConfigFromLookupEnv(settings *GCSettings) GCConfig {
	return ResolveGCConfig(os.LookupEnv, settings)
}

// FileView mirrors FileView.
type FileView struct {
	ID             *string
	SavedAt        int64
	ContextTokens  float64
	EverCompressed bool
	RawInputTokens *float64
	// StoredTokens is the companion content-store (#1180) footprint, folded
	// into the size gate by IsGcEligible; nil = no companion.
	StoredTokens *float64
}

func gcAsRecord(value any) (map[string]any, bool) {
	record, ok := value.(map[string]any)
	return record, ok
}

func gcNum(value any) (float64, bool) {
	return jsNumber(value)
}

// ViewFromParsed mirrors viewFromParsed: interpret a parsed session record (v3
// envelope or legacy flat, with the grouped-then-flat fallbacks the persistence
// readers use). nil when unusable.
func ViewFromParsed(parsed any) *FileView {
	top, ok := gcAsRecord(parsed)
	if !ok {
		return nil
	}
	payload, _ := gcAsRecord(top["payload"])
	rec := payload
	if rec == nil {
		rec = top
	}
	savedAtValue := top["savedAt"]
	if savedAtValue == nil {
		savedAtValue = rec["savedAt"]
	}
	savedAt, ok := gcNum(savedAtValue)
	if !ok || savedAt <= 0 {
		return nil
	}
	state, _ := gcAsRecord(rec["state"])
	if rec["state"] != nil && state == nil {
		return nil
	}
	if state != nil && state["blocks"] != nil {
		if _, blocksIsArray := state["blocks"].([]any); !blocksIsArray {
			return nil
		}
	}
	blocks := []any{}
	if state != nil {
		if list, ok := state["blocks"].([]any); ok {
			blocks = list
		}
	}
	blockContentsRaw := rec["blockContents"]
	blockContents, blockContentsOK := gcAsRecord(blockContentsRaw)
	if blockContentsRaw != nil && !blockContentsOK {
		return nil
	}
	everCompressed := len(blocks) > 0 || (blockContentsOK && len(blockContents) > 0)
	stats, _ := gcAsRecord(rec["stats"])
	if rec["stats"] != nil && stats == nil {
		return nil
	}
	metadata, _ := gcAsRecord(rec["metadata"])
	contextValue := any(nil)
	if stats != nil {
		contextValue = stats["contextTokens"]
	}
	if contextValue == nil {
		contextValue = rec["contextTokens"]
	}
	var rawValue any
	if metadata != nil {
		rawValue = metadata["rawInputTokens"]
	}
	for _, value := range []any{contextValue, rawValue} {
		if value == nil {
			continue
		}
		number, ok := gcNum(value)
		if !ok || !isFiniteFloat(number) || number < 0 {
			return nil
		}
	}
	contextTokens, _ := gcNum(contextValue)
	rawInputTokens, hasRaw := gcNum(rawValue)
	var id *string
	if text, ok := top["id"].(string); ok {
		id = &text
	} else if text, ok := rec["id"].(string); ok {
		id = &text
	}
	view := &FileView{
		ID:             id,
		SavedAt:        int64(savedAt),
		ContextTokens:  contextTokens,
		EverCompressed: everCompressed,
	}
	if hasRaw {
		view.RawInputTokens = &rawInputTokens
	}
	return view
}

// ContentStoreTokens mirrors contentStoreTokens (#1097/#1180): unique-content
// tokens over byHash values via the kernel's CJK-aware defaultCountTokens.
// nil when the value is not a store envelope — the caller keeps the session
// rather than guessing at an unknown companion.
func ContentStoreTokens(parsed any) *int {
	rec, ok := gcAsRecord(parsed)
	if !ok {
		return nil
	}
	if version, ok := gcNum(rec["version"]); !ok || version != 1 {
		return nil
	}
	byHash, ok := gcAsRecord(rec["byHash"])
	if !ok {
		return nil
	}
	if _, ok := gcAsRecord(rec["byRef"]); !ok {
		return nil
	}
	tokens := 0
	for _, value := range byHash {
		text, ok := value.(string)
		if !ok {
			return nil
		}
		tokens += DefaultCountTokens(text)
	}
	return &tokens
}

// IsGcEligible mirrors isGcEligible: BOTH gates must hold — age and a
// small/lossless rebuild. A session WITH folds can read small yet carry huge
// raw history, so it is never GC-eligible.
func IsGcEligible(view *FileView, now int64, cfg GCConfig) bool {
	if view == nil {
		return false
	}
	if now-view.SavedAt < cfg.MaxAgeMs {
		return false
	}
	if view.EverCompressed {
		return false
	}
	base := view.ContextTokens
	if view.RawInputTokens != nil {
		base = *view.RawInputTokens
	}
	stored := 0.0
	if view.StoredTokens != nil {
		stored = *view.StoredTokens
	}
	return base+stored <= cfg.MaxTokens
}

// SessionSuffixLookup mirrors sessionSuffixLookup: preserve arbitrary basename
// suffixes (including legacy cross-namespace names), building the index only
// when a companion needs matching, and retaining disk-walk probe order for the
// matches.
func SessionSuffixLookup(files []string) func(stem string) []string {
	type indexed struct {
		reversed string
		file     string
		order    int
	}
	var index []indexed
	reverse := func(name string) string {
		runes := []rune(name)
		for left, right := 0, len(runes)-1; left < right; left, right = left+1, right-1 {
			runes[left], runes[right] = runes[right], runes[left]
		}
		return string(runes)
	}
	return func(stem string) []string {
		if index == nil {
			index = make([]indexed, 0, len(files))
			for order, file := range files {
				index = append(index, indexed{reversed: reverse(gcBaseName(file)), file: file, order: order})
			}
			sort.SliceStable(index, func(i, j int) bool { return index[i].reversed < index[j].reversed })
		}
		prefix := reverse(stem + ".json")
		low := 0
		high := len(index)
		for low < high {
			middle := low + (high-low)/2
			if index[middle].reversed < prefix {
				low = middle + 1
			} else {
				high = middle
			}
		}
		matches := make([]indexed, 0)
		for cursor := low; cursor < len(index) && strings.HasPrefix(index[cursor].reversed, prefix); cursor++ {
			matches = append(matches, index[cursor])
		}
		sort.SliceStable(matches, func(i, j int) bool { return matches[i].order < matches[j].order })
		out := make([]string, 0, len(matches))
		for _, match := range matches {
			out = append(out, match.file)
		}
		return out
	}
}

func gcBaseName(path string) string {
	trimmed := path
	if index := strings.LastIndexByte(trimmed, '/'); index >= 0 {
		trimmed = trimmed[index+1:]
	}
	return trimmed
}

// GCCompanion is one content-store companion candidate.
type GCCompanion struct {
	Path   string
	Size   int64
	Tokens *int
}

// GCResidentState is the in-memory state of the session a file belongs to.
type GCResidentState struct {
	InFlight    int
	PendingSave bool
	LastSeen    int64
}

// GCSessionCandidate is one discovered session file plus its parsed view.
type GCSessionCandidate struct {
	Path             string
	Size             int64
	MTimeMs          int64
	View             *FileView
	Companion        *GCCompanion
	HasSurvivingTwin bool
}

// GCDecisionKind is the outcome for one file.
type GCDecisionKind string

const (
	GCDecisionKeep       GCDecisionKind = "keep"
	GCDecisionRemove     GCDecisionKind = "remove"
	GCDecisionUnreadable GCDecisionKind = "unreadable"
)

// GCDecision is the pure per-file decision gcSessionFiles applies.
type GCDecision struct {
	Kind              GCDecisionKind
	Reason            string
	CoDeleteCompanion bool
	KeepCompanion     bool
	RemoveImageDir    bool
}

// DecideSessionGc mirrors the per-session-file block of gcSessionFiles: mtime
// pre-filter, parse failure, companion footprint, age/size gate, resident
// freshness, then removal (co-deleting the companion and the image-spill dir
// unless a surviving twin needs it).
func DecideSessionGc(candidate GCSessionCandidate, resident *GCResidentState, cfg GCConfig, now int64) GCDecision {
	if now-candidate.MTimeMs < cfg.MaxAgeMs {
		return GCDecision{Kind: GCDecisionKeep, Reason: "fresh on disk (mtime pre-filter)"}
	}
	view := candidate.View
	if view == nil {
		return GCDecision{Kind: GCDecisionUnreadable, Reason: "unparseable session record"}
	}
	storedTokens := (*float64)(nil)
	if candidate.Companion != nil {
		if candidate.Companion.Tokens == nil {
			// Companion present but not a recognizable store envelope — cannot
			// verify what deletion would lose. Keep both (never guess).
			return GCDecision{Kind: GCDecisionKeep, Reason: "companion is not a recognizable content store"}
		}
		tokens := float64(*candidate.Companion.Tokens)
		storedTokens = &tokens
	}
	effective := *view
	effective.StoredTokens = storedTokens
	if !IsGcEligible(&effective, now, cfg) {
		return GCDecision{Kind: GCDecisionKeep, Reason: "age/size gate"}
	}
	if view.ID != nil && resident != nil {
		if resident.InFlight > 0 || resident.PendingSave || resident.LastSeen > view.SavedAt+1000 {
			return GCDecision{Kind: GCDecisionKeep, Reason: "resident and fresh in memory"}
		}
	}
	decision := GCDecision{
		Kind:              GCDecisionRemove,
		Reason:            "age and lossless-rebuild gates passed",
		CoDeleteCompanion: candidate.Companion != nil,
		RemoveImageDir:    view.ID != nil && !candidate.HasSurvivingTwin,
	}
	return decision
}

// DecideOrphanCompanion mirrors the orphaned-companion pass: an unpaired store
// older than the age gate is unreferenced payload garbage; a companion whose
// hash stem is still shared by a surviving session file is referenced.
func DecideOrphanCompanion(entry GCCompanion, mtimeMs int64, referenced bool, cfg GCConfig, now int64) GCDecision {
	if now-mtimeMs < cfg.MaxAgeMs {
		return GCDecision{Kind: GCDecisionKeep, Reason: "fresh on disk (mtime pre-filter)"}
	}
	if referenced {
		return GCDecision{Kind: GCDecisionKeep, Reason: "referenced by a surviving session file"}
	}
	return GCDecision{Kind: GCDecisionRemove, Reason: "orphaned content store"}
}
