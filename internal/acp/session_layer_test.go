package acp

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// Go-only behavior tests for the session layer. The fixture-backed tests cover
// the TypeScript-observable outputs; these cover the parts a JSON fixture cannot
// express (panic-on-refused-drop, pool eviction, hooks) plus the persistence
// codecs whose upstream helpers are module-private.

func TestLazyBlockContentsDropAndRematerialize(t *testing.T) {
	record := map[string]BlockContent{"b1": {Full: BlockView{Text: "one", Count: 1}}}
	loaderCalls := 0
	lazy := NewLazyBlockContents("session-a", nil, func(id string, meta *SessionMeta) map[string]BlockContent {
		loaderCalls++
		if id != "session-a" {
			t.Fatalf("loader id = %q", id)
		}
		return record
	})
	lazy.Set("b2", BlockContent{Full: BlockView{Text: "two", Count: 2}})
	if lazy.IsDropped() {
		t.Fatal("fresh map must not be dropped")
	}
	lazy.Drop()
	if !lazy.IsDropped() {
		t.Fatal("drop must fold the map away")
	}
	if loaderCalls != 0 {
		t.Fatal("drop must not re-materialize")
	}
	// The drop folded everything away; the first access restores exactly what
	// the store captured (b2 was never saved, so it is gone).
	value, ok := lazy.Get("b1")
	if !ok || value.Full.Text != "one" || loaderCalls != 1 {
		t.Fatalf("rematerialized value = %+v (calls %d)", value, loaderCalls)
	}
	if _, present := lazy.Get("b2"); present {
		t.Fatal("unsaved entries must not survive the fold")
	}
	if lazy.Size() != 1 {
		t.Fatalf("size = %d, want 1", lazy.Size())
	}
	lazy.Clear()
	if lazy.IsDropped() || lazy.Size() != 0 {
		t.Fatal("an explicit clear is a real clear, not a drop")
	}

	withoutLoader := NewLazyBlockContents("session-b", nil, nil)
	withoutLoader.Set("b1", BlockContent{})
	withoutLoader.Drop()
	if withoutLoader.IsDropped() {
		t.Fatal("a map that cannot be re-materialized must never drop")
	}
}

func TestLazyBlockContentsRefusesThinnedView(t *testing.T) {
	lazy := NewLazyBlockContents("session-c", nil, func(string, *SessionMeta) map[string]BlockContent { return nil })
	lazy.Drop()
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("materialization failure must panic like the upstream throw")
		}
		message, _ := recovered.(string)
		if !strings.Contains(message, "could not be re-materialized from the store — refusing the thinned view") {
			t.Fatalf("panic = %v", recovered)
		}
	}()
	_, _ = lazy.Get("b1")
}

func TestLazyMetadataAndContentStore(t *testing.T) {
	metadata := NewLazyMetadata("session-d", nil, func(string, *SessionMeta) map[string]any {
		return map[string]any{"k": "v", "n": 1}
	})
	if !metadata.IsDropped() {
		t.Fatal("lazyMetadata starts dropped")
	}
	if got := metadata.Get("k"); got != "v" {
		t.Fatalf("get = %v", got)
	}
	if metadata.IsDropped() {
		t.Fatal("first access must materialize")
	}
	metadata.Set("x", true)
	if !metadata.Has("x") {
		t.Fatal("set must persist")
	}
	failing := NewLazyMetadata("session-e", nil, func(string, *SessionMeta) map[string]any { return nil })
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("metadata refusal must panic")
			}
		}()
		failing.Get("k")
	}()

	store := NewLazyContentStore("session-f", func(string) *MessageContentStore {
		return &MessageContentStore{Version: 1, ByHash: map[string]string{"h": "x"}, ByRef: map[string]StoredEntry{"m1": {Hash: "h"}}}
	})
	if len(store.Materialize().ByRef) != 1 {
		t.Fatal("content store must materialize")
	}
	empty := NewLazyContentStore("session-g", func(string) *MessageContentStore {
		return &MessageContentStore{Version: 1, ByHash: map[string]string{}, ByRef: map[string]StoredEntry{}}
	})
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("an empty-byRef store must be refused")
		}
		if !strings.Contains(recovered.(string), "resident content store for session-g could not be re-materialized") {
			t.Fatalf("panic = %v", recovered)
		}
	}()
	empty.Materialize()
}

func TestEffectiveConfigHooksAndFunctionResolution(t *testing.T) {
	previousEpoch, previousOverlay := ConfigFileEpoch, LiveFileOverlayConfig
	previousPaths, previousProtection := DurableMessageToolPaths, WithDurableProtection
	t.Cleanup(func() {
		ConfigFileEpoch, LiveFileOverlayConfig = previousEpoch, previousOverlay
		DurableMessageToolPaths, WithDurableProtection = previousPaths, previousProtection
	})
	ConfigFileEpoch = func() string { return "epoch-1" }
	overlayCalls := 0
	LiveFileOverlayConfig = func(base Config) Config {
		overlayCalls++
		base.PreserveRecentMessages = 11
		return base
	}
	classifier := func(CoreMessage) *string {
		value := "durable/agents-md"
		return &value
	}
	DurableMessageToolPaths = map[string]func(CoreMessage) *string{"dsh": classifier}

	session := literalSession()
	session.Metadata["pluginAgent"] = "dsh"
	fallback := DefaultConfig(100000, ConfigOverrides{})
	fallback.IsToolProtected = func(string, *string) bool { return true }
	StoreEffectiveConfig(session, DefaultConfig(200000, ConfigOverrides{PreserveRecentMessages: intPtr(7)}))
	resolved := EffectiveConfig(session, fallback)
	if resolved.ModelContextLimit != 200000 || resolved.PreserveRecentMessages != 7 {
		t.Fatalf("stamped config lost: %+v", resolved)
	}
	if resolved.IsToolProtected == nil || !resolved.IsToolProtected("x", nil) {
		t.Fatal("function fields must be re-resolved from the fallback")
	}
	if resolved.MessagePathOf == nil {
		t.Fatal("durable classifier must be attached at read time")
	}
	path := resolved.MessagePathOf(CoreMessage{})
	if path == nil || *path != "durable/agents-md" {
		t.Fatalf("classifier path = %v", path)
	}

	session.Metadata["effectiveConfigEpoch"] = "stale"
	stale := EffectiveConfig(session, fallback)
	if overlayCalls != 1 || stale.PreserveRecentMessages != 11 {
		t.Fatalf("stale stamp must re-resolve the live file overlay (calls %d): %+v", overlayCalls, stale)
	}
	if stale.MessagePathOf == nil {
		t.Fatal("stale branch must also attach the lane classifier")
	}
}

// fakeSessionStore is the persistence seam a host would provide.
type fakeSessionStore struct {
	mu      sync.Mutex
	enabled bool
	loaded  map[string]*Session
	saved   []string
	pending map[string]bool
	flushOK bool
	flushed []string
	forks   map[string]string
}

func newFakeSessionStore() *fakeSessionStore {
	return &fakeSessionStore{enabled: true, loaded: map[string]*Session{}, pending: map[string]bool{}, flushOK: true, forks: map[string]string{}}
}

func (store *fakeSessionStore) Enabled() bool { return store.enabled }
func (store *fakeSessionStore) LoadSync(id string, meta *SessionMeta) *Session {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.loaded[id]
}
func (store *fakeSessionStore) ScheduleSave(session *Session) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.saved = append(store.saved, session.ID)
}
func (store *fakeSessionStore) FlushSync(session *Session) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.flushed = append(store.flushed, session.ID)
	return store.flushOK
}
func (store *fakeSessionStore) FlushAll(sessions []*Session) {
	for _, session := range sessions {
		store.FlushSync(session)
	}
}
func (store *fakeSessionStore) PersistForkSession(parentID string, session *Session) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.forks[session.ID] = parentID
	store.loaded[session.ID] = session
	return nil
}
func (store *fakeSessionStore) HasPending(id string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.pending[id]
}

func TestSessionPoolLifecycle(t *testing.T) {
	SetSessionStore(nil)
	t.Cleanup(func() { SetSessionStore(nil) })
	maxSessions, maxBytes := 2, int64(64*1024*1024)
	ResetSessionsForTest(&maxSessions, &maxBytes)
	t.Cleanup(func() { ResetSessionsForTest(nil, nil) })

	store := newFakeSessionStore()
	SetSessionStore(store)
	first, err := GetSession("session-1", &SessionMeta{Protocol: stringPtr("anthropic")})
	if err != nil {
		t.Fatal(err)
	}
	again, err := GetSession("session-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatal("getSession must return the resident object")
	}
	if again.Meta.Protocol == nil || *again.Meta.Protocol != "anthropic" {
		t.Fatal("meta must be stamped on the existing session")
	}
	if SessionsSizeForTest() != 1 {
		t.Fatalf("pool size = %d", SessionsSizeForTest())
	}

	// Count-cap admission evicts the least-recently-seen idle session.
	old := CreateSession("session-old", nil)
	old.LastSeen = time.Now().UnixMilli() - 10_000
	AddSessionForTest(old)
	newest, err := GetSession("session-new", nil)
	if err != nil {
		t.Fatal(err)
	}
	if newest == nil || SessionsSizeForTest() != 2 {
		t.Fatalf("pool size after admission = %d", SessionsSizeForTest())
	}
	if PeekSession("session-old") != nil {
		t.Fatal("oldest idle session must be evicted")
	}
	if len(store.flushed) == 0 {
		t.Fatal("eviction must flush through the store")
	}

	// A failed flush keeps the session resident.
	store.flushOK = false
	blocked := CreateSession("session-blocked", nil)
	blocked.LastSeen = time.Now().UnixMilli() - 20_000
	AddSessionForTest(blocked)
	PeekSession("session-new").LastSeen = time.Now().UnixMilli()
	PeekSession("session-1").LastSeen = time.Now().UnixMilli()
	if _, err := GetSession("session-extra", nil); err == nil {
		t.Fatal("a pool whose only candidate fails to flush must refuse admission")
	}
	store.flushOK = true

	// In-flight sessions are pinned; an all-in-flight pool refuses admission.
	for _, session := range ListSessions() {
		AcquireInFlight(session)
	}
	if _, err := GetSession("session-overflow", nil); err == nil {
		t.Fatal("all-in-flight pool must refuse admission")
	}
	for _, session := range ListSessions() {
		ReleaseInFlight(session)
	}
	if TotalInFlight() != 0 {
		t.Fatalf("total in flight = %d", TotalInFlight())
	}

	pressure := ResidentPressureOf("session-1")
	if pressure.WeightBytes == nil || pressure.OtherBytes < 0 {
		t.Fatalf("resident pressure = %+v", pressure)
	}
	report := MemoryReportOf()
	if report.Pool.Sessions != SessionsSizeForTest() || report.Pool.MaxSessions != 2 {
		t.Fatalf("memory report pool = %+v", report.Pool)
	}
	for _, row := range report.Sessions {
		fields := row.Fields
		sum := fields.LastMessages + fields.PluginSnapshot + fields.BlockContents + fields.ContentStore + fields.State + fields.Metadata + fields.Other
		if sum != fields.Total {
			t.Fatalf("breakdown columns do not sum: %+v", fields)
		}
	}

	// Drop-for-GC refuses in-flight sessions.
	target := PeekSession("session-1")
	AcquireInFlight(target)
	if DropSessionForGc("session-1") {
		t.Fatal("an in-flight session must not be dropped for GC")
	}
	ReleaseInFlight(target)
	if !DropSessionForGc("session-1") {
		t.Fatal("an idle resident session must be droppable for GC")
	}
}

func TestSessionLockSerializes(t *testing.T) {
	session := literalSession()
	counter := 0
	var wg sync.WaitGroup
	for index := 0; index < 16; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = WithSessionLock(session, func() error {
				value := counter
				time.Sleep(time.Millisecond)
				counter = value + 1
				return nil
			})
		}()
	}
	wg.Wait()
	if counter != 16 {
		t.Fatalf("counter = %d, want 16", counter)
	}
}

func TestCanonicalIdsAndSplitWarnings(t *testing.T) {
	maxSessions, maxBytes := 4, int64(64*1024*1024)
	ResetSessionsForTest(&maxSessions, &maxBytes)
	t.Cleanup(func() { ResetSessionsForTest(nil, nil) })
	SetSessionStore(nil)
	defer SetSessionStore(nil)

	legacy := CreateSession("client-1", nil)
	AddSessionForTest(legacy)
	canonical := EnsureCanonicalID(legacy)
	if !strings.HasPrefix(canonical, "pfa-") || len(canonical) != len("pfa-")+16 {
		t.Fatalf("canonical id = %q", canonical)
	}
	if got := EnsureCanonicalID(legacy); got != canonical {
		t.Fatal("canonical id must be stable")
	}
	if FindSessionByCanonicalID(canonical) != legacy {
		t.Fatal("reverse lookup failed")
	}
	anonymous := CreateSession("pfa-0123456789abcdef", nil)
	if got := EnsureCanonicalID(anonymous); got != anonymous.ID {
		t.Fatalf("anonymous canonical id = %q", got)
	}

	now := time.Now().UnixMilli()
	raw := CreateSession("conv", nil)
	raw.LastSeen, raw.Stats.Requests = now, 2
	fork := CreateSession("conv|sub:abc", nil)
	fork.LastSeen = now
	designed := CreateSession("conv2|sub:def", nil)
	designed.LastSeen = now
	designed.Metadata["personaNamespace"] = true
	designedPeer := CreateSession("conv2", nil)
	designedPeer.LastSeen = now
	warnings := SplitSessionWarnings([]*Session{raw, fork, designed, designedPeer}, now)
	if len(warnings) != 1 || warnings[0].Base != "conv" {
		t.Fatalf("split warnings = %+v", warnings)
	}
	stale := SplitSessionWarnings([]*Session{raw, fork}, now+2*SplitCanaryFreshMs)
	if len(stale) != 0 {
		t.Fatalf("stale split warning = %+v", stale)
	}
}

func TestSessionStateTransitions(t *testing.T) {
	session := literalSession()
	session.State.NextBlockID = 4
	session.State.MessageRefs.ByRaw["raw-1"] = "m00001"
	session.State.MessageRefs.ByRef["m00001"] = "raw-1"
	session.Stats.LastInputTokens = 900
	source := "estimate"
	session.Stats.LastInputTokensSource = &source
	session.Metadata["postRebuildAnchor"] = PostRebuildAnchor{Tokens: 100, RemainingPrepares: 1}
	ResetSessionCompression(session)
	if session.State.NextBlockID != 1 || len(session.State.MessageRefs.ByRaw) != 0 || session.Stats.LastInputTokens != 0 || session.Stats.LastInputTokensSource != nil {
		t.Fatalf("reset did not clear state/stats: %+v", session.Stats)
	}
	if _, exists := session.Metadata["postRebuildAnchor"]; exists {
		t.Fatal("reset must drop the post-rebuild anchor")
	}
	if !session.ContentStoreDirty {
		t.Fatal("reset must mark the content store dirty")
	}

	session.State.MessageRefs.ByRaw["raw-2"] = "m00003"
	session.State.MessageRefs.ByRef["m00003"] = "raw-2"
	MarkNativeCompactionBoundary(session)
	if !ReconcileNativeCompactionBoundary(session) {
		t.Fatal("pending native boundary must rebase once")
	}
	if ReconcileNativeCompactionBoundary(session) {
		t.Fatal("a consumed boundary must not rebase twice")
	}
	floor := session.State.MessageRefs.ByRaw[RefFloorRawID]
	if floor != "m00003" {
		t.Fatalf("ref floor = %q, want m00003", floor)
	}

	// Announced compaction archive: deactivate b2, prune refs to raw-2.
	activeBefore := map[string]struct{}{"b1": {}, "b2": {}}
	block1 := &CompressionBlock{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"raw-2"}}
	block2 := &CompressionBlock{BlockID: "b2", Active: false, EffectiveMessageIDs: []string{"raw-3"}}
	session.State.Blocks = []*CompressionBlock{block1, block2}
	session.State.MessageRefs.ByRaw["raw-3"] = "m00004"
	session.State.MessageRefs.ByRef["m00004"] = "raw-3"
	session.Metadata["postRebuildAnchor"] = PostRebuildAnchor{Tokens: 1, RemainingPrepares: 1}
	MarkCompactionBoundary(session)
	var logged []string
	ApplyCompactionArchive(session, activeBefore, []string{"raw-2"}, func(level, message string) {
		logged = append(logged, level+":"+message)
	})
	archive := PreCompactionArchiveOf(session)
	if _, archived := archive["b2"]; !archived {
		t.Fatalf("deactivated block not archived: %+v", archive)
	}
	if _, kept := session.State.MessageRefs.ByRaw["raw-3"]; kept {
		t.Fatal("refs to non-live ids must be pruned")
	}
	foundDead := false
	for _, ref := range session.State.DeadRefs {
		if ref == "m00004" {
			foundDead = true
		}
	}
	if !foundDead {
		t.Fatalf("freed ref must be tombstoned: %v", session.State.DeadRefs)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "archived 1 pre-compaction block(s) (b2)") {
		t.Fatalf("archive log = %v", logged)
	}

	reaped := ReapDestroyedSubstrate(session, []string{"b1", "missing"}, []string{"raw-2"}, nil)
	if !reflect.DeepEqual(reaped, []string{"b1"}) {
		t.Fatalf("reaped = %v", reaped)
	}
	if len(session.State.Blocks) != 1 || session.State.Blocks[0].BlockID != "b2" {
		t.Fatalf("blocks after reap = %+v", session.State.Blocks)
	}
	if _, archived := PreCompactionArchiveOf(session)["b1"]; !archived {
		t.Fatal("reaped block must be archived")
	}

	// #1724 exact deadRefs ordering: freed refs merge into the tombstone list
	// and the union is numerically sorted.
	session.State.DeadRefs = []string{"m00010", "m00002"}
	session.State.MessageRefs.ByRaw["raw-x"] = "m00005"
	session.State.MessageRefs.ByRef["m00005"] = "raw-x"
	pruneRefsToLiveIDs(session, map[string]struct{}{"raw-2": {}})
	if !reflect.DeepEqual(session.State.DeadRefs, []string{"m00002", "m00005", "m00010"}) {
		t.Fatalf("deadRefs = %v", session.State.DeadRefs)
	}
}

func TestRewriteAndCoverageDetectors(t *testing.T) {
	session := literalSession()
	for index := 0; index < 2; index++ {
		session.State.Blocks = append(session.State.Blocks, &CompressionBlock{BlockID: "b" + itoaValue(index), Active: true})
	}
	known := map[string]struct{}{RefFloorRawID: {}}
	for index := 0; index < 25; index++ {
		known["known-"+itoaValue(index)] = struct{}{}
	}
	live := []string{"known-0", "known-1", "new-1", "new-2"}
	for index := 0; index < 9; index++ {
		live = append(live, "new-x-"+itoaValue(index))
	}
	got := DetectUnannouncedHistoryRewrite(session, known, live, nil)
	if !got.Detected || got.KnownBefore != 25 || got.IncomingTotal != 13 || got.KnownIncoming != 2 {
		t.Fatalf("rewrite detection = %+v", got)
	}
	explained := DetectUnannouncedHistoryRewrite(session, known, live, &FoldReconcileHint{Kind: "reanchored", Unmatched: 0})
	if explained.Detected || !explained.ChurnExplained {
		t.Fatalf("churn explanation = %+v", explained)
	}
	partial := DetectUnannouncedHistoryRewrite(session, known, live, &FoldReconcileHint{Kind: "reanchored", Unmatched: 1})
	if !partial.Detected || partial.ChurnExplained {
		t.Fatalf("partial reconcile must keep the legacy escalation: %+v", partial)
	}

	covered := map[string]struct{}{"a": {}, "b": {}, "c": {}}
	if coverage := FoldCoverageOf(covered, []string{"a", "c", "d"}); coverage == nil || coverage.Expected != 3 || coverage.Matched != 2 {
		t.Fatalf("coverage = %+v", coverage)
	}
	if coverage := FoldCoverageOf(covered, []string{"a", "b", "c"}); coverage != nil {
		t.Fatalf("complete coverage = %+v", coverage)
	}
	realIDs := CoveredRealHistoryIDs([]CoveredBlock{
		{Active: true, EffectiveMessageIDs: []string{"a", ResponsesTurnSeparatorIDPrefix + "x"}},
		{Active: false, EffectiveMessageIDs: []string{"b"}},
	})
	if _, ok := realIDs["a"]; !ok || len(realIDs) != 1 {
		t.Fatalf("covered real ids = %v", realIDs)
	}
}

func TestAffinityPersistenceCodecs(t *testing.T) {
	mine := []AffinitySnapshotEntry{
		{SessionID: "a", Depth: 3, TailHash: "mine", LastSeen: 10},
		{SessionID: "b", Depth: 2, TailHash: "mine-b", LastSeen: 5},
		{SessionID: "c", Depth: 1, TailHash: "fork", LastSeen: 50},
	}
	disk := []AffinitySnapshotEntry{
		{SessionID: "a", Depth: 2, TailHash: "disk", LastSeen: 20},
		{SessionID: "b", Depth: 2, TailHash: "other", LastSeen: 5},
		{SessionID: "d", Depth: 1, TailHash: "disk-d", LastSeen: 1},
	}
	merged, forks := MergeAffinityWithDisk(mine, disk)
	if forks != 1 {
		t.Fatalf("forks = %d, want 1", forks)
	}
	byID := map[string]AffinitySnapshotEntry{}
	for _, entry := range merged {
		byID[entry.SessionID] = entry
	}
	if byID["a"].TailHash != "mine" || byID["a"].Depth != 3 {
		t.Fatalf("deeper chain must win: %+v", byID["a"])
	}
	if byID["b"].TailHash != "mine-b" {
		t.Fatalf("same depth/age must prefer mine: %+v", byID["b"])
	}
	if byID["d"].TailHash != "disk-d" {
		t.Fatal("disk-only chains must survive")
	}
	capped := NormalizeAffinityForWrite(func() []AffinitySnapshotEntry {
		entries := make([]AffinitySnapshotEntry, 0, MaxTrackedSessions+1)
		for index := 0; index <= MaxTrackedSessions; index++ {
			entries = append(entries, AffinitySnapshotEntry{SessionID: itoaValue(index), LastSeen: int64(index)})
		}
		return entries
	}())
	if len(capped) != MaxTrackedSessions || capped[0].LastSeen <= capped[len(capped)-1].LastSeen {
		t.Fatalf("normalized cap = %d entries, first %d last %d", len(capped), capped[0].LastSeen, capped[len(capped)-1].LastSeen)
	}
	if _, ok := ParseAffinityStoreDoc([]any{}); ok {
		t.Fatal("a non-object store doc is unusable")
	}
	doc, ok := ParseAffinityStoreDoc(map[string]any{"version": 1.0, "entries": []any{
		map[string]any{"sessionId": "x", "depth": 1.0, "tailHash": "t", "itemHashes": []any{"i"}, "lastSeen": 5.0},
		map[string]any{"sessionId": "bad"},
	}})
	if !ok || len(doc) != 1 || doc[0].SessionID != "x" {
		t.Fatalf("parsed store doc = %+v (%v)", doc, ok)
	}
	if fileDoc, ok := ParseAffinityFileDoc(map[string]any{"version": 1.0}); !ok || len(fileDoc) != 0 {
		t.Fatalf("missing entries array = empty file doc, got %+v (%v)", fileDoc, ok)
	}
	encoded, err := EncodeAffinitySnapshot([]AffinitySnapshotEntry{{SessionID: "x", Depth: 1, TailHash: "t", ItemHashes: []string{"i"}, LastSeen: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"version":1`) || !strings.Contains(string(encoded), `"sessionId":"x"`) {
		t.Fatalf("encoded = %s", encoded)
	}
}

func TestAffinityChainContinues(t *testing.T) {
	messages := []any{
		map[string]any{"role": "user", "content": "the quick brown fox jumps over the lazy dog"},
		map[string]any{"role": "assistant", "content": "an answer long enough to clear the canonical byte floor"},
		map[string]any{"role": "user", "content": "another question with plenty of bytes in it"},
	}
	turns := NeutralTurns(messages)
	fingerprints := NeutralFingerprints(turns, 0)
	tail := NeutralTailHashOf(turns, len(turns))
	if len(fingerprints.Hashes) == 0 || tail == nil {
		t.Fatal("neutral fingerprint products must exist")
	}
	hv := 2
	store := NewAffinityChainStore()
	store.ImportSnapshot([]AffinitySnapshotEntry{{
		SessionID: "chain", HV: &hv, Depth: len(turns),
		TailHash:     fingerprints.Hashes[len(fingerprints.Hashes)-1],
		NormTailHash: tail, ItemHashes: []string{"i"}, LastSeen: 1,
	}})
	if !store.ChainContinues(messages, "chain") {
		t.Fatal("a prefix replay must continue the chain")
	}
	grown := append(append([]any{}, messages...), map[string]any{"role": "assistant", "content": "tail"})
	if !store.ChainContinues(grown, "chain") {
		t.Fatal("a grown replay must continue the chain")
	}
	diverged := append([]any{}, messages...)
	diverged[len(diverged)-1] = map[string]any{"role": "user", "content": "completely different tail content here"}
	if store.ChainContinues(diverged, "chain") {
		t.Fatal("a diverged replay must not continue the chain")
	}
	if store.ChainContinues([]any{}, "chain") || store.ChainContinues(messages, "unknown") {
		t.Fatal("empty/unknown chains never continue")
	}
	// A v1 raw-wire entry continues on the exact raw chain.
	rawMessages := []any{
		map[string]any{"role": "user", "content": strings.Repeat("raw ", 30)},
		map[string]any{"role": "assistant", "content": strings.Repeat("answer ", 30)},
	}
	rawHashes := ChainHashes(rawMessages)
	rawStore := NewAffinityChainStore()
	rawStore.ImportSnapshot([]AffinitySnapshotEntry{{SessionID: "raw", Depth: len(rawMessages), TailHash: rawHashes[len(rawHashes)-1], ItemHashes: []string{"i"}, LastSeen: 1}})
	if !rawStore.ChainContinues(rawMessages, "raw") {
		t.Fatal("a v1 raw chain must continue")
	}
	if rawStore.ChainContinues(diverged, "raw") {
		t.Fatal("a v1 raw chain must reject divergent content")
	}
}

func TestOrderPersistenceCodecs(t *testing.T) {
	if _, ok := ParseOrderStoreDoc(map[string]any{"entries": "nope"}); ok {
		t.Fatal("non-array entries must be unusable")
	}
	doc, ok := ParseOrderStoreDoc(map[string]any{"version": 1.0, "entries": []any{
		map[string]any{"id": "a", "kinds": []any{"user"}, "frags": []any{"f"}, "tagHash": "t", "lastSeen": 1.0},
		map[string]any{"id": "b", "kinds": "nope"},
	}})
	if !ok || len(doc) != 1 || doc[0].ID != "a" {
		t.Fatalf("parsed order doc = %+v", doc)
	}
	if fileDoc, ok := ParseOrderFileDoc(map[string]any{}); !ok || len(fileDoc) != 0 {
		t.Fatalf("missing entries = empty, got %+v", fileDoc)
	}
	mine := []OrderSkeletonEntry{
		{ID: "a", Kinds: []string{"user", "assistant"}, LastSeen: 10},
		{ID: "b", Kinds: []string{"tool"}, LastSeen: 30},
	}
	disk := []OrderSkeletonEntry{
		{ID: "a", Kinds: []string{"user"}, LastSeen: 20},
		{ID: "c", Kinds: []string{"raw"}, LastSeen: 5},
	}
	merged := MergeOrderWithDisk(mine, disk)
	byID := map[string]OrderSkeletonEntry{}
	for _, entry := range merged {
		byID[entry.ID] = entry
	}
	if byID["a"].LastSeen != 20 {
		t.Fatalf("fresher disk row must win: %+v", byID["a"])
	}
	if byID["b"].LastSeen != 30 || byID["c"].LastSeen != 5 {
		t.Fatalf("union rows = %+v", byID)
	}
	tied := MergeOrderWithDisk([]OrderSkeletonEntry{{ID: "x", LastSeen: 5}}, []OrderSkeletonEntry{{ID: "x", LastSeen: 5, TagHash: "disk"}})
	if len(tied) != 1 || tied[0].TagHash != "" {
		t.Fatalf("mine must win lastSeen ties: %+v", tied)
	}
	many := make([]OrderSkeletonEntry, 0, MaxOrderEntries+5)
	for index := 0; index < MaxOrderEntries+5; index++ {
		many = append(many, OrderSkeletonEntry{ID: itoaValue(index), LastSeen: int64(index)})
	}
	normalized := NormalizeOrderForWrite(many)
	if len(normalized) != MaxOrderEntries || normalized[0].LastSeen <= normalized[len(normalized)-1].LastSeen {
		t.Fatalf("normalized order entries = %d, first %d last %d", len(normalized), normalized[0].LastSeen, normalized[len(normalized)-1].LastSeen)
	}
	encoded, err := EncodeOrderSnapshot([]OrderSkeletonEntry{{ID: "a", Kinds: []string{"user"}, Frags: []string{"f"}, TagHash: "t", LastSeen: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"version":1`) || !strings.Contains(string(encoded), `"tagHash":"t"`) {
		t.Fatalf("encoded order snapshot = %s", encoded)
	}
}

func TestSessionGcDecisionEdges(t *testing.T) {
	cfg := GCConfig{MaxAgeMs: 1000, MaxTokens: 1000}
	now := int64(10_000)
	view := &FileView{SavedAt: 1, ContextTokens: 10}
	// An unrecognizable companion keeps both files.
	unrecognized := DecideSessionGc(GCSessionCandidate{
		Path: "s.json", Size: 10, MTimeMs: 1, View: view,
		Companion: &GCCompanion{Path: "s.content-store.json", Size: 10},
	}, nil, cfg, now)
	if unrecognized.Kind != GCDecisionKeep || !strings.Contains(unrecognized.Reason, "recognizable content store") {
		t.Fatalf("unrecognized companion decision = %+v", unrecognized)
	}
	// A resident session with fresh activity defers deletion.
	fresh := DecideSessionGc(GCSessionCandidate{Path: "s.json", Size: 10, MTimeMs: 1, View: &FileView{ID: stringPtr("s"), SavedAt: 1, ContextTokens: 10}}, &GCResidentState{LastSeen: view.SavedAt + 2000}, cfg, now)
	if fresh.Kind != GCDecisionKeep || fresh.Reason != "resident and fresh in memory" {
		t.Fatalf("fresh resident decision = %+v", fresh)
	}
	// Eligible + no twin removes and co-deletes.
	id := "s"
	withID := &FileView{ID: &id, SavedAt: 1, ContextTokens: 10}
	remove := DecideSessionGc(GCSessionCandidate{
		Path: "s.json", Size: 10, MTimeMs: 1, View: withID,
		Companion: &GCCompanion{Path: "s.content-store.json", Size: 10, Tokens: intPtrValue(5)},
	}, nil, cfg, now)
	if remove.Kind != GCDecisionRemove || !remove.CoDeleteCompanion || !remove.RemoveImageDir {
		t.Fatalf("remove decision = %+v", remove)
	}
	withTwin := DecideSessionGc(GCSessionCandidate{
		Path: "s.json", Size: 10, MTimeMs: 1, View: withID, HasSurvivingTwin: true,
	}, nil, cfg, now)
	if withTwin.RemoveImageDir {
		t.Fatalf("a surviving twin keeps the image dir: %+v", withTwin)
	}
	if decision := DecideOrphanCompanion(GCCompanion{Path: "x"}, 1, true, cfg, now); decision.Kind != GCDecisionKeep {
		t.Fatalf("referenced companion = %+v", decision)
	}
	if decision := DecideOrphanCompanion(GCCompanion{Path: "x"}, 1, false, cfg, now); decision.Kind != GCDecisionRemove {
		t.Fatalf("orphan companion = %+v", decision)
	}
	if decision := DecideOrphanCompanion(GCCompanion{Path: "x"}, now-10, false, cfg, now); decision.Kind != GCDecisionKeep {
		t.Fatalf("fresh companion = %+v", decision)
	}
}

func TestSessionWeightAndBreakdown(t *testing.T) {
	session := literalSession()
	session.LastMessages = []CoreMessage{{ID: "m1", Role: RoleUser, ContentType: ContentTypeText, Text: stringPtr(strings.Repeat("x", 100))}}
	session.PluginSnapshot = []CoreMessage{{ID: "p1"}}
	session.Metadata["blob"] = strings.Repeat("y", 100)
	session.State.Blocks = []*CompressionBlock{{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"m1"}}}
	weight := SessionWeight(session)
	if weight <= 0 {
		t.Fatalf("weight = %d", weight)
	}
	if again := SessionWeight(session); again != weight {
		t.Fatal("weight must be revision-cached")
	}
	revision := 1
	session.RevisionEpoch = &revision
	session.Metadata["blob"] = strings.Repeat("z", 1000)
	if SessionWeight(session) == weight {
		t.Fatal("a new revision must re-measure")
	}
	breakdown := ResidentBreakdown(session)
	sum := breakdown.LastMessages + breakdown.PluginSnapshot + breakdown.BlockContents + breakdown.ContentStore + breakdown.State + breakdown.Metadata + breakdown.Other
	if sum != breakdown.Total || breakdown.LastMessages <= 0 || breakdown.Other < 0 {
		t.Fatalf("breakdown = %+v", breakdown)
	}
	// Encoding parity for a stored snapshot document.
	encoded, err := json.Marshal(AffinitySnapshotDoc{Version: 1, Entries: []AffinitySnapshotEntry{{SessionID: "x", Depth: 1, TailHash: "t", ItemHashes: []string{"i"}, LastSeen: 1}}})
	if err != nil || !strings.Contains(string(encoded), `"sessionId":"x"`) {
		t.Fatalf("encoded affinity doc = %s (%v)", encoded, err)
	}
}

func TestRelayAffinityAblation(t *testing.T) {
	ResetPckProbeForTest()
	t.Cleanup(ResetPckProbeForTest)
	egress := "https://upstream.example.com/v1"
	origin := "https://OTHER.example.com"
	model := "model-1"
	clientKey := "client-key"
	sessionID := "session-1"
	internalHeader := "x-bili-plugin-conversation"
	plainHeader := "x-session-id"

	if got := ResolveRelayAffinityPck(&plainHeader, clientKey, &egress, origin, PromptCacheRoutingAuto, &sessionID, &model); got != RelayAffinityPckKeepClient {
		t.Fatalf("unablated client key = %q", got)
	}
	RecordPckAblation(egress, &model)
	if got := ResolveRelayAffinityPck(&plainHeader, clientKey, &egress, origin, PromptCacheRoutingAuto, &sessionID, &model); got != RelayAffinityPckDrop {
		t.Fatalf("ablated client key = %q", got)
	}
	if got := ResolveRelayAffinityPck(&internalHeader, nil, &egress, origin, PromptCacheRoutingAuto, &sessionID, &model); got != RelayAffinityPckDrop {
		t.Fatalf("ablated internal lane = %q", got)
	}
	otherModel := "model-2"
	if got := ResolveRelayAffinityPck(&internalHeader, nil, &egress, origin, PromptCacheRoutingAuto, &sessionID, &otherModel); got != RelayAffinityPckStamp {
		t.Fatalf("a different model must stay unablated = %q", got)
	}
	// mitm:// is normalized to https for the ablation key.
	ResetPckProbeForTest()
	RecordPckAblation("mitm://upstream.example.com", &model)
	if !PckKeyAbated(&egress, nil, &model) {
		t.Fatal("mitm origin must normalize onto the https origin")
	}
	normalized := NormalizeUpstreamOriginURL(stringPtr("https://Upstream.Example.com/path?q=1"))
	if normalized == nil || *normalized != "https://upstream.example.com" {
		t.Fatalf("normalized origin = %v", normalized)
	}
	// A defined (even empty) client value is client-owned: keep-client.
	empty := ""
	if got := ResolveRelayAffinityPck(&internalHeader, empty, nil, origin, PromptCacheRoutingAuto, &sessionID, &model); got != RelayAffinityPckKeepClient {
		t.Fatalf("empty client key = %q", got)
	}
}
