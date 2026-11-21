package core

import (
	"strings"
	"testing"
)

func pruneState(blocks ...Block) State {
	return State{Blocks: blocks}
}

func TestPruneNoCoverageReturnsMessages(t *testing.T) {
	msgs := []Message{testUser("u1", "a"), testAssistant("a1", "b")}
	out, dropped := pruneMessages(msgs, State{})
	if len(out) != 2 || len(dropped) != 0 {
		t.Fatalf("out=%+v dropped=%v", out, dropped)
	}
}

func TestPruneDropsCoveredAndInsertsSummary(t *testing.T) {
	msgs := []Message{
		testUser("u1", "one"),
		testAssistant("a1", "two"),
		testUser("u2", "three"),
		testAssistant("a2", "four"),
		testUser("u3", "five"),
	}
	state := State{}
	assignRefs(msgs, &state)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Topic: "topic", Summary: "summary body", Active: true,
		DirectMessageIDs: []string{"a1", "u2"}, EffectiveMessageIDs: []string{"a1", "u2"},
	}}
	out, dropped := pruneMessages(msgs, state)
	if len(dropped) != 2 {
		t.Fatalf("dropped=%v", dropped)
	}
	if len(out) != 4 {
		t.Fatalf("out len=%d: %+v", len(out), out)
	}
	if !isRenderedSummary(out[1]) {
		t.Fatalf("summary not at earliest covered position: %+v", out)
	}
	if out[1].RawID != SummaryMessageID("b1") {
		t.Fatalf("summary id=%q", out[1].RawID)
	}
	if !strings.Contains(out[1].Text, SummaryHeader) || !strings.Contains(out[1].Text, "summary body") {
		t.Fatalf("summary text=%q", out[1].Text)
	}
	if !strings.Contains(out[1].Text, "topic") {
		t.Fatalf("summary topic missing: %q", out[1].Text)
	}
	if _, ok := findMessage(out, "a1"); ok {
		t.Fatal("covered a1 survived")
	}
	if _, ok := findMessage(out, "u2"); ok {
		t.Fatal("covered u2 survived")
	}
}

func TestPrunePinsFirstUserEvenWhenCovered(t *testing.T) {
	msgs := []Message{
		testUser("u1", "first request"),
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "first two messages", Active: true,
		EffectiveMessageIDs: []string{"u1", "a1"},
	}}
	out, dropped := pruneMessages(msgs, state)
	if _, ok := findMessage(out, "u1"); !ok {
		t.Fatal("first user was dropped despite pin")
	}
	for _, m := range out {
		if m.RawID == "u1" && !m.Pinned {
			t.Fatal("pinned flag not set")
		}
	}
	if len(dropped) != 1 || dropped[0] != "m00002" {
		t.Fatalf("dropped=%v (a1 should be the only covered drop)", dropped)
	}
	// Summary must not precede the pinned first user.
	if !isRenderedSummary(out[1]) {
		t.Fatalf("summary inserted before first user: %+v", out)
	}
}

func TestPruneSummaryNeverBeforeFirstUser(t *testing.T) {
	msgs := []Message{
		testSystem("s1", "system preamble"),
		testUser("u1", "first request"),
		testAssistant("a1", "answer"),
	}
	state := pruneState(Block{
		BlockID: "b1", Tier: 1, Summary: "covered user plus assistant", Active: true,
		EffectiveMessageIDs: []string{"u1", "a1"},
	})
	out, _ := pruneMessages(msgs, state)
	for i, m := range out {
		if isRenderedSummary(m) {
			if i < 2 {
				t.Fatalf("summary at %d precedes first user at 1: %+v", i, out)
			}
			return
		}
	}
	t.Fatal("summary missing")
}

func TestPruneMultipleBlocksOrdered(t *testing.T) {
	msgs := []Message{
		testUser("u1", "one"),
		testAssistant("a1", "two"),
		testUser("u2", "three"),
		testAssistant("a2", "four"),
		testUser("u3", "five"),
	}
	state := pruneState(
		Block{BlockID: "b2", Tier: 1, Summary: "second", Active: true, EffectiveMessageIDs: []string{"u2"}},
		Block{BlockID: "b1", Tier: 1, Summary: "first", Active: true, EffectiveMessageIDs: []string{"a1"}},
	)
	out, _ := pruneMessages(msgs, state)
	var order []string
	for _, m := range out {
		if isRenderedSummary(m) {
			order = append(order, m.RawID)
		}
	}
	if len(order) != 2 || order[0] != "acp_summary_b1" || order[1] != "acp_summary_b2" {
		t.Fatalf("summary order=%v", order)
	}
}

func TestPruneDropsStaleSummaryCarriers(t *testing.T) {
	msgs := []Message{
		testUser("u1", "one"),
		testUser("u2", "two"),
		{RawID: SummaryMessageID("b1"), Role: "system", ContentType: "text", Text: SummaryHeader + "\nold render"},
	}
	state := pruneState(Block{
		BlockID: "b1", Tier: 1, Summary: "fresh", Active: true, EffectiveMessageIDs: []string{"u2"},
	})
	out, _ := pruneMessages(msgs, state)
	count := 0
	for _, m := range out {
		if m.RawID == SummaryMessageID("b1") {
			count++
			if !strings.Contains(m.Text, "fresh") {
				t.Fatalf("stale summary survived: %q", m.Text)
			}
		}
	}
	if count != 1 {
		t.Fatalf("summary count=%d", count)
	}
}

func TestPruneAnchorPairSafetyToolCall(t *testing.T) {
	call := testToolCall("c1", "call-1", "read", "{}")
	result := testToolResult("r1", "call-1", "read", "body")
	msgs := []Message{
		testUser("u1", "go"),
		call,
		result,
		testUser("u2", "next"),
	}
	// Cover only the result. The summary must not land between call and result.
	state := pruneState(Block{
		BlockID: "b1", Tier: 1, Summary: "result summary", Active: true,
		EffectiveMessageIDs: []string{"r1"},
	})
	out, _ := pruneMessages(msgs, state)
	summaryIndex := -1
	callIndex := -1
	resultIndex := -1
	for i, m := range out {
		switch {
		case isRenderedSummary(m):
			summaryIndex = i
		case m.RawID == "c1":
			callIndex = i
		case m.RawID == "r1":
			resultIndex = i
		}
	}
	if callIndex >= 0 && summaryIndex > callIndex && summaryIndex < resultIndex {
		t.Fatalf("summary split the tool pair: %+v", out)
	}
	if !pairIsComplete(out) {
		t.Fatalf("orphan pair after prune: %+v", out)
	}
}

func TestPruneAnchorPairSafetyAssistantRun(t *testing.T) {
	msgs := []Message{
		testUser("u1", "go"),
		testMessage("a1", "assistant", "reasoning", "thinking"),
		testMessage("a2", "assistant", "text", "answer"),
		testUser("u2", "next"),
	}
	// Cover only the assistant text; the summary must move to the run start.
	state := pruneState(Block{
		BlockID: "b1", Tier: 1, Summary: "answer summary", Active: true,
		EffectiveMessageIDs: []string{"a2"},
	})
	out, _ := pruneMessages(msgs, state)
	summaryIndex := -1
	for i, m := range out {
		if isRenderedSummary(m) {
			summaryIndex = i
			break
		}
	}
	if summaryIndex < 0 {
		t.Fatal("no summary")
	}
	if summaryIndex != 1 {
		t.Fatalf("summary index=%d want 1 (run start): %+v", summaryIndex, out)
	}
}

func TestPruneStripsOrphanToolResult(t *testing.T) {
	msgs := []Message{
		testUser("u1", "go"),
		testToolResult("r1", "missing-call", "read", "body"),
		testUser("u2", "next"),
	}
	out, _ := pruneMessages(msgs, State{})
	for _, m := range out {
		if m.RawID == "r1" {
			t.Fatalf("orphan result survived: %+v", out)
		}
	}
}

func TestPruneStripsOrphanToolCall(t *testing.T) {
	msgs := []Message{
		testUser("u1", "go"),
		testToolCall("c1", "missing-result", "read", "{}"),
		testUser("u2", "next"),
	}
	out, _ := pruneMessages(msgs, State{})
	for _, m := range out {
		if m.RawID == "c1" {
			t.Fatalf("orphan call survived: %+v", out)
		}
	}
}

func TestPruneKeepsContextToolCallEvenWithoutResult(t *testing.T) {
	msgs := []Message{
		testUser("u1", "go"),
		testToolCall("c1", "call-compress", "compress", "{}"),
		testUser("u2", "next"),
	}
	out, _ := pruneMessages(msgs, State{})
	if _, ok := findMessage(out, "c1"); !ok {
		t.Fatalf("context tool call stripped too early: %+v", out)
	}
}

func TestPruneStripsOrphanReasoning(t *testing.T) {
	msgs := []Message{
		testUser("u1", "go"),
		testMessage("r1", "assistant", "reasoning", "thinking"),
		testUser("u2", "next"),
	}
	out, _ := pruneMessages(msgs, State{})
	for _, m := range out {
		if m.RawID == "r1" {
			t.Fatalf("orphan reasoning survived: %+v", out)
		}
	}
}

func TestPruneKeepsReasoningWithCompanion(t *testing.T) {
	msgs := []Message{
		testUser("u1", "go"),
		testMessage("r1", "assistant", "reasoning", "thinking"),
		testAssistant("a1", "answer"),
		testUser("u2", "next"),
	}
	out, _ := pruneMessages(msgs, State{})
	if _, ok := findMessage(out, "r1"); !ok {
		t.Fatalf("valid reasoning was stripped: %+v", out)
	}
}

func TestPruneFallbackAnchorBeforeLatestUser(t *testing.T) {
	msgs := []Message{
		testUser("u1", "one"),
		testAssistant("a1", "two"),
		testUser("u2", "latest"),
	}
	state := pruneState(Block{
		BlockID: "b1", Tier: 1, Summary: "summary", Active: true,
		EffectiveMessageIDs: []string{"absent"},
	})
	out, _ := pruneMessages(msgs, state)
	idx := -1
	for i, m := range out {
		if isRenderedSummary(m) {
			idx = i
			break
		}
	}
	if idx != 2 {
		t.Fatalf("summary index=%d want 2 (before latest user): %+v", idx, out)
	}
}

func TestPruneInactiveBlockNotRendered(t *testing.T) {
	msgs := []Message{testUser("u1", "one"), testAssistant("a1", "two")}
	state := pruneState(Block{
		BlockID: "b1", Tier: 1, Summary: "inactive", Active: false,
		EffectiveMessageIDs: []string{"a1"},
	})
	out, _ := pruneMessages(msgs, state)
	if len(out) != 2 {
		t.Fatalf("inactive block rendered: %+v", out)
	}
}

func TestPruneDroppedRefsRecorded(t *testing.T) {
	msgs := []Message{testUser("u1", "one"), testAssistant("a1", "two"), testUser("u2", "three")}
	state := State{}
	assignRefs(msgs, &state)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "s", Active: true, EffectiveMessageIDs: []string{"a1"},
	}}
	_, dropped := pruneMessages(msgs, state)
	if len(dropped) != 1 || dropped[0] != "m00002" {
		t.Fatalf("dropped=%v", dropped)
	}
}

func TestPruneEmptyInput(t *testing.T) {
	out, dropped := pruneMessages(nil, State{})
	if len(out) != 0 || len(dropped) != 0 {
		t.Fatalf("out=%+v dropped=%v", out, dropped)
	}
}
