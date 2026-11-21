package acp

import (
	"encoding/json"
	"sort"
)

// This file ports the pure persistence codec of src/order-persist.ts
// (#3397/#5753): skeleton-row validation, the fresher-wins union merge, the
// write-time entry/byte bounds, and the snapshot encoder. The debounced atomic
// write, unified kv_store RMW and boot hydration stay in the host.

const (
	// MaxOrderEntries is MAX_ORDER_ENTRIES.
	MaxOrderEntries = 1024
	// MaxSnapshotBytes is MAX_SNAPSHOT_BYTES.
	MaxSnapshotBytes = 8 * 1024 * 1024
)

// OrderEntryOf mirrors orderEntryOf: validate one skeleton row (kv payload and
// file entry share the shape). Missing model is tolerated.
func OrderEntryOf(value any) *OrderSkeletonEntry {
	record, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	id, ok := record["id"].(string)
	if !ok {
		return nil
	}
	kinds, ok := stringArrayOf(record["kinds"])
	if !ok {
		return nil
	}
	frags, ok := stringArrayOf(record["frags"])
	if !ok {
		return nil
	}
	tagHash, ok := record["tagHash"].(string)
	if !ok {
		return nil
	}
	lastSeen, ok := jsNumber(record["lastSeen"])
	if !ok {
		return nil
	}
	entry := &OrderSkeletonEntry{
		ID:       id,
		Kinds:    kinds,
		Frags:    frags,
		TagHash:  tagHash,
		LastSeen: int64(lastSeen),
	}
	if model, ok := record["model"].(string); ok {
		entry.Model = &model
	}
	return entry
}

// ParseOrderStoreDoc mirrors parseStoreDoc: validate a persisted unified
// snapshot; false when unusable. Entries missing knobs are skipped.
func ParseOrderStoreDoc(value any) ([]OrderSkeletonEntry, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	rawEntries, ok := record["entries"].([]any)
	if !ok {
		return nil, false
	}
	out := make([]OrderSkeletonEntry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		if entry := OrderEntryOf(raw); entry != nil {
			out = append(out, *entry)
		}
	}
	return out, true
}

// ParseOrderFileDoc mirrors readDiskEntries' parse step: a parsed legacy file
// yields the valid rows (no entries array = empty; an unreadable file is the
// host's null signal).
func ParseOrderFileDoc(value any) ([]OrderSkeletonEntry, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	rawEntries, ok := record["entries"].([]any)
	if !ok {
		return []OrderSkeletonEntry{}, true
	}
	out := make([]OrderSkeletonEntry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		if entry := OrderEntryOf(raw); entry != nil {
			out = append(out, *entry)
		}
	}
	return out, true
}

// MergeOrderWithDisk mirrors mergeWithDisk: union keyed by id, fresher record
// wins (mine wins ties).
func MergeOrderWithDisk(mine, disk []OrderSkeletonEntry) []OrderSkeletonEntry {
	order := make([]string, 0, len(disk)+len(mine))
	byID := map[string]OrderSkeletonEntry{}
	appendOrder := func(id string) {
		if _, seen := byID[id]; !seen {
			order = append(order, id)
		}
	}
	for _, entry := range disk {
		appendOrder(entry.ID)
		byID[entry.ID] = entry
	}
	for _, entry := range mine {
		current, exists := byID[entry.ID]
		if !exists {
			appendOrder(entry.ID)
			byID[entry.ID] = entry
			continue
		}
		if entry.LastSeen >= current.LastSeen {
			byID[entry.ID] = entry
		}
	}
	out := make([]OrderSkeletonEntry, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}

// orderEntryJSONShape mirrors the object literal JSON.stringify sees.
func orderEntryJSONShape(entry OrderSkeletonEntry) map[string]any {
	value := map[string]any{
		"id":       entry.ID,
		"kinds":    toAnyStringSlice(entry.Kinds),
		"frags":    toAnyStringSlice(entry.Frags),
		"tagHash":  entry.TagHash,
		"lastSeen": entry.LastSeen,
	}
	if entry.Model != nil {
		value["model"] = *entry.Model
	}
	return value
}

// toAnyStringSlice adapts []string for the JS-JSON writer.
func toAnyStringSlice(values []string) []any {
	out := make([]any, len(values))
	for index, value := range values {
		out[index] = value
	}
	return out
}

// jsJSONStringLength is `JSON.stringify(value).length` in UTF-16 code units.
func jsJSONStringLength(value any) int {
	return utf16Length(canon(value))
}

// NormalizeOrderForWrite mirrors normalizeForWrite: cap the entry count
// (freshest first), then the serialized byte budget.
func NormalizeOrderForWrite(entries []OrderSkeletonEntry) []OrderSkeletonEntry {
	capped := entries
	if len(entries) > MaxOrderEntries {
		capped = append([]OrderSkeletonEntry{}, entries...)
		sort.SliceStable(capped, func(i, j int) bool { return capped[i].LastSeen > capped[j].LastSeen })
		capped = capped[:MaxOrderEntries]
	}
	kept := make([]OrderSkeletonEntry, 0, len(capped))
	size := jsJSONStringLength(map[string]any{"version": 1, "entries": []any{}})
	for _, entry := range capped {
		delta := jsJSONStringLength(orderEntryJSONShape(entry)) + 1
		if len(kept) > 0 && size+delta > MaxSnapshotBytes {
			break
		}
		kept = append(kept, entry)
		size += delta
	}
	return kept
}

// OrderSnapshotDoc is the persisted envelope.
type OrderSnapshotDoc struct {
	Version int                  `json:"version"`
	Entries []OrderSkeletonEntry `json:"entries"`
}

// EncodeOrderSnapshot renders the persisted snapshot JSON.
func EncodeOrderSnapshot(entries []OrderSkeletonEntry) ([]byte, error) {
	return json.Marshal(OrderSnapshotDoc{Version: 1, Entries: entries})
}

// ApplyHydratedOrderSnapshot hydrates rows into the resolver's skeleton table.
func ApplyHydratedOrderSnapshot(entries []OrderSkeletonEntry) int {
	return ApplyOrderSnapshot(entries)
}
