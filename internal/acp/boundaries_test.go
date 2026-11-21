package acp

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func boundaryMessages(ids ...string) []CoreMessage {
	messages := make([]CoreMessage, 0, len(ids))
	for index, id := range ids {
		role := RoleUser
		if index%2 == 1 {
			role = RoleAssistant
		}
		messages = append(messages, testMessage(id, role))
	}
	return messages
}

func summaryMessage(blockID string) CoreMessage {
	text := "summary"
	return CoreMessage{
		ID:          SummaryMessageID(blockID),
		Role:        RoleSystem,
		ContentType: ContentTypeText,
		Text:        &text,
	}
}

func retrievalMessage(ref string) CoreMessage {
	text := "retrieved"
	return CoreMessage{
		ID:          RetrievedMessageID(ref),
		Role:        RoleUser,
		ContentType: ContentTypeText,
		Text:        &text,
	}
}

func TestParseBoundary(t *testing.T) {
	cases := []struct {
		ref       string
		wantNil   bool
		kind      BoundaryKind
		numericID int
		raw       string
	}{
		{"m100000", false, BoundaryKindMessage, 100000, "m100000"},
		{"m9999999", false, BoundaryKindMessage, 9_999_999, "m9999999"},
		{"m10000000", true, "", 0, ""},
		{"m00001", false, BoundaryKindMessage, 1, "m00001"},
		{"m1", false, BoundaryKindMessage, 1, "m1"},
		{" B0003 ", false, BoundaryKindBlock, 3, "b0003"},
		{"b3", false, BoundaryKindBlock, 3, "b3"},
		{"m0", true, "", 0, ""},
		{"b0", true, "", 0, ""},
		{"m0000000", true, "", 0, ""},
		{"m12345678", true, "", 0, ""},
		{"", true, "", 0, ""},
		{"xyz", true, "", 0, ""},
	}
	for _, test := range cases {
		parsed := ParseBoundary(test.ref)
		if test.wantNil {
			if parsed != nil {
				t.Fatalf("ParseBoundary(%q) = %+v, want nil", test.ref, parsed)
			}
			continue
		}
		if parsed == nil || parsed.Kind != test.kind || parsed.NumericID != test.numericID || parsed.Raw != test.raw {
			t.Fatalf("ParseBoundary(%q) = %+v", test.ref, parsed)
		}
	}
}

func TestResolveBoundariesBasicAndReversed(t *testing.T) {
	messages := boundaryMessages("v1", "v2", "v3", "v4", "v5")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002", "v3": "m00003", "v4": "m00004", "v5": "m00005"})
	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00002", EndRef: "m00004", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartIndex != 1 || resolved.EndIndex != 3 ||
		!reflect.DeepEqual(resolved.MessageIDs, []string{"v2", "v3", "v4"}) ||
		resolved.BoundaryKind != BoundaryKindMessage ||
		len(resolved.NestedBlockIDs) != 0 || len(resolved.SnappedBoundaries) != 0 ||
		resolved.ReversedNote != nil || len(resolved.ProtectedGaps) != 0 {
		t.Fatalf("resolved = %+v", resolved)
	}

	reversed, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00003", EndRef: "m00001", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if reversed.StartIndex != 0 || reversed.EndIndex != 2 {
		t.Fatalf("reversed indices = %d..%d", reversed.StartIndex, reversed.EndIndex)
	}
	if reversed.ReversedNote == nil ||
		*reversed.ReversedNote != "note: refs were given reversed (m00003→m00001), normalized to m00001..m00003" {
		t.Fatalf("reversed note = %v", reversed.ReversedNote)
	}
}

func TestResolveBoundariesExcludesSyntheticMessages(t *testing.T) {
	messages := []CoreMessage{
		testMessage("v1", RoleUser),
		summaryMessage("b1"),
		retrievalMessage("m00099"),
		testMessage("v4", RoleAssistant),
	}
	state := ccrState(map[string]string{"v1": "m00001", "v4": "m00004"})
	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00001", EndRef: "m00004", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved.MessageIDs, []string{"v1", "v4"}) {
		t.Fatalf("messageIds = %v", resolved.MessageIDs)
	}
}

func TestResolveBoundariesBlockKindAndNestedBlocks(t *testing.T) {
	messages := boundaryMessages("v1", "v2")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002"})
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"v1", "v2"}
	state.Blocks = []*CompressionBlock{block}

	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "b1", EndRef: "m00002", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.BoundaryKind != BoundaryKindBlock || resolved.StartIndex != 0 || resolved.EndIndex != 1 {
		t.Fatalf("resolved = %+v", resolved)
	}
	if !reflect.DeepEqual(resolved.NestedBlockIDs, []string{"b1"}) {
		t.Fatalf("nested = %v", resolved.NestedBlockIDs)
	}
}

func TestResolveBoundariesEndAboveHighestClamps(t *testing.T) {
	messages := boundaryMessages("v1", "v2")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002"})
	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00001", EndRef: "m00099", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.EndIndex != 1 || len(resolved.SnappedBoundaries) != 1 {
		t.Fatalf("resolved = %+v", resolved)
	}
	snapped := resolved.SnappedBoundaries[0]
	if !strings.Contains(snapped, `endId="m00099" is above this session's highest allocated ref (m00002)`) ||
		!strings.Contains(snapped, "clamped to it") {
		t.Fatalf("snapped = %q", snapped)
	}
}

func TestResolveBoundariesUnknownAndSparse(t *testing.T) {
	messages := boundaryMessages("v1", "v3")
	state := ccrState(map[string]string{"v1": "m00001", "v3": "m00003"})

	_, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00099", EndRef: "m00003", Messages: messages, State: state,
	})
	var notFound *BoundaryNotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "unknown" || notFound.Endpoint != "start" ||
		notFound.Code != "BOUNDARY_NOT_FOUND" ||
		!strings.Contains(notFound.Error(), "cannot exist in this session") {
		t.Fatalf("above-highest start = %+v", err)
	}

	_, err = ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00002", EndRef: "m00003", Messages: messages, State: state,
	})
	if !errors.As(err, &notFound) || notFound.Kind != "unknown" || notFound.Endpoint != "start" ||
		!strings.Contains(notFound.Error(), "ref space is sparse") {
		t.Fatalf("sparse ref = %+v", err)
	}
}

func TestResolveBoundariesDeadRefsSnapAndFail(t *testing.T) {
	messages := boundaryMessages("v1", "v2", "v4", "v5")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002", "v4": "m00004", "v5": "m00005"})
	state.DeadRefs = []string{"m00003"}
	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00003", EndRef: "m00005", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartIndex != 2 || len(resolved.SnappedBoundaries) != 1 ||
		!strings.Contains(resolved.SnappedBoundaries[0], "no longer backs any visible message") {
		t.Fatalf("dead-ref snap = %+v", resolved)
	}

	noNeighborMessages := boundaryMessages("v1", "v2")
	noNeighborState := ccrState(map[string]string{"v1": "m00001", "v2": "m00002"})
	noNeighborState.DeadRefs = []string{"m00003"}
	_, err = ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00003", EndRef: "m00002", Messages: noNeighborMessages, State: noNeighborState,
	})
	var notFound *BoundaryNotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "consumed" || notFound.Endpoint != "start" ||
		!strings.Contains(notFound.Error(), "no adjacent visible message") {
		t.Fatalf("dead-ref failure = %+v", err)
	}
}

func TestResolveBoundariesHiddenOrphanSnapAndFail(t *testing.T) {
	messages := boundaryMessages("v1", "v2", "v5")
	state := ccrState(map[string]string{
		"v1": "m00001", "v2": "m00002", "orphanCall": "m00003", "v5": "m00005",
	})
	state.HiddenOrphanRefs = []string{"m00003"}
	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00003", EndRef: "m00005", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartIndex != 2 || len(resolved.SnappedBoundaries) != 1 ||
		!strings.Contains(resolved.SnappedBoundaries[0], "hidden orphan compress call") ||
		!strings.Contains(resolved.SnappedBoundaries[0], "next visible message after it") {
		t.Fatalf("hidden-orphan snap = %+v", resolved)
	}

	noNeighborMessages := boundaryMessages("v1", "v2")
	noNeighborState := ccrState(map[string]string{"v1": "m00001", "v2": "m00002", "orphanCall": "m00003"})
	noNeighborState.HiddenOrphanRefs = []string{"m00003"}
	_, err = ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00003", EndRef: "m00002", Messages: noNeighborMessages, State: noNeighborState,
	})
	var notFound *BoundaryNotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "consumed" ||
		!strings.Contains(notFound.Error(), "no adjacent visible message") {
		t.Fatalf("hidden-orphan failure = %+v", err)
	}
}

func TestResolveBoundariesDanglingRefStaysConsumed(t *testing.T) {
	messages := boundaryMessages("v1", "v2", "v6")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002", "v6": "m00006", "driftedGone": "m00005"})
	_, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00005", EndRef: "m00006", Messages: messages, State: state,
	})
	var notFound *BoundaryNotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "consumed" || notFound.Endpoint != "start" ||
		!strings.Contains(notFound.Error(), "likely consumed by an existing block") {
		t.Fatalf("dangling ref = %+v", err)
	}
}

func TestResolveBoundariesDirectBlockConsumptionDoesNotSnap(t *testing.T) {
	messages := boundaryMessages("v2")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002"})
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"v1"}
	state.Blocks = []*CompressionBlock{block}
	_, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00001", EndRef: "m00002", Messages: messages, State: state,
	})
	var notFound *BoundaryNotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "consumed" {
		t.Fatalf("direct block ref = %+v", err)
	}
}

func TestResolveBoundariesAnchorsToInheritingOwner(t *testing.T) {
	messages := boundaryMessages("v2", "v3")
	state := ccrState(map[string]string{"v1": "m00001", "v2": "m00002", "v3": "m00003"})
	child := newTestBlock("b1")
	child.EffectiveMessageIDs = []string{"v1"}
	parent := newTestBlock("b2")
	parent.DirectBlockIDs = []string{"b1"}
	parent.EffectiveMessageIDs = []string{"v1", "v2"}
	state.Blocks = []*CompressionBlock{child, parent}

	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "m00001", EndRef: "m00003", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartIndex != 0 || len(resolved.SnappedBoundaries) != 1 ||
		!strings.Contains(resolved.SnappedBoundaries[0], "anchored to the active block covering it instead") {
		t.Fatalf("owner snap = %+v", resolved)
	}
	if !reflect.DeepEqual(resolved.MessageIDs, []string{"v2", "v3"}) {
		t.Fatalf("messageIds = %v", resolved.MessageIDs)
	}
}

func TestResolveBoundariesBlockAnchors(t *testing.T) {
	messages := []CoreMessage{summaryMessage("b1"), testMessage("v2", RoleAssistant)}
	state := ccrState(map[string]string{"v2": "m00002"})
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"v9"}
	state.Blocks = []*CompressionBlock{block}

	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "b1", EndRef: "m00002", Messages: messages, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.StartIndex != 0 || resolved.BoundaryKind != BoundaryKindBlock {
		t.Fatalf("summary anchor = %+v", resolved)
	}

	unknownState := ccrState(map[string]string{})
	_, err = ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "b99", EndRef: "m00002", Messages: messages, State: unknownState,
	})
	var notFound *BoundaryNotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "unknown" ||
		!strings.Contains(notFound.Error(), `startId="b99" does not exist in this session`) {
		t.Fatalf("unknown block = %+v", err)
	}

	inactive := newTestBlock("b1")
	inactive.Active = false
	inactive.EffectiveMessageIDs = []string{"v1"}
	inactiveState := ccrState(map[string]string{"v1": "m00001"})
	inactiveState.Blocks = []*CompressionBlock{inactive}
	_, err = ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "b1", EndRef: "m00001", Messages: []CoreMessage{testMessage("v1", RoleUser)}, State: inactiveState,
	})
	if !errors.As(err, &notFound) || notFound.Kind != "consumed" ||
		!strings.Contains(notFound.Error(), "distilled/consumed by a higher-tier block") {
		t.Fatalf("inactive block = %+v", err)
	}

	emptyMessages := []CoreMessage{testMessage("v1", RoleUser)}
	emptyState := ccrState(map[string]string{"v1": "m00001"})
	activeNoVisible := newTestBlock("b1")
	activeNoVisible.EffectiveMessageIDs = []string{"v9"}
	emptyState.Blocks = []*CompressionBlock{activeNoVisible}
	_, err = ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "b1", EndRef: "m00001", Messages: emptyMessages, State: emptyState,
	})
	if !errors.As(err, &notFound) || notFound.Kind != "consumed" ||
		!strings.Contains(notFound.Error(), "none of its content") {
		t.Fatalf("active block without visible content = %+v", err)
	}
}

func TestResolveBoundariesInvalidRefs(t *testing.T) {
	state := ccrState(map[string]string{})
	_, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef: "zzz", EndRef: "m00001", Messages: nil, State: state,
	})
	if err == nil || err.Error() != `Invalid boundary ref(s): startId="zzz", endId="m00001". Use mNNNNN or bN.` {
		t.Fatalf("invalid ref error = %v", err)
	}
	var notFound *BoundaryNotFoundError
	if errors.As(err, &notFound) {
		t.Fatal("invalid refs are a plain error upstream, not BoundaryNotFoundError")
	}
}

func TestBuildIndexByMessageIDLastWins(t *testing.T) {
	messages := []CoreMessage{testMessage("dup", RoleUser), testMessage("dup", RoleAssistant)}
	index := BuildIndexByMessageID(messages)
	if index["dup"] != 1 {
		t.Fatalf("duplicate id index = %d", index["dup"])
	}
}

func TestVisibleBlockAnchorAndRange(t *testing.T) {
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"v1", "v2"}
	index := map[string]int{"v1": 2, "v2": 5, SummaryMessageID("b1"): 7}
	if anchor, ok := VisibleBlockAnchor(block, index); !ok || anchor != 7 {
		t.Fatalf("summary anchor = %d/%v", anchor, ok)
	}
	delete(index, SummaryMessageID("b1"))
	if anchor, ok := VisibleBlockAnchor(block, index); !ok || anchor != 2 {
		t.Fatalf("raw anchor = %d/%v", anchor, ok)
	}
	if _, ok := VisibleBlockAnchor(newTestBlock("b2"), index); ok {
		t.Fatal("a block with no visible content must not anchor")
	}
	if earliest, ok := EarliestIndexOfIDs([]string{"v2", "v1"}, index); !ok || earliest != 2 {
		t.Fatalf("earliest = %d/%v", earliest, ok)
	}
	if _, ok := EarliestIndexOfIDs([]string{"missing"}, index); ok {
		t.Fatal("missing ids should not resolve")
	}

	summaryOnly := map[string]int{SummaryMessageID("b1"): 0, "v2": 2}
	if !BlockVisibleInRange(block, summaryOnly, 0, 0) {
		t.Fatal("summary inside range should count")
	}
	if BlockVisibleInRange(block, summaryOnly, 1, 1) {
		t.Fatal("summary outside and no raw in range")
	}
	// The summary sits before the first raw; a range holding only the raw must
	// still detect the block.
	if !BlockVisibleInRange(block, summaryOnly, 2, 3) {
		t.Fatal("raw inside range should count even when summary is outside")
	}
}

func TestToResolvedBoundary(t *testing.T) {
	rangeValue := ResolvedRange{StartIndex: 2, EndIndex: 4, ProtectedGaps: []int{3}}
	boundary := ToResolvedBoundary(rangeValue)
	if boundary.StartIndex != 2 || boundary.EndIndex != 4 || !reflect.DeepEqual(boundary.ProtectedGaps, []int{3}) {
		t.Fatalf("boundary = %+v", boundary)
	}
}
