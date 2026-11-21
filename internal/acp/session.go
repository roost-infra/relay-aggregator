package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// This file ports the proxy session layer from the billion-context checkout:
//
//	src/session.ts  the Session type and every export that does not need the
//	                host store/filesystem: lazy block contents / lazy metadata
//	                / lazy content store, effective-config stamping and
//	                resolution, stale-anchor and usage-evidence readers,
//	                status baselines, nudge stamps / reject / restore / hold,
//	                aborted-turn and truncated-upstream notes, the post-rebuild
//	                anchor, resident weight / breakdown / pool reports,
//	                diagnostics, native-compaction and zombie-reap state
//	                transitions, rewrite/coverage detectors and the resident
//	                session pool (eviction + reports).
//
// The persistence host (src/persist.ts) is a seam: SessionStore below.
// Upstream reaches it through a module-level getStore(); this port installs one
// through SetSessionStore, and a nil store means "persistence disabled" (the
// same observable behavior as store.enabled === false). Filesystem walks and
// debounced writers stay in the host.
//
// Go has no JavaScript Proxy, so the transparent lazy wrappers become explicit
// types with the same refusal semantics: an unrecoverable re-materialization
// panics with the upstream message (upstream throws). Session.Metadata is a
// plain map; LazyMetadata is the standalone wrapper a persistence layer can
// hand around.

// BlockView mirrors BlockView.
type BlockView struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

// BlockContent mirrors BlockContent. One is nil when the one-level view is
// byte-identical to Full (leaf blocks, #401).
type BlockContent struct {
	One  *BlockView `json:"one"`
	Full BlockView  `json:"full"`
}

// LazyBlockContentsLoader re-materializes a session's block contents.
type LazyBlockContentsLoader func(id string, meta *SessionMeta) map[string]BlockContent

// LazyBlockContents mirrors LazyBlockContents: a map that folds away after a
// save captured it and re-materializes on first access. The loader is bound to
// one store instance upstream; here it is a plain callback.
type LazyBlockContents struct {
	SessionID   string
	SessionMeta *SessionMeta
	Load        LazyBlockContentsLoader

	contents map[string]BlockContent
	dropped  bool
}

// NewLazyBlockContents mirrors the constructor. A nil loader makes Drop a
// no-op (a map that cannot be re-materialized must never drop).
func NewLazyBlockContents(sessionID string, meta *SessionMeta, loader LazyBlockContentsLoader) *LazyBlockContents {
	return &LazyBlockContents{
		SessionID:   sessionID,
		SessionMeta: meta,
		Load:        loader,
		contents:    map[string]BlockContent{},
	}
}

// NewBlockContentsFrom builds a resident (never-dropped) lazy map.
func NewBlockContentsFrom(values map[string]BlockContent) *LazyBlockContents {
	copied := make(map[string]BlockContent, len(values))
	for key, value := range values {
		copied[key] = value
	}
	return &LazyBlockContents{contents: copied}
}

func (lazy *LazyBlockContents) ensureMap() {
	if lazy.contents == nil {
		lazy.contents = map[string]BlockContent{}
	}
}

// Drop folds the resident contents away. No-op without a wired loader.
func (lazy *LazyBlockContents) Drop() {
	if lazy.dropped || lazy.Load == nil {
		return
	}
	lazy.contents = map[string]BlockContent{}
	lazy.dropped = true
}

// IsDropped mirrors `isDropped`.
func (lazy *LazyBlockContents) IsDropped() bool { return lazy.dropped }

// materialize mirrors the private ensure(): it restores the record or panics
// with the upstream "refusing the thinned view" error.
func (lazy *LazyBlockContents) materialize() {
	if !lazy.dropped {
		return
	}
	if lazy.Load != nil {
		if record := lazy.Load(lazy.SessionID, lazy.SessionMeta); record != nil {
			lazy.contents = record
			lazy.dropped = false
			return
		}
	}
	panic("[persist] resident block contents for " + lazy.SessionID +
		" could not be re-materialized from the store — refusing the thinned view")
}

// Get mirrors Map.get.
func (lazy *LazyBlockContents) Get(key string) (BlockContent, bool) {
	lazy.materialize()
	value, ok := lazy.contents[key]
	return value, ok
}

// Has mirrors Map.has.
func (lazy *LazyBlockContents) Has(key string) bool {
	lazy.materialize()
	_, ok := lazy.contents[key]
	return ok
}

// Set mirrors Map.set.
func (lazy *LazyBlockContents) Set(key string, value BlockContent) {
	lazy.materialize()
	lazy.ensureMap()
	lazy.contents[key] = value
}

// Delete mirrors Map.delete.
func (lazy *LazyBlockContents) Delete(key string) bool {
	lazy.materialize()
	if _, ok := lazy.contents[key]; !ok {
		return false
	}
	delete(lazy.contents, key)
	return true
}

// Clear mirrors an explicit Map.clear (a real clear, not a drop).
func (lazy *LazyBlockContents) Clear() {
	lazy.dropped = false
	lazy.contents = map[string]BlockContent{}
}

// Size mirrors Map.size.
func (lazy *LazyBlockContents) Size() int {
	lazy.materialize()
	return len(lazy.contents)
}

// Keys mirrors Map.keys in insertion order where known; Go maps are ordered
// lexicographically for determinism.
func (lazy *LazyBlockContents) Keys() []string {
	lazy.materialize()
	keys := make([]string, 0, len(lazy.contents))
	for key := range lazy.contents {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// Values mirrors Map.values in key order.
func (lazy *LazyBlockContents) Values() []BlockContent {
	keys := lazy.Keys()
	values := make([]BlockContent, 0, len(keys))
	for _, key := range keys {
		values = append(values, lazy.contents[key])
	}
	return values
}

// Entries mirrors Map.entries in key order.
func (lazy *LazyBlockContents) Entries() []BlockContentEntry {
	keys := lazy.Keys()
	entries := make([]BlockContentEntry, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, BlockContentEntry{Key: key, Value: lazy.contents[key]})
	}
	return entries
}

// BlockContentEntry is one key/value pair.
type BlockContentEntry struct {
	Key   string
	Value BlockContent
}

// LazyMetadataLoader re-materializes a session's metadata record.
type LazyMetadataLoader func(id string, meta *SessionMeta) map[string]any

// LazyMetadata mirrors lazyMetadata: a metadata record that starts folded away
// and re-materializes from the store on the first access. An unrecoverable drop
// panics with the upstream message instead of ever letting a save write a
// thinned record.
type LazyMetadata struct {
	SessionID   string
	SessionMeta *SessionMeta
	Load        LazyMetadataLoader

	target  map[string]any
	dropped bool
}

// NewLazyMetadata mirrors lazyMetadata(): starts dropped.
func NewLazyMetadata(sessionID string, meta *SessionMeta, loader LazyMetadataLoader) *LazyMetadata {
	return &LazyMetadata{SessionID: sessionID, SessionMeta: meta, Load: loader, dropped: true}
}

// IsDropped mirrors isDroppedMetadata for this wrapper.
func (lazy *LazyMetadata) IsDropped() bool { return lazy.dropped }

// Materialize mirrors ensure(): it restores the record or panics.
func (lazy *LazyMetadata) Materialize() {
	if !lazy.dropped {
		return
	}
	if lazy.Load != nil {
		if record := lazy.Load(lazy.SessionID, lazy.SessionMeta); record != nil {
			lazy.target = record
			lazy.dropped = false
			return
		}
	}
	panic("[persist] resident metadata for " + lazy.SessionID +
		" could not be re-materialized from the store — refusing the thinned view")
}

// Get mirrors the Proxy get trap.
func (lazy *LazyMetadata) Get(key string) any {
	lazy.Materialize()
	return lazy.target[key]
}

// Set mirrors the Proxy set trap.
func (lazy *LazyMetadata) Set(key string, value any) {
	lazy.Materialize()
	if lazy.target == nil {
		lazy.target = map[string]any{}
	}
	lazy.target[key] = value
}

// Has mirrors the Proxy has trap.
func (lazy *LazyMetadata) Has(key string) bool {
	lazy.Materialize()
	_, ok := lazy.target[key]
	return ok
}

// Delete mirrors the Proxy deleteProperty trap.
func (lazy *LazyMetadata) Delete(key string) {
	lazy.Materialize()
	delete(lazy.target, key)
}

// Keys mirrors ownKeys in sorted order.
func (lazy *LazyMetadata) Keys() []string {
	lazy.Materialize()
	keys := make([]string, 0, len(lazy.target))
	for key := range lazy.target {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// LazyContentStoreLoader re-materializes a CCR content store.
type LazyContentStoreLoader func(id string) *MessageContentStore

// LazyContentStore mirrors lazyContentStore: a content store that folds away
// after its save and re-materializes on first touch.
type LazyContentStore struct {
	SessionID string
	Load      LazyContentStoreLoader

	store   *MessageContentStore
	dropped bool
}

// NewLazyContentStore mirrors lazyContentStore(): starts dropped.
func NewLazyContentStore(sessionID string, loader LazyContentStoreLoader) *LazyContentStore {
	return &LazyContentStore{SessionID: sessionID, Load: loader, dropped: true}
}

// IsDropped mirrors isDroppedContentStore for this wrapper.
func (lazy *LazyContentStore) IsDropped() bool { return lazy.dropped }

// Materialize mirrors ensure(): a missing, malformed or empty-byRef record
// panics with the upstream message (#2674 payload-first discipline).
func (lazy *LazyContentStore) Materialize() *MessageContentStore {
	if !lazy.dropped {
		return lazy.store
	}
	if lazy.Load != nil {
		if record := lazy.Load(lazy.SessionID); record != nil && len(record.ByRef) > 0 {
			lazy.store = record
			lazy.dropped = false
			return lazy.store
		}
	}
	panic("[persist] resident content store for " + lazy.SessionID +
		" could not be re-materialized from the store — refusing the thinned view")
}

// PendingRetrieval mirrors PendingRetrieval (#1343).
type PendingRetrieval struct {
	Ref       string      `json:"ref"`
	Tokens    float64     `json:"tokens"`
	Chars     float64     `json:"chars"`
	QueuedAt  int64       `json:"queuedAt"`
	Injection CoreMessage `json:"injection"`
	CCR       *bool       `json:"ccr,omitempty"`
}

// CostUsd is SessionStats.CostUsd.
type CostUsd struct {
	Input      float64 `json:"input"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Output     float64 `json:"output"`
}

// OutputClampEvent is SessionStats.LastOutputClamp (#3148).
type OutputClampEvent struct {
	Raw           float64 `json:"raw"`
	Capped        float64 `json:"capped"`
	Window        float64 `json:"window"`
	PlanningInput float64 `json:"planningInput"`
	LedgerFloor   float64 `json:"ledgerFloor"`
	At            int64   `json:"at"`
}

// CalibrationRing is SessionStats.CalibrationRing (#1933 F1/#2117 B).
type CalibrationRing struct {
	Origin string    `json:"origin"`
	Model  *string   `json:"model,omitempty"`
	Values []float64 `json:"values"`
}

// CalibrationPolicy is SessionStats.LastCalibrationPolicy (#3211).
type CalibrationPolicy struct {
	Disabled *bool    `json:"disabled,omitempty"`
	Max      *float64 `json:"max,omitempty"`
}

// SessionStats mirrors Session["stats"]. Optional fields are pointers so
// absence survives (evidence-grade readers treat absent as untrusted, which is
// not the same as zero).
type SessionStats struct {
	Requests                           int                `json:"requests"`
	CostUsd                            *CostUsd           `json:"costUsd,omitempty"`
	TokensSaved                        float64            `json:"tokensSaved"`
	InputTokens                        float64            `json:"inputTokens"`
	CachedTokens                       float64            `json:"cachedTokens"`
	OutputTokens                       float64            `json:"outputTokens"`
	CacheSamples                       int                `json:"cacheSamples"`
	LastInputTokens                    float64            `json:"lastInputTokens"`
	LastInputTokensSource              *string            `json:"lastInputTokensSource,omitempty"`
	EmergencyShrinkAt                  *int64             `json:"emergencyShrinkAt,omitempty"`
	EmergencyShrinkEstimate            *float64           `json:"emergencyShrinkEstimate,omitempty"`
	LastOutputClamp                    *OutputClampEvent  `json:"lastOutputClamp,omitempty"`
	OverflowArmTokens                  *float64           `json:"overflowArmTokens,omitempty"`
	OverflowArmCompletionReserve       *float64           `json:"overflowArmCompletionReserve,omitempty"`
	OverflowArmMismatchWarned          *bool              `json:"overflowArmMismatchWarned,omitempty"`
	ProvenCompletionWall               *float64           `json:"provenCompletionWall,omitempty"`
	ProvenCompletionWallOrigin         *string            `json:"provenCompletionWallOrigin,omitempty"`
	ProvenCompletionWallModel          *string            `json:"provenCompletionWallModel,omitempty"`
	ImageCountCaps                     map[string]float64 `json:"imageCountCaps,omitempty"`
	CompressCreditTokens               float64            `json:"compressCreditTokens"`
	PendingFoldUsage                   *bool              `json:"pendingFoldUsage,omitempty"`
	ContextTokens                      float64            `json:"contextTokens"`
	ContextTokensSource                *string            `json:"contextTokensSource,omitempty"`
	LocalInputEstimate                 *float64           `json:"localInputEstimate,omitempty"`
	LastUsagePayloadUpper              *float64           `json:"lastUsagePayloadUpper,omitempty"`
	ContextEstimateTokens              *float64           `json:"contextEstimateTokens,omitempty"`
	ContextEstimateCalibrated          *bool              `json:"contextEstimateCalibrated,omitempty"`
	LastUsageGradeTokens               *float64           `json:"lastUsageGradeTokens,omitempty"`
	LastInputTokensOrigin              *string            `json:"lastInputTokensOrigin,omitempty"`
	CalibratedEstimate                 *float64           `json:"calibratedEstimate,omitempty"`
	CalibratedEstimateOrigin           *string            `json:"calibratedEstimateOrigin,omitempty"`
	CalibratedEstimateModel            *string            `json:"calibratedEstimateModel,omitempty"`
	CalibrationRing                    *CalibrationRing   `json:"calibrationRing,omitempty"`
	LastLocalTextEstimate              *float64           `json:"lastLocalTextEstimate,omitempty"`
	LastLocalTextEstimateOrigin        *string            `json:"lastLocalTextEstimateOrigin,omitempty"`
	LastCalibrationPolicy              *CalibrationPolicy `json:"lastCalibrationPolicy,omitempty"`
	LastCalibrationPolicyOrigin        *string            `json:"lastCalibrationPolicyOrigin,omitempty"`
	RetrieveCalls                      int                `json:"retrieveCalls"`
	RetrieveHits                       int                `json:"retrieveHits"`
	RetrieveMisses                     int                `json:"retrieveMisses"`
	RetrieveDropped                    *int               `json:"retrieveDropped,omitempty"`
	RetrieveDelivered                  *int               `json:"retrieveDelivered,omitempty"`
	StoredBytes                        int                `json:"storedBytes"`
	StoreBytesSaved                    int                `json:"storeBytesSaved"`
	RangeRestores                      int                `json:"rangeRestores"`
	WholeBlockRestores                 *int               `json:"wholeBlockRestores,omitempty"`
	WholeBlockRestoresPreciseAvailable *int               `json:"wholeBlockRestoresPreciseAvailable,omitempty"`
}

// SessionMeta mirrors Session["meta"].
type SessionMeta struct {
	Protocol            *string `json:"protocol,omitempty"`
	UpstreamOrigin      *string `json:"upstreamOrigin,omitempty"`
	Label               *string `json:"label,omitempty"`
	Title               *string `json:"title,omitempty"`
	HostTitle           *string `json:"hostTitle,omitempty"`
	ActivePack          *string `json:"activePack,omitempty"`
	SummaryInstructions *string `json:"summaryInstructions,omitempty"`
}

// PluginMessagesCache is Session.transient.pluginMessages.
type PluginMessagesCache struct {
	Processed []CoreMessage  `json:"processed"`
	Original  []CoreMessage  `json:"original"`
	Nudge     *NudgeDecision `json:"nudge,omitempty"`
}

// RequestMembership is Session.transient.requestMembership (#4805).
type RequestMembership struct {
	Member bool    `json:"member"`
	Needle *string `json:"needle"`
}

// AbortReanchor is Session.transient.abortReanchor (#5293).
type AbortReanchor struct {
	Anchor float64 `json:"anchor"`
	At     int64   `json:"at"`
}

// TruncatedUpstream is Session.transient.truncatedUpstream (#5981).
type TruncatedUpstream struct {
	At       int64  `json:"at"`
	Protocol string `json:"protocol"`
	Cause    string `json:"cause"` // "eof" | "read-error"
}

// Truncated-upstream causes.
const (
	TruncatedCauseEOF       = "eof"
	TruncatedCauseReadError = "read-error"
)

// SessionTransient is Session.transient: derived caches that are released with
// the session and never enter the persisted projection. Fields whose upstream
// types live in modules outside this port keep `any` and stay untyped here.
type SessionTransient struct {
	PluginMessages       *PluginMessagesCache `json:"pluginMessages,omitempty"`
	SentBody             any                  `json:"sentBody,omitempty"`
	SettledBody          any                  `json:"settledBody,omitempty"`
	InBody               any                  `json:"inBody,omitempty"`
	SettledInBody        any                  `json:"settledInBody,omitempty"`
	LatestKnownMsgID     *string              `json:"latestKnownMsgId,omitempty"`
	NeedlePayloadUpper   *float64             `json:"needlePayloadUpper,omitempty"`
	RequestMembership    *RequestMembership   `json:"requestMembership,omitempty"`
	AbortReanchor        *AbortReanchor       `json:"abortReanchor,omitempty"`
	NudgeHeldAfterReject bool                 `json:"nudgeHeldAfterReject,omitempty"`
	UnpromptedGate       any                  `json:"unpromptedGate,omitempty"`
	TruncatedUpstream    *TruncatedUpstream   `json:"truncatedUpstream,omitempty"`
}

// IncomingImageRef is one entry of Session.incomingImageIndex (#1995).
type IncomingImageRef struct {
	MediaType string `json:"mediaType"`
	Bytes     int    `json:"bytes"`
	Width     *int   `json:"width,omitempty"`
	Height    *int   `json:"height,omitempty"`
	Path      string `json:"path"`
}

// PluginRevisionCache is Session.pluginRevisionCache (#2017).
type PluginRevisionCache struct {
	Epoch    int    `json:"epoch"`
	Revision string `json:"revision"`
}

// Session mirrors Session in src/session.ts. Fields marked in-memory upstream
// carry the same note here; the persisted projection itself is host-owned
// (buildRecord is not in this port).
type Session struct {
	Transient *SessionTransient `json:"transient,omitempty"`
	ID        string            `json:"id"`
	Meta      SessionMeta       `json:"meta"`
	Stats     SessionStats      `json:"stats"`
	Metadata  map[string]any    `json:"metadata"`

	State *CompressionState `json:"state"`

	// RestampSuperseded maps refs to raw ids that changed hands in the one-time
	// ledger re-stamp. Process-lifetime only.
	RestampSuperseded map[string]string `json:"-"`
	// PendingLedgerAlign defers the #4316 citation-space alignment to the next
	// successful fold. Process-lifetime only.
	PendingLedgerAlign bool `json:"-"`

	CreatedAt int64 `json:"createdAt"`
	LastSeen  int64 `json:"lastSeen"`

	BlockContents *LazyBlockContents `json:"blockContents"`

	LastMessages       []CoreMessage `json:"lastMessages,omitempty"`
	LastMessagesFolded bool          `json:"lastMessagesFolded,omitempty"`
	PluginSnapshot     []CoreMessage `json:"pluginSnapshot,omitempty"`
	DecompositionLog   []CoreMessage `json:"decompositionLog,omitempty"`

	// In-memory only (NOT persisted).
	RevisionEpoch       *int                 `json:"-"`
	PluginRevisionCache *PluginRevisionCache `json:"-"`
	// In-memory only: the kernel CCR envelope, separate from session.state.
	ContentStore      *MessageContentStore `json:"-"`
	ContentStoreDirty bool                 `json:"-"`
	// In-memory only: acp_retrieve hit count per ref.
	RetrieveCountsByRef map[string]int `json:"-"`
	// In-memory only: request-only injections riding the nudge channel.
	PendingRetrievals []PendingRetrieval `json:"-"`
	// In-memory only: ref -> images index built per request (#1995).
	IncomingImageIndex map[string][]IncomingImageRef `json:"-"`
	LastImgPrune       *int64                        `json:"-"`

	// In-flight request count. A session with InFlight > 0 must not be
	// LRU-evicted (split-brain writes).
	InFlight int `json:"-"`
	// False until the first successful write to disk.
	Persisted bool `json:"-"`

	// In-memory only: restored from disk and untouched in THIS process (#404).
	Restored bool `json:"-"`
	// In-memory only: persist's load set this; the next reconcile clears it.
	CCRReconcilePending bool `json:"-"`
	// In-memory only: last full re-materialization in this process (#5782).
	ColdLoadedAt *int64 `json:"-"`

	// In-memory only: most recent successful compress (#189).
	LastCompress *LastCompressInfo `json:"-"`

	lockMu sync.Mutex `json:"-"`
	// selfHealCounters backs evaluateSelfHealRound's WeakMap. Attached to the
	// session so it shares the object's lifetime.
	selfHealCounters *selfHealCounters `json:"-"`
}

// NewSessionTransient builds an empty transient bag.
func NewSessionTransient() *SessionTransient { return &SessionTransient{} }

// ensureTransient mirrors `session.transient ??= {}`.
func ensureTransient(session *Session) *SessionTransient {
	if session.Transient == nil {
		session.Transient = &SessionTransient{}
	}
	return session.Transient
}

// ensureMetadata mirrors `session.metadata ??= {}`.
func ensureMetadata(session *Session) map[string]any {
	if session.Metadata == nil {
		session.Metadata = map[string]any{}
	}
	return session.Metadata
}

// ZeroStats mirrors zeroStats (#1991): every persisted counter at 0. The two
// optional retrieve counters are explicitly present as 0 upstream (absent in
// pre-#1343 records), so the pointers are non-nil.
func ZeroStats() SessionStats {
	zero := 0
	return SessionStats{
		RetrieveDropped:   &zero,
		RetrieveDelivered: &zero,
	}
}

// --- effective config ------------------------------------------------------

// ConfigFileEpoch mirrors configFileEpoch(): identity of the live config
// source (upstream: a content hash). The host installs it; "" is the
// no-config-source default.
var ConfigFileEpoch = func() string { return "" }

// LiveFileOverlayConfig mirrors liveFileOverlayConfig: re-resolve the FILE tier
// onto base when a session's effectiveConfig stamp is stale. The host installs
// it; the default identity keeps the bare fallback.
var LiveFileOverlayConfig = func(base Config) Config { return base }

// DurableMessageToolPaths mirrors durableMessageToolPaths: lane id -> the
// per-lane durable classifier.
var DurableMessageToolPaths = map[string]func(CoreMessage) *string{}

// WithDurableProtection mirrors withDurableProtection: attach the lane
// classifier (and the durable default policy) when the config does not already
// carry a path classifier. The host may replace it.
var WithDurableProtection = func(config Config, classifier func(CoreMessage) *string) Config {
	if config.MessagePathOf == nil {
		config.MessagePathOf = classifier
	}
	return config
}

// StoreEffectiveConfig mirrors storeEffectiveConfig (#833): stamp a
// clone-safe snapshot of the resolved kernel Config plus the config-source
// epoch. Function fields are dropped (fork structuredClone and disk JSON cannot
// carry them) and re-resolved at read time.
func StoreEffectiveConfig(session *Session, config Config) {
	clone := config
	clone.IsToolProtected = nil
	clone.IsCompressTool = nil
	clone.IsMessageProtected = nil
	clone.MessagePathOf = nil
	ensureMetadata(session)["effectiveConfig"] = clone
	session.Metadata["effectiveConfigEpoch"] = ConfigFileEpoch()
}

// staleEffectiveStamp mirrors staleEffectiveStamp (#2960⑥).
func staleEffectiveStamp(session *Session) bool {
	if session == nil || session.Metadata == nil {
		return false
	}
	stamped, ok := session.Metadata["effectiveConfigEpoch"].(string)
	return ok && stamped != ConfigFileEpoch()
}

// EffectiveConfig mirrors effectiveConfig: the session's stamped config
// snapshot over the fallback, with function fields and the per-lane durable
// classifier re-resolved at read time. A stale stamp (#2960⑥) is refused and
// the live file tier is layered onto the fallback instead.
func EffectiveConfig(session *Session, fallback Config) Config {
	if staleEffectiveStamp(session) {
		live := LiveFileOverlayConfig(fallback)
		return withLaneDurable(live, session)
	}
	base := fallback
	if session != nil && session.Metadata != nil {
		switch stored := session.Metadata["effectiveConfig"].(type) {
		case Config:
			base = mergeResolvedOverFallback(fallback, stored)
		case *Config:
			if stored != nil {
				base = mergeResolvedOverFallback(fallback, *stored)
			}
		}
	}
	return withLaneDurable(base, session)
}

// mergeResolvedOverFallback mirrors `{ ...fallback, ...stored }` for the typed
// stamp: the stored value wins field-by-field, and the function fields the
// stamp deliberately omitted come back from the fallback.
func mergeResolvedOverFallback(fallback, stored Config) Config {
	merged := stored
	merged.IsToolProtected = fallback.IsToolProtected
	merged.IsCompressTool = fallback.IsCompressTool
	merged.IsMessageProtected = fallback.IsMessageProtected
	merged.MessagePathOf = fallback.MessagePathOf
	return merged
}

func withLaneDurable(config Config, session *Session) Config {
	if session == nil || session.Metadata == nil {
		return config
	}
	lane, ok := session.Metadata["pluginAgent"].(string)
	if !ok {
		return config
	}
	classifier, ok := DurableMessageToolPaths[lane]
	if !ok || classifier == nil || config.MessagePathOf != nil {
		return config
	}
	return WithDurableProtection(config, classifier)
}

// --- usage evidence / status baselines ------------------------------------

// StaleAnchorRatio is STALE_ANCHOR_RATIO (#4383).
const StaleAnchorRatio = 0.25

// StaleSmallAnchorFallback mirrors staleSmallAnchorFallback: an anchor below
// 25% of the billing-caliber estimate while a later main send measured
// "estimate" cannot describe this conversation; the estimate replaces it.
// Returns (0, false) when the fallback does not apply.
func StaleSmallAnchorFallback(stats SessionStats, anchor float64) (float64, bool) {
	if stats.ContextTokensSource == nil || *stats.ContextTokensSource != "estimate" {
		return 0, false
	}
	if !(anchor > 0) || stats.ContextEstimateTokens == nil {
		return 0, false
	}
	estimate := *stats.ContextEstimateTokens
	if !isFiniteFloat(estimate) || !(estimate > 0) {
		return 0, false
	}
	if anchor < StaleAnchorRatio*estimate {
		return estimate, true
	}
	return 0, false
}

// UsageAnchorCycleStale mirrors usageAnchorCycleStale (#4383).
func UsageAnchorCycleStale(stats SessionStats) bool {
	if stats.LastInputTokensSource == nil || *stats.LastInputTokensSource != "usage" {
		return false
	}
	if stats.ContextTokensSource == nil || *stats.ContextTokensSource != "estimate" {
		return false
	}
	return stats.LocalInputEstimate != nil && *stats.LocalInputEstimate > 0
}

// EvidenceInputBaseline mirrors evidenceInputBaseline: last measured usage or
// bounded overflow evidence, before status fallbacks.
func EvidenceInputBaseline(stats SessionStats) float64 {
	if stats.LastInputTokensSource != nil {
		switch *stats.LastInputTokensSource {
		case "usage", "overflow-arm":
			return stats.LastInputTokens
		}
	}
	if stats.LastUsageGradeTokens != nil {
		return *stats.LastUsageGradeTokens
	}
	return 0
}

// StatusInputBaseline mirrors statusInputBaseline (#2029): the
// provenance-aware baseline every STATUS reader uses.
func StatusInputBaseline(session *Session) float64 {
	if session == nil {
		return 0
	}
	stats := session.Stats
	if UsageAnchorCycleStale(stats) {
		if stats.LocalInputEstimate != nil {
			return *stats.LocalInputEstimate
		}
		return 0
	}
	baseline := EvidenceInputBaseline(stats)
	if replacement, ok := StaleSmallAnchorFallback(stats, baseline); ok {
		return replacement
	}
	return baseline
}

// ContextBestKind is the provenance of a ContextBest reading.
type ContextBestKind string

const (
	ContextBestUsage    ContextBestKind = "usage"
	ContextBestEstimate ContextBestKind = "estimate"
	ContextBestUpper    ContextBestKind = "upper"
)

// ContextBest mirrors ContextBest (#2117).
type ContextBest struct {
	Tokens     float64         `json:"tokens"`
	Kind       ContextBestKind `json:"kind"`
	Calibrated bool            `json:"calibrated,omitempty"`
	At         *int64          `json:"at,omitempty"`
}

// ContextBestSource is the minimal structural input displayContextBest reads:
// bounded summary rows carry stats plus a metadata bag, not a Session.
type ContextBestSource struct {
	Stats    SessionStats
	Metadata map[string]any
}

// DisplayContextBest mirrors displayContextBest (#2117 x #1937): the honest
// best reading for DISPLAY surfaces, picked by provenance.
func DisplayContextBest(source ContextBestSource) *ContextBest {
	stats := source.Stats
	if stats.ContextTokensSource != nil && *stats.ContextTokensSource == "usage" && stats.ContextTokens > 0 {
		var at *int64
		if source.Metadata != nil {
			if value, ok := jsNumber(source.Metadata["contextTokensAt"]); ok {
				millis := int64(value)
				at = &millis
			}
		}
		return &ContextBest{Tokens: stats.ContextTokens, Kind: ContextBestUsage, At: at}
	}
	anchored := (stats.LastUsageGradeTokens != nil && *stats.LastUsageGradeTokens > 0) ||
		(stats.LastInputTokensSource != nil && *stats.LastInputTokensSource == "usage")
	if anchored && stats.ContextEstimateTokens != nil && *stats.ContextEstimateTokens > 0 {
		best := &ContextBest{Tokens: *stats.ContextEstimateTokens, Kind: ContextBestEstimate}
		if stats.ContextEstimateCalibrated != nil && *stats.ContextEstimateCalibrated {
			best.Calibrated = true
		}
		return best
	}
	if stats.ContextTokens > 0 {
		return &ContextBest{Tokens: stats.ContextTokens, Kind: ContextBestUpper}
	}
	return nil
}

// --- diagnostics / transient notes ---------------------------------------

// DiagnoseSuccessWithoutUsage mirrors diagnoseSuccessWithoutUsage (#1595): the
// once-per-session warning for an upstream success that carries no input usage.
func DiagnoseSuccessWithoutUsage(session *Session, wire string, log LogFunc) {
	if session == nil || session.Metadata == nil {
		return
	}
	if jsTruthy(session.Metadata["warnedNoUsage"]) {
		return
	}
	session.Metadata["warnedNoUsage"] = true
	MarkDirty(session)
	source := "none"
	if session.Stats.LastInputTokensSource != nil {
		source = *session.Stats.LastInputTokensSource
	}
	logf(log, "warn", fmt.Sprintf("[%s] [%s] upstream success without usage report — keeping lastInputTokens=%s (source=%s); nudge decisions ride local estimates until a usage-grade sample lands (#1595)",
		session.ID, wire, jsNumberString(session.Stats.LastInputTokens), source))
}

// AbortReanchorMaxAgeMs is ABORT_REANCHOR_MAX_AGE_MS (#5293).
const AbortReanchorMaxAgeMs int64 = 30 * 60 * 1000

// TruncatedUpstreamMaxAgeMs is TRUNCATED_UPSTREAM_MAX_AGE_MS (#5981).
const TruncatedUpstreamMaxAgeMs int64 = 5 * 60 * 1000

// NoteTruncatedUpstream mirrors noteTruncatedUpstream (#5981).
func NoteTruncatedUpstream(session *Session, protocol string, cause string) {
	NoteTruncatedUpstreamAt(session, protocol, cause, time.Now().UnixMilli())
}

// NoteTruncatedUpstreamAt is NoteTruncatedUpstream with an explicit clock.
func NoteTruncatedUpstreamAt(session *Session, protocol string, cause string, at int64) {
	ensureTransient(session).TruncatedUpstream = &TruncatedUpstream{
		At:       at,
		Protocol: protocol,
		Cause:    cause,
	}
}

// TruncatedUpstreamOf mirrors truncatedUpstreamOf: non-consuming, TTL-bounded.
func TruncatedUpstreamOf(session *Session) *TruncatedUpstream {
	return TruncatedUpstreamOfAt(session, time.Now().UnixMilli())
}

// TruncatedUpstreamOfAt is TruncatedUpstreamOf with an explicit clock.
func TruncatedUpstreamOfAt(session *Session, now int64) *TruncatedUpstream {
	transient := session.Transient
	if transient == nil || transient.TruncatedUpstream == nil {
		return nil
	}
	flag := transient.TruncatedUpstream
	if now-flag.At > TruncatedUpstreamMaxAgeMs {
		transient.TruncatedUpstream = nil
		return nil
	}
	return flag
}

// NoteAbortedTurn mirrors noteAbortedTurn (#5293): stamp a pending aborted-turn
// re-anchor. A zero/unknown meter carries no information, so it is skipped.
func NoteAbortedTurn(session *Session) {
	NoteAbortedTurnAt(session, time.Now().UnixMilli())
}

// NoteAbortedTurnAt is NoteAbortedTurn with an explicit clock.
func NoteAbortedTurnAt(session *Session, now int64) {
	if !isFiniteFloat(session.Stats.LastInputTokens) || !(session.Stats.LastInputTokens > 0) {
		return
	}
	ensureTransient(session).AbortReanchor = &AbortReanchor{
		Anchor: session.Stats.LastInputTokens,
		At:     now,
	}
}

// AbsorbAbortedTurnGrowth mirrors absorbAbortedTurnGrowth (#5293/#5415):
// consume a pending aborted-turn re-anchor only once the meter moved past the
// pre-abort anchor; bank the skipped measured growth as debt.
func AbsorbAbortedTurnGrowth(session *Session, tokenCount float64, log LogFunc) {
	AbsorbAbortedTurnGrowthAt(session, tokenCount, time.Now().UnixMilli(), log)
}

// AbsorbAbortedTurnGrowthAt is AbsorbAbortedTurnGrowth with an explicit clock.
func AbsorbAbortedTurnGrowthAt(session *Session, tokenCount float64, now int64, log LogFunc) {
	transient := session.Transient
	if transient == nil || transient.AbortReanchor == nil {
		return
	}
	flag := transient.AbortReanchor
	if now-flag.At > AbortReanchorMaxAgeMs {
		transient.AbortReanchor = nil
		return
	}
	if !(tokenCount > flag.Anchor) {
		return
	}
	if session.State == nil {
		return
	}
	nudge := &session.State.Nudge
	oldRef := nudge.LastPerMessageNudgeTokens
	recovered := max(0, flag.Anchor-oldRef)
	absorbCount := 0
	if nudge.AbsorbCount != nil {
		absorbCount = *nudge.AbsorbCount
	}
	absorbCount++
	nudge.AbsorbCount = &absorbCount
	if recovered > 0 {
		debt := 0.0
		if nudge.AbsorbedDebt != nil {
			debt = *nudge.AbsorbedDebt
		}
		debt += recovered
		nudge.AbsorbedDebt = &debt
	}
	nudge.LastPerMessageNudgeTokens = max(oldRef, tokenCount)
	// The pending nudge (if any) died with its turn: clear the shown stamp and
	// the per-tier cadence stamps together.
	nudge.LastNudgeShownTokens = 0
	nudge.LastShownByTier = map[int]float64{}
	transient.AbortReanchor = nil
	debt := 0.0
	if nudge.AbsorbedDebt != nil {
		debt = *nudge.AbsorbedDebt
	}
	logf(log, "info", fmt.Sprintf("[%s] aborted-turn growth absorbed: nudge reference %s→%s (meter %s, pre-abort anchor %s, growth debt +%s → %s over %d absorb(s)) (#5293/#5415)",
		session.ID, jsNumberString(oldRef), jsNumberString(nudge.LastPerMessageNudgeTokens),
		jsNumberString(tokenCount), jsNumberString(flag.Anchor),
		jsNumberString(recovered), jsNumberString(debt), absorbCount))
}

// --- nudge stamps ---------------------------------------------------------

// NudgeStamps mirrors NudgeStamps.
type NudgeStamps struct {
	Shown  float64
	ByTier map[int]float64
}

// NudgeStampsOf mirrors nudgeStampsOf.
func NudgeStampsOf(session *Session) NudgeStamps {
	if session.State == nil {
		return NudgeStamps{ByTier: map[int]float64{}}
	}
	return NudgeStamps{
		Shown:  session.State.Nudge.LastNudgeShownTokens,
		ByTier: session.State.Nudge.LastShownByTier,
	}
}

// RestoreNudgeStamps mirrors restoreNudgeStamps.
func RestoreNudgeStamps(session *Session, stamps NudgeStamps) {
	if session.State == nil {
		return
	}
	session.State.Nudge.LastNudgeShownTokens = stamps.Shown
	session.State.Nudge.LastShownByTier = stamps.ByTier
}

// RejectNudge mirrors rejectNudge: an upstream rejected the request that
// carried a nudge, so the model never saw it. Roll the stamps back and hold
// nudges until a request succeeds.
func RejectNudge(session *Session, before NudgeStamps, status int, log LogFunc) {
	RestoreNudgeStamps(session, before)
	ensureTransient(session).NudgeHeldAfterReject = true
	MarkDirty(session)
	logf(log, "info", fmt.Sprintf("[%s] nudge rejected with its request (upstream %d): stamps rolled back to shown=%s; nudges held until a request succeeds",
		session.ID, status, jsNumberString(before.Shown)))
}

// ReleaseNudgeHold mirrors releaseNudgeHold: the hold ends on ANY success,
// including ones that never report usage (#6531).
func ReleaseNudgeHold(session *Session) {
	if session.Transient != nil && session.Transient.NudgeHeldAfterReject {
		session.Transient.NudgeHeldAfterReject = false
	}
}

// --- post-rebuild anchor --------------------------------------------------

// PostRebuildAnchorPrepares is POST_REBUILD_ANCHOR_PREPARES (#1820).
const PostRebuildAnchorPrepares = 3

// PostRebuildAnchor is the metadata stamp setPostRebuildAnchor writes.
type PostRebuildAnchor struct {
	Tokens            float64 `json:"tokens"`
	RemainingPrepares int     `json:"remainingPrepares"`
}

// SetPostRebuildAnchor mirrors setPostRebuildAnchor: stamp the rebuilt
// payload's measured size for a bounded number of prepares.
func SetPostRebuildAnchor(session *Session, tokens float64) {
	if !isFiniteFloat(tokens) || tokens <= 0 {
		return
	}
	ensureMetadata(session)["postRebuildAnchor"] = PostRebuildAnchor{
		Tokens:            tokens,
		RemainingPrepares: PostRebuildAnchorPrepares,
	}
	MarkDirty(session)
}

// postRebuildAnchorOf re-validates the persisted, user-editable stamp; a
// corrupt stamp degrades to "no anchor".
func postRebuildAnchorOf(session *Session) (PostRebuildAnchor, bool) {
	if session == nil || session.Metadata == nil {
		return PostRebuildAnchor{}, false
	}
	switch value := session.Metadata["postRebuildAnchor"].(type) {
	case PostRebuildAnchor:
		if isFiniteFloat(value.Tokens) && value.Tokens > 0 {
			return value, true
		}
	case *PostRebuildAnchor:
		if value != nil && isFiniteFloat(value.Tokens) && value.Tokens > 0 {
			return *value, true
		}
	case map[string]any:
		tokens, ok := jsNumber(value["tokens"])
		if !ok || !(tokens > 0) {
			return PostRebuildAnchor{}, false
		}
		remaining := 0
		if number, ok := jsNumber(value["remainingPrepares"]); ok {
			remaining = int(jsFloor(number))
		}
		return PostRebuildAnchor{Tokens: tokens, RemainingPrepares: remaining}, true
	}
	return PostRebuildAnchor{}, false
}

// PostRebuildAnchorTokens mirrors postRebuildAnchorTokens.
func PostRebuildAnchorTokens(session *Session) float64 {
	anchor, ok := postRebuildAnchorOf(session)
	if !ok {
		return 0
	}
	return anchor.Tokens
}

// TickPostRebuildAnchor mirrors tickPostRebuildAnchor: one prepare consumed;
// the last deletes the anchor.
func TickPostRebuildAnchor(session *Session) {
	if session == nil || session.Metadata == nil {
		return
	}
	anchor, ok := postRebuildAnchorOf(session)
	if !ok {
		return
	}
	remaining := anchor.RemainingPrepares - 1
	if remaining <= 0 {
		delete(session.Metadata, "postRebuildAnchor")
	} else {
		anchor.RemainingPrepares = remaining
		session.Metadata["postRebuildAnchor"] = anchor
	}
	MarkDirty(session)
}

// ClearPostRebuildAnchor mirrors clearPostRebuildAnchor.
func ClearPostRebuildAnchor(session *Session) {
	if session == nil || session.Metadata == nil {
		return
	}
	if _, ok := session.Metadata["postRebuildAnchor"]; !ok {
		return
	}
	delete(session.Metadata, "postRebuildAnchor")
	MarkDirty(session)
}

// --- small JS helpers -----------------------------------------------------

// jsNumber reads a JSON-decoded number (float64) and tolerates the integer
// types a host may have stored.
func jsNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		number, err := typed.Float64()
		return number, err == nil
	}
	return 0, false
}

// IsFinite mirrors Number.isFinite.
func IsFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// sha256Hex is the ported createHash("sha256").update(text).digest("hex").
func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// fp16 mirrors the resolver's fp16 helper (sha256 hex, first 16 chars).
func fp16(text string) string {
	return sha256Hex(text)[:16]
}
