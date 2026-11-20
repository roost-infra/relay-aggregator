package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"time"
)

// This file carries the stateful half of the session-layer port: the resident
// session pool (create/admit/evict), resident-weight accounting, the memory
// report, the nudge/compaction state transitions that mutate session.state, and
// the history-rewrite/coverage detectors.
//
// Upstream reaches persistence through the module-level getStore(); this port
// installs one through SetSessionStore. A nil store behaves exactly like an
// disabled store: eviction flush always succeeds, markDirty only bumps the
// revision, and no session is reloaded.

// SessionStore is the persistence seam (src/persist.ts). Only the calls the
// session layer makes are required; the store's own codecs, debounce timers and
// filesystem/DB backends stay in the host.
type SessionStore interface {
	// Enabled reports whether persistence is armed.
	Enabled() bool
	// LoadSync reloads a session from storage (nil when absent).
	LoadSync(id string, meta *SessionMeta) *Session
	// ScheduleSave mirrors the debounced writer.
	ScheduleSave(session *Session)
	// FlushSync writes a session synchronously; false means the flush failed
	// and the session must stay resident.
	FlushSync(session *Session) bool
	// FlushAll writes every session (shutdown path).
	FlushAll(sessions []*Session)
	// PersistForkSession writes a fork child under its parent.
	PersistForkSession(parentID string, session *Session) error
	// HasPending reports a queued debounced save.
	HasPending(id string) bool
}

// SessionBootStore is the optional boot-warm extension of SessionStore.
type SessionBootStore interface {
	// Boot hydrates up to maxSessions / maxBytes of recent sessions.
	Boot(maxSessions int, maxBytes int64) map[string]*Session
}

var sessionStoreMu sync.Mutex
var sessionStore SessionStore

// SetSessionStore installs the persistence seam (nil disables persistence).
func SetSessionStore(store SessionStore) {
	sessionStoreMu.Lock()
	sessionStore = store
	sessionStoreMu.Unlock()
}

// GetSessionStore returns the installed store (nil = disabled).
func GetSessionStore() SessionStore {
	sessionStoreMu.Lock()
	defer sessionStoreMu.Unlock()
	return sessionStore
}

// SessionLogger is the pool-level log seam (evictions, admission warnings).
var SessionLogger LogFunc

// SessionBiliVersion is the biliVersion metadata stamp createSession writes
// (the proxy's VERSION constant).
var SessionBiliVersion = ""

// EffectiveFileStorageMode is the storageMode metadata stamp (#3093).
var EffectiveFileStorageMode = func() string { return "" }

const (
	defaultMaxSessions      = 256
	defaultMaxResidentBytes = int64(4 * 1024 * 1024 * 1024)
	coldLoadEvictGraceMs    = int64(10 * 60 * 1000)
	evictedWeightCap        = 256
)

type residentWeightCache struct {
	revision int
	bytes    int64
}

type sessionPoolState struct {
	mu               sync.Mutex
	sessions         map[string]*Session
	maxSessions      int
	maxResidentBytes int64
	initialized      bool
	publishingForks  map[string]struct{}
	evictedWeights   map[string]int64
	evictedOrder     []string
	residentWeights  map[*Session]residentWeightCache
}

var pool = sessionPoolState{
	sessions:         map[string]*Session{},
	maxSessions:      defaultMaxSessions,
	maxResidentBytes: defaultMaxResidentBytes,
	publishingForks:  map[string]struct{}{},
	evictedWeights:   map[string]int64{},
	residentWeights:  map[*Session]residentWeightCache{},
}

// ConfigureSessionPool mirrors the knobs the proxy resolves before the pool is
// touched (sessions.max / sessions.residentMaxBytes).
func ConfigureSessionPool(maxSessions int, maxResidentBytes int64) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if maxSessions > 0 {
		pool.maxSessions = maxSessions
	}
	if maxResidentBytes > 0 {
		pool.maxResidentBytes = maxResidentBytes
	}
}

// MaxSessionsLimit reports the active count cap.
func MaxSessionsLimit() int {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.maxSessions
}

// MaxResidentBytesLimit reports the active byte budget.
func MaxResidentBytesLimit() int64 {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.maxResidentBytes
}

// CreateSession mirrors createSession: a fresh session with zero stats, the
// live-provenance metadata stamps, an initial kernel state, and empty block
// contents / pending retrievals.
func CreateSession(id string, meta *SessionMeta) *Session {
	now := time.Now().UnixMilli()
	session := &Session{
		ID:    id,
		Meta:  SessionMeta{},
		Stats: ZeroStats(),
		Metadata: map[string]any{
			"biliVersion": SessionBiliVersion,
			"storageMode": EffectiveFileStorageMode(),
		},
		State:             CreateInitialState(),
		CreatedAt:         now,
		LastSeen:          now,
		BlockContents:     NewLazyBlockContents(id, nil, nil),
		InFlight:          0,
		Persisted:         false,
		PendingRetrievals: []PendingRetrieval{},
	}
	if meta != nil {
		session.Meta.Protocol = meta.Protocol
		session.Meta.UpstreamOrigin = meta.UpstreamOrigin
		session.Meta.Label = meta.Label
	}
	return session
}

// revisionEpochOf mirrors `session.revisionEpoch ?? 0`.
func revisionEpochOf(session *Session) int {
	if session.RevisionEpoch == nil {
		return 0
	}
	return *session.RevisionEpoch
}

// MarkDirty mirrors markDirty: bump the revision and schedule a save.
func MarkDirty(session *Session) {
	revision := revisionEpochOf(session) + 1
	session.RevisionEpoch = &revision
	if store := GetSessionStore(); store != nil {
		store.ScheduleSave(session)
	}
}

// blockContentsOf materializes a resident lazy map for literal Session values
// (CreateSession always wires one).
func blockContentsOf(session *Session) *LazyBlockContents {
	if session.BlockContents == nil {
		session.BlockContents = NewLazyBlockContents(session.ID, nil, nil)
	}
	return session.BlockContents
}

// CacheBlockContent mirrors cacheBlockContent.
func CacheBlockContent(session *Session, blockID string, content BlockContent) {
	blockContentsOf(session).Set(blockID, content)
}

// SnapshotMessages mirrors snapshotMessages: replace the full-conversation
// snapshot with the latest client raw request; empty arrays never clobber a
// good snapshot.
func SnapshotMessages(session *Session, messages []CoreMessage) {
	if len(messages) > 0 {
		session.LastMessages = messages
		session.LastMessagesFolded = false
		if session.Metadata != nil {
			delete(session.Metadata, "handoffResponse")
		}
	}
}

func stampExisting(existing *Session, meta *SessionMeta) {
	existing.LastSeen = time.Now().UnixMilli()
	existing.Restored = false
	if meta == nil {
		return
	}
	if meta.Protocol != nil && existing.Meta.Protocol == nil {
		existing.Meta.Protocol = meta.Protocol
	}
	if meta.UpstreamOrigin != nil && existing.Meta.UpstreamOrigin == nil {
		existing.Meta.UpstreamOrigin = meta.UpstreamOrigin
	}
	if meta.Label != nil && existing.Meta.Label == nil {
		existing.Meta.Label = meta.Label
	}
}

// isColdLoadGraced mirrors isColdLoadGraced (#5782).
func isColdLoadGraced(session *Session) bool {
	if session.ColdLoadedAt == nil {
		return false
	}
	return time.Now().UnixMilli()-*session.ColdLoadedAt < coldLoadEvictGraceMs
}

func isColdLoadGracedAt(session *Session, now int64) bool {
	if session.ColdLoadedAt == nil {
		return false
	}
	return now-*session.ColdLoadedAt < coldLoadEvictGraceMs
}

// SessionPoolExhaustedError mirrors the two pool-exhaustion throw sites.
type SessionPoolExhaustedError struct {
	Max    int
	Reason string
}

func (err *SessionPoolExhaustedError) Error() string {
	return fmt.Sprintf("session pool exhausted (MAX_SESSIONS=%d; %s)", err.Max, err.Reason)
}

// ErrForkPublicationInProgress mirrors "child fork publication in progress".
var errForkPublicationInProgress = &ForkError{"child fork publication in progress"}

// ErrForkChildExists mirrors "child session already exists".
var errForkChildExists = &ForkError{"child session already exists"}

// ForkError is a fork-admission failure.
type ForkError struct{ Message string }

func (err *ForkError) Error() string { return err.Message }

// GetSession mirrors getSession: the resident session, a reload on a memory
// miss, or a freshly created one under the pool caps. The publication-race
// guard (#5044) fails loudly instead of adopting a fresh empty session.
func GetSession(id string, meta *SessionMeta) (*Session, error) {
	pool.mu.Lock()
	if _, publishing := pool.publishingForks[id]; publishing {
		pool.mu.Unlock()
		return nil, errForkPublicationInProgress
	}
	if existing := pool.sessions[id]; existing != nil {
		stampExisting(existing, meta)
		pool.mu.Unlock()
		return existing, nil
	}
	pool.mu.Unlock()

	if err := makeResidentRoom(0); err != nil {
		return nil, err
	}
	var reloaded *Session
	if store := GetSessionStore(); store != nil && store.Enabled() {
		reloaded = store.LoadSync(id, meta)
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()
	if existing := pool.sessions[id]; existing != nil {
		stampExisting(existing, meta)
		return existing, nil
	}
	return pool.adoptOrCreateLocked(id, meta, reloaded)
}

func (state *sessionPoolState) adoptOrCreateLocked(id string, meta *SessionMeta, reloaded *Session) (*Session, error) {
	if reloaded != nil {
		now := time.Now().UnixMilli()
		reloaded.LastSeen = now
		reloaded.Restored = false
		reloaded.Persisted = true
		reloaded.ColdLoadedAt = &now
		weight := state.sessionWeightLocked(reloaded)
		if err := state.makeResidentRoomLocked(weight); err != nil {
			return nil, err
		}
		if weight > state.maxResidentBytes {
			logf(SessionLogger, "warn", fmt.Sprintf("[session] %s live weight %d bytes exceeds the WHOLE resident pool budget (%d bytes) — the pool cannot hold it alongside peers; raise sessions.residentMaxBytes (env BILI_SESSION_RESIDENT_MAX_BYTES) toward your working-set total or close large sessions (#5782)",
				id, weight, state.maxResidentBytes))
		}
		state.sessions[id] = reloaded
		return reloaded, nil
	}
	if len(state.sessions) >= state.maxSessions {
		if !state.evictOldestLocked(true) {
			return nil, &SessionPoolExhaustedError{Max: state.maxSessions, Reason: "all in-flight"}
		}
	}
	session := CreateSession(id, meta)
	if err := state.makeResidentRoomLocked(state.sessionWeightLocked(session)); err != nil {
		return nil, err
	}
	state.sessions[id] = session
	return session, nil
}

func makeResidentRoom(incoming int64) error {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.makeResidentRoomLocked(incoming)
}

// makeResidentRoomLocked mirrors makeResidentRoom: the count cap is the HARD
// admission bound (grace may be overridden); the byte budget only limits the
// idle cache.
func (state *sessionPoolState) makeResidentRoomLocked(incoming int64) error {
	for len(state.sessions) >= state.maxSessions {
		if !state.evictOldestLocked(true) {
			reason := "active requests or failed saves prevent safe eviction"
			allInFlight := true
			for _, session := range state.sessions {
				if session.InFlight <= 0 {
					allInFlight = false
					break
				}
			}
			if allInFlight {
				reason = "all in-flight"
			}
			return &SessionPoolExhaustedError{Max: state.maxSessions, Reason: reason}
		}
	}
	for len(state.sessions) > 0 && state.residentBytesLocked()+incoming > state.maxResidentBytes {
		if !state.evictOldestLocked(false) {
			break
		}
	}
	return nil
}

// evictOldest mirrors evictOldest: flush + drop the least-recently-seen idle
// session. Refuses in-flight sessions and failed flushes; byte-budget callers
// skip cold-load-graced sessions unless overrideGrace is set.
func (state *sessionPoolState) evictOldestLocked(overrideGrace bool) bool {
	now := time.Now().UnixMilli()
	oldestID := ""
	oldestSeen := int64(0)
	for id, session := range state.sessions {
		if session.InFlight > 0 {
			continue
		}
		if !overrideGrace && isColdLoadGracedAt(session, now) {
			continue
		}
		if oldestID == "" || session.LastSeen < oldestSeen {
			oldestSeen = session.LastSeen
			oldestID = id
		}
	}
	if oldestID == "" {
		return false
	}
	session := state.sessions[oldestID]
	graceOverride := isColdLoadGracedAt(session, now)
	weight := state.sessionWeightLocked(session)
	if store := GetSessionStore(); store != nil {
		if !store.FlushSync(session) {
			return false
		}
	}
	delete(state.sessions, oldestID)
	state.stampEvictedWeightLocked(oldestID, weight)
	extra := ""
	if graceOverride {
		extra = ", cold-load grace overridden for count-cap admission"
	}
	logf(SessionLogger, "info", fmt.Sprintf("[session] evicted %s from resident pool (weight %d bytes, %d session(s) remain, budget %d bytes%s)",
		oldestID, weight, len(state.sessions), state.maxResidentBytes, extra))
	return true
}

func (state *sessionPoolState) stampEvictedWeightLocked(id string, bytes int64) {
	if _, seen := state.evictedWeights[id]; seen {
		delete(state.evictedWeights, id)
		state.removeEvictedOrder(id)
	}
	state.evictedWeights[id] = bytes
	state.evictedOrder = append(state.evictedOrder, id)
	for len(state.evictedWeights) > evictedWeightCap {
		oldest := state.evictedOrder[0]
		state.evictedOrder = state.evictedOrder[1:]
		delete(state.evictedWeights, oldest)
	}
}

func (state *sessionPoolState) removeEvictedOrder(id string) {
	for index, candidate := range state.evictedOrder {
		if candidate == id {
			state.evictedOrder = append(state.evictedOrder[:index], state.evictedOrder[index+1:]...)
			return
		}
	}
}

func (state *sessionPoolState) residentBytesLocked() int64 {
	var bytes int64
	for _, session := range state.sessions {
		bytes += state.sessionWeightLocked(session)
	}
	return bytes
}

// sessionWeightLocked is sessionWeight for callers already holding pool.mu.
func (state *sessionPoolState) sessionWeightLocked(session *Session) int64 {
	revision := revisionEpochOf(session)
	if cached, ok := state.residentWeights[session]; ok && cached.revision == revision {
		return cached.bytes
	}
	bytes := deepSizeOf(session)
	state.residentWeights[session] = residentWeightCache{revision: revision, bytes: bytes}
	return bytes
}

// ResidentBytes reports the pool's estimated resident weight.
func ResidentBytes() int64 {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.residentBytesLocked()
}

// InitSessions mirrors initSessions: idempotent boot warm-up. maxSessions is the
// sessionWarmMax knob; warmMaxBytes the boot byte budget.
func InitSessions(maxSessions int, maxBytes int64) {
	pool.mu.Lock()
	if pool.initialized {
		pool.mu.Unlock()
		return
	}
	pool.initialized = true
	pool.mu.Unlock()
	store := GetSessionStore()
	if store == nil || !store.Enabled() {
		return
	}
	bootStore, ok := store.(SessionBootStore)
	if !ok {
		return
	}
	loaded := bootStore.Boot(maxSessions, maxBytes)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for id, session := range loaded {
		pool.sessions[id] = session
	}
}

// AcquireInFlight mirrors acquireInFlight.
func AcquireInFlight(session *Session) {
	session.InFlight++
}

// ReleaseInFlight mirrors releaseInFlight: drop the in-flight marker, invalidate
// the weight cache, and discharge growth until the pool fits its budget.
func ReleaseInFlight(session *Session) {
	if session.InFlight > 0 {
		session.InFlight--
	}
	pool.mu.Lock()
	delete(pool.residentWeights, session)
	for pool.residentBytesLocked() > pool.maxResidentBytes && pool.evictOldestLocked(false) {
	}
	pool.mu.Unlock()
}

// TotalInFlight mirrors totalInFlight: the self-restart gate (#811) requires 0.
func TotalInFlight() int {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	total := 0
	for _, session := range pool.sessions {
		total += session.InFlight
	}
	return total
}

// WithSessionLock mirrors withSessionLock: serialize a critical section per
// session. Upstream chains promises and returns the callback's value; Go's
// equivalent is a mutex around an error-returning callback.
func WithSessionLock(session *Session, fn func() error) error {
	session.lockMu.Lock()
	defer session.lockMu.Unlock()
	return fn()
}

// ListSessions mirrors listSessions: most-recently-seen first.
func ListSessions() []*Session {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	out := make([]*Session, 0, len(pool.sessions))
	for _, session := range pool.sessions {
		out = append(out, session)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastSeen > out[j].LastSeen })
	return out
}

// SplitCanaryFreshMs is SPLIT_CANARY_FRESH_MS (#2170).
const SplitCanaryFreshMs int64 = 10 * 60 * 1000

// SplitSessionWarning mirrors SplitSessionWarning.
type SplitSessionWarning struct {
	Base     string            `json:"base"`
	Sessions []SplitSessionRow `json:"sessions"`
}

// SplitSessionRow is one session row of a split warning.
type SplitSessionRow struct {
	ID       string `json:"id"`
	Requests int    `json:"requests"`
	LastSeen int64  `json:"lastSeen"`
}

// SplitSessionWarnings mirrors splitSessionWarnings (#2170/#2165): the runtime
// canary for one conversation split across the raw id and a |sub: fork.
func SplitSessionWarnings(sessions []*Session, now int64) []SplitSessionWarning {
	byBase := map[string][]*Session{}
	order := []string{}
	for _, session := range sessions {
		if session.Metadata != nil && session.Metadata["personaNamespace"] == true {
			continue // designed split (#970/#1916)
		}
		base := session.ID
		if index := indexOfSubSeparator(session.ID); index >= 0 {
			base = session.ID[:index]
		}
		if _, seen := byBase[base]; !seen {
			order = append(order, base)
		}
		byBase[base] = append(byBase[base], session)
	}
	out := []SplitSessionWarning{}
	for _, base := range order {
		group := byBase[base]
		if len(group) < 2 {
			continue
		}
		fresh := []*Session{}
		for _, session := range group {
			if now-session.LastSeen < SplitCanaryFreshMs {
				fresh = append(fresh, session)
			}
		}
		anyTraffic := false
		anyChild := false
		for _, session := range fresh {
			if session.Stats.Requests > 0 {
				anyTraffic = true
			}
			if indexOfSubSeparator(session.ID) >= 0 {
				anyChild = true
			}
		}
		if len(fresh) >= 2 && anyTraffic && anyChild {
			rows := make([]SplitSessionRow, 0, len(fresh))
			for _, session := range fresh {
				rows = append(rows, SplitSessionRow{ID: session.ID, Requests: session.Stats.Requests, LastSeen: session.LastSeen})
			}
			out = append(out, SplitSessionWarning{Base: base, Sessions: rows})
		}
	}
	return out
}

func indexOfSubSeparator(id string) int {
	for index := 0; index+len("|sub:") <= len(id); index++ {
		if id[index:index+len("|sub:")] == "|sub:" {
			return index
		}
	}
	return -1
}

// PeekSession mirrors peekSession: a read-only in-memory lookup that never
// creates or reloads.
func PeekSession(id string) *Session {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.sessions[id]
}

// HasProcessedState mirrors hasProcessedState (#1086): memory first, then the
// persisted record.
func HasProcessedState(id string, meta *SessionMeta) bool {
	if session := PeekSession(id); session != nil {
		return processedEvidence(session)
	}
	store := GetSessionStore()
	if store == nil || !store.Enabled() {
		return false
	}
	reloaded := store.LoadSync(id, meta)
	return reloaded != nil && processedEvidence(reloaded)
}

func processedEvidence(session *Session) bool {
	return session.Stats.Requests > 0 ||
		(session.State != nil && session.State.NextBlockID > 1) ||
		blockContentsOf(session).Size() > 0
}

// DropSessionForGc mirrors dropSessionForGc (#1082): remove an idle session so
// a debounced writer cannot resurrect the file GC deleted.
func DropSessionForGc(id string) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	session := pool.sessions[id]
	if session == nil || session.InFlight > 0 {
		return false
	}
	delete(pool.sessions, id)
	return true
}

// derivedLegacyCanonicalId mirrors derivedLegacyCanonicalId (#760b).
func derivedLegacyCanonicalID(sessionID string) string {
	hash := sha256.Sum256([]byte("legacy:" + sessionID))
	return "pfa-" + hex.EncodeToString(hash[:])[:16]
}

// canonicalIdOf mirrors canonicalIdOf: pure, always pfa-*.
func canonicalIDOf(session *Session) string {
	if len(session.ID) >= 4 && session.ID[:4] == "pfa-" {
		return session.ID
	}
	if session.Metadata != nil {
		if value, ok := session.Metadata["canonicalId"].(string); ok && value != "" {
			return value
		}
	}
	return derivedLegacyCanonicalID(session.ID)
}

// EnsureCanonicalId mirrors ensureCanonicalId: materialize + persist the
// canonical id (idempotent).
func EnsureCanonicalID(session *Session) string {
	id := canonicalIDOf(session)
	if !(len(session.ID) >= 4 && session.ID[:4] == "pfa-") {
		ensureMetadata(session)
		if current, _ := session.Metadata["canonicalId"].(string); current != id {
			session.Metadata["canonicalId"] = id
			MarkDirty(session)
		}
	}
	return id
}

// FindSessionByCanonicalId mirrors findSessionByCanonicalId: read-only scan of
// the resident pool.
func FindSessionByCanonicalID(canonicalID string) *Session {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, session := range pool.sessions {
		if canonicalIDOf(session) == canonicalID {
			return session
		}
	}
	return nil
}

// PublishForkSession mirrors publishForkSession: refuse an existing child, then
// persist and adopt it. Upstream's async existence probe hits the DB; this port
// uses the store's synchronous load.
func PublishForkSession(session *Session, parentID string) error {
	pool.mu.Lock()
	if _, publishing := pool.publishingForks[session.ID]; publishing {
		pool.mu.Unlock()
		return errForkPublicationInProgress
	}
	pool.mu.Unlock()

	store := GetSessionStore()
	if PeekSession(session.ID) != nil {
		return errForkChildExists
	}
	if store != nil && store.Enabled() && store.LoadSync(session.ID, &session.Meta) != nil {
		return errForkChildExists
	}
	pool.mu.Lock()
	pool.publishingForks[session.ID] = struct{}{}
	pool.mu.Unlock()
	defer func() {
		pool.mu.Lock()
		delete(pool.publishingForks, session.ID)
		pool.mu.Unlock()
	}()

	if err := makeResidentRoom(SessionWeight(session)); err != nil {
		return err
	}
	if store != nil {
		if err := store.PersistForkSession(parentID, session); err != nil {
			return err
		}
		session.Persisted = store.Enabled()
	}
	pool.mu.Lock()
	pool.sessions[session.ID] = session
	pool.mu.Unlock()
	return nil
}

// --- resident weight -----------------------------------------------------

// utf16Length mirrors JavaScript's string length (UTF-16 code units).
func utf16Length(text string) int {
	units := 0
	for _, runeValue := range text {
		if runeValue > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

// deepSizeOf mirrors deepSizeOf: an estimated retained-byte count that never
// serializes a second copy. Go has no V8 object layout, so the walker uses the
// same constants over the Go representation (string 32+2/unit, number/bool 8,
// object 64 + 16/key, map entry 32+key+value, slice item 8+value). It is
// deterministic and cached by revision like upstream; cross-runtime byte
// equality is not a goal (see doc.go).
func deepSizeOf(value any) int64 {
	seen := map[uintptr]struct{}{}
	return deepSizeValue(reflect.ValueOf(value), seen)
}

func deepSizeValue(value reflect.Value, seen map[uintptr]struct{}) int64 {
	if !value.IsValid() {
		return 8
	}
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return 8
		}
		return deepSizeValue(value.Elem(), seen)
	case reflect.Ptr:
		if value.IsNil() {
			return 8
		}
		if _, ok := seen[value.Pointer()]; ok {
			return 0
		}
		seen[value.Pointer()] = struct{}{}
		if lazy, ok := value.Interface().(*LazyBlockContents); ok && lazy.IsDropped() {
			return 64
		}
		if lazy, ok := value.Interface().(*LazyMetadata); ok && lazy.IsDropped() {
			return 64
		}
		if lazy, ok := value.Interface().(*LazyContentStore); ok && lazy.IsDropped() {
			return 64
		}
		return deepSizeValue(value.Elem(), seen)
	case reflect.String:
		return 32 + int64(utf16Length(value.String()))*2
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return 8
	case reflect.Map:
		if value.IsNil() {
			return 8
		}
		if _, ok := seen[value.Pointer()]; ok {
			return 0
		}
		seen[value.Pointer()] = struct{}{}
		total := int64(64)
		iter := value.MapRange()
		for iter.Next() {
			total += 32 + deepSizeValue(iter.Key(), seen) + deepSizeValue(iter.Value(), seen)
		}
		return total
	case reflect.Slice:
		if value.IsNil() {
			return 8
		}
		if _, ok := seen[value.Pointer()]; ok {
			return 0
		}
		seen[value.Pointer()] = struct{}{}
		total := int64(64)
		for index := 0; index < value.Len(); index++ {
			total += 8 + deepSizeValue(value.Index(index), seen)
		}
		return total
	case reflect.Array:
		total := int64(64)
		for index := 0; index < value.Len(); index++ {
			total += 8 + deepSizeValue(value.Index(index), seen)
		}
		return total
	case reflect.Struct:
		total := int64(64)
		valueType := value.Type()
		for index := 0; index < value.NumField(); index++ {
			field := valueType.Field(index)
			if field.PkgPath != "" { // unexported
				continue
			}
			total += 16 + int64(utf16Length(field.Name))*2 + deepSizeValue(value.Field(index), seen)
		}
		return total
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return 8
	}
	return 8
}

// SessionWeight mirrors sessionWeight: the revision-cached retained-byte
// estimate for one session.
func SessionWeight(session *Session) int64 {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.sessionWeightLocked(session)
}

// ResidentFieldBreakdown mirrors ResidentFieldBreakdown (#R3 diagnostics).
type ResidentFieldBreakdown struct {
	LastMessages   int64 `json:"lastMessages"`
	PluginSnapshot int64 `json:"pluginSnapshot"`
	BlockContents  int64 `json:"blockContents"`
	ContentStore   int64 `json:"contentStore"`
	State          int64 `json:"state"`
	Metadata       int64 `json:"metadata"`
	Other          int64 `json:"other"`
	Total          int64 `json:"total"`
}

// ResidentBreakdown mirrors residentBreakdown: per-field resident bytes whose
// columns sum to total (other absorbs the clamped remainder).
func ResidentBreakdown(session *Session) ResidentFieldBreakdown {
	total := SessionWeight(session)
	lastMessages := int64(0)
	if session.LastMessages != nil {
		lastMessages = deepSizeOf(session.LastMessages)
	}
	pluginSnapshot := int64(0)
	if session.PluginSnapshot != nil {
		pluginSnapshot = deepSizeOf(session.PluginSnapshot)
	}
	blockContents := deepSizeOf(blockContentsOf(session))
	contentStore := int64(0)
	if session.ContentStore != nil {
		contentStore = deepSizeOf(session.ContentStore)
	}
	state := deepSizeOf(session.State)
	metadata := deepSizeOf(session.Metadata)
	other := max(int64(0), total-lastMessages-pluginSnapshot-blockContents-contentStore-state-metadata)
	return ResidentFieldBreakdown{
		LastMessages:   lastMessages,
		PluginSnapshot: pluginSnapshot,
		BlockContents:  blockContents,
		ContentStore:   contentStore,
		State:          state,
		Metadata:       metadata,
		Other:          other,
		Total:          total,
	}
}

// MemoryPoolReport is MemoryReport.pool.
type MemoryPoolReport struct {
	Sessions      int   `json:"sessions"`
	MaxSessions   int   `json:"maxSessions"`
	ResidentBytes int64 `json:"residentBytes"`
	BudgetBytes   int64 `json:"budgetBytes"`
}

// MemorySessionRow is one MemoryReport.sessions row.
type MemorySessionRow struct {
	ID           string                 `json:"id"`
	InFlight     int                    `json:"inFlight"`
	LastSeen     int64                  `json:"lastSeen"`
	Revision     int                    `json:"revision"`
	ColdLoadedAt *int64                 `json:"coldLoadedAt,omitempty"`
	Fields       ResidentFieldBreakdown `json:"fields"`
}

// MemoryReport mirrors MemoryReport: the /__bili/memory diagnostics payload.
type MemoryReport struct {
	Pool      MemoryPoolReport       `json:"pool"`
	Breakdown ResidentFieldBreakdown `json:"breakdown"`
	Sessions  []MemorySessionRow     `json:"sessions"`
}

// MemoryReportOf mirrors memoryReport: budget vs resident totals, per-field
// sums, and the heaviest sessions first.
func MemoryReportOf() MemoryReport {
	pool.mu.Lock()
	sessions := make([]*Session, 0, len(pool.sessions))
	for _, session := range pool.sessions {
		sessions = append(sessions, session)
	}
	maxSessions := pool.maxSessions
	budget := pool.maxResidentBytes
	pool.mu.Unlock()

	rows := make([]MemorySessionRow, 0, len(sessions))
	sums := ResidentFieldBreakdown{}
	for _, session := range sessions {
		fields := ResidentBreakdown(session)
		sums.LastMessages += fields.LastMessages
		sums.PluginSnapshot += fields.PluginSnapshot
		sums.BlockContents += fields.BlockContents
		sums.Metadata += fields.Metadata
		sums.ContentStore += fields.ContentStore
		sums.State += fields.State
		sums.Other += fields.Other
		sums.Total += fields.Total
		rows = append(rows, MemorySessionRow{
			ID:           session.ID,
			InFlight:     session.InFlight,
			LastSeen:     session.LastSeen,
			Revision:     revisionEpochOf(session),
			ColdLoadedAt: session.ColdLoadedAt,
			Fields:       fields,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Fields.Total > rows[j].Fields.Total })
	return MemoryReport{
		Pool: MemoryPoolReport{
			Sessions:      len(sessions),
			MaxSessions:   maxSessions,
			ResidentBytes: ResidentBytes(),
			BudgetBytes:   budget,
		},
		Breakdown: sums,
		Sessions:  rows,
	}
}

// ResidentPressure mirrors ResidentPressure (#3918/#5782).
type ResidentPressure struct {
	Permanent     bool
	WeightBytes   *int64
	OtherBytes    int64
	ResidentBytes int64
	BudgetBytes   int64
}

// ResidentPressureOf mirrors residentPressure: can this session's view survive
// BETWEEN model requests under the current pool state?
func ResidentPressureOf(id string) ResidentPressure {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	resident := pool.sessions[id]
	var self int64
	if resident != nil {
		self = pool.sessionWeightLocked(resident)
	}
	total := pool.residentBytesLocked()
	known, hasKnown := pool.evictedWeights[id]
	var weightBytes *int64
	if hasKnown {
		value := max(known, self)
		weightBytes = &value
	} else if resident != nil {
		value := self
		weightBytes = &value
	}
	graced := resident != nil && isColdLoadGraced(resident)
	permanent := weightBytes != nil && !graced && *weightBytes+(total-self) > pool.maxResidentBytes
	return ResidentPressure{
		Permanent:     permanent,
		WeightBytes:   weightBytes,
		OtherBytes:    total - self,
		ResidentBytes: total,
		BudgetBytes:   pool.maxResidentBytes,
	}
}

// --- session state transitions ------------------------------------------

// RefFloorRawID mirrors REF_FLOOR_RAW_ID.
const RefFloorRawID = "bili:ref-floor"

// ResetSessionCompression mirrors resetSessionCompression: a full native-
// compaction rebase. Every pre-compaction evidence channel is dropped so the
// rebuilt conversation cannot be sized by a payload lineage that no longer
// exists.
func ResetSessionCompression(session *Session) {
	session.State = CreateInitialState()
	blockContentsOf(session).Clear()
	session.ContentStore = nil
	session.ContentStoreDirty = true
	session.PendingRetrievals = []PendingRetrieval{}
	ensureMetadata(session)
	delete(session.Metadata, "ccrUndelivered")
	delete(session.Metadata, "ccrDropNotes")
	session.CCRReconcilePending = false
	session.Stats.LastInputTokens = 0
	session.Stats.LastInputTokensSource = nil
	session.Stats.OverflowArmTokens = nil
	session.Stats.OverflowArmCompletionReserve = nil
	session.Stats.OverflowArmMismatchWarned = nil
	zero := 0.0
	session.Stats.LocalInputEstimate = &zero
	session.Stats.LastUsageGradeTokens = nil
	session.Stats.LastInputTokensOrigin = nil
	session.Stats.CalibratedEstimate = nil
	session.Stats.CalibratedEstimateOrigin = nil
	session.Stats.CalibratedEstimateModel = nil
	session.Stats.CalibrationRing = nil
	session.Stats.LastLocalTextEstimate = nil
	session.Stats.LastLocalTextEstimateOrigin = nil
	session.Stats.LastCalibrationPolicy = nil
	session.Stats.LastCalibrationPolicyOrigin = nil
	session.Stats.ContextEstimateTokens = nil
	session.Stats.ContextEstimateCalibrated = nil
	delete(session.Metadata, "postRebuildAnchor")
	session.Stats.ContextTokens = 0
	session.Stats.ContextTokensSource = nil
	session.Metadata["nativeCompactionAt"] = time.Now().UnixMilli()
	MarkDirty(session)
}

// MarkNativeCompactionBoundary mirrors markNativeCompactionBoundary: arm the
// pending rebase consumed by reconcileNativeCompactionBoundary.
func MarkNativeCompactionBoundary(session *Session) {
	ensureMetadata(session)["nativeCompactionBoundary"] = map[string]any{
		"at":            time.Now().UnixMilli(),
		"pendingRebase": true,
	}
	MarkDirty(session)
}

// ReconcileNativeCompactionBoundary mirrors reconcileNativeCompactionBoundary:
// rebase once, pin the pre-rebase ref high-water mark so a ref the model still
// remembers is never re-allocated (#2592/F5), and record the rebase time.
func ReconcileNativeCompactionBoundary(session *Session) bool {
	if session.Metadata == nil {
		return false
	}
	boundary, ok := session.Metadata["nativeCompactionBoundary"].(map[string]any)
	if !ok || !jsTruthy(boundary["pendingRebase"]) {
		return false
	}
	highestBefore := HighestUsedIndex(session.State.MessageRefs)
	ResetSessionCompression(session)
	if highestBefore > 0 && ReserveRefsThrough(session, highestBefore) {
		MarkDirty(session)
	}
	updated := map[string]any{}
	for key, value := range boundary {
		updated[key] = value
	}
	updated["pendingRebase"] = false
	updated["rebasedAt"] = time.Now().UnixMilli()
	session.Metadata["nativeCompactionBoundary"] = updated
	MarkDirty(session)
	return true
}

// MarkCompactionBoundary mirrors markCompactionBoundary (#395): arm the
// archive-on-next-processTurn boundary.
func MarkCompactionBoundary(session *Session) {
	ensureMetadata(session)["compactionBoundary"] = map[string]any{
		"at":      time.Now().UnixMilli(),
		"pending": true,
	}
	MarkDirty(session)
}

// PreCompactionArchive is the metadata.preCompactionArchive shape: block id ->
// (at, reason). Ordered by block id for determinism.
type PreCompactionArchive map[string]PreCompactionArchiveEntry

// PreCompactionArchiveEntry is one archive record.
type PreCompactionArchiveEntry struct {
	At     int64  `json:"at"`
	Reason string `json:"reason"`
}

// PreCompactionArchiveOf mirrors preCompactionArchiveOf.
func PreCompactionArchiveOf(session *Session) PreCompactionArchive {
	return readPreCompactionArchive(session)
}

func readPreCompactionArchive(session *Session) PreCompactionArchive {
	archive := PreCompactionArchive{}
	if session.Metadata == nil {
		return archive
	}
	switch raw := session.Metadata["preCompactionArchive"].(type) {
	case PreCompactionArchive:
		for key, value := range raw {
			archive[key] = value
		}
	case map[string]any:
		for key, value := range raw {
			if entry, ok := value.(map[string]any); ok {
				at, _ := jsNumber(entry["at"])
				reason, _ := entry["reason"].(string)
				archive[key] = PreCompactionArchiveEntry{At: int64(at), Reason: reason}
			}
		}
	}
	return archive
}

func writePreCompactionArchive(session *Session, archive PreCompactionArchive) {
	ensureMetadata(session)
	value := map[string]any{}
	for key, entry := range archive {
		value[key] = map[string]any{"at": entry.At, "reason": entry.Reason}
	}
	session.Metadata["preCompactionArchive"] = value
}

// ReserveRefsThrough mirrors reserveRefsThrough: raise the session's ref floor
// to at least index (no-op when the map already reaches that high).
func ReserveRefsThrough(session *Session, index int) bool {
	if index <= HighestUsedIndex(session.State.MessageRefs) {
		return false
	}
	ref, err := IndexToRef(index)
	if err != nil {
		return false
	}
	session.State.MessageRefs.ByRaw[RefFloorRawID] = ref
	return true
}

// ApplyCompactionArchive mirrors applyCompactionArchive (#395): archive blocks
// that deactivated across the boundary, then prune byRaw/byRef to the live raw
// ids while pinning the high-water mark.
func ApplyCompactionArchive(session *Session, activeBefore map[string]struct{}, liveRawIDs []string, log LogFunc) {
	if session.Metadata == nil {
		return
	}
	boundary, ok := session.Metadata["compactionBoundary"].(map[string]any)
	if !ok || !jsTruthy(boundary["pending"]) {
		return
	}
	activeAfter := map[string]struct{}{}
	for _, block := range session.State.Blocks {
		if block.Active {
			activeAfter[block.BlockID] = struct{}{}
		}
	}
	deactivated := make([]string, 0)
	for id := range activeBefore {
		if _, stillActive := activeAfter[id]; !stillActive {
			deactivated = append(deactivated, id)
		}
	}
	sort.Strings(deactivated)
	if len(deactivated) > 0 {
		archive := readPreCompactionArchive(session)
		at := time.Now().UnixMilli()
		for _, id := range deactivated {
			archive[id] = PreCompactionArchiveEntry{At: at, Reason: "content replaced by client native compaction summary"}
		}
		writePreCompactionArchive(session, archive)
	}

	live := make(map[string]struct{}, len(liveRawIDs))
	for _, id := range liveRawIDs {
		live[id] = struct{}{}
	}
	droppedIDs := map[string]struct{}{}
	for id := range session.State.MessageRefs.ByRaw {
		if id == RefFloorRawID {
			continue
		}
		if _, liveID := live[id]; !liveID {
			droppedIDs[id] = struct{}{}
		}
	}
	coverageNote := ""
	if len(droppedIDs) > 0 {
		affected := make([]string, 0)
		for _, block := range session.State.Blocks {
			for _, id := range block.EffectiveMessageIDs {
				if _, dropped := droppedIDs[id]; dropped {
					affected = append(affected, block.BlockID)
					break
				}
			}
		}
		coverageNote = fmt.Sprintf("; %d ref(s) dropped", len(droppedIDs))
		if len(affected) > 0 {
			coverageNote += ", covering block(s) " + joinStrings(affected, ", ")
		}
	}
	pruneRefsToLiveIDs(session, live)

	updated := map[string]any{}
	for key, value := range boundary {
		updated[key] = value
	}
	updated["pending"] = false
	updated["archivedAt"] = time.Now().UnixMilli()
	updated["archivedBlocks"] = deactivated
	session.Metadata["compactionBoundary"] = updated
	MarkDirty(session)
	detail := ""
	if len(deactivated) > 0 {
		detail = " (" + joinStrings(deactivated, ", ") + ")"
	}
	logf(log, "info", fmt.Sprintf("[%s] native compaction boundary: archived %d pre-compaction block(s)%s; pruned ref maps to %d live raw id(s)%s",
		session.ID, len(deactivated), detail, len(live), coverageNote))
}

// pruneRefsToLiveIds mirrors pruneRefsToLiveIds: keep the same map objects
// (session.state stays the object the kernel mutates), re-pin the high-water
// mark through REF_FLOOR_RAW_ID, and tombstone freed refs in deadRefs (#3302).
func pruneRefsToLiveIDs(session *Session, liveRawIDs map[string]struct{}) {
	highestBefore := HighestUsedIndex(session.State.MessageRefs)
	prunedByRaw := map[string]string{}
	for rawID, ref := range session.State.MessageRefs.ByRaw {
		if _, live := liveRawIDs[rawID]; live {
			prunedByRaw[rawID] = ref
		}
	}
	prunedMap := MessageRefMap{ByRaw: prunedByRaw, ByRef: map[string]string{}}
	if highestBefore > HighestUsedIndex(prunedMap) {
		if ref, err := IndexToRef(highestBefore); err == nil {
			prunedByRaw[RefFloorRawID] = ref
		}
	}
	prunedByRef := map[string]string{}
	droppedRefs := make([]string, 0)
	for ref, rawID := range session.State.MessageRefs.ByRef {
		if _, live := liveRawIDs[rawID]; live {
			prunedByRef[ref] = rawID
		} else {
			droppedRefs = append(droppedRefs, ref)
		}
	}
	session.State.MessageRefs.ByRaw = prunedByRaw
	session.State.MessageRefs.ByRef = prunedByRef
	if len(droppedRefs) > 0 {
		merged := map[string]struct{}{}
		for _, ref := range session.State.DeadRefs {
			merged[ref] = struct{}{}
		}
		for _, ref := range droppedRefs {
			merged[ref] = struct{}{}
		}
		sorted := make([]string, 0, len(merged))
		for ref := range merged {
			sorted = append(sorted, ref)
		}
		sort.SliceStable(sorted, func(i, j int) bool {
			return refSortNumber(sorted[i]) < refSortNumber(sorted[j])
		})
		if len(sorted) > 0 {
			session.State.DeadRefs = sorted
		} else {
			session.State.DeadRefs = nil
		}
	}
}

func refSortNumber(ref string) float64 {
	text := ref
	if len(text) > 0 && text[0] == 'm' {
		text = text[1:]
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0
	}
	return number
}

// ReapDestroyedSubstrate mirrors reapDestroyedSubstrate (#2695): RE MOVE blocks
// whose covered substrate the client destroyed, keep their blockContents, and
// archive them with the #395 machinery's reason text.
func ReapDestroyedSubstrate(session *Session, blockIDs []string, liveRawIDs []string, log LogFunc) []string {
	if len(blockIDs) == 0 || len(session.State.Blocks) == 0 {
		return []string{}
	}
	present := map[string]struct{}{}
	for _, block := range session.State.Blocks {
		present[block.BlockID] = struct{}{}
	}
	reaped := make([]string, 0, len(blockIDs))
	remove := map[string]struct{}{}
	for _, id := range blockIDs {
		if _, exists := present[id]; exists {
			reaped = append(reaped, id)
			remove[id] = struct{}{}
		}
	}
	if len(reaped) == 0 {
		return []string{}
	}
	remaining := make([]*CompressionBlock, 0, len(session.State.Blocks)-len(reaped))
	for _, block := range session.State.Blocks {
		if _, drop := remove[block.BlockID]; !drop {
			remaining = append(remaining, block)
		}
	}
	session.State.Blocks = remaining
	archive := readPreCompactionArchive(session)
	at := time.Now().UnixMilli()
	for _, id := range reaped {
		archive[id] = PreCompactionArchiveEntry{At: at, Reason: "covered substrate destroyed by unannounced client history rewrite (#2695)"}
	}
	writePreCompactionArchive(session, archive)
	live := make(map[string]struct{}, len(liveRawIDs))
	for _, id := range liveRawIDs {
		live[id] = struct{}{}
	}
	pruneRefsToLiveIDs(session, live)
	MarkDirty(session)
	logf(log, "info", fmt.Sprintf("[%s] zombie fold reap: removed %d block(s) (%s) from ACP state; blockContents retained, refs pruned to live ids (#2695)",
		session.ID, len(reaped), joinStrings(reaped, ", ")))
	return reaped
}

// --- rewrite / coverage detectors ---------------------------------------

const (
	rewriteMinKnownRefs  = 20
	rewriteMaxKnownRatio = 0.5
	// RewriteMinIncomingTotal is REWRITE_MIN_INCOMING_TOTAL (#1075).
	RewriteMinIncomingTotal = 10
)

// FoldReconcileHint is the Pick<FoldReconcileResult,"kind"|"unmatched"> the
// rewrite detector consults (#4131).
type FoldReconcileHint struct {
	Kind      string
	Unmatched int
}

// RewriteDetection mirrors RewriteDetection.
type RewriteDetection struct {
	Detected       bool
	KnownBefore    int
	IncomingTotal  int
	KnownIncoming  int
	ChurnExplained bool
}

// DetectUnannouncedHistoryRewrite mirrors detectUnannouncedHistoryRewrite
// (#1001/#1075/#4131). TIMING INVARIANT: callers must capture knownRefsBefore
// BEFORE processTurn.
func DetectUnannouncedHistoryRewrite(session *Session, knownRefsBefore map[string]struct{}, liveRawIDs []string, reconcile *FoldReconcileHint) RewriteDetection {
	knownBefore := len(knownRefsBefore)
	if _, hasFloor := knownRefsBefore[RefFloorRawID]; hasFloor {
		knownBefore--
	}
	incomingTotal := 0
	knownIncoming := 0
	for _, id := range liveRawIDs {
		incomingTotal++
		if _, known := knownRefsBefore[id]; known {
			knownIncoming++
		}
	}
	rawDetected := knownBefore >= rewriteMinKnownRefs &&
		session.State != nil && len(session.State.Blocks) > 0 &&
		incomingTotal >= RewriteMinIncomingTotal &&
		knownIncoming > 0 &&
		float64(knownIncoming)/float64(incomingTotal) < rewriteMaxKnownRatio &&
		float64(knownIncoming)/float64(knownBefore) < rewriteMaxKnownRatio
	churnExplained := rawDetected && reconcile != nil &&
		(reconcile.Kind == "reanchored" || reconcile.Kind == "resend") &&
		reconcile.Unmatched == 0
	return RewriteDetection{
		Detected:       rawDetected && !churnExplained,
		KnownBefore:    knownBefore,
		IncomingTotal:  incomingTotal,
		KnownIncoming:  knownIncoming,
		ChurnExplained: churnExplained,
	}
}

// FoldCoverage mirrors FoldCoverage.
type FoldCoverage struct {
	Expected int
	Matched  int
}

// FoldCoverageOf mirrors foldCoverage (#1195): how many covered ids are present
// in the resent history, or nil when coverage is complete (or nothing was
// covered).
func FoldCoverageOf(coveredBefore map[string]struct{}, liveRawIDs []string) *FoldCoverage {
	if len(coveredBefore) == 0 {
		return nil
	}
	incoming := make(map[string]struct{}, len(liveRawIDs))
	for _, id := range liveRawIDs {
		incoming[id] = struct{}{}
	}
	matched := 0
	for id := range coveredBefore {
		if _, ok := incoming[id]; ok {
			matched++
		}
	}
	if matched < len(coveredBefore) {
		return &FoldCoverage{Expected: len(coveredBefore), Matched: matched}
	}
	return nil
}

// CoveredBlock is the structural input coveredRealHistoryIds reads.
type CoveredBlock struct {
	Active              bool
	EffectiveMessageIDs []string
}

// CoveredRealHistoryIds mirrors coveredRealHistoryIds (#2627): active blocks'
// effective ids minus outbound-only turn separators.
func CoveredRealHistoryIDs(blocks []CoveredBlock) map[string]struct{} {
	covered := map[string]struct{}{}
	for _, block := range blocks {
		if !block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			if IsResponsesTurnSeparatorID(id) {
				continue
			}
			covered[id] = struct{}{}
		}
	}
	return covered
}

// CoveredRealHistoryIDsFromBlocks is CoveredRealHistoryIDs over kernel blocks.
func CoveredRealHistoryIDsFromBlocks(blocks []*CompressionBlock) map[string]struct{} {
	covered := map[string]struct{}{}
	for _, block := range blocks {
		if !block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			if IsResponsesTurnSeparatorID(id) {
				continue
			}
			covered[id] = struct{}{}
		}
	}
	return covered
}

// ResponsesTurnSeparatorIDPrefix mirrors RESPONSES_TURN_SEPARATOR_ID_PREFIX.
const ResponsesTurnSeparatorIDPrefix = "responses-turn-separator:"

// IsResponsesTurnSeparatorID mirrors isResponsesTurnSeparatorId.
func IsResponsesTurnSeparatorID(id string) bool {
	return len(id) >= len(ResponsesTurnSeparatorIDPrefix) && id[:len(ResponsesTurnSeparatorIDPrefix)] == ResponsesTurnSeparatorIDPrefix
}

// FlushAllSessions mirrors flushAllSessions: the shutdown sweep. Upstream is
// async; the Go store contract is synchronous.
func FlushAllSessions() {
	store := GetSessionStore()
	if store == nil {
		return
	}
	pool.mu.Lock()
	sessions := make([]*Session, 0, len(pool.sessions))
	for _, session := range pool.sessions {
		sessions = append(sessions, session)
	}
	pool.mu.Unlock()
	store.FlushAll(sessions)
}

// ResetSessionsForTest mirrors _resetSessionsForTest. A fresh process boots with
// initialized=false; tests that re-run InitSessions need that reset too.
func ResetSessionsForTest(maxSessions *int, maxResidentBytes *int64) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if maxSessions != nil {
		pool.maxSessions = max(1, *maxSessions)
	}
	if maxResidentBytes != nil {
		pool.maxResidentBytes = max(1, *maxResidentBytes)
	}
	pool.initialized = false
	for _, session := range pool.sessions {
		if session.InFlight > 0 {
			session.InFlight = 0
		}
	}
	pool.sessions = map[string]*Session{}
	pool.evictedWeights = map[string]int64{}
	pool.evictedOrder = nil
	pool.residentWeights = map[*Session]residentWeightCache{}
}

// SessionsSizeForTest mirrors _sessionsSizeForTest.
func SessionsSizeForTest() int {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return len(pool.sessions)
}

// AddSessionForTest admits a session into the resident pool without store IO.
func AddSessionForTest(session *Session) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.sessions[session.ID] = session
}
