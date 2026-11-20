package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	refWidth = 5
	minRef   = 1
	maxRef   = 9999999

	// blockedRef is reserved for messages that must never be cited. The core
	// currently has no media-class messages, but keeping the constant makes the
	// map format forward compatible with adapters that do.
	blockedRef = "BLOCKED"
)

var (
	messageRefPattern = regexp.MustCompile(`^m0*(\d{1,7})$`)
	blockRefPattern   = regexp.MustCompile(`^b(\d{1,9})$`)
)

// IndexToRef formats a numeric index as mNNNNN. The width is a padding floor,
// not a hard cap: indices above 99999 widen naturally.
func IndexToRef(index int) (string, error) {
	if index < minRef || index > maxRef {
		return "", fmt.Errorf("core: ref index %d out of range [%d,%d]", index, minRef, maxRef)
	}
	return fmt.Sprintf("m%05d", index), nil
}

// RefIndex parses mNNNNN and returns its numeric index.
func RefIndex(ref string) (int, bool) {
	m := messageRefPattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref)))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < minRef || n > maxRef {
		return 0, false
	}
	return n, true
}

// NormalizeRef canonicalizes an m-ref to the mNNNNN display form. Raw ids and
// block ids are returned trimmed but otherwise untouched.
func NormalizeRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if n, ok := RefIndex(ref); ok {
		return fmt.Sprintf("m%05d", n)
	}
	return ref
}

// IsMessageRef reports whether ref is a valid mNNNNN citation.
func IsMessageRef(ref string) bool {
	_, ok := RefIndex(ref)
	return ok
}

// IsBlockRef reports whether ref is a valid bN block reference.
func IsBlockRef(ref string) bool {
	_, ok := blockRefIndex(ref)
	return ok
}

func blockRefIndex(ref string) (int, bool) {
	m := blockRefPattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref)))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// SummaryMessageID is the transient visible id of a block's rendered summary.
// It is view-only and must never be stored in a block's coverage.
func SummaryMessageID(blockID string) string { return summaryIDPrefix + blockID }

// IsSummaryMessageID reports whether id is a core-rendered summary id.
func IsSummaryMessageID(id string) bool { return strings.HasPrefix(id, summaryIDPrefix) }

// messageKey is the durable identity used by the ref map and block coverage.
// RawID wins. A message without a host id gets a deterministic content hash
// (or an already-assigned ref) and the RawID field is filled in so the key is
// stable across turns.
func messageKey(m Message) string {
	if m.RawID != "" {
		return m.RawID
	}
	if m.Ref != "" {
		if n, ok := RefIndex(m.Ref); ok {
			return fmt.Sprintf("m%05d", n)
		}
		return m.Ref
	}
	return autoMessageKey(m)
}

func autoMessageKey(m Message) string {
	h := sha256.New()
	_, _ = h.Write([]byte(m.Role))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(m.ContentType))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(m.ToolName))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(m.ToolCallID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(m.Text))
	sum := h.Sum(nil)
	return "auto-" + hex.EncodeToString(sum[:12])
}

// MessageKey exposes the stable identity a message is addressed by.
func MessageKey(m Message) string { return messageKey(m) }

// ensureMessageKeys fills in RawID for messages that lack a host id and
// captures a pre-existing Ref binding from the state.
func ensureMessageKeys(messages []Message, state State) {
	for i := range messages {
		if messages[i].RawID != "" {
			continue
		}
		if ref := NormalizeRef(messages[i].Ref); ref != "" {
			if key, ok := state.Refs.ByRef[ref]; ok && key != blockedRef {
				messages[i].RawID = key
				continue
			}
			if IsMessageRef(ref) {
				messages[i].RawID = ref
				continue
			}
		}
		messages[i].RawID = autoMessageKey(messages[i])
	}
}

// assignRefs adds stable mNNNNN refs for every non-synthetic message. It is
// append-only: existing bindings are preserved and no ref is ever reissued.
func assignRefs(messages []Message, state *State) {
	ensureState(state)
	ensureMessageKeys(messages, *state)

	next := highestUsedIndex(state.Refs) + 1
	for i := range messages {
		m := &messages[i]
		if isRenderedSummary(*m) {
			m.Ref = ""
			continue
		}
		key := messageKey(*m)
		if ref, ok := state.Refs.ByRaw[key]; ok && isUsableRef(ref) {
			m.Ref = ref
			if _, exists := state.Refs.ByRef[ref]; !exists {
				state.Refs.ByRef[ref] = key
			}
			continue
		}
		// Adopt an incoming ref only when it is free and was not previously
		// bound to a different key. This keeps restarted sessions byte-stable.
		if incoming := NormalizeRef(m.Ref); IsMessageRef(incoming) {
			if owner, taken := state.Refs.ByRef[incoming]; !taken || owner == key {
				state.Refs.ByRaw[key] = incoming
				state.Refs.ByRef[incoming] = key
				m.Ref = incoming
				if n, _ := RefIndex(incoming); n >= next {
					next = n + 1
				}
				continue
			}
		}
		ref, idx := allocateRef(state.Refs, next)
		if ref == "" {
			// Capacity exhausted: leave the message untagged rather than panic.
			m.Ref = ""
			continue
		}
		next = idx + 1
		state.Refs.ByRaw[key] = ref
		state.Refs.ByRef[ref] = key
		m.Ref = ref
	}
}

func isUsableRef(ref string) bool {
	if ref == "" || ref == blockedRef {
		return false
	}
	return IsMessageRef(ref)
}

func allocateRef(refs RefMap, start int) (string, int) {
	if start < minRef {
		start = minRef
	}
	for i := start; i <= maxRef; i++ {
		ref, err := IndexToRef(i)
		if err != nil {
			return "", 0
		}
		if _, exists := refs.ByRef[ref]; !exists {
			return ref, i
		}
	}
	return "", 0
}

func highestUsedIndex(refs RefMap) int {
	highest := 0
	consider := func(ref string) {
		if n, ok := RefIndex(ref); ok && n > highest {
			highest = n
		}
	}
	for _, ref := range refs.ByRaw {
		consider(ref)
	}
	for ref := range refs.ByRef {
		consider(ref)
	}
	return highest
}

// refForMessage returns the message's assigned reference, if any.
func refForMessage(m Message, state State) string {
	ref := state.Refs.ByRaw[messageKey(m)]
	if ref == "" {
		ref = NormalizeRef(m.Ref)
	}
	if ref == blockedRef {
		return ""
	}
	return ref
}

// keyForRef resolves a citation back to the raw key.
func keyForRef(ref string, state State) (string, bool) {
	ref = NormalizeRef(ref)
	if key, ok := state.Refs.ByRef[ref]; ok && key != blockedRef {
		return key, true
	}
	return "", false
}

// refOfKey is the inverse of keyForRef.
func refOfKey(key string, state State) string {
	ref := state.Refs.ByRaw[key]
	if ref == blockedRef {
		return ""
	}
	return ref
}
