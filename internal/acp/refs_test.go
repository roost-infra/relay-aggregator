package acp

import (
	"errors"
	"testing"
)

func TestIndexToRefPaddingAndWidening(t *testing.T) {
	cases := map[int]string{
		1:       "m00001",
		42:      "m00042",
		99999:   "m99999",
		100000:  "m100000",
		123456:  "m123456",
		9999999: "m9999999",
	}
	for index, want := range cases {
		got, err := IndexToRef(index)
		if err != nil {
			t.Fatalf("IndexToRef(%d) error: %v", index, err)
		}
		if got != want {
			t.Fatalf("IndexToRef(%d) = %q, want %q", index, got, want)
		}
	}
}

func TestIndexToRefOutOfRange(t *testing.T) {
	for _, index := range []int{0, -1, 10_000_000} {
		if _, err := IndexToRef(index); !errors.Is(err, ErrRefIndexOutOfRange) {
			t.Fatalf("IndexToRef(%d) error = %v, want ErrRefIndexOutOfRange", index, err)
		}
	}
}

func TestRefToIndex(t *testing.T) {
	valid := map[string]int{
		"m00001":   1,
		"m1":       1,
		"M0042":    42,
		" m00001 ": 1,
		"m100000":  100000,
		// Leading zeros, 7 digits.
		"m0000001": 1,
		"m9999999": 9999999,
	}
	for ref, want := range valid {
		got, ok := RefToIndex(ref)
		if !ok || got != want {
			t.Fatalf("RefToIndex(%q) = %d/%v, want %d/true", ref, got, ok, want)
		}
	}
	for _, ref := range []string{"BLOCKED", "b3", "xyz", "", "m10000000", "m12345678", "m0"} {
		if got, ok := RefToIndex(ref); ok {
			t.Fatalf("RefToIndex(%q) = %d/true, want false", ref, got)
		}
	}
}

func TestRefRawLookupsAndOrderedPair(t *testing.T) {
	refs := refMap(map[string]string{"a": "m00001", "b": "m00002"})
	if ref, ok := RefForRaw(refs, "a"); !ok || ref != "m00001" {
		t.Fatalf("RefForRaw(a) = %q/%v", ref, ok)
	}
	if rawID, ok := RawForRef(refs, "m00002"); !ok || rawID != "b" {
		t.Fatalf("RawForRef(m00002) = %q/%v", rawID, ok)
	}
	if _, ok := RefForRaw(refs, "missing"); ok {
		t.Fatal("RefForRaw(missing) must be absent")
	}

	start, end := OrderedRefPair("m00020", "m00010")
	if start != "m00010" || end != "m00020" {
		t.Fatalf("ordered ascending pair = %q..%q", start, end)
	}
	start, end = OrderedRefPair("m00010", "m00020")
	if start != "m00010" || end != "m00020" {
		t.Fatalf("ordered pair unchanged = %q..%q", start, end)
	}
	start, end = OrderedRefPair("BLOCKED", "m00010")
	if start != "BLOCKED" || end != "m00010" {
		t.Fatalf("unparseable pair must pass through: %q..%q", start, end)
	}
	start, end = OrderedRefPair("b2", "m00010")
	if start != "b2" || end != "m00010" {
		t.Fatalf("block spec pair must pass through: %q..%q", start, end)
	}
}

func TestAssignRefsSequential(t *testing.T) {
	messages := []CoreMessage{testMessage("a", RoleUser), testMessage("b", RoleUser), testMessage("c", RoleUser)}
	result, err := AssignRefs(messages, AssignRefsOptions{Existing: EmptyRefMap(), NextIndex: 1})
	if err != nil {
		t.Fatal(err)
	}
	if result.NewlyAssigned != 3 {
		t.Fatalf("NewlyAssigned = %d, want 3", result.NewlyAssigned)
	}
	if ref, _ := RefForRaw(result.Map, "a"); ref != "m00001" {
		t.Fatalf("a = %q", ref)
	}
	if ref, _ := RefForRaw(result.Map, "b"); ref != "m00002" {
		t.Fatalf("b = %q", ref)
	}
	if ref, _ := RefForRaw(result.Map, "c"); ref != "m00003" {
		t.Fatalf("c = %q", ref)
	}
	if rawID, _ := RawForRef(result.Map, "m00002"); rawID != "b" {
		t.Fatalf("m00002 -> %q", rawID)
	}
}

func TestAssignRefsPreservesExistingAndContinuesNumbering(t *testing.T) {
	existing := refMap(map[string]string{"a": "m00001"})
	result, err := AssignRefs(
		[]CoreMessage{testMessage("a", RoleUser), testMessage("b", RoleUser)},
		AssignRefsOptions{Existing: existing, NextIndex: 5},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.NewlyAssigned != 1 {
		t.Fatalf("NewlyAssigned = %d, want 1", result.NewlyAssigned)
	}
	if ref, _ := RefForRaw(result.Map, "b"); ref != "m00005" {
		t.Fatalf("b = %q, want m00005", ref)
	}
}

func TestAssignRefsProtectedBecomesBlockedWithoutConsumingIndex(t *testing.T) {
	messages := []CoreMessage{testMessage("a", RoleUser), testMessage("b", RoleUser), testMessage("c", RoleUser)}
	result, err := AssignRefs(messages, AssignRefsOptions{
		Existing:    EmptyRefMap(),
		NextIndex:   1,
		IsProtected: func(m CoreMessage) bool { return m.ID == "b" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "a"); ref != "m00001" {
		t.Fatalf("a = %q", ref)
	}
	if ref, _ := RefForRaw(result.Map, "b"); ref != BlockedRef {
		t.Fatalf("b = %q, want BLOCKED", ref)
	}
	if ref, _ := RefForRaw(result.Map, "c"); ref != "m00002" {
		t.Fatalf("c = %q, want m00002", ref)
	}
	if result.NewlyAssigned != 2 {
		t.Fatalf("NewlyAssigned = %d, want 2", result.NewlyAssigned)
	}
}

func TestAssignRefsShouldSkip(t *testing.T) {
	messages := []CoreMessage{testMessage("a", RoleUser), testMessage("b", RoleUser), testMessage("c", RoleUser)}
	result, err := AssignRefs(messages, AssignRefsOptions{
		Existing:   EmptyRefMap(),
		NextIndex:  1,
		ShouldSkip: func(m CoreMessage) bool { return m.ID == "b" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := RefForRaw(result.Map, "b"); ok {
		t.Fatal("skipped message must not receive a ref")
	}
	if ref, _ := RefForRaw(result.Map, "c"); ref != "m00002" {
		t.Fatalf("c = %q, want m00002", ref)
	}
}

func TestAssignRefsSkipsTakenFreeIndex(t *testing.T) {
	existing := refMap(map[string]string{"old": "m00002"})
	result, err := AssignRefs([]CoreMessage{testMessage("x", RoleUser)}, AssignRefsOptions{
		Existing:  existing,
		NextIndex: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "x"); ref != "m00001" {
		t.Fatalf("x = %q, want m00001", ref)
	}
	if result.NextIndex != 2 {
		t.Fatalf("NextIndex = %d, want 2", result.NextIndex)
	}
}

func TestAssignRefsAcrossWidenedBoundary(t *testing.T) {
	existing := refMap(map[string]string{"raw-99999": "m99999"})
	result, err := AssignRefs(
		[]CoreMessage{testMessage("new-1", RoleUser), testMessage("new-2", RoleUser)},
		AssignRefsOptions{Existing: existing, NextIndex: 99999},
	)
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "new-1"); ref != "m100000" {
		t.Fatalf("new-1 = %q, want m100000", ref)
	}
	if ref, _ := RefForRaw(result.Map, "new-2"); ref != "m100001" {
		t.Fatalf("new-2 = %q, want m100001", ref)
	}
	if result.NextIndex != 100002 {
		t.Fatalf("NextIndex = %d, want 100002", result.NextIndex)
	}
}

func TestAssignRefsLedgerSeqStampsAndAdvancesCursor(t *testing.T) {
	first := testMessage("m1", RoleUser)
	first.LedgerSeq = ptr(5)
	messages := []CoreMessage{first, testMessage("m2", RoleUser)}
	result, err := AssignRefs(messages, AssignRefsOptions{Existing: EmptyRefMap(), NextIndex: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "m1"); ref != "m00005" {
		t.Fatalf("stamped ref = %q, want m00005", ref)
	}
	if ref, _ := RefForRaw(result.Map, "m2"); ref != "m00006" {
		t.Fatalf("counter ref = %q, want m00006", ref)
	}
	if result.NextIndex != 7 {
		t.Fatalf("NextIndex = %d, want 7", result.NextIndex)
	}
	if result.NewlyAssigned != 2 {
		t.Fatalf("NewlyAssigned = %d, want 2", result.NewlyAssigned)
	}
}

func TestAssignRefsLedgerSeqCollisionFallsThrough(t *testing.T) {
	existing := refMap(map[string]string{"old": "m00005"})
	stamped := testMessage("new", RoleUser)
	stamped.LedgerSeq = ptr(5)
	result, err := AssignRefs([]CoreMessage{stamped}, AssignRefsOptions{
		Existing:  existing,
		NextIndex: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "new"); ref != "m00001" {
		t.Fatalf("collided stamp = %q, want counter ref m00001", ref)
	}
	if rawID, _ := RawForRef(result.Map, "m00005"); rawID != "old" {
		t.Fatalf("m00005 owner = %q, want old", rawID)
	}
	if result.NextIndex != 2 {
		t.Fatalf("NextIndex = %d, want 2", result.NextIndex)
	}
}

func TestAssignRefsLedgerSeqOutOfRangeIgnored(t *testing.T) {
	for _, seq := range []int{0, -4, 10_000_000} {
		message := testMessage("m", RoleUser)
		message.LedgerSeq = ptr(seq)
		result, err := AssignRefs([]CoreMessage{message}, AssignRefsOptions{Existing: EmptyRefMap(), NextIndex: 1})
		if err != nil {
			t.Fatal(err)
		}
		if ref, _ := RefForRaw(result.Map, "m"); ref != "m00001" {
			t.Fatalf("seq %d produced ref %q, want counter m00001", seq, ref)
		}
	}
}

func TestAssignRefsBlockedMigration(t *testing.T) {
	existing := refMap(map[string]string{"img": BlockedRef})
	result, err := AssignRefs(
		[]CoreMessage{testMessage("img", RoleUser)},
		AssignRefsOptions{Existing: existing, NextIndex: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "img"); ref != "m00001" {
		t.Fatalf("migrated ref = %q, want m00001", ref)
	}
	if len(result.MigratedIDs) != 1 || result.MigratedIDs[0] != "img" {
		t.Fatalf("MigratedIDs = %v, want [img]", result.MigratedIDs)
	}
	if result.NewlyAssigned != 1 {
		t.Fatalf("NewlyAssigned = %d, want 1", result.NewlyAssigned)
	}
}

func TestAssignRefsBlockedMigrationRequiresNoProtectedSibling(t *testing.T) {
	existing := refMap(map[string]string{"img": BlockedRef})
	// Two messages share the id: one is no longer protected, the other still is.
	messages := []CoreMessage{testMessage("img", RoleUser), testMessage("img", RoleAssistant)}
	result, err := AssignRefs(messages, AssignRefsOptions{
		Existing:    existing,
		NextIndex:   1,
		IsProtected: func(m CoreMessage) bool { return m.Role == RoleAssistant },
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(result.Map, "img"); ref != BlockedRef {
		t.Fatalf("img = %q, want BLOCKED while a sibling is protected", ref)
	}
	if len(result.MigratedIDs) != 0 {
		t.Fatalf("MigratedIDs = %v, want none", result.MigratedIDs)
	}
	if result.NewlyAssigned != 0 {
		t.Fatalf("NewlyAssigned = %d, want 0", result.NewlyAssigned)
	}
}

func TestAssignRefsCapacityExhausted(t *testing.T) {
	existing := refMap(map[string]string{"old": "m9999999"})
	_, err := AssignRefs([]CoreMessage{testMessage("x", RoleUser)}, AssignRefsOptions{
		Existing:  existing,
		NextIndex: 9999999,
	})
	if !errors.Is(err, ErrRefCapacityExhausted) {
		t.Fatalf("error = %v, want ErrRefCapacityExhausted", err)
	}
}

func TestRebuildRefIndex(t *testing.T) {
	refs := EmptyRefMap()
	refs.ByRaw["a"] = "m00001"
	refs.ByRaw["b"] = BlockedRef
	refs.ByRef["m00001"] = "a"
	refs.ByRef["m00099"] = "ghost"

	rebuilt := RebuildRefIndex(refs)
	if rawID, _ := RawForRef(rebuilt, "m00001"); rawID != "a" {
		t.Fatalf("m00001 -> %q, want a", rawID)
	}
	if _, ok := RawForRef(rebuilt, "m00099"); ok {
		t.Fatal("stale byRef entry must be dropped")
	}
	if _, ok := RawForRef(rebuilt, BlockedRef); ok {
		t.Fatal("BLOCKED must never be indexed")
	}
	// byRaw is copied, not shared.
	rebuilt.ByRaw["a"] = "changed"
	if refs.ByRaw["a"] != "m00001" {
		t.Fatal("RebuildRefIndex must copy byRaw")
	}
}

func TestHighestUsedIndex(t *testing.T) {
	refs := EmptyRefMap()
	refs.ByRaw["a"] = "m00003"
	refs.ByRaw["b"] = "m00010"
	refs.ByRaw["c"] = BlockedRef
	refs.ByRaw["d"] = "garbage"
	if got := HighestUsedIndex(refs); got != 10 {
		t.Fatalf("HighestUsedIndex = %d, want 10", got)
	}
}

func TestRestampRefsToLedgerBasic(t *testing.T) {
	state := CreateInitialState()
	state.MessageRefs = MessageRefMap{
		ByRaw: map[string]string{"a": "m00001", "b": "m00002", "c": BlockedRef},
		ByRef: map[string]string{"m00001": "a", "m00002": "b"},
	}
	outcome, err := RestampRefsToLedger(state, []LedgerSeqStamp{
		{RawID: "a", Seq: 2},
		{RawID: "b", Seq: 1},
		{RawID: "c", Seq: 5},
		{RawID: "d", Seq: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "a"); ref != "m00003" {
		t.Fatalf("a = %q, want m00003", ref)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "b"); ref != "m00002" {
		t.Fatalf("b = %q, want m00002 (kept)", ref)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "c"); ref != BlockedRef {
		t.Fatalf("c = %q, want BLOCKED", ref)
	}
	if _, ok := RawForRef(state.MessageRefs, "m00001"); ok {
		t.Fatal("vacated m00001 must be removed from byRef")
	}
	if rawID, _ := RawForRef(state.MessageRefs, "m00003"); rawID != "a" {
		t.Fatalf("m00003 -> %q, want a", rawID)
	}
	if outcome.Kept != 1 || outcome.Restamped != 1 || outcome.Blocked != 1 || outcome.Rehomed != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if got := outcome.Superseded["m00001"]; got != "a" {
		t.Fatalf("Superseded[m00001] = %q, want a", got)
	}
	if !state.RefLedgerAligned {
		t.Fatal("RefLedgerAligned must be set")
	}
	if state.TimestampsHighWaterRefSeq != 3 {
		t.Fatalf("TimestampsHighWaterRefSeq = %d, want 3", state.TimestampsHighWaterRefSeq)
	}
}

func TestRestampRefsToLedgerNoOps(t *testing.T) {
	// Already aligned: nothing moves, maps are untouched.
	state := CreateInitialState()
	state.RefLedgerAligned = true
	state.MessageRefs = refMap(map[string]string{"a": "m00001"})
	outcome, err := RestampRefsToLedger(state, []LedgerSeqStamp{{RawID: "a", Seq: 7}})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kept != 0 || outcome.Restamped != 0 || len(outcome.Superseded) != 0 {
		t.Fatalf("aligned outcome = %#v", outcome)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "a"); ref != "m00001" {
		t.Fatalf("aligned ref changed to %q", ref)
	}

	// Nil ref maps: no panic, no alignment claim.
	uninitialized := CreateInitialState()
	uninitialized.MessageRefs = MessageRefMap{}
	outcome, err = RestampRefsToLedger(uninitialized, []LedgerSeqStamp{{RawID: "a", Seq: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Restamped != 0 || uninitialized.RefLedgerAligned {
		t.Fatalf("nil-map outcome = %#v aligned=%v", outcome, uninitialized.RefLedgerAligned)
	}
}

// #5196: a swap retires the slot each mover leaves, so the second mover parks
// on a fresh number instead of aliasing a superseded citation.
func TestRestampRefsToLedgerSlotRetirement(t *testing.T) {
	state := CreateInitialState()
	state.MessageRefs = refMap(map[string]string{"x": "m00001", "y": "m00002"})
	outcome, err := RestampRefsToLedger(state, []LedgerSeqStamp{
		{RawID: "x", Seq: 1},
		{RawID: "y", Seq: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "x"); ref != "m00002" {
		t.Fatalf("x = %q, want m00002", ref)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "y"); ref != "m00003" {
		t.Fatalf("y = %q, want m00003 (parked)", ref)
	}
	if rawID, _ := RawForRef(state.MessageRefs, "m00002"); rawID != "x" {
		t.Fatalf("m00002 -> %q, want x", rawID)
	}
	if rawID, _ := RawForRef(state.MessageRefs, "m00003"); rawID != "y" {
		t.Fatalf("m00003 -> %q, want y", rawID)
	}
	if _, ok := RawForRef(state.MessageRefs, "m00001"); ok {
		t.Fatal("retired m00001 must be vacant")
	}
	if outcome.Restamped != 1 || outcome.Rehomed != 1 || outcome.Kept != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if outcome.Superseded["m00001"] != "x" || outcome.Superseded["m00002"] != "y" {
		t.Fatalf("Superseded = %v", outcome.Superseded)
	}
}

// A leftover mover still holding its pre-pass number releases it and parks.
func TestRestampRefsToLedgerLeftoverRehome(t *testing.T) {
	state := CreateInitialState()
	state.MessageRefs = refMap(map[string]string{"a": "m00001", "b": "m00002", "c": "m00003"})
	outcome, err := RestampRefsToLedger(state, []LedgerSeqStamp{
		{RawID: "a", Seq: 4},
		{RawID: "b", Seq: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "a"); ref != "m00005" {
		t.Fatalf("a = %q, want m00005", ref)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "b"); ref != "m00006" {
		t.Fatalf("b = %q, want m00006", ref)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "c"); ref != "m00003" {
		t.Fatalf("c = %q, want m00003", ref)
	}
	if outcome.Restamped != 1 || outcome.Rehomed != 1 {
		t.Fatalf("outcome = %#v", outcome)
	}
	for _, stale := range []string{"m00001", "m00002"} {
		if _, ok := RawForRef(state.MessageRefs, stale); ok {
			t.Fatalf("%s must be vacant", stale)
		}
	}
}

func TestRestampRefsToLedgerSkipsOutOfRangeTargets(t *testing.T) {
	state := CreateInitialState()
	state.MessageRefs = refMap(map[string]string{"a": "m00001", "b": "m00002"})
	outcome, err := RestampRefsToLedger(state, []LedgerSeqStamp{
		{RawID: "a", Seq: -1},      // target 0 < 1
		{RawID: "b", Seq: 9999999}, // target 10,000,000 > max
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Restamped != 0 || outcome.Kept != 0 || outcome.Rehomed != 0 {
		t.Fatalf("outcome = %#v, want zero", outcome)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "a"); ref != "m00001" {
		t.Fatalf("a = %q, want unchanged m00001", ref)
	}
	if ref, _ := RefForRaw(state.MessageRefs, "b"); ref != "m00002" {
		t.Fatalf("b = %q, want unchanged m00002", ref)
	}
	if !state.RefLedgerAligned {
		t.Fatal("a completed pass still marks the state aligned")
	}
}

func TestRestampRefsToLedgerKeepsHigherHighWater(t *testing.T) {
	state := CreateInitialState()
	state.TimestampsHighWaterRefSeq = 50
	state.MessageRefs = refMap(map[string]string{"a": "m00002"})
	if _, err := RestampRefsToLedger(state, []LedgerSeqStamp{{RawID: "a", Seq: 1}}); err != nil {
		t.Fatal(err)
	}
	if state.TimestampsHighWaterRefSeq != 50 {
		t.Fatalf("TimestampsHighWaterRefSeq = %d, want 50", state.TimestampsHighWaterRefSeq)
	}
}

func TestAssignRefsCursorDefaultsForNonPositiveNextIndex(t *testing.T) {
	for _, nextIndex := range []int{0, -5} {
		result, err := AssignRefs(
			[]CoreMessage{testMessage("a", RoleUser)},
			AssignRefsOptions{Existing: EmptyRefMap(), NextIndex: nextIndex},
		)
		if err != nil {
			t.Fatal(err)
		}
		if ref, _ := RefForRaw(result.Map, "a"); ref != "m00001" {
			t.Fatalf("NextIndex %d produced %q, want m00001", nextIndex, ref)
		}
		if result.NextIndex != 2 {
			t.Fatalf("NextIndex %d produced cursor %d, want 2", nextIndex, result.NextIndex)
		}
	}
}

func TestAssignRefsSkipsMessagesWithoutID(t *testing.T) {
	messages := []CoreMessage{
		{Role: RoleUser, ContentType: ContentTypeText},
		testMessage("a", RoleUser),
	}
	result, err := AssignRefs(messages, AssignRefsOptions{Existing: EmptyRefMap(), NextIndex: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := RefForRaw(result.Map, ""); ok {
		t.Fatal("id-less message must not receive a ref")
	}
	if ref, _ := RefForRaw(result.Map, "a"); ref != "m00001" {
		t.Fatalf("a = %q, want m00001", ref)
	}
	if result.NewlyAssigned != 1 {
		t.Fatalf("NewlyAssigned = %d, want 1", result.NewlyAssigned)
	}
}
