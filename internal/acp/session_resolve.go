package acp

import (
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// This file ports src/session-resolve.ts (#2944 v2): order-primary session
// resolution on the wire-neutral domain. Order claims; content-fragment
// fingerprints only disambiguate the order-ambiguous corners; the persona tag
// is a guard rail, never a claim.
//
// The module keeps the recorded-skeleton table in memory (upstream persists it
// through order-persist.ts; ScheduleOrderPersist below is that seam) and calls
// the prefix-affinity chain store for the post-restart persona-race rung.

// SessionOrderAction is the resolution outcome.
type SessionOrderAction string

const (
	SessionOrderClaim          SessionOrderAction = "claim"
	SessionOrderContinue       SessionOrderAction = "continue"
	SessionOrderReanchor       SessionOrderAction = "reanchor"
	SessionOrderDerivedAux     SessionOrderAction = "derived-aux"
	SessionOrderDerivedTask    SessionOrderAction = "derived-task"
	SessionOrderDerivedPersona SessionOrderAction = "derived-persona"
)

// SessionOrderResolution mirrors SessionOrderResolution.
type SessionOrderResolution struct {
	Key    string             `json:"key"`
	Action SessionOrderAction `json:"action"`
	Reason *string            `json:"reason,omitempty"`
}

// OrderSkeletonEntry mirrors the persisted skeleton row (#3397).
type OrderSkeletonEntry struct {
	ID       string   `json:"id"`
	Kinds    []string `json:"kinds"`
	Frags    []string `json:"frags"`
	TagHash  string   `json:"tagHash"`
	Model    *string  `json:"model,omitempty"`
	LastSeen int64    `json:"lastSeen"`
}

type orderRecorded struct {
	kinds    []string
	frags    []string
	tagHash  string
	model    *string
	lastSeen int64
}

var (
	sessionOrderMu sync.Mutex
	skeletons      = map[string]*orderRecorded{}
)

// ScheduleOrderPersist is the order-persist.ts debounce seam (a no-op here).
var ScheduleOrderPersist = func() {}

// SessionResolveLog is the resolver's warn-log seam.
var SessionResolveLog LogFunc

var (
	tailWindow         = 8
	continuationMinRun = 8
	harnessRoles       = map[string]struct{}{"system": {}, "developer": {}}
	biliSnapshotConvRe = regexp.MustCompile(`\x3cbili-snapshot v1 [^\x3e]*\bconv="([^"]+)"`)
)

// OrderSkeletonOf mirrors orderSkeletonOf: the per-turn KIND sequence of the
// wire-neutral projection (content-blind).
func OrderSkeletonOf(messages any) []string {
	list := anySlice(messages)
	turns := NeutralTurns(list)
	kinds := make([]string, len(turns))
	for index, turn := range turns {
		kinds[index] = turn.Kind
	}
	return kinds
}

func fragsOf(turns []NeutralTurn) []string {
	out := make([]string, len(turns))
	for index, turn := range turns {
		frags := turn.Frags
		if frags == nil {
			frags = []string{turn.Kind}
		}
		out[index] = joinStrings(frags, "\x01")
	}
	return out
}

func tailAligns(kinds, recorded []string) bool {
	window := tailWindow
	if len(kinds) < window {
		window = len(kinds)
	}
	if len(recorded) < window {
		window = len(recorded)
	}
	if window == 0 {
		return false
	}
	for offset := 1; offset <= window; offset++ {
		if kinds[len(kinds)-offset] != recorded[len(recorded)-offset] {
			return false
		}
	}
	return true
}

// mainShaped mirrors mainShaped: a main conversation has assistant turns and
// at least a few cells.
func mainShaped(kinds []string) bool {
	if len(kinds) < 3 {
		return false
	}
	for _, kind := range kinds {
		if kind == "assistant" {
			return true
		}
	}
	return false
}

func skel8(kinds []string) string {
	return sha256Hex(joinStrings(kinds, "\x00"))[:8]
}

// maxAlignedFragRun mirrors maxAlignedFragRun (#4778): longest run of
// consecutive same-index fragment agreements over conversation cells only.
func maxAlignedFragRun(kindsA, fragsA, kindsB, fragsB []string) int {
	fa := make([]string, 0, len(fragsA))
	fb := make([]string, 0, len(fragsB))
	for index := 0; index < len(fragsA); index++ {
		if _, harness := harnessRoles[kindsA[index]]; harness {
			continue
		}
		fa = append(fa, fragsA[index])
	}
	for index := 0; index < len(fragsB); index++ {
		if _, harness := harnessRoles[kindsB[index]]; harness {
			continue
		}
		fb = append(fb, fragsB[index])
	}
	count := len(fa)
	if len(fb) < count {
		count = len(fb)
	}
	best := 0
	current := 0
	for index := 0; index < count; index++ {
		if fa[index] == fb[index] {
			current++
		} else {
			current = 0
		}
		if current > best {
			best = current
		}
	}
	return best
}

// selfCheckpointDeclares mirrors selfCheckpointDeclares (#5719 E5): does the
// FIRST user message carry our authored-checkpoint header declaring rawId?
func selfCheckpointDeclares(history any, rawID string) bool {
	list, ok := history.([]any)
	if !ok {
		return false
	}
	for _, raw := range list {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := message["role"].(string); role != "user" {
			continue
		}
		var content any
		if value, exists := message["content"]; exists {
			content = value
		} else {
			content = message["parts"]
		}
		text := ""
		switch typed := content.(type) {
		case string:
			text = typed
		case []any:
			for _, rawPart := range typed {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				if value, ok := part["text"].(string); ok {
					text += value
				}
			}
		}
		match := biliSnapshotConvRe.FindStringSubmatch(text)
		return match != nil && match[1] == rawID
	}
	return false
}

func tagHashOf(tag string) string {
	if tag == "" {
		return ""
	}
	return sha256Hex(tag)
}

func anySlice(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return []any{}
}

func recordSessionOrder(rawID string, turns []NeutralTurn, tagHash string, model *string) {
	entry := &orderRecorded{
		kinds:    make([]string, len(turns)),
		frags:    fragsOf(turns),
		tagHash:  tagHash,
		model:    model,
		lastSeen: SessionResolveNowMillis(),
	}
	for index, turn := range turns {
		entry.kinds[index] = turn.Kind
	}
	sessionOrderMu.Lock()
	skeletons[rawID] = entry
	sessionOrderMu.Unlock()
	ScheduleOrderPersist()
}

func recordedSkeleton(rawID string) *orderRecorded {
	sessionOrderMu.Lock()
	defer sessionOrderMu.Unlock()
	return skeletons[rawID]
}

// ResolveSessionOrder mirrors resolveSessionOrder (#2944 v2). rawId MUST be a
// client-minted, unambiguous conversation id (the caller's provenance
// contract). See the upstream header for the rung rationale.
func ResolveSessionOrder(
	rawID string,
	history any,
	personaTag *string,
	declaredModel *string,
	laneToken *string,
	laneDiscriminator *string,
	msgIDs []string,
	readStoredMsgIDs func(rawKey string) ([]string, bool),
) SessionOrderResolution {
	list := anySlice(history)
	turns := NeutralTurns(list)

	var inboundIDs []string
	if len(msgIDs) > 0 {
		valid := true
		normalized := make([]string, 0, len(msgIDs))
		for _, id := range msgIDs {
			trimmed := trimJSSpace(id)
			if trimmed == "" {
				valid = false
				break
			}
			normalized = append(normalized, id)
		}
		if valid {
			inboundIDs = normalized
		}
	}
	kinds := make([]string, len(turns))
	for index, turn := range turns {
		kinds[index] = turn.Kind
	}
	incomingFrags := fragsOf(turns)
	tag := ""
	if personaTag != nil {
		trimmed := trimJSSpace(*personaTag)
		if trimmed != "" {
			tag = *personaTag
		}
	}
	tagHash := tagHashOf(tag)
	var model *string
	if declaredModel != nil {
		trimmed := trimJSSpace(*declaredModel)
		if trimmed != "" {
			model = &trimmed
		}
	}

	if laneToken != nil && IsClaudeLaneToken(*laneToken) {
		laneKey := rawID + "|sub:"
		if tag != "" {
			laneKey += fp16(tag) + ":"
		}
		laneKey += "t:" + *laneToken
		recordSessionOrder(laneKey, turns, tagHash, model)
		return SessionOrderResolution{Key: laneKey, Action: SessionOrderDerivedPersona, Reason: stringPointerOf("dispatch lane token — per-dispatch persona lane (#5095)")}
	}

	discriminator := ""
	if laneDiscriminator != nil {
		discriminator = trimJSSpace(*laneDiscriminator)
	}
	recorded := recordedSkeleton(rawID)
	if recorded == nil {
		// First sight under the id: a main-shaped history claims the raw key; a
		// shallow history claims ONLY with a persona tag; a tag-less shallow
		// blob is an aux persona and never claims (#1916).
		if !mainShaped(kinds) && tag == "" {
			return SessionOrderResolution{Key: rawID + "|sub:aux", Action: SessionOrderDerivedAux, Reason: stringPointerOf("shallow history with no assistant turns")}
		}
		recordSessionOrder(rawID, turns, tagHash, model)
		return SessionOrderResolution{Key: rawID, Action: SessionOrderClaim}
	}

	fragTailEquals := func(count int) bool {
		window := tailWindow
		if count < window {
			window = count
		}
		if window <= 0 {
			return false
		}
		a := incomingFrags[len(incomingFrags)-window:]
		if len(recorded.frags) < window {
			return false
		}
		b := recorded.frags[len(recorded.frags)-window:]
		for index := 0; index < window; index++ {
			if a[index] != b[index] {
				return false
			}
		}
		return true
	}
	tagChanged := tagHash != "" && tagHash != recorded.tagHash
	effectiveTagHash := tagHash
	if effectiveTagHash == "" {
		effectiveTagHash = recorded.tagHash
	}
	effectiveModel := model
	if effectiveModel == nil {
		effectiveModel = recorded.model
	}

	tryMsgIDRescue := func(exit string) *SessionOrderResolution {
		if inboundIDs == nil || readStoredMsgIDs == nil {
			return nil
		}
		stored, ok := readStoredMsgIDs(rawID)
		if !ok || len(stored) == 0 {
			return nil
		}
		known := make(map[string]struct{}, len(stored))
		for _, id := range stored {
			known[id] = struct{}{}
		}
		hits := 0
		firstHit := ""
		for _, id := range inboundIDs {
			if _, found := known[id]; found {
				hits++
				if firstHit == "" {
					firstHit = id
				}
			}
		}
		if hits == 0 {
			return nil
		}
		logf(SessionResolveLog, "warn", "[session-resolve][msgid-rescue] "+rawID+" hits="+strconv.Itoa(hits)+"/"+strconv.Itoa(len(inboundIDs))+" exit="+exit+" firstHit="+firstHit+" (#5719 overlap-rung reachability evidence)")
		recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
		reason := "byte-level continuation failed but " + strconv.Itoa(hits) + " host message id(s) match rows recorded for this key in the unified store (" + firstHit + ") — same conversation by sessionid+msgid identity (#5719)"
		return &SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: &reason}
	}

	if tagChanged {
		if selfCheckpointDeclares(list, rawID) {
			recordSessionOrder(rawID, turns, tagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("self-authored checkpoint declares this raw id — continuation across full-compaction rewrite (#5719)")}
		}
		headN := len(kinds)
		if len(recorded.kinds) < headN {
			headN = len(recorded.kinds)
		}
		headAligns := headN > 0
		if headAligns {
			for index := 0; index < len(recorded.kinds); index++ {
				if index >= len(kinds) || kinds[index] != recorded.kinds[index] {
					headAligns = false
					break
				}
			}
		}
		headFragsEqual := headN > 0
		if headFragsEqual {
			limit := headN
			if len(incomingFrags) < limit {
				limit = len(incomingFrags)
			}
			for index := 0; index < limit; index++ {
				if index >= len(recorded.frags) || incomingFrags[index] != recorded.frags[index] {
					headFragsEqual = false
					break
				}
			}
		}
		if mainShaped(kinds) && headAligns && headFragsEqual {
			recordSessionOrder(rawID, turns, tagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("persona text changed on continuing history — anchor migrated (#2241/#2250)")}
		}
		if mainShaped(kinds) && model != nil && recorded.model != nil && *model != *recorded.model {
			recordSessionOrder(rawID, turns, tagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("header-corroborated model switch — anchor migrated (#2601/#2817)")}
		}
		if _, ok := history.([]any); ok && PrefixAffinity.ChainContinues(list, rawID) {
			recordSessionOrder(rawID, turns, tagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("persona text changed on a history that continues the raw key’s persisted chain — anchor migrated (post-restart persona race #2241/#2250)")}
		}
		if mainShaped(kinds) && len(kinds) >= len(recorded.kinds) &&
			maxAlignedFragRun(kinds, incomingFrags, recorded.kinds, recorded.frags) >= continuationMinRun {
			recordSessionOrder(rawID, turns, tagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("persona text changed but the recorded history continues inside the incoming — anchor migrated (#4778)")}
		}
		if len(kinds) > 0 && len(kinds) < len(recorded.kinds) && tailAligns(kinds, recorded.kinds) && fragTailEquals(len(kinds)) {
			recordSessionOrder(rawID, turns, tagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("persona text changed but the shorter incoming keeps the recorded conversation's fragment-verified tail — head rewrite under a new system prompt, anchor kept (#5686)")}
		}
		if rescue := tryMsgIDRescue("tag-changed"); rescue != nil {
			return *rescue
		}
		laneKey := rawID + "|sub:" + fp16(tag)
		if discriminator != "" {
			laneKey += ":" + fp16(discriminator)
		}
		recordSessionOrder(laneKey, turns, tagHash, model)
		return SessionOrderResolution{Key: laneKey, Action: SessionOrderDerivedPersona, Reason: stringPointerOf("persona text changed without continuing history — persona lane")}
	}
	if !mainShaped(kinds) {
		recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
		return SessionOrderResolution{Key: rawID, Action: SessionOrderContinue}
	}
	if len(kinds) >= len(recorded.kinds) {
		prefixAligned := true
		for index := 0; index < len(recorded.kinds); index++ {
			if kinds[index] != recorded.kinds[index] {
				prefixAligned = false
				break
			}
		}
		if prefixAligned {
			recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderContinue}
		}
		window := len(kinds)
		if len(recorded.kinds) < window {
			window = len(recorded.kinds)
		}
		if tailAligns(kinds, recorded.kinds) && fragTailEquals(window) {
			recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("order tail aligned and tail fragments match, head rewritten")}
		}
		if tag != "" {
			recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
			return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("same persona id, diverged order — skeleton follows the living end")}
		}
		if rescue := tryMsgIDRescue("diverged-order"); rescue != nil {
			return *rescue
		}
		return SessionOrderResolution{Key: rawID + "|sub:task:" + skel8(kinds), Action: SessionOrderDerivedTask, Reason: stringPointerOf("no order+fragment alignment with the recorded skeleton")}
	}
	if tailAligns(kinds, recorded.kinds) && fragTailEquals(len(kinds)) {
		recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
		return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("truncated head, tail aligned and fragment-verified")}
	}
	if tag != "" {
		recordSessionOrder(rawID, turns, effectiveTagHash, effectiveModel)
		return SessionOrderResolution{Key: rawID, Action: SessionOrderReanchor, Reason: stringPointerOf("same persona id, shorter replay — skeleton follows the living end")}
	}
	if rescue := tryMsgIDRescue("shorter-divergent"); rescue != nil {
		return *rescue
	}
	return SessionOrderResolution{
		Key:    rawID + "|sub:task:" + skel8(kinds),
		Action: SessionOrderDerivedTask,
		Reason: stringPointerOf("shorter history with a divergent tail — id-reuse guard (subagent replay?)"),
	}
}

// SessionOrderSkeletonOf mirrors sessionOrderSkeletonOf: diagnostic/test
// surface for the recorded skeleton.
func SessionOrderSkeletonOf(rawID string) []string {
	recorded := recordedSkeleton(rawID)
	if recorded == nil {
		return nil
	}
	return append([]string{}, recorded.kinds...)
}

// ResetSessionOrderForTest mirrors resetSessionOrderForTest.
func ResetSessionOrderForTest() {
	sessionOrderMu.Lock()
	skeletons = map[string]*orderRecorded{}
	sessionOrderMu.Unlock()
}

// OrderSnapshot mirrors orderSnapshot (#3397): the persisted wire shape, sorted
// by id for determinism.
func OrderSnapshot() []OrderSkeletonEntry {
	sessionOrderMu.Lock()
	entries := make([]OrderSkeletonEntry, 0, len(skeletons))
	for id, recorded := range skeletons {
		entries = append(entries, OrderSkeletonEntry{
			ID:       id,
			Kinds:    append([]string{}, recorded.kinds...),
			Frags:    append([]string{}, recorded.frags...),
			TagHash:  recorded.tagHash,
			Model:    recorded.model,
			LastSeen: recorded.lastSeen,
		})
	}
	sessionOrderMu.Unlock()
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries
}

// ApplyOrderSnapshot mirrors applyOrderSnapshot: merge a hydrated snapshot,
// per-id newer lastSeen wins. Returns the imported count.
func ApplyOrderSnapshot(entries []OrderSkeletonEntry) int {
	imported := 0
	for _, entry := range entries {
		sessionOrderMu.Lock()
		current := skeletons[entry.ID]
		if current == nil || entry.LastSeen > current.lastSeen {
			skeletons[entry.ID] = &orderRecorded{
				kinds:    append([]string{}, entry.Kinds...),
				frags:    append([]string{}, entry.Frags...),
				tagHash:  entry.TagHash,
				model:    entry.Model,
				lastSeen: entry.LastSeen,
			}
			imported++
		}
		sessionOrderMu.Unlock()
	}
	return imported
}

// SessionResolveObserver mirrors SessionResolveObserver.
type SessionResolveObserver func(rawID string, resolution SessionOrderResolution)

// PersonaConversationOrder mirrors personaConversationOrder: the handle.ts
// wiring adapter. The observer is best-effort (a panicking observer never breaks
// resolution).
func PersonaConversationOrder(
	rawID string,
	history any,
	personaTag *string,
	declaredModel *string,
	laneToken *string,
	laneDiscriminator *string,
	onResolve SessionResolveObserver,
	msgIDs []string,
	readStoredMsgIDs func(rawKey string) ([]string, bool),
) string {
	tag := ""
	if personaTag != nil {
		tag = *personaTag
	}
	resolution := ResolveSessionOrder(rawID, history, &tag, declaredModel, laneToken, laneDiscriminator, msgIDs, readStoredMsgIDs)
	if onResolve != nil {
		func() {
			defer func() { _ = recover() }()
			onResolve(rawID, resolution)
		}()
	}
	return resolution.Key
}

func stringPointerOf(value string) *string {
	return &value
}

// SessionResolveNowMillis is the resolver clock seam (upstream Date.now()).
var SessionResolveNowMillis = func() int64 { return time.Now().UnixMilli() }
