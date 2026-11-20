package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestIndexToRefAndBack(t *testing.T) {
	tests := []struct {
		index int
		ref   string
		ok    bool
	}{
		{1, "m00001", true},
		{42, "m00042", true},
		{99999, "m99999", true},
		{100000, "m100000", true},
		{9999999, "m9999999", true},
		{0, "", false},
		{-1, "", false},
		{10000000, "", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("index_%d", tt.index), func(t *testing.T) {
			ref, err := IndexToRef(tt.index)
			if tt.ok && err != nil {
				t.Fatalf("IndexToRef(%d) error: %v", tt.index, err)
			}
			if !tt.ok {
				if err == nil {
					t.Fatalf("IndexToRef(%d) expected error, got %q", tt.index, ref)
				}
				return
			}
			if ref != tt.ref {
				t.Fatalf("IndexToRef(%d)=%q want %q", tt.index, ref, tt.ref)
			}
			got, ok := RefIndex(ref)
			if !ok || got != tt.index {
				t.Fatalf("RefIndex(%q)=%d,%v want %d,true", ref, got, ok, tt.index)
			}
		})
	}
}

func TestRefIndexLeniency(t *testing.T) {
	tests := []struct {
		in  string
		out int
		ok  bool
	}{
		{"m1", 1, true},
		{"m00001", 1, true},
		{"  M42  ", 42, true},
		{"m100000", 100000, true},
		{"b1", 0, false},
		{"m0", 0, false},
		{"m00000", 0, false},
		{"m", 0, false},
		{"", 0, false},
		{"m12345678", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, ok := RefIndex(tt.in)
			if got != tt.out || ok != tt.ok {
				t.Fatalf("RefIndex(%q)=%d,%v want %d,%v", tt.in, got, ok, tt.out, tt.ok)
			}
		})
	}
}

func TestNormalizeRefAndPredicates(t *testing.T) {
	cases := map[string]string{
		"m1":       "m00001",
		" M00042 ": "m00042",
		"raw-id":   "raw-id",
		"b12":      "b12",
		"":         "",
	}
	for in, want := range cases {
		if got := NormalizeRef(in); got != want {
			t.Errorf("NormalizeRef(%q)=%q want %q", in, got, want)
		}
	}
	if !IsBlockRef("b12") || !IsBlockRef("B1") {
		t.Fatal("expected block refs to parse")
	}
	if IsBlockRef("b0") || IsBlockRef("m1") {
		t.Fatal("unexpected block ref parse")
	}
}

func TestAssignRefsStabilityAcrossTurns(t *testing.T) {
	cfg := testConfig()
	state := State{}
	turn1 := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "second"),
	}
	res1 := mustProcess(t, turn1, state, cfg, 100)
	want1 := []string{"m00001", "m00002", "m00003"}
	if got := refsOf(res1.Messages); strings.Join(got, ",") != strings.Join(want1, ",") {
		t.Fatalf("turn1 refs=%v want %v", got, want1)
	}
	// The same history plus a new message must not renumber earlier refs.
	turn2 := append(append([]Message{}, turn1...), testAssistant("a2", "more"))
	res2 := mustProcess(t, turn2, res1.State, cfg, 200)
	want2 := []string{"m00001", "m00002", "m00003", "m00004"}
	if got := refsOf(res2.Messages); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("turn2 refs=%v want %v", got, want2)
	}
	// A third pass over the exact same input must be byte-identical.
	res3 := mustProcess(t, turn2, res2.State, cfg, 200)
	if got := refsOf(res3.Messages); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("turn3 refs=%v want %v", got, want2)
	}
}

func TestAssignRefsNoReuseAfterRemoval(t *testing.T) {
	cfg := testConfig()
	state := State{}
	res := mustProcess(t, []Message{
		testUser("u1", "one"),
		testAssistant("a1", "two"),
		testUser("u2", "three"),
	}, state, cfg, 10)
	// Drop a1 and append a new message. Ref m00002 must not be reused.
	next := []Message{
		testUser("u1", "one"),
		testUser("u2", "three"),
		testUser("u3", "four"),
	}
	res2 := mustProcess(t, next, res.State, cfg, 10)
	byRaw := res2.State.Refs.ByRaw
	if byRaw["a1"] != "m00002" {
		t.Fatalf("existing mapping changed: %q", byRaw["a1"])
	}
	if byRaw["u3"] != "m00004" {
		t.Fatalf("new ref = %q, want m00004 (m00002 must not be reused)", byRaw["u3"])
	}
	for raw, ref := range byRaw {
		if raw == "a1" {
			continue
		}
		if ref == "m00002" {
			t.Fatalf("ref m00002 was reused by %q", raw)
		}
	}
}

func TestAssignRefsRawAndAutoIDs(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		{Role: "user", ContentType: "text", Text: "no raw id"},
		{Role: "assistant", ContentType: "text", Text: "also none"},
	}
	res := mustProcess(t, msgs, State{}, cfg, 1)
	if res.Messages[0].RawID == "" || res.Messages[1].RawID == "" {
		t.Fatalf("expected generated RawIDs, got %+v", res.Messages)
	}
	if !strings.HasPrefix(res.Messages[0].RawID, "auto-") {
		t.Fatalf("auto id = %q", res.Messages[0].RawID)
	}
	if res.State.Refs.ByRaw[res.Messages[0].RawID] != "m00001" {
		t.Fatalf("ref map does not contain generated id: %+v", res.State.Refs)
	}
	// Passing the output back must preserve the generated identity.
	res2 := mustProcess(t, res.Messages, res.State, cfg, 1)
	if res2.Messages[0].RawID != res.Messages[0].RawID || res2.Messages[0].Ref != "m00001" {
		t.Fatalf("auto identity not stable: %+v", res2.Messages)
	}
}

func TestAssignRefsDuplicateAutoText(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		{Role: "user", ContentType: "text", Text: "same text"},
		{Role: "user", ContentType: "text", Text: "same text"},
	}
	res := mustProcess(t, msgs, State{}, cfg, 1)
	if len(res.Messages) != 2 {
		t.Fatalf("got %d messages", len(res.Messages))
	}
	// Both messages keep distinct raw ids in the array even though the
	// content hash is identical; this documents current behavior rather than
	// claiming uniqueness that the hash cannot provide.
	if res.Messages[0].RawID != res.Messages[1].RawID {
		t.Fatalf("expected identical auto ids for identical content")
	}
}

func TestAssignRefsAdoptsIncomingRef(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		{RawID: "raw1", Ref: "m00007", Role: "user", ContentType: "text", Text: "hello"},
		testAssistant("raw2", "hi"),
	}
	res := mustProcess(t, msgs, State{}, cfg, 10)
	if res.Messages[0].Ref != "m00007" {
		t.Fatalf("incoming ref not adopted: %q", res.Messages[0].Ref)
	}
	if res.Messages[1].Ref == "" || res.Messages[1].Ref == "m00007" {
		t.Fatalf("second ref invalid: %q", res.Messages[1].Ref)
	}
}

func TestRenderRefsNonAssistantOnly(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "question"),
		testAssistant("a1", "answer"),
		testSystem("s1", "system note"),
		testToolResult("r1", "call1", "read", "tool output"),
		testToolCall("c1", "call2", "read", `{"x":1}`),
	}
	res := mustProcess(t, msgs, State{}, cfg, 10)
	for _, m := range res.Messages {
		switch m.Role {
		case "assistant":
			if strings.Contains(m.Text, "[ref=") {
				t.Fatalf("assistant message was tagged: %q", m.Text)
			}
		default:
			if m.Ref != "" && !strings.HasPrefix(m.Text, "[ref="+m.Ref+"]") {
				t.Fatalf("%s message missing ref tag: %q", m.Role, m.Text)
			}
		}
	}
	if !getTextContaining(res.Messages, "question").Contains("[ref=m00001]") {
		t.Fatal("user text missing tag")
	}
	if !getTextContaining(res.Messages, "system note").Contains("[ref=m00003]") {
		t.Fatal("system text missing tag")
	}
}

func getTextContaining(messages []Message, needle string) taggedText {
	for _, m := range messages {
		if strings.Contains(m.Text, needle) {
			return taggedText(m.Text)
		}
	}
	return ""
}

type taggedText string

func (t taggedText) Contains(s string) bool { return strings.Contains(string(t), s) }

func TestRenderRefsIdempotent(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{testUser("u1", "hello"), testAssistant("a1", "hi")}
	res := mustProcess(t, msgs, State{}, cfg, 10)
	again := mustProcess(t, res.Messages, res.State, cfg, 10)
	if again.Messages[0].Text != res.Messages[0].Text {
		t.Fatalf("ref tag duplicated:\n first=%q\nsecond=%q", res.Messages[0].Text, again.Messages[0].Text)
	}
	if strings.Count(again.Messages[0].Text, "[ref=") != 1 {
		t.Fatalf("expected exactly one tag, got %q", again.Messages[0].Text)
	}
}

func TestRenderRefsEmptyText(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{testUser("u1", ""), testAssistant("a1", "")}
	res := mustProcess(t, msgs, State{}, cfg, 0)
	if res.Messages[0].Text != "[ref=m00001]" {
		t.Fatalf("empty user message render = %q", res.Messages[0].Text)
	}
	if res.Messages[1].Text != "" {
		t.Fatalf("empty assistant message was modified: %q", res.Messages[1].Text)
	}
}

func TestRenderRefsStripsForeignTagOnlyForOwner(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		{RawID: "u1", Ref: "m00001", Role: "user", ContentType: "text", Text: "[ref=m00009] foreign"},
	}
	res := mustProcess(t, msgs, State{}, cfg, 1)
	if !strings.Contains(res.Messages[0].Text, "[ref=m00009] foreign") {
		t.Fatalf("foreign tag was removed: %q", res.Messages[0].Text)
	}
	if !strings.HasPrefix(res.Messages[0].Text, "[ref=m00001]") {
		t.Fatalf("own tag missing: %q", res.Messages[0].Text)
	}
}

func TestRefMapJSONShape(t *testing.T) {
	state := State{Refs: RefMap{
		ByRaw: map[string]string{"raw": "m00001"},
		ByRef: map[string]string{"m00001": "raw"},
	}}
	encoded := mustJSON(t, state)
	if !strings.Contains(encoded, `"by_raw"`) || !strings.Contains(encoded, `"by_ref"`) {
		t.Fatalf("ref map JSON shape wrong: %s", encoded)
	}
}

func TestHighestUsedIndex(t *testing.T) {
	refs := RefMap{
		ByRaw: map[string]string{"a": "m00003", "b": "m00010", "c": "BLOCKED"},
		ByRef: map[string]string{"m00003": "a", "m00010": "b"},
	}
	if got := highestUsedIndex(refs); got != 10 {
		t.Fatalf("highestUsedIndex=%d want 10", got)
	}
	if got := highestUsedIndex(RefMap{}); got != 0 {
		t.Fatalf("empty highest=%d", got)
	}
}

func TestAssignRefsWithSummaryMessagesSkipped(t *testing.T) {
	cfg := testConfig()
	summary := Message{
		RawID:       SummaryMessageID("b1"),
		Role:        "system",
		ContentType: "text",
		Text:        SummaryHeader + "\nold stuff",
	}
	res := mustProcess(t, []Message{testUser("u1", "hi"), summary}, State{}, cfg, 10)
	if res.Messages[1].Ref != "" {
		t.Fatalf("summary was assigned a ref: %q", res.Messages[1].Ref)
	}
	if res.Messages[0].Ref != "m00001" {
		t.Fatalf("user ref = %q", res.Messages[0].Ref)
	}
}

func TestSummaryMessageIDRoundTrip(t *testing.T) {
	id := SummaryMessageID("b42")
	if id != "acp_summary_b42" {
		t.Fatalf("id=%q", id)
	}
	if !IsSummaryMessageID(id) || IsSummaryMessageID("b42") {
		t.Fatal("summary id predicate wrong")
	}
}
