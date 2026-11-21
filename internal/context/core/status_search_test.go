package core

import (
	"strings"
	"testing"
)

func TestCompositionOfCategories(t *testing.T) {
	msgs := []Message{
		testSystem("s1", strings.Repeat("system ", 10)),
		testToolResult("r1", "call1", "read", strings.Repeat("tool ", 10)),
		{RawID: SummaryMessageID("b1"), Role: "system", ContentType: "text", Text: SummaryHeader + " " + strings.Repeat("sum ", 10)},
		testAssistant("a1", "```go\nfunc main() {}\n```"),
		testUser("u1", strings.Repeat("words ", 10)),
	}
	comp := compositionOf(msgs)
	if comp["system"] <= 0 || comp["tool"] <= 0 || comp["summary"] <= 0 || comp["code"] <= 0 || comp["text"] <= 0 {
		t.Fatalf("composition=%v", comp)
	}
	total := int64(0)
	for _, v := range comp {
		total += v
	}
	expected := CountMessagesTokens(msgs)
	if total != expected {
		t.Fatalf("composition total=%d expected %d (%v)", total, expected, comp)
	}
}

func TestStatusAfterProcessTurn(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", strings.Repeat("answer ", 20)),
		testUser("u2", "latest"),
	}
	res := mustProcess(t, msgs, State{}, cfg, 1234)
	report := New().Status(res.State, 1234, cfg)
	if report.TokenCount != 1234 {
		t.Fatalf("token count=%d", report.TokenCount)
	}
	for _, key := range []string{"system", "tool", "summary", "code", "text"} {
		if _, ok := report.Composition[key]; !ok {
			t.Fatalf("missing composition key %q: %v", key, report.Composition)
		}
	}
	var sum int64
	for _, v := range report.Composition {
		sum += v
	}
	if sum != 1234 {
		t.Fatalf("composition sum=%d want 1234", sum)
	}
	if report.ActiveBlocks == nil {
		t.Fatal("ActiveBlocks must not be nil")
	}
}

func TestStatusFallbackComposition(t *testing.T) {
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Active: true, Summary: strings.Repeat("summary ", 20), EffectiveMessageIDs: []string{"u1"},
	}}}
	report := New().Status(state, 100, testConfig())
	if report.Composition["summary"] <= 0 {
		t.Fatalf("summary composition=%v", report.Composition)
	}
	if report.Composition["text"] <= 0 {
		t.Fatalf("text remainder=%v", report.Composition)
	}
	var sum int64
	for _, v := range report.Composition {
		sum += v
	}
	if sum != 100 {
		t.Fatalf("sum=%d", sum)
	}
}

func TestStatusReturnsActiveBlocksAndRanges(t *testing.T) {
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Tier: 1, Active: true, Summary: "one"},
			{BlockID: "b2", Tier: 1, Active: false, Summary: "two"},
		},
		LastRanges: []RangeStat{{StartRef: "m00001", EndRef: "m00002", Tokens: 5}},
	}
	report := New().Status(state, 10, testConfig())
	if len(report.ActiveBlocks) != 1 || report.ActiveBlocks[0].BlockID != "b1" {
		t.Fatalf("active=%+v", report.ActiveBlocks)
	}
	if len(report.CompressibleRanges) != 1 {
		t.Fatalf("ranges=%+v", report.CompressibleRanges)
	}
	// Returned slices must not alias state.
	report.ActiveBlocks[0].Summary = "mutated"
	if state.Blocks[0].Summary == "mutated" {
		t.Fatal("ActiveBlocks aliases state")
	}
	report.CompressibleRanges[0].Tokens = 99
	if state.LastRanges[0].Tokens == 99 {
		t.Fatal("CompressibleRanges aliases state")
	}
}

func TestSearchBlocksAndMessages(t *testing.T) {
	state := State{
		Blocks: []Block{
			{
				BlockID: "b1", Tier: 1, Active: true,
				Topic: "database choice", Summary: "We chose Postgres for transactional guarantees.",
				EffectiveMessageIDs: []string{"u1"},
			},
			{
				BlockID: "b2", Tier: 2, Active: false,
				Topic: "unrelated", Summary: "A note about frontend rendering.",
				EffectiveMessageIDs: []string{"u2"},
			},
		},
		Refs: RefMap{
			ByRaw: map[string]string{"u1": "m00001", "u2": "m00002", "u3": "m00003"},
			ByRef: map[string]string{"m00001": "u1", "m00002": "u2", "m00003": "u3"},
		},
	}
	msgs := []Message{
		{RawID: "u1", Ref: "m00001", Role: "user", ContentType: "text", Text: "old"},
		{RawID: "u3", Ref: "m00003", Role: "user", ContentType: "text", Text: "Postgres notes from the live thread"},
	}
	hits := New().Search("postgres", state, msgs)
	if len(hits) == 0 {
		t.Fatal("no hits")
	}
	foundBlock := false
	foundMessage := false
	for _, h := range hits {
		if h.BlockID == "b1" {
			foundBlock = true
			if h.Ref != "m00001" {
				t.Fatalf("block hit ref=%q", h.Ref)
			}
			if !strings.Contains(strings.ToLower(h.Snippet), "postgres") {
				t.Fatalf("snippet=%q", h.Snippet)
			}
		}
		if h.Ref == "m00003" {
			foundMessage = true
		}
		if h.Score <= 0 {
			t.Fatalf("non-positive score: %+v", h)
		}
	}
	if !foundBlock || !foundMessage {
		t.Fatalf("hits=%+v", hits)
	}
}

func TestSearchInactiveBlocksAreSearchable(t *testing.T) {
	state := State{Blocks: []Block{{
		BlockID: "b9", Tier: 1, Active: false, Topic: "archived", Summary: "the archived decision about queues",
	}}}
	hits := New().Search("queues", state, nil)
	if len(hits) != 1 || hits[0].BlockID != "b9" {
		t.Fatalf("hits=%+v", hits)
	}
}

func TestSearchLimitAndOrdering(t *testing.T) {
	state := State{}
	for i := 0; i < 15; i++ {
		state.Blocks = append(state.Blocks, Block{
			BlockID: "b" + itoa(i+1),
			Active:  true,
			Summary: strings.Repeat("needle ", i+1),
		})
	}
	hits := New().Search("needle", state, nil)
	if len(hits) > 10 {
		t.Fatalf("limit not applied: %d", len(hits))
	}
	for i := 1; i < len(hits); i++ {
		if hits[i-1].Score < hits[i].Score {
			t.Fatalf("not sorted descending: %+v", hits)
		}
	}
}

func TestSearchEmptyQuery(t *testing.T) {
	if hits := New().Search("   ", State{}, nil); hits != nil {
		t.Fatalf("hits=%+v", hits)
	}
}

func TestSearchMessageOwnedByBlock(t *testing.T) {
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Active: true, Summary: "sum", EffectiveMessageIDs: []string{"u1"},
		}},
		Refs: RefMap{ByRaw: map[string]string{"u1": "m00001"}, ByRef: map[string]string{"m00001": "u1"}},
	}
	msgs := []Message{{RawID: "u1", Ref: "m00001", Role: "user", ContentType: "text", Text: "find me"}}
	hits := New().Search("find", state, msgs)
	if len(hits) != 1 || hits[0].BlockID != "b1" {
		t.Fatalf("hits=%+v", hits)
	}
}

func TestSearchUnicodeSnippet(t *testing.T) {
	state := State{Blocks: []Block{{
		BlockID: "b1", Active: true, Summary: "前置说明 数据库选择 Postgres 事务保证 后置说明",
	}}}
	hits := New().Search("Postgres", state, nil)
	if len(hits) != 1 {
		t.Fatalf("hits=%+v", hits)
	}
	if !strings.Contains(hits[0].Snippet, "Postgres") {
		t.Fatalf("snippet=%q", hits[0].Snippet)
	}
}

func TestSearchSnippetBounded(t *testing.T) {
	state := State{Blocks: []Block{{
		BlockID: "b1", Active: true, Summary: strings.Repeat("a ", 1000) + " target " + strings.Repeat("b ", 1000),
	}}}
	hits := New().Search("target", state, nil)
	if len(hits) != 1 {
		t.Fatalf("hits=%+v", hits)
	}
	if len([]rune(hits[0].Snippet)) > 210 {
		t.Fatalf("snippet too long: %d", len([]rune(hits[0].Snippet)))
	}
}

func TestFilterMessagesVisibility(t *testing.T) {
	tests := []struct {
		name string
		in   Message
		want bool
	}{
		{"user text", testUser("u", "hello"), true},
		{"assistant text", testAssistant("a", "hello"), true},
		{"system text", testSystem("s", "hello"), true},
		{"tool result", testToolResult("r", "c", "read", "out"), true},
		{"tool call", testToolCall("c", "id", "read", "{}"), true},
		{"reasoning", testMessage("r", "assistant", "reasoning", "thinking"), true},
		{"image", testMessage("i", "user", "image", ""), true},
		{"empty content type becomes text", Message{RawID: "x", Role: "user"}, true},
		{"bad role", Message{RawID: "x", Role: "wizard", ContentType: "text", Text: "x"}, false},
		{"empty role", Message{RawID: "x", ContentType: "text", Text: "x"}, false},
		{"bad content type", Message{RawID: "x", Role: "user", ContentType: "audio", Text: "x"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := filterMessages([]Message{tt.in})
			if got := len(out) == 1; got != tt.want {
				t.Fatalf("kept=%v want %v (out=%+v)", got, tt.want, out)
			}
		})
	}
}

func TestFilterNormalizesRoleAndContentType(t *testing.T) {
	out := filterMessages([]Message{{RawID: "x", Role: " USER ", Text: "hello"}})
	if len(out) != 1 || out[0].Role != "user" || out[0].ContentType != "text" {
		t.Fatalf("out=%+v", out)
	}
}

func TestHideContextToolCalls(t *testing.T) {
	msgs := []Message{
		testUser("u1", "start"),
		testToolCall("c1", "call-compress", "compress", "{}"),
		testToolResult("r1", "call-compress", "compress", "[Compressed]"),
		testToolCall("c2", "call-search", "search", "{}"),
		testToolResult("r2", "call-search", "search", "hits"),
		testToolCall("c3", "call-status", "status", "{}"),
		testToolResult("r3", "call-status", "status", "report"),
		testToolCall("c4", "call-decompress", "decompress", "{}"),
		testToolResult("r4", "call-decompress", "decompress", "restored"),
		testToolCall("c5", "call-read", "read", "{}"),
		testToolResult("r5", "call-read", "read", "body"),
		testUser("u2", "end"),
	}
	out := hideContextToolCalls(msgs)
	for _, raw := range []string{"c1", "r1", "c2", "r2", "c3", "r3", "c4", "r4"} {
		if _, ok := findMessage(out, raw); ok {
			t.Fatalf("context tool message %q survived: %+v", raw, out)
		}
	}
	if _, ok := findMessage(out, "c5"); !ok {
		t.Fatal("non-context tool call was hidden")
	}
	if _, ok := findMessage(out, "r5"); !ok {
		t.Fatal("non-context tool result was hidden")
	}
}

func TestHideContextToolCallsMCPNames(t *testing.T) {
	msgs := []Message{
		testToolCall("c1", "call-1", "mcp__relay__compress", "{}"),
		testToolResult("r1", "call-1", "mcp__relay__compress", "ok"),
	}
	out := hideContextToolCalls(msgs)
	if len(out) != 0 {
		t.Fatalf("MCP context tools not hidden: %+v", out)
	}
}

func TestHideContextToolCallsResultWithoutCall(t *testing.T) {
	msgs := []Message{
		testToolResult("r1", "orphan", "status", "report"),
		testAssistant("a1", "answer"),
	}
	out := hideContextToolCalls(msgs)
	if len(out) != 1 || out[0].RawID != "a1" {
		t.Fatalf("out=%+v", out)
	}
}

func TestStatusFallbackCompressibleRangesFromBlocks(t *testing.T) {
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Active: true, Summary: "summary text",
			EffectiveMessageIDs: []string{"u1", "a1"},
		}},
		Refs: RefMap{
			ByRaw: map[string]string{"u1": "m00001", "a1": "m00002"},
			ByRef: map[string]string{"m00001": "u1", "m00002": "a1"},
		},
	}
	report := New().Status(state, 100, testConfig())
	if len(report.CompressibleRanges) != 1 {
		t.Fatalf("ranges=%+v", report.CompressibleRanges)
	}
	r := report.CompressibleRanges[0]
	if r.StartRef != "m00001" || r.EndRef != "m00002" || r.Messages != 2 || r.Tokens <= 0 {
		t.Fatalf("range=%+v", r)
	}
}
