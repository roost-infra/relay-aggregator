package acp

import (
	"slices"
	"strings"
	"testing"
)

func TestBaseIDOfAndIsCovered(t *testing.T) {
	cases := map[string]string{
		"h_abc#r0":    "h_abc",
		"h_abc#call1": "h_abc",
		"h_abc":       "h_abc",
		"#leading":    "#leading",
		"":            "",
	}
	for id, want := range cases {
		if got := BaseIDOf(id); got != want {
			t.Fatalf("BaseIDOf(%q) = %q, want %q", id, got, want)
		}
	}
	bases := map[string]struct{}{"h_abc": {}}
	if !IsCovered("h_abc#call1", bases) {
		t.Fatal("sub-id projection must be covered by its base")
	}
	if IsCovered("h_abcde", bases) {
		t.Fatal("a distinct id extending a covered base must not be covered")
	}
}

func TestSummaryIdentifiers(t *testing.T) {
	if got := SummaryMessageID("b3"); got != "acp_summary_b3" {
		t.Fatalf("SummaryMessageID = %q", got)
	}
	if !IsSummaryMessageID("acp_summary_b3") || IsSummaryMessageID("m00001") {
		t.Fatal("IsSummaryMessageID mismatch")
	}
	rendered := CoreMessage{ID: "acp_summary_b1", Role: RoleSystem, ContentType: ContentTypeText}
	if !IsRenderedSummaryMessage(rendered) {
		t.Fatal("system/text summary must be a rendered summary")
	}
	for _, message := range []CoreMessage{
		{ID: "acp_summary_b1", Role: RoleUser, ContentType: ContentTypeText},
		{ID: "acp_summary_b1", Role: RoleSystem, ContentType: ContentTypeToolCall},
		{ID: "m00001", Role: RoleSystem, ContentType: ContentTypeText},
	} {
		if IsRenderedSummaryMessage(message) {
			t.Fatalf("%#v must not count as a rendered summary", message)
		}
	}
}

func TestPruneReturnsUnchangedCopyWhenNothingCovered(t *testing.T) {
	state := CreateInitialState()
	messages := []CoreMessage{testMessage("a", RoleUser), testMessage("b", RoleAssistant)}
	result := Prune(messages, state, PruneOptions{})
	if !slices.Equal(messageIDs(result), []string{"a", "b"}) {
		t.Fatalf("ids = %v", messageIDs(result))
	}
}

func TestPruneRemovesCoveredAndInjectsSummary(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.Summary = "the summary"
	block.EffectiveMessageIDs = []string{"m2", "m3"}
	state.Blocks = append(state.Blocks, block)

	messages := []CoreMessage{
		testMessage("m1", RoleUser),
		testMessage("m2", RoleUser),
		testMessage("m3", RoleUser),
		testMessage("m4", RoleUser),
	}
	result := Prune(messages, state, PruneOptions{})
	requireIDs(t, result, "m1", "acp_summary_b1", "m4")
	summary := result[1]
	if summary.Role != RoleSystem || summary.ContentType != ContentTypeText {
		t.Fatalf("summary shape = %#v", summary)
	}
	if summary.Text == nil {
		t.Fatal("summary text missing")
	}
	if *summary.Text != SummaryHeader+"\nthe summary" {
		t.Fatalf("summary text = %q", *summary.Text)
	}
}

func TestPruneWithoutSummaryInjection(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"m2"}
	state.Blocks = append(state.Blocks, block)

	messages := []CoreMessage{testMessage("m1", RoleUser), testMessage("m2", RoleUser), testMessage("m3", RoleUser)}
	result := Prune(messages, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "m1", "m3")
}

func TestPruneKeepsFirstUserMessageEvenWhenCovered(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"m1", "m2"}
	state.Blocks = append(state.Blocks, block)

	messages := []CoreMessage{testMessage("m1", RoleUser), testMessage("m2", RoleUser), testMessage("m3", RoleUser)}
	result := Prune(messages, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "m1", "m3")
}

// #3642: the pin spans the opening wire message's whole core run.
func TestPruneFirstUserPinSpansWireRun(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"m1", "m2", "m3"}
	state.Blocks = append(state.Blocks, block)

	m1 := testMessage("m1", RoleUser)
	m1.WireIndex = ptr(0)
	m2 := testMessage("m2", RoleUser)
	m2.WireIndex = ptr(0)
	m3 := testMessage("m3", RoleUser)
	m3.WireIndex = ptr(1)
	m4 := testAssistantText("m4", "m4")
	messages := []CoreMessage{m1, m2, m3, m4}

	result := Prune(messages, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "m1", "m2", "m4")
}

// #3642: kernel-rendered cores (no wireIndex) never extend the pin run.
func TestPruneFirstUserPinStopsAtKernelCore(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"m1", "m2"}
	state.Blocks = append(state.Blocks, block)

	m1 := testMessage("m1", RoleUser)
	m1.WireIndex = ptr(0)
	m2 := testMessage("m2", RoleUser)
	m3 := testAssistantText("m3", "m3")

	result := Prune([]CoreMessage{m1, m2, m3}, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "m1", "m3")
}

func TestPruneKeepsRenderedCopiesWhenInjectionOff(t *testing.T) {
	state := CreateInitialState()
	consumed := newTestBlock("b1")
	consumed.Active = false
	consumed.EffectiveMessageIDs = []string{"m2"}
	successor := newTestBlock("b2")
	successor.EffectiveMessageIDs = []string{"m3"}
	successor.DirectBlockIDs = []string{"b1"}
	state.Blocks = append(state.Blocks, consumed, successor)

	stale := CoreMessage{ID: "acp_summary_b1", Role: RoleSystem, ContentType: ContentTypeText, Text: ptr("old")}
	result := Prune(
		[]CoreMessage{testMessage("m1", RoleUser), stale, testMessage("m4", RoleUser)},
		state,
		PruneOptions{InjectSummaries: ptr(false)},
	)
	requireIDs(t, result, "m1", "acp_summary_b1", "m4")
}

func TestPruneBaseIDProjections(t *testing.T) {
	// Block recorded sub-ids, view emits the base id.
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.Summary = "subid summary"
	block.EffectiveMessageIDs = []string{"h_abc#r0", "h_abc#call1"}
	state.Blocks = append(state.Blocks, block)
	result := Prune(
		[]CoreMessage{testMessage("h_pre", RoleUser), testMessage("h_abc", RoleUser), testMessage("h_post", RoleUser)},
		state,
		PruneOptions{},
	)
	requireIDs(t, result, "h_pre", "acp_summary_b1", "h_post")

	// Block recorded the base id, view emits sub-id projections.
	state = CreateInitialState()
	block = newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"h_abc"}
	state.Blocks = append(state.Blocks, block)
	result = Prune(
		[]CoreMessage{
			testMessage("h_pre", RoleUser),
			testMessage("h_abc#r0", RoleUser),
			testMessage("h_abc#call1", RoleUser),
			testMessage("h_post", RoleUser),
		},
		state,
		PruneOptions{InjectSummaries: ptr(false)},
	)
	requireIDs(t, result, "h_pre", "h_post")

	// Sibling projections of the same base are all covered.
	state = CreateInitialState()
	block = newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"h_abc#r0"}
	state.Blocks = append(state.Blocks, block)
	result = Prune(
		[]CoreMessage{testMessage("h_abc#call1", RoleAssistant), testMessage("h_post", RoleUser)},
		state,
		PruneOptions{InjectSummaries: ptr(false)},
	)
	requireIDs(t, result, "h_post")

	// A distinct id that only extends the base string is not covered.
	state = CreateInitialState()
	block = newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"h_abc#r0"}
	state.Blocks = append(state.Blocks, block)
	result = Prune(
		[]CoreMessage{testMessage("h_abcde", RoleAssistant), testMessage("h_post", RoleUser)},
		state,
		PruneOptions{InjectSummaries: ptr(false)},
	)
	requireIDs(t, result, "h_abcde", "h_post")
}

func TestPruneOrdersMultipleSummariesByAnchor(t *testing.T) {
	state := CreateInitialState()
	later := newTestBlock("b1")
	later.Summary = "later"
	later.EffectiveMessageIDs = []string{"x"}
	earlier := newTestBlock("b2")
	earlier.Summary = "earlier"
	earlier.EffectiveMessageIDs = []string{"w"}
	state.Blocks = append(state.Blocks, later, earlier)

	messages := []CoreMessage{
		testMessage("u", RoleUser),
		testMessage("w", RoleUser),
		testMessage("x", RoleUser),
		testMessage("z", RoleUser),
	}
	result := Prune(messages, state, PruneOptions{})
	requireIDs(t, result, "u", "acp_summary_b2", "acp_summary_b1", "z")
	if result[1].Text == nil || !strings.Contains(*result[1].Text, "earlier") {
		t.Fatalf("earlier summary text = %v", result[1].Text)
	}
	if result[2].Text == nil || !strings.Contains(*result[2].Text, "later") {
		t.Fatalf("later summary text = %v", result[2].Text)
	}
}

func TestPruneDropsStaleSummaryInFavorOfFreshRender(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.Summary = "fresh"
	block.EffectiveMessageIDs = []string{"m2"}
	state.Blocks = append(state.Blocks, block)

	stale := CoreMessage{ID: "acp_summary_b1", Role: RoleSystem, ContentType: ContentTypeText, Text: ptr("old")}
	messages := []CoreMessage{testMessage("m1", RoleUser), stale, testMessage("m2", RoleUser), testMessage("m3", RoleUser)}
	result := Prune(messages, state, PruneOptions{})
	requireIDs(t, result, "m1", "acp_summary_b1", "m3")
	for _, message := range result {
		if message.ID == "acp_summary_b1" && message.Text != nil && *message.Text == "old" {
			t.Fatal("stale summary bytes survived")
		}
	}
	if result[1].Text == nil || *result[1].Text != SummaryHeader+"\nfresh" {
		t.Fatalf("fresh summary = %v", result[1].Text)
	}
}

// #3640: unresolved anchors park before the newest user message, never at the
// tail.
func TestPruneUnresolvedAnchorParksBeforeNewestUser(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.Summary = "orphaned history summary"
	block.EffectiveMessageIDs = []string{"gone1", "gone2"}
	state.Blocks = append(state.Blocks, block)

	messages := []CoreMessage{
		testAssistantText("keep1", "keep1"),
		testAssistantText("keep2", "keep2"),
		testMessage("q", RoleUser),
	}
	result := Prune(messages, state, PruneOptions{})
	anchorIndex := slices.Index(messageIDs(result), "acp_summary_b1")
	questionIndex := slices.Index(messageIDs(result), "q")
	if anchorIndex < 0 || questionIndex < 0 {
		t.Fatalf("missing entries: %v", messageIDs(result))
	}
	if anchorIndex >= questionIndex {
		t.Fatalf("summary at %d must precede newest user turn at %d", anchorIndex, questionIndex)
	}
}

// #3641: assistant-only history keeps the legacy tail placement.
func TestPruneUnresolvedAnchorWithoutUserGoesToTail(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"gone"}
	state.Blocks = append(state.Blocks, block)

	result := Prune(
		[]CoreMessage{testAssistantText("a1", "a1"), testAssistantText("a2", "a2")},
		state,
		PruneOptions{},
	)
	if last := result[len(result)-1].ID; last != "acp_summary_b1" {
		t.Fatalf("last id = %q, want acp_summary_b1", last)
	}
}

func TestPruneHeadSummaryAnchors(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.EffectiveMessageIDs = []string{"gone"}
	state.Blocks = append(state.Blocks, block)
	messages := []CoreMessage{testAssistantText("a1", "a1"), testMessage("q", RoleUser)}

	pinned := Prune(messages, state, PruneOptions{})
	if pinned[0].ID != "a1" || pinned[1].ID != "acp_summary_b1" {
		t.Fatalf("pin-safe placement = %v", messageIDs(pinned))
	}
	head := Prune(messages, state, PruneOptions{HeadSummaryAnchors: true})
	if head[0].ID != "acp_summary_b1" {
		t.Fatalf("head placement = %v", messageIDs(head))
	}
}

func TestCoveredSeqIntervals(t *testing.T) {
	state := CreateInitialState()
	sentinel := newTestBlock("sentinel")
	sentinel.StartSeq, sentinel.EndSeq = ptr(-1), ptr(-1)
	real := newTestBlock("real")
	real.StartSeq, real.EndSeq = ptr(4), ptr(9)
	zero := newTestBlock("zero")
	zero.StartSeq, zero.EndSeq = ptr(0), ptr(0)
	negStart := newTestBlock("neg-start")
	negStart.StartSeq, negStart.EndSeq = ptr(-1), ptr(5)
	negEnd := newTestBlock("neg-end")
	negEnd.StartSeq, negEnd.EndSeq = ptr(2), ptr(-3)
	unbounded := newTestBlock("unbounded")
	inactive := newTestBlock("inactive")
	inactive.Active = false
	inactive.StartSeq, inactive.EndSeq = ptr(1), ptr(2)
	state.Blocks = append(state.Blocks, sentinel, real, zero, negStart, negEnd, unbounded, inactive)

	intervals := CoveredSeqIntervals(state)
	want := []SeqInterval{{Start: 4, End: 9}, {Start: 0, End: 0}}
	if !slices.Equal(intervals, want) {
		t.Fatalf("intervals = %v, want %v", intervals, want)
	}

	if IsCoveredBySeq(nil, intervals) {
		t.Fatal("nil seq must not be covered")
	}
	for _, seq := range []int{4, 5, 9, 0} {
		if !IsCoveredBySeq(ptr(seq), intervals) {
			t.Fatalf("seq %d should be covered", seq)
		}
	}
	for _, seq := range []int{1, 3, 10, -1} {
		if IsCoveredBySeq(ptr(seq), intervals) {
			t.Fatalf("seq %d should not be covered", seq)
		}
	}
}

func TestPruneSeqCoverage(t *testing.T) {
	newState := func() (*CompressionState, *CompressionBlock) {
		state := CreateInitialState()
		block := newTestBlock("b1")
		block.EffectiveMessageIDs = []string{"old-id"}
		state.Blocks = append(state.Blocks, block)
		return state, block
	}

	// Real interval: a re-minted id inside the span is still folded.
	state, block := newState()
	block.StartSeq, block.EndSeq = ptr(4), ptr(9)
	stamped := testAssistantText("re-minted", "x")
	stamped.LedgerSeq = ptr(5)
	result := Prune([]CoreMessage{stamped, testMessage("q", RoleUser)}, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "q")

	// -1/-1 sentinel claims nothing.
	state, block = newState()
	block.StartSeq, block.EndSeq = ptr(-1), ptr(-1)
	stamped = testAssistantText("re-minted", "x")
	stamped.LedgerSeq = ptr(5)
	result = Prune([]CoreMessage{stamped, testMessage("q", RoleUser)}, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "re-minted", "q")

	// [0,0] is a legitimate claim on seq 0.
	state, block = newState()
	block.StartSeq, block.EndSeq = ptr(0), ptr(0)
	stamped = testAssistantText("re-minted", "x")
	stamped.LedgerSeq = ptr(0)
	result = Prune([]CoreMessage{stamped, testMessage("q", RoleUser)}, state, PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "q")
}

func TestPruneRendersTopicLine(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.Topic = ptr("deploy notes")
	block.Summary = "did work"
	block.EffectiveMessageIDs = []string{"m2"}
	state.Blocks = append(state.Blocks, block)

	result := Prune([]CoreMessage{testMessage("m1", RoleUser), testMessage("m2", RoleUser)}, state, PruneOptions{})
	if len(result) != 2 || result[1].Text == nil {
		t.Fatalf("result = %#v", result)
	}
	if want := SummaryHeader + " — deploy notes\ndid work"; *result[1].Text != want {
		t.Fatalf("text = %q, want %q", *result[1].Text, want)
	}

	// Empty (whitespace-only) body renders the topic line alone.
	block.Summary = "   "
	result = Prune([]CoreMessage{testMessage("m1", RoleUser), testMessage("m2", RoleUser)}, state, PruneOptions{})
	if want := SummaryHeader + " — deploy notes"; *result[1].Text != want {
		t.Fatalf("text = %q, want %q", *result[1].Text, want)
	}
}

func TestPruneStripsOrphanedToolExchanges(t *testing.T) {
	newOrphanState := func() *CompressionState {
		state := CreateInitialState()
		block := newTestBlock("b1")
		block.EffectiveMessageIDs = []string{"gone"}
		state.Blocks = append(state.Blocks, block)
		return state
	}

	// A tool-result whose declaring call is not visible before it is dropped.
	result := Prune([]CoreMessage{{
		ID:          "r1",
		Role:        RoleTool,
		ContentType: ContentTypeToolResult,
		ToolCallID:  ptr("call1"),
	}}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false)})
	if len(result) != 0 {
		t.Fatalf("orphan result survived: %v", messageIDs(result))
	}

	// A tool-call with no answering result is dropped.
	call := CoreMessage{
		ID:          "c1",
		Role:        RoleAssistant,
		ContentType: ContentTypeToolCall,
		ToolCallID:  ptr("call1"),
		ToolName:    ptr("read"),
	}
	result = Prune([]CoreMessage{call}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false)})
	if len(result) != 0 {
		t.Fatalf("orphan call survived: %v", messageIDs(result))
	}

	// Compress calls are exempt (their result is managed elsewhere).
	compressCall := call
	compressCall.ToolName = ptr("compress")
	result = Prune([]CoreMessage{compressCall}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "c1")

	// The host's isCompressTool predicate is honored.
	mcpCall := call
	mcpCall.ToolName = ptr("mcp__bili__compress")
	isCompressTool := func(name string) bool {
		return name == "compress" || strings.HasSuffix(name, "__compress")
	}
	result = Prune([]CoreMessage{mcpCall}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false), IsCompressTool: isCompressTool})
	requireIDs(t, result, "c1")

	// A properly paired call + result survives.
	result = Prune([]CoreMessage{call, {
		ID:          "r1",
		Role:        RoleTool,
		ContentType: ContentTypeToolResult,
		ToolCallID:  ptr("call1"),
	}}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "c1", "r1")

	// Reasoning without its assistant companion is dropped.
	reasoning := CoreMessage{ID: "rn", Role: RoleAssistant, ContentType: ContentTypeReasoning}
	result = Prune([]CoreMessage{reasoning}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false)})
	if len(result) != 0 {
		t.Fatalf("dangling reasoning survived: %v", messageIDs(result))
	}

	// Reasoning followed by assistant text is kept.
	companion := testAssistantText("a1", "answer")
	result = Prune([]CoreMessage{reasoning, companion}, newOrphanState(), PruneOptions{InjectSummaries: ptr(false)})
	requireIDs(t, result, "rn", "a1")
}

// The rendered summary body uses ECMAScript trim semantics, not Go's
// strings.TrimSpace: U+FEFF is whitespace there, U+0085 is not.
func TestRenderSummaryUsesECMAScriptTrim(t *testing.T) {
	state := CreateInitialState()
	block := newTestBlock("b1")
	block.Summary = "\ufeff \ndid work\u0085"
	block.EffectiveMessageIDs = []string{"m2"}
	state.Blocks = append(state.Blocks, block)

	result := Prune([]CoreMessage{testMessage("m1", RoleUser), testMessage("m2", RoleUser)}, state, PruneOptions{})
	want := SummaryHeader + "\ndid work\u0085"
	if len(result) != 2 || result[1].Text == nil || *result[1].Text != want {
		t.Fatalf("summary text = %v, want %q", result[1].Text, want)
	}
}
