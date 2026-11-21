package acp

import (
	"encoding/json"
	"sort"
)

// This file ports the pure persistence codec of src/affinity-persist.ts
// (#499/#1724/#5753): snapshot validation, the union merge with what another
// process left on disk (deeper/fresher wins), the write-time LRU bound, and the
// snapshot encoder. The debounced writer, unified kv_store RMW, legacy-file
// migration and filesystem paths stay in the host.

// ParseAffinityStoreDoc mirrors parseStoreDoc: validate a persisted unified
// snapshot ({version, entries}); false when unusable.
func ParseAffinityStoreDoc(value any) ([]AffinitySnapshotEntry, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	rawEntries, ok := record["entries"].([]any)
	if !ok {
		return nil, false
	}
	out := make([]AffinitySnapshotEntry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		if entry, ok := AffinitySnapshotEntryOf(raw); ok {
			out = append(out, entry)
		}
	}
	return out, true
}

// ParseAffinityFileDoc mirrors readDiskEntries' parse step: a parsed legacy file
// ({entries}) yields the valid rows (no entries array = empty, not unusable).
func ParseAffinityFileDoc(value any) ([]AffinitySnapshotEntry, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	rawEntries, ok := record["entries"].([]any)
	if !ok {
		return []AffinitySnapshotEntry{}, true
	}
	out := make([]AffinitySnapshotEntry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		if entry, ok := AffinitySnapshotEntryOf(raw); ok {
			out = append(out, entry)
		}
	}
	return out, true
}

// AffinitySnapshotEntryOf validates + decodes one entry (the filter predicate
// both readers share).
func AffinitySnapshotEntryOf(value any) (AffinitySnapshotEntry, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return AffinitySnapshotEntry{}, false
	}
	sessionID, ok := record["sessionId"].(string)
	if !ok {
		return AffinitySnapshotEntry{}, false
	}
	depth, ok := jsNumber(record["depth"])
	if !ok {
		return AffinitySnapshotEntry{}, false
	}
	tailHash, ok := record["tailHash"].(string)
	if !ok {
		return AffinitySnapshotEntry{}, false
	}
	rawItems, ok := record["itemHashes"].([]any)
	if !ok {
		return AffinitySnapshotEntry{}, false
	}
	itemHashes := make([]string, 0, len(rawItems))
	for _, item := range rawItems {
		text, ok := item.(string)
		if !ok {
			return AffinitySnapshotEntry{}, false
		}
		itemHashes = append(itemHashes, text)
	}
	lastSeen, ok := jsNumber(record["lastSeen"])
	if !ok {
		return AffinitySnapshotEntry{}, false
	}
	entry := AffinitySnapshotEntry{
		SessionID:  sessionID,
		Depth:      int(depth),
		TailHash:   tailHash,
		ItemHashes: itemHashes,
		LastSeen:   int64(lastSeen),
	}
	if hv, ok := jsNumber(record["hv"]); ok {
		value := int(hv)
		entry.HV = &value
	}
	if identified, ok := record["identified"].(bool); ok {
		entry.Identified = &identified
	}
	if normTailHash, ok := record["normTailHash"].(string); ok {
		entry.NormTailHash = &normTailHash
	}
	if sketches, ok := stringArrayOf(record["sketches"]); ok {
		entry.Sketches = sketches
	}
	if flags, ok := boolArrayOf(record["userFlags"]); ok {
		entry.UserFlags = flags
	}
	if frags, ok := stringArrayOf(record["tailFrags"]); ok {
		entry.TailFrags = frags
	}
	return entry, true
}

func stringArrayOf(value any) ([]string, bool) {
	raw, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, text)
	}
	return out, true
}

func boolArrayOf(value any) ([]bool, bool) {
	raw, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]bool, 0, len(raw))
	for _, item := range raw {
		flag, ok := item.(bool)
		if !ok {
			return nil, false
		}
		out = append(out, flag)
	}
	return out, true
}

// MergeAffinityWithDisk mirrors mergeWithDisk (#1724): union keyed by
// sessionId, deeper/fresher chain wins per id, counting same-depth forks.
func MergeAffinityWithDisk(mine, disk []AffinitySnapshotEntry) ([]AffinitySnapshotEntry, int) {
	order := make([]string, 0, len(disk)+len(mine))
	byID := map[string]AffinitySnapshotEntry{}
	appendOrder := func(id string) {
		if _, seen := byID[id]; !seen {
			order = append(order, id)
		}
	}
	for _, entry := range disk {
		appendOrder(entry.SessionID)
		byID[entry.SessionID] = entry
	}
	forks := 0
	for _, entry := range mine {
		current, exists := byID[entry.SessionID]
		if !exists {
			appendOrder(entry.SessionID)
			byID[entry.SessionID] = entry
			continue
		}
		if entry.Depth == current.Depth && entry.TailHash != current.TailHash {
			forks++
		}
		if entry.Depth > current.Depth || (entry.Depth == current.Depth && entry.LastSeen >= current.LastSeen) {
			byID[entry.SessionID] = entry
		}
	}
	out := make([]AffinitySnapshotEntry, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, forks
}

// NormalizeAffinityForWrite mirrors normalizeForWrite: re-apply the store's LRU
// bound (chains never expire with time — most-recently-seen first).
func NormalizeAffinityForWrite(entries []AffinitySnapshotEntry) []AffinitySnapshotEntry {
	if len(entries) <= MaxTrackedSessions {
		return entries
	}
	sorted := append([]AffinitySnapshotEntry{}, entries...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].LastSeen > sorted[j].LastSeen })
	return sorted[:MaxTrackedSessions]
}

// AffinitySnapshotDoc is the persisted envelope ({version:1, entries}).
type AffinitySnapshotDoc struct {
	Version int                     `json:"version"`
	Entries []AffinitySnapshotEntry `json:"entries"`
}

// EncodeAffinitySnapshot renders the persisted snapshot JSON.
func EncodeAffinitySnapshot(entries []AffinitySnapshotEntry) ([]byte, error) {
	return json.Marshal(AffinitySnapshotDoc{Version: 1, Entries: entries})
}

// ApplyAffinitySnapshot hydrates entries into the process-level chain store.
func ApplyAffinitySnapshot(entries []AffinitySnapshotEntry) int {
	return PrefixAffinity.ImportSnapshot(entries)
}

// AffinitySnapshotRows is the deterministic (sorted-by-id) snapshot surface
// tests compare; the persisted order itself carries no semantics.
func AffinitySnapshotRows(entries []AffinitySnapshotEntry) []AffinitySnapshotEntry {
	return SortedAffinitySnapshot(entries)
}
