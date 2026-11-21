package acp

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Ref tags render zero-padded to refWidth digits up to 99,999; above that they
// widen naturally so every tag issued below the old cap stays byte-identical
// while the ceiling lifts (acp-kernel#483). refWidth is a padding floor, not a
// fixed width: formatting is a no-op for indices >= 10^5.
const (
	refWidth    = 5
	minRefIndex = 1
	maxRefIndex = 9_999_999
)

// BlockedRef is the ref-map value for messages that must never be cited
// (kernel/src/refs.ts BLOCKED_REF).
const BlockedRef = "BLOCKED"

// Sentinel errors for the two throw sites in kernel/src/refs.ts.
var (
	// ErrRefIndexOutOfRange is returned by IndexToRef for indices outside
	// [1, 9999999]. Upstream throws a RangeError.
	ErrRefIndexOutOfRange = errors.New("acp: ref index out of bounds")
	// ErrRefCapacityExhausted is returned when assignRefs cannot allocate a
	// free ref at or below 9,999,999.
	ErrRefCapacityExhausted = errors.New("acp: ref capacity exhausted")
)

var refPattern = regexp.MustCompile(`^m0*(\d{1,7})$`)

// EmptyRefMap mirrors emptyRefMap().
func EmptyRefMap() MessageRefMap {
	return MessageRefMap{
		ByRaw: map[string]string{},
		ByRef: map[string]string{},
	}
}

// IndexToRef formats a numeric index as "mNNNNN". Width is a padding floor:
// indices above 99999 widen naturally ("m100000" ... "m9999999"). Upstream also
// rejects non-integers; Go's int parameter makes that case unrepresentable.
func IndexToRef(index int) (string, error) {
	if index < minRefIndex || index > maxRefIndex {
		return "", fmt.Errorf("%w: %d (allowed %d-%d)", ErrRefIndexOutOfRange, index, minRefIndex, maxRefIndex)
	}
	return "m" + fmt.Sprintf("%0*d", refWidth, index), nil
}

// RefToIndex parses an m-ref, trimming and lowercasing it first. It accepts
// any leading-zero width up to 7 digits and enforces the widened 9,999,999
// ceiling. Returns false for anything that is not a live-range message ref
// (BLOCKED, bN, unknown text, over-cap or 8+ digit numbers).
func RefToIndex(ref string) (int, bool) {
	match := refPattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref)))
	if match == nil {
		return 0, false
	}
	index, err := strconv.Atoi(match[1])
	if err != nil || index < minRefIndex || index > maxRefIndex {
		return 0, false
	}
	return index, true
}

// RefForRaw mirrors refForRaw(): the ref bound to a raw message id, if any.
func RefForRaw(m MessageRefMap, rawID string) (string, bool) {
	ref, ok := m.ByRaw[rawID]
	return ref, ok
}

// RawForRef mirrors rawForRef(): the raw message id bound to a ref, if any.
func RawForRef(m MessageRefMap, ref string) (string, bool) {
	rawID, ok := m.ByRef[ref]
	return rawID, ok
}

// OrderedRefPair canonicalizes a positional ref pair to ascending numeric
// order for display. Pairs with an unparseable side (BLOCKED, bN specs) pass
// through unchanged (kernel/src/refs.ts orderedRefPair, #2168).
func OrderedRefPair(startRef, endRef string) (string, string) {
	a, aOK := RefToIndex(startRef)
	b, bOK := RefToIndex(endRef)
	if aOK && bOK && b < a {
		return endRef, startRef
	}
	return startRef, endRef
}

// AssignRefsOptions mirrors AssignRefsOptions in kernel/src/refs.ts.
type AssignRefsOptions struct {
	Existing    MessageRefMap
	NextIndex   int
	IsProtected func(message CoreMessage) bool
	ShouldSkip  func(message CoreMessage) bool
}

// AssignRefsResult mirrors AssignRefsResult in kernel/src/refs.ts.
type AssignRefsResult struct {
	Map           MessageRefMap
	NextIndex     int
	NewlyAssigned int
	// MigratedIDs are ids whose stale BLOCKED entry migrated to a fresh numeric
	// ref this pass (#2607).
	MigratedIDs []string
}

// AssignRefs mirrors assignRefs(). It copies the existing map, honors a
// ledgerSeq stamp when that number is free, otherwise allocates the next free
// ref at or after the cursor. Messages without an id, skipped messages and
// still-protected messages keep their old binding.
//
// A BLOCKED entry migrates to a fresh numeric ref only when no message with
// that id is protected this pass (#2607/#3945): the binding is shared by every
// sibling carrying the id, so one unprotected sibling must not re-tag a
// protected one.
func AssignRefs(messages []CoreMessage, options AssignRefsOptions) (AssignRefsResult, error) {
	m := MessageRefMap{
		ByRaw: cloneStringMap(options.Existing.ByRaw),
		ByRef: cloneStringMap(options.Existing.ByRef),
	}
	cursor := minRefIndex
	if options.NextIndex >= minRefIndex {
		cursor = options.NextIndex
	}
	newlyAssigned := 0
	var migratedIDs []string

	siblingProtected := make(map[string]struct{})
	for i := range messages {
		message := &messages[i]
		if message.ID == "" || skipMessage(options, *message) {
			continue
		}
		if options.IsProtected != nil && options.IsProtected(*message) {
			siblingProtected[message.ID] = struct{}{}
		}
	}

	for i := range messages {
		message := &messages[i]
		if message.ID == "" || skipMessage(options, *message) {
			continue
		}
		protectedNow := options.IsProtected != nil && options.IsProtected(*message)
		prev, hasPrev := m.ByRaw[message.ID]
		if hasPrev {
			_, siblingIsProtected := siblingProtected[message.ID]
			if prev == BlockedRef && !protectedNow && !siblingIsProtected {
				delete(m.ByRaw, message.ID)
				migratedIDs = append(migratedIDs, message.ID)
			} else {
				continue
			}
		}

		if protectedNow {
			m.ByRaw[message.ID] = BlockedRef
			continue
		}

		// #4316 layer 3: a store-served ledgerSeq is the unified transcript
		// position and the ref IS its direct display. Collisions fall through to
		// the counter path; the cursor advances past every stamp either way.
		if message.LedgerSeq != nil {
			seq := *message.LedgerSeq
			if seq >= minRefIndex && seq <= maxRefIndex {
				text, err := IndexToRef(seq)
				if err != nil {
					return AssignRefsResult{}, err
				}
				if _, taken := m.ByRef[text]; !taken {
					m.ByRaw[message.ID] = text
					m.ByRef[text] = message.ID
					newlyAssigned++
					if seq >= cursor {
						cursor = seq + 1
					}
					continue
				}
			}
		}

		ref, err := allocateFreeRef(m, cursor)
		if err != nil {
			return AssignRefsResult{}, err
		}
		cursor = ref.index + 1
		m.ByRaw[message.ID] = ref.text
		m.ByRef[ref.text] = message.ID
		newlyAssigned++
	}

	return AssignRefsResult{
		Map:           m,
		NextIndex:     cursor,
		NewlyAssigned: newlyAssigned,
		MigratedIDs:   migratedIDs,
	}, nil
}

func skipMessage(options AssignRefsOptions, message CoreMessage) bool {
	return options.ShouldSkip != nil && options.ShouldSkip(message)
}

type allocatedRef struct {
	text  string
	index int
}

func allocateFreeRef(m MessageRefMap, start int) (allocatedRef, error) {
	candidate := max(start, minRefIndex)
	for candidate <= maxRefIndex {
		text, err := IndexToRef(candidate)
		if err != nil {
			return allocatedRef{}, err
		}
		if _, taken := m.ByRef[text]; !taken {
			return allocatedRef{text: text, index: candidate}, nil
		}
		candidate++
	}
	return allocatedRef{}, fmt.Errorf("%w: cannot allocate beyond %s", ErrRefCapacityExhausted, "m"+strconv.Itoa(maxRefIndex))
}

// RebuildRefIndex mirrors rebuildRefIndex(): byRaw is copied verbatim, byRef is
// rebuilt from it (stale byRef entries are dropped) and BLOCKED entries are
// never indexed.
func RebuildRefIndex(m MessageRefMap) MessageRefMap {
	byRef := make(map[string]string, len(m.ByRaw))
	for rawID, ref := range m.ByRaw {
		if ref != BlockedRef {
			byRef[ref] = rawID
		}
	}
	return MessageRefMap{
		ByRaw: cloneStringMap(m.ByRaw),
		ByRef: byRef,
	}
}

// HighestUsedIndex is the highest numeric ref bound in byRaw (BLOCKED and
// unparseable values ignored).
func HighestUsedIndex(m MessageRefMap) int {
	highest := 0
	for _, ref := range m.ByRaw {
		if ref == BlockedRef {
			continue
		}
		index, ok := RefToIndex(ref)
		if ok && index > highest {
			highest = index
		}
	}
	return highest
}

// LedgerSeqStamp is one (raw message id, ledgerSeq) pair for
// RestampRefsToLedger. Upstream iterates a Map<string, number>, which preserves
// insertion order; the Go port takes an ordered slice so the collision and
// slot-retirement outcomes are reproducible.
type LedgerSeqStamp struct {
	RawID string
	Seq   int
}

// RefRestampOutcome mirrors RefRestampOutcome in kernel/src/refs.ts.
type RefRestampOutcome struct {
	// Kept counts row-backed refs that already equal seq+1.
	Kept int
	// Restamped counts row-backed refs re-pointed onto seq+1.
	Restamped int
	// Rehomed counts unbacked refs displaced by a stamp and re-homed onto
	// fresh numbers.
	Rehomed int
	// Blocked counts BLOCKED entries (protected messages take no number).
	Blocked int
	// Superseded is old ref -> rawID for every mapping that changed hands.
	Superseded map[string]string
}

// RestampRefsToLedger mirrors restampRefsToLedger() (#4316 layer 3 PR3/3):
// align the citation space with the unified ledger exactly once per state,
// setting ref = seq+1 for every row-backed, currently-mapped raw id.
//
// The state is swapped only after the whole pass succeeds; an error on ref
// capacity leaves state untouched. BLOCKED entries stay BLOCKED, unmapped ids
// are left to AssignRefs, and a stamp permanently retires the slot it vacates
// so no other id can inherit a superseded citation (#5196): movers whose
// target slot was retired in this pass park on a fresh high number instead.
func RestampRefsToLedger(state *CompressionState, stamps []LedgerSeqStamp) (RefRestampOutcome, error) {
	out := RefRestampOutcome{Superseded: map[string]string{}}
	if state.RefLedgerAligned {
		return out, nil
	}
	refs := state.MessageRefs
	if refs.ByRaw == nil || refs.ByRef == nil {
		return out, nil
	}

	byRaw := cloneStringMap(refs.ByRaw)
	byRef := cloneStringMap(refs.ByRef)
	scratch := MessageRefMap{ByRaw: byRaw, ByRef: byRef}
	displaced := make([]string, 0)
	retiredThisPass := make(map[string]struct{})
	leftovers := make([]string, 0)
	nextIndex := HighestUsedIndex(refs) + 1

	for _, stamp := range stamps {
		current, mapped := byRaw[stamp.RawID]
		if !mapped {
			continue
		}
		if current == BlockedRef {
			out.Blocked++
			continue
		}
		targetIndex := stamp.Seq + 1
		if targetIndex < minRefIndex || targetIndex > maxRefIndex {
			continue
		}
		target, err := IndexToRef(targetIndex)
		if err != nil {
			return RefRestampOutcome{}, err
		}
		if current == target {
			out.Kept++
			if targetIndex+1 > nextIndex {
				nextIndex = targetIndex + 1
			}
			continue
		}
		// #5196: stamping into a slot this pass already retired would make a
		// stale citation resolve live-first to us. Park on a fresh number
		// instead; the vacated slot sits below the cursor.
		if _, retired := retiredThisPass[target]; retired {
			leftovers = append(leftovers, stamp.RawID)
			continue
		}
		if occupant, occupied := byRef[target]; occupied && occupant != stamp.RawID {
			displaced = append(displaced, occupant)
		}
		if byRef[current] == stamp.RawID {
			delete(byRef, current)
		}
		out.Superseded[current] = stamp.RawID
		byRaw[stamp.RawID] = target
		byRef[target] = stamp.RawID
		out.Restamped++
		retiredThisPass[current] = struct{}{}
		if targetIndex+1 > nextIndex {
			nextIndex = targetIndex + 1
		}
	}

	// #5196 two-phase settlement: displaced occupants lose their number (unless
	// the slot was already re-occupied by this pass's mover), leftovers still
	// hold their pre-pass number and release it here.
	parked := make(map[string]struct{})
	for _, rawID := range displaced {
		held, present := byRaw[rawID]
		if !present {
			continue
		}
		if byRef[held] == rawID {
			continue
		}
		free, err := allocateFreeRef(scratch, nextIndex)
		if err != nil {
			return RefRestampOutcome{}, err
		}
		out.Superseded[held] = rawID
		byRaw[rawID] = free.text
		byRef[free.text] = rawID
		nextIndex = free.index + 1
		out.Rehomed++
		parked[rawID] = struct{}{}
	}
	for _, rawID := range leftovers {
		if _, alreadyParked := parked[rawID]; alreadyParked {
			continue
		}
		held, present := byRaw[rawID]
		if !present {
			continue
		}
		if byRef[held] == rawID {
			delete(byRef, held)
		}
		free, err := allocateFreeRef(scratch, nextIndex)
		if err != nil {
			return RefRestampOutcome{}, err
		}
		out.Superseded[held] = rawID
		byRaw[rawID] = free.text
		byRef[free.text] = rawID
		nextIndex = free.index + 1
		out.Rehomed++
		parked[rawID] = struct{}{}
	}

	state.MessageRefs = MessageRefMap{ByRaw: byRaw, ByRef: byRef}
	state.RefLedgerAligned = true
	// #5608-C: alignment moves old refs onto higher ledger seats; raise the
	// visibility mark so no ref gains a time attribute without a real fold.
	if alignedMax := HighestUsedIndex(state.MessageRefs); alignedMax > state.TimestampsHighWaterRefSeq {
		state.TimestampsHighWaterRefSeq = alignedMax
	}
	return out, nil
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}
