package acp

import (
	"sort"
	"sync"
)

// This file ports the chain-storage slice of src/prefix-affinity.ts that
// session-resolve (#2241/#2944) and affinity-persist (#499/#5753) need:
// AffinitySnapshotEntry, import/export validation with the LRU cap, and
// chainContinues. The full anonymous-affinity resolver (adoption rungs,
// simhash sketches, lineage attribution) is NOT ported; a host may implement it
// on top of the same entry shape.

// AffinitySnapshotEntry mirrors AffinitySnapshotEntry.
type AffinitySnapshotEntry struct {
	SessionID    string   `json:"sessionId"`
	HV           *int     `json:"hv,omitempty"`
	Depth        int      `json:"depth"`
	TailHash     string   `json:"tailHash"`
	ItemHashes   []string `json:"itemHashes"`
	LastSeen     int64    `json:"lastSeen"`
	Identified   *bool    `json:"identified,omitempty"`
	Sketches     []string `json:"sketches,omitempty"`
	UserFlags    []bool   `json:"userFlags,omitempty"`
	NormTailHash *string  `json:"normTailHash,omitempty"`
	TailFrags    []string `json:"tailFrags,omitempty"`
}

// ValidateAffinitySnapshotEntry mirrors the importSnapshot validation: sessionId
// string, depth number, tailHash string, itemHashes a string array. A `hv`
// other than 2 is treated as the legacy v1 domain.
func ValidateAffinitySnapshotEntry(entry AffinitySnapshotEntry) bool {
	if entry.SessionID == "" {
		return false
	}
	if entry.ItemHashes == nil {
		return false
	}
	return true
}

// AffinityChainStore is the tracked-chains table (a port of the map + the
// chainContinues method; the rest of the resolver is host territory).
type AffinityChainStore struct {
	mu     sync.Mutex
	chains map[string]*AffinitySnapshotEntry
	order  []string
}

// NewAffinityChainStore builds an empty store.
func NewAffinityChainStore() *AffinityChainStore {
	return &AffinityChainStore{chains: map[string]*AffinitySnapshotEntry{}}
}

// PrefixAffinity is the shared process-level chain store.
var PrefixAffinity = NewAffinityChainStore()

// ChainContinues mirrors chainContinues: true when the stored chain is a
// byte-exact head-anchored prefix of the incoming list (or the entry's
// normalized tail fingerprint matches).
func (store *AffinityChainStore) ChainContinues(messages []any, sessionID string) bool {
	store.mu.Lock()
	entry := store.chains[sessionID]
	store.mu.Unlock()
	if entry == nil {
		return false
	}
	msgs := normalizeAffinityMessages(messages)
	if !hasUserMessage(msgs) {
		return false
	}
	if entry.HV != nil && *entry.HV == 2 {
		turns := NeutralTurns(messages)
		hashes := NeutralFingerprints(turns, 0).Hashes
		if len(hashes) == 0 || len(turns) < entry.Depth || entry.Depth < 1 {
			return false
		}
		if hashes[entry.Depth-1] == entry.TailHash {
			return true
		}
		if entry.NormTailHash != nil {
			normalized := NeutralTailHashOf(turns, entry.Depth)
			return normalized != nil && *normalized == *entry.NormTailHash
		}
		return false
	}
	hashes := ChainHashes(msgs)
	if len(hashes) == 0 || len(msgs) < entry.Depth || entry.Depth < 1 {
		return false
	}
	if hashes[entry.Depth-1] == entry.TailHash {
		return true
	}
	if entry.NormTailHash != nil {
		normalized := NormalizedTailHashOf(msgs, entry.Depth)
		return normalized != nil && *normalized == *entry.NormTailHash
	}
	return false
}

// PeekChain mirrors peekChain: the tracked entry for an id, without touching
// lastSeen.
func (store *AffinityChainStore) PeekChain(sessionID string) *AffinitySnapshotEntry {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.chains[sessionID]
}

// Forget mirrors forget: drop tracking for a removed session.
func (store *AffinityChainStore) Forget(sessionID string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.chains[sessionID]; !ok {
		return
	}
	delete(store.chains, sessionID)
	for index, id := range store.order {
		if id == sessionID {
			store.order = append(store.order[:index], store.order[index+1:]...)
			return
		}
	}
}

// TrackedSessionIds mirrors trackedSessionIds.
func (store *AffinityChainStore) TrackedSessionIds() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string{}, store.order...)
}

// NoteChain adopts an entry (the note() side is host/host-resolver territory,
// but import and tests use this to seed continuity).
func (store *AffinityChainStore) NoteChain(entry AffinitySnapshotEntry) {
	store.mu.Lock()
	defer store.mu.Unlock()
	copy := entry
	if _, exists := store.chains[entry.SessionID]; !exists {
		store.order = append(store.order, entry.SessionID)
	}
	store.chains[entry.SessionID] = &copy
	store.evictLocked()
}

func (store *AffinityChainStore) evictLocked() {
	for len(store.chains) > MaxTrackedSessions {
		oldestID := ""
		oldestSeen := int64(1<<62 - 1)
		for id, entry := range store.chains {
			if oldestID == "" || entry.LastSeen < oldestSeen {
				oldestID = id
				oldestSeen = entry.LastSeen
			}
		}
		if oldestID == "" {
			return
		}
		delete(store.chains, oldestID)
		store.removeOrderLocked(oldestID)
	}
}

func (store *AffinityChainStore) removeOrderLocked(id string) {
	for index, candidate := range store.order {
		if candidate == id {
			store.order = append(store.order[:index], store.order[index+1:]...)
			return
		}
	}
}

// ExportSnapshot mirrors exportSnapshot: a serializable copy of the tracked
// chains. Rows are ordered by insertion (upstream Map order).
func (store *AffinityChainStore) ExportSnapshot() []AffinitySnapshotEntry {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]AffinitySnapshotEntry, 0, len(store.order))
	for _, id := range store.order {
		entry := store.chains[id]
		if entry == nil {
			continue
		}
		out = append(out, *entry)
	}
	return out
}

// ImportSnapshot mirrors importSnapshot: normalize the persisted entry into the
// in-memory chain shape (hash domain, churn-key and length validation), skip
// malformed rows, and enforce the LRU cap. Returns the count imported.
func (store *AffinityChainStore) ImportSnapshot(entries []AffinitySnapshotEntry) int {
	store.mu.Lock()
	defer store.mu.Unlock()
	imported := 0
	for index := range entries {
		raw := entries[index]
		if !ValidateAffinitySnapshotEntry(raw) {
			continue
		}
		// #2791: absent/other hv means the raw-wire v1 domain.
		hv2 := raw.HV != nil && *raw.HV == 2
		entry := AffinitySnapshotEntry{
			SessionID: raw.SessionID,
			Depth:     raw.Depth,
			TailHash:  raw.TailHash,
			LastSeen:  raw.LastSeen,
		}
		if hv2 {
			value := 2
			entry.HV = &value
		}
		identified := raw.Identified != nil && *raw.Identified
		entry.Identified = &identified
		items := raw.ItemHashes
		if len(items) > maxStoredItems {
			items = items[len(items)-maxStoredItems:]
		}
		entry.ItemHashes = append([]string{}, items...)
		// #2265: sketches are hv2-only, whole-carrier validated.
		if hv2 && raw.Sketches != nil && len(raw.Sketches) >= alignMinDepth && allHexStrings(raw.Sketches, 16) {
			sketches := raw.Sketches
			if len(sketches) > sketchMaxDepth {
				sketches = sketches[:sketchMaxDepth]
			}
			entry.Sketches = append([]string{}, sketches...)
			if raw.UserFlags != nil && len(raw.UserFlags) > 0 {
				flags := raw.UserFlags
				if len(flags) > maxStoredItems {
					flags = flags[len(flags)-maxStoredItems:]
				}
				entry.UserFlags = append([]bool{}, flags...)
			}
		}
		if raw.NormTailHash != nil && allHexStrings([]string{*raw.NormTailHash}, 64) {
			value := *raw.NormTailHash
			entry.NormTailHash = &value
		}
		// #2807: tail fragments are hv2-only, whole-carrier validated.
		if hv2 && raw.TailFrags != nil && len(raw.TailFrags) > 0 && allHexStrings(raw.TailFrags, 64) {
			frags := raw.TailFrags
			if len(frags) > MaxTurnFrags {
				frags = frags[:MaxTurnFrags]
			}
			entry.TailFrags = append([]string{}, frags...)
		}
		if _, exists := store.chains[entry.SessionID]; !exists {
			store.order = append(store.order, entry.SessionID)
		}
		store.chains[entry.SessionID] = &entry
		imported++
	}
	store.evictLocked()
	return imported
}

const (
	alignMinDepth  = 8
	sketchMaxDepth = 2048
)

func allHexStrings(values []string, width int) bool {
	for _, value := range values {
		if len(value) != width {
			return false
		}
		for index := 0; index < len(value); index++ {
			if !isLowerHex(value[index]) {
				return false
			}
		}
	}
	return true
}

// SortedAffinitySnapshot returns entries ordered by session id. Used by
// persistence tests where insertion order is not observable.
func SortedAffinitySnapshot(entries []AffinitySnapshotEntry) []AffinitySnapshotEntry {
	out := append([]AffinitySnapshotEntry{}, entries...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}
