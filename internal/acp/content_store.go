package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
)

// This file ports kernel/src/content-store.ts: the content-addressed message
// store that backs CCR retrieval. Pure data + pure functions, no IO.
//
// Invariants preserved:
//   - content-addressing dedups identical text by sha256;
//   - byRef is append-only per ref (first write wins);
//   - the ref -> rawId alias is frozen at store time;
//   - restampContentStore re-keys live entries onto the post-restamp ref map
//     while dead/BLOCKED raw ids keep their frozen alias.
//
// One documented ordering difference: upstream iterates byRef in JavaScript
// insertion order. MessageContentStore has no order field (it is the persisted
// shape), so Go map iteration is unordered; RestampContentStore sorts the keys
// before each pass. Valid kernel state holds one ref per raw id, where the
// result is order-independent; only invalid state with two refs aliasing the
// same rawId can observe the tie-break (lexicographically smallest old ref
// wins instead of the earliest inserted one).

// ContentStoreVersion is MessageContentStore.version (literal 1 upstream).
const ContentStoreVersion = 1

// StoredEntry mirrors StoredEntry in kernel/src/content-store.ts.
type StoredEntry struct {
	// Hash is the sha256 hex of the stored original text (key into ByHash).
	Hash string `json:"hash"`
	// RawID is the raw message id at store time (frozen alias).
	RawID string `json:"rawId"`
	// Kind is the placeholder kind label ("shell output", "file read", ...).
	Kind string `json:"kind"`
	// ToolName is the tool name at arrival, if any.
	ToolName *string `json:"toolName,omitempty"`
	// Tokens is the original's token count, fixed at arrival.
	Tokens int `json:"tokens"`
	// Chars is the original's JavaScript string length (UTF-16 code units).
	Chars int `json:"chars"`
	// Head is the deterministic head preview embedded in the placeholder.
	Head string `json:"head"`
	// Command is the call subject frozen at arrival, if extractable.
	Command *string `json:"command,omitempty"`
}

// MessageContentStore mirrors MessageContentStore.
type MessageContentStore struct {
	Version int                    `json:"version"`
	ByHash  map[string]string      `json:"byHash"`
	ByRef   map[string]StoredEntry `json:"byRef"`
}

// StoreSpec mirrors StoreSpec. ToolName/Command are optional.
type StoreSpec struct {
	Ref      string
	RawID    string
	Text     string
	Kind     string
	ToolName *string
	Tokens   int
	Head     string
	Command  *string
}

// RetrieveResult is the Go form of RetrieveResult's discriminated union:
// OK=false means Reason=="not-found" and Text/Entry are zero.
type RetrieveResult struct {
	OK     bool
	Text   string
	Entry  StoredEntry
	Reason string
}

// ContentStoreStats mirrors ContentStoreStats.
type ContentStoreStats struct {
	Entries        int
	UniqueContents int
	TotalChars     int
}

// CreateContentStore mirrors createContentStore().
func CreateContentStore() *MessageContentStore {
	return &MessageContentStore{
		Version: ContentStoreVersion,
		ByHash:  map[string]string{},
		ByRef:   map[string]StoredEntry{},
	}
}

// HashContent mirrors hashContent(): sha256 hex of the UTF-8 bytes.
func HashContent(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// StoreOriginal mirrors storeOriginal(): append-only insert, first write wins,
// content deduped by hash. The input store is never mutated; when the ref is
// already stored the same pointer is returned.
func StoreOriginal(store *MessageContentStore, spec StoreSpec) *MessageContentStore {
	if spec.Ref == "" {
		return store
	}
	if _, exists := store.ByRef[spec.Ref]; exists {
		return store
	}
	hash := HashContent(spec.Text)
	entry := StoredEntry{
		Hash:   hash,
		RawID:  spec.RawID,
		Kind:   spec.Kind,
		Tokens: spec.Tokens,
		Chars:  utf16Units(spec.Text),
		Head:   spec.Head,
	}
	if spec.ToolName != nil {
		entry.ToolName = stringPtr(*spec.ToolName)
	}
	if spec.Command != nil {
		entry.Command = stringPtr(*spec.Command)
	}
	byHash := store.ByHash
	if _, exists := byHash[hash]; !exists {
		byHash = cloneStringStringMap(byHash, hash, spec.Text)
	}
	byRef := make(map[string]StoredEntry, len(store.ByRef)+1)
	for ref, stored := range store.ByRef {
		byRef[ref] = stored
	}
	byRef[spec.Ref] = entry
	return &MessageContentStore{Version: store.Version, ByHash: byHash, ByRef: byRef}
}

// RetrieveByRef mirrors retrieveByRef(): unknown refs and dangling hashes are
// not-found, resolved through the store's own byRef index.
func RetrieveByRef(store *MessageContentStore, ref string) RetrieveResult {
	entry, ok := store.ByRef[ref]
	if !ok {
		return RetrieveResult{Reason: "not-found"}
	}
	text, ok := store.ByHash[entry.Hash]
	if !ok {
		return RetrieveResult{Reason: "not-found"}
	}
	return RetrieveResult{OK: true, Text: text, Entry: entry}
}

// HasStoredRef mirrors hasStoredRef().
func HasStoredRef(store *MessageContentStore, ref string) bool {
	_, ok := store.ByRef[ref]
	return ok
}

// RestampContentStore mirrors restampContentStore() (#4733): re-key entries
// whose rawId has a live numeric ref in the new map; unmapped/BLOCKED raw ids
// keep their frozen alias. Live mappings claim keys before frozen aliases, so
// a dead entry's old key can never shadow a live mapping. Returns the same
// pointer when nothing changes.
//
// Go map order is compensated with sorted keys (see the file comment).
func RestampContentStore(store *MessageContentStore, byRaw map[string]string) *MessageContentStore {
	keys := sortedRefKeys(store.ByRef)
	next := make(map[string]StoredEntry, len(store.ByRef))
	for _, ref := range keys {
		entry := store.ByRef[ref]
		live, isLive := liveRefForRaw(byRaw, entry.RawID)
		if !isLive {
			continue
		}
		if _, taken := next[live]; !taken {
			next[live] = entry
		}
	}
	changed := len(next) != len(store.ByRef)
	for _, ref := range keys {
		entry := store.ByRef[ref]
		if _, isLive := liveRefForRaw(byRaw, entry.RawID); isLive {
			continue
		}
		if _, taken := next[ref]; taken {
			changed = true // frozen alias shadowed by a live mapping — dropped
			continue
		}
		next[ref] = entry
	}
	if !changed {
		for _, ref := range keys {
			entry, present := next[ref]
			if !present || !storedEntryEqual(entry, store.ByRef[ref]) {
				changed = true
				break
			}
		}
	}
	if !changed {
		return store
	}
	return &MessageContentStore{Version: store.Version, ByHash: store.ByHash, ByRef: next}
}

// ContentStoreStats mirrors contentStoreStats(). TotalChars counts JavaScript
// string length (UTF-16 code units) over unique contents.
func ComputeContentStoreStats(store *MessageContentStore) ContentStoreStats {
	totalChars := 0
	for _, text := range store.ByHash {
		totalChars += utf16Units(text)
	}
	return ContentStoreStats{
		Entries:        len(store.ByRef),
		UniqueContents: len(store.ByHash),
		TotalChars:     totalChars,
	}
}

func liveRefForRaw(byRaw map[string]string, rawID string) (string, bool) {
	live, ok := byRaw[rawID]
	if !ok || live == BlockedRef {
		return "", false
	}
	return live, true
}

func sortedRefKeys(byRef map[string]StoredEntry) []string {
	keys := make([]string, 0, len(byRef))
	for ref := range byRef {
		keys = append(keys, ref)
	}
	sort.Strings(keys)
	return keys
}

func storedEntryEqual(left, right StoredEntry) bool {
	return left.Hash == right.Hash &&
		left.RawID == right.RawID &&
		left.Kind == right.Kind &&
		left.Tokens == right.Tokens &&
		left.Chars == right.Chars &&
		left.Head == right.Head &&
		stringPtrEqual(left.ToolName, right.ToolName) &&
		stringPtrEqual(left.Command, right.Command)
}

func stringPtrEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func cloneStringStringMap(source map[string]string, key string, value string) map[string]string {
	cloned := make(map[string]string, len(source)+1)
	for sourceKey, sourceValue := range source {
		cloned[sourceKey] = sourceValue
	}
	cloned[key] = value
	return cloned
}
