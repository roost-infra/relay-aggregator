package core

import (
	"fmt"
	"strings"
)

// BoundaryError is the structured error returned when a range endpoint cannot
// be anchored. Code is stable and machine-readable.
type BoundaryError struct {
	Code     string // invalid_ref | unknown_ref | consumed_ref
	Endpoint string // start | end
	Ref      string
	Message  string
}

func (e *BoundaryError) Error() string {
	if e == nil {
		return "core: nil boundary error"
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("core: %s ref %q cannot be anchored", e.Endpoint, e.Ref)
}

type boundaryKind int

const (
	boundaryMessage boundaryKind = iota
	boundaryBlock
)

type parsedBoundary struct {
	kind      boundaryKind
	index     int
	raw       string
	isNumeric bool
}

// messageIndex is a one-pass lookup over the message array used for range
// resolution.
type messageIndex struct {
	byKey map[string]int
	byRef map[string]int
	byRaw map[string]int
	byID  map[string]int // exact RawID (same as byKey, kept for clarity)
	slice []Message
}

func buildMessageIndex(messages []Message) *messageIndex {
	idx := &messageIndex{
		byKey: make(map[string]int, len(messages)),
		byRef: make(map[string]int, len(messages)),
		byRaw: make(map[string]int, len(messages)),
		byID:  make(map[string]int, len(messages)),
		slice: messages,
	}
	for i := range messages {
		m := messages[i]
		key := messageKey(m)
		if _, exists := idx.byKey[key]; !exists {
			idx.byKey[key] = i
		}
		idx.byID[key] = i
		if m.RawID != "" {
			if _, exists := idx.byRaw[m.RawID]; !exists {
				idx.byRaw[m.RawID] = i
			}
		}
		if ref := NormalizeRef(m.Ref); IsMessageRef(ref) {
			if _, exists := idx.byRef[ref]; !exists {
				idx.byRef[ref] = i
			}
			if _, exists := idx.byRaw[ref]; !exists {
				idx.byRaw[ref] = i
			}
		}
	}
	return idx
}

func (idx *messageIndex) indexForRaw(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	if i, ok := idx.byKey[raw]; ok {
		return i, true
	}
	if i, ok := idx.byRaw[raw]; ok {
		return i, true
	}
	if ref := NormalizeRef(raw); IsMessageRef(ref) {
		if i, ok := idx.byRef[ref]; ok {
			return i, true
		}
	}
	return 0, false
}

// parseBoundaryRef parses one range endpoint into an index over messages.
func parseBoundaryRef(ref, endpoint string, messages []Message, state State, idx *messageIndex) (parsedBoundary, error) {
	raw := strings.TrimSpace(ref)
	if raw == "" {
		return parsedBoundary{}, &BoundaryError{Code: "invalid_ref", Endpoint: endpoint, Ref: ref, Message: fmt.Sprintf("core: %s ref is empty", endpoint)}
	}
	lower := strings.ToLower(raw)
	if n, ok := RefIndex(lower); ok {
		padded := fmt.Sprintf("m%05d", n)
		key, mapped := state.Refs.ByRef[padded]
		if !mapped {
			// The map can be absent for stateless callers that pass rendered
			// messages with refs already stamped on them.
			if i, ok := idx.byRef[padded]; ok {
				return parsedBoundary{kind: boundaryMessage, index: i, raw: padded, isNumeric: true}, nil
			}
			if n > highestUsedIndex(state.Refs) {
				return parsedBoundary{}, &BoundaryError{Code: "unknown_ref", Endpoint: endpoint, Ref: raw, Message: fmt.Sprintf("core: %s ref %q is above the highest allocated reference", endpoint, raw)}
			}
			return parsedBoundary{}, &BoundaryError{Code: "unknown_ref", Endpoint: endpoint, Ref: raw, Message: fmt.Sprintf("core: %s ref %q is not present in this session (references are sparse and never reused)", endpoint, raw)}
		}
		if i, ok := idx.byKey[key]; ok {
			return parsedBoundary{kind: boundaryMessage, index: i, raw: padded, isNumeric: true}, nil
		}
		return parsedBoundary{}, &BoundaryError{Code: "consumed_ref", Endpoint: endpoint, Ref: padded, Message: fmt.Sprintf("core: %s ref %q refers to a message that is no longer visible (already compressed)", endpoint, padded)}
	}
	if n, ok := blockRefIndex(lower); ok {
		blockID := fmt.Sprintf("b%d", n)
		block, exists := blockByID(state, blockID)
		if !exists {
			return parsedBoundary{}, &BoundaryError{Code: "unknown_ref", Endpoint: endpoint, Ref: raw, Message: fmt.Sprintf("core: %s block ref %q does not exist in this session", endpoint, raw)}
		}
		if !block.Active {
			return parsedBoundary{}, &BoundaryError{Code: "consumed_ref", Endpoint: endpoint, Ref: blockID, Message: fmt.Sprintf("core: %s block ref %q was consumed or deactivated by a higher-tier block", endpoint, blockID)}
		}
		if i, ok := idx.byKey[SummaryMessageID(block.BlockID)]; ok {
			return parsedBoundary{kind: boundaryBlock, index: i, raw: blockID}, nil
		}
		for _, key := range block.DirectMessageIDs {
			if i, ok := idx.byKey[key]; ok {
				return parsedBoundary{kind: boundaryBlock, index: i, raw: blockID}, nil
			}
		}
		for _, key := range block.EffectiveMessageIDs {
			if i, ok := idx.byKey[key]; ok {
				return parsedBoundary{kind: boundaryBlock, index: i, raw: blockID}, nil
			}
		}
		return parsedBoundary{}, &BoundaryError{Code: "consumed_ref", Endpoint: endpoint, Ref: blockID, Message: fmt.Sprintf("core: %s block ref %q has no visible representation", endpoint, blockID)}
	}
	// Raw host id / bare key.
	if i, ok := idx.indexForRaw(raw); ok {
		return parsedBoundary{kind: boundaryMessage, index: i, raw: raw}, nil
	}
	if _, mapped := state.Refs.ByRaw[raw]; mapped {
		return parsedBoundary{}, &BoundaryError{Code: "consumed_ref", Endpoint: endpoint, Ref: raw, Message: fmt.Sprintf("core: %s ref %q refers to a message that is not visible", endpoint, raw)}
	}
	return parsedBoundary{}, &BoundaryError{Code: "unknown_ref", Endpoint: endpoint, Ref: raw, Message: fmt.Sprintf("core: %s ref %q is not a known message or block reference; use mNNNNN, bN, or a raw message id", endpoint, raw)}
}

// ResolveBoundaries resolves a positional range to [start,end] indices in the
// supplied message array. Reversed endpoints are normalized (direction is
// notational), matching the reference algorithm.
func (k *Kernel) ResolveBoundaries(startRef, endRef string, messages []Message, state State) (start, end int, err error) {
	state = cloneState(state)
	ensureState(&state)
	idx := buildMessageIndex(messages)
	s, err := parseBoundaryRef(startRef, "start", messages, state, idx)
	if err != nil {
		return 0, 0, err
	}
	e, err := parseBoundaryRef(endRef, "end", messages, state, idx)
	if err != nil {
		return 0, 0, err
	}
	start, end = s.index, e.index
	if start > end {
		start, end = end, start
	}
	if start < 0 || end >= len(messages) || start >= len(messages) {
		return 0, 0, &BoundaryError{Code: "invalid_ref", Endpoint: "start", Ref: startRef, Message: "core: resolved range falls outside the message array"}
	}
	return start, end, nil
}
