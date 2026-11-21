package acp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func storeSpec(ref, rawID, text string) StoreSpec {
	return StoreSpec{Ref: ref, RawID: rawID, Text: text, Kind: "shell output", Tokens: 1, Head: text}
}

func TestCreateContentStore(t *testing.T) {
	store := CreateContentStore()
	if store.Version != ContentStoreVersion {
		t.Fatalf("version = %d", store.Version)
	}
	if store.ByHash == nil || store.ByRef == nil || len(store.ByHash) != 0 || len(store.ByRef) != 0 {
		t.Fatalf("store = %+v", store)
	}
}

func TestHashContentIsDeterministicSHA256Hex(t *testing.T) {
	// Golden sha256("abc").
	if got := HashContent("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("hashContent(abc) = %s", got)
	}
	if HashContent("abc") != HashContent("abc") {
		t.Fatal("hash must be deterministic")
	}
	if HashContent("abc") == HashContent("abd") {
		t.Fatal("different content must hash differently")
	}
	if len(HashContent("")) != 64 {
		t.Fatal("hash must be 64 hex chars")
	}
}

func TestStoreOriginalRetrieveRoundTrip(t *testing.T) {
	toolName := "bash"
	command := "npm run build"
	store := StoreOriginal(CreateContentStore(), StoreSpec{
		Ref:      "m00042",
		RawID:    "h_raw1",
		Text:     "hello world",
		Kind:     "shell output",
		ToolName: &toolName,
		Tokens:   3,
		Head:     "hello world",
		Command:  &command,
	})
	if !HasStoredRef(store, "m00042") {
		t.Fatal("ref should be stored")
	}
	found := RetrieveByRef(store, "m00042")
	if !found.OK || found.Text != "hello world" {
		t.Fatalf("retrieve = %+v", found)
	}
	entry := found.Entry
	if entry.RawID != "h_raw1" || entry.Kind != "shell output" ||
		entry.ToolName == nil || *entry.ToolName != "bash" ||
		entry.Command == nil || *entry.Command != "npm run build" ||
		entry.Tokens != 3 || entry.Chars != len("hello world") ||
		entry.Hash != HashContent("hello world") {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestStoreOriginalCountsUTF16Characters(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), storeSpec("m00001", "r1", "a😀b"))
	found := RetrieveByRef(store, "m00001")
	if !found.OK {
		t.Fatal("missing")
	}
	if found.Entry.Chars != 4 {
		t.Fatalf("chars = %d, want 4 (JS string length)", found.Entry.Chars)
	}
}

func TestStoreDedupsIdenticalContentAcrossRefs(t *testing.T) {
	text := "same bytes twice"
	store := StoreOriginal(CreateContentStore(), storeSpec("m00001", "a", text))
	store = StoreOriginal(store, storeSpec("m00002", "b", text))
	if len(store.ByHash) != 1 || len(store.ByRef) != 2 {
		t.Fatalf("byHash=%d byRef=%d", len(store.ByHash), len(store.ByRef))
	}
	stats := ComputeContentStoreStats(store)
	if stats != (ContentStoreStats{Entries: 2, UniqueContents: 1, TotalChars: len(text)}) {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestStoreOriginalIsAppendOnlyFirstWriteWins(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), storeSpec("m00001", "a", "original"))
	previous := store
	store = StoreOriginal(store, storeSpec("m00001", "b", "MUTATED"))
	if store != previous {
		t.Fatal("a duplicate ref must return the same store pointer")
	}
	found := RetrieveByRef(store, "m00001")
	if !found.OK || found.Text != "original" || found.Entry.RawID != "a" {
		t.Fatalf("first write must win, got %+v", found)
	}
	// An empty ref is a no-op.
	if StoreOriginal(store, storeSpec("", "c", "x")) != store {
		t.Fatal("empty ref must be a no-op")
	}
}

func TestStoreOriginalDoesNotMutateInput(t *testing.T) {
	first := StoreOriginal(CreateContentStore(), storeSpec("m00001", "a", "one"))
	snapshotByHash := map[string]string{}
	for key, value := range first.ByHash {
		snapshotByHash[key] = value
	}
	snapshotByRef := map[string]StoredEntry{}
	for key, value := range first.ByRef {
		snapshotByRef[key] = value
	}
	second := StoreOriginal(first, storeSpec("m00002", "b", "two"))
	if len(first.ByRef) != 1 || len(first.ByHash) != 1 {
		t.Fatal("input store was mutated")
	}
	if !reflect.DeepEqual(first.ByHash, snapshotByHash) || !reflect.DeepEqual(first.ByRef, snapshotByRef) {
		t.Fatal("input store contents changed")
	}
	if second == first || len(second.ByRef) != 2 {
		t.Fatal("new store should carry both refs")
	}
}

func TestRetrieveByRefNotFound(t *testing.T) {
	store := CreateContentStore()
	if result := RetrieveByRef(store, "m99999"); result.OK || result.Reason != "not-found" {
		t.Fatalf("unknown ref = %+v", result)
	}
	if result := RetrieveByRef(store, ""); result.OK || result.Reason != "not-found" {
		t.Fatalf("empty ref = %+v", result)
	}
	// A dangling hash is not-found too.
	store.ByRef["m00001"] = StoredEntry{Hash: "missing"}
	if result := RetrieveByRef(store, "m00001"); result.OK || result.Reason != "not-found" {
		t.Fatalf("dangling hash = %+v", result)
	}
}

func TestRestampContentStoreReKeysLiveEntries(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), storeSpec("m00002", "rawA", "AAA original"))
	store = StoreOriginal(store, storeSpec("m00003", "rawB", "BBB original"))
	store = StoreOriginal(store, storeSpec("m00004", "rawD", "DDD original"))

	next := RestampContentStore(store, map[string]string{"rawA": "m00003", "rawB": "m00005"})
	a := RetrieveByRef(next, "m00003")
	if !a.OK || a.Entry.RawID != "rawA" || a.Text != "AAA original" {
		t.Fatalf("m00003 = %+v", a)
	}
	b := RetrieveByRef(next, "m00005")
	if !b.OK || b.Entry.RawID != "rawB" || b.Text != "BBB original" {
		t.Fatalf("m00005 = %+v", b)
	}
	d := RetrieveByRef(next, "m00004")
	if !d.OK || d.Entry.RawID != "rawD" {
		t.Fatalf("dead alias = %+v", d)
	}
	if _, ok := next.ByRef["m00002"]; ok {
		t.Fatal("rawA's old key should be vacated")
	}
}

func TestRestampContentStoreLiveMappingBeatsFrozenAlias(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), storeSpec("m00004", "rawD", "DDD original"))
	store = StoreOriginal(store, storeSpec("m00009", "rawA", "AAA original"))
	next := RestampContentStore(store, map[string]string{"rawA": "m00004"})
	result := RetrieveByRef(next, "m00004")
	if !result.OK || result.Entry.RawID != "rawA" || result.Text != "AAA original" {
		t.Fatalf("live mapping must win, got %+v", result)
	}
}

func TestRestampContentStoreKeepsBlockedAliasesAndAlignsNoOp(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), storeSpec("m00002", "rawA", "AAA original"))
	if next := RestampContentStore(store, map[string]string{"rawA": "m00002"}); next != store {
		t.Fatal("aligned store must be returned unchanged (identity)")
	}
	blocked := RestampContentStore(store, map[string]string{"rawA": BlockedRef})
	// Upstream's changed check compares key counts before the frozen-alias
	// pass, so a BLOCKED mapping yields a new (equal-contents) store.
	if blocked == store {
		t.Fatal("upstream returns a new store when the live pass claims no keys")
	}
	if result := RetrieveByRef(blocked, "m00002"); !result.OK || result.Entry.RawID != "rawA" {
		t.Fatalf("blocked alias = %+v", result)
	}
}

func TestContentStoreJSONShapeAndRoundTrip(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), StoreSpec{
		Ref: "m00001", RawID: "r1", Text: "hello 😀", Kind: "shell output",
		ToolName: ptr("bash"), Tokens: 2, Head: "hello", Command: ptr("run"),
	})
	encoded, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"version"`, `"byHash"`, `"byRef"`, `"rawId"`, `"toolName"`, `"command"`, `"chars"`} {
		if !strings.Contains(string(encoded), key) {
			t.Fatalf("encoded store missing %s: %s", key, encoded)
		}
	}
	var decoded MessageContentStore
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, *store) {
		t.Fatalf("round trip = %+v, want %+v", decoded, *store)
	}
}

func TestComputeContentStoreStatsTotalsUTF16(t *testing.T) {
	store := StoreOriginal(CreateContentStore(), storeSpec("m00001", "a", "😀"))
	store = StoreOriginal(store, storeSpec("m00002", "b", "😀"))
	stats := ComputeContentStoreStats(store)
	if stats.Entries != 2 || stats.UniqueContents != 1 || stats.TotalChars != 2 {
		t.Fatalf("stats = %+v", stats)
	}
}
