package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

// Ports the behavioural assertions of kernel/tests/hide-consumed-stub.test.ts and
// kernel/tests/hide-consumed-mcp.test.ts. Exact per-case results are pinned by
// testdata/hide_consumed.json.

func hideTestBlock(overrides func(*CompressionBlock)) *CompressionBlock {
	block := newTestBlock("b1")
	overrides(block)
	return block
}

func hideTestCall(text string, toolCallID string) CoreMessage {
	return CoreMessage{
		ID:          "mc1",
		Role:        RoleAssistant,
		ContentType: ContentTypeToolCall,
		ToolName:    ptr(CompressToolName),
		ToolCallID:  &toolCallID,
		Text:        &text,
	}
}

func hideTestResult(toolCallID string) CoreMessage {
	text := "ok"
	return CoreMessage{
		ID:          "mr1",
		Role:        RoleTool,
		ContentType: ContentTypeToolResult,
		ToolCallID:  &toolCallID,
		Text:        &text,
	}
}

func TestHideConsumedStubsLongLiveSummaries(t *testing.T) {
	longSummary := strings.Repeat("x", 5000)
	args, err := json.Marshal(map[string]any{
		"content": []any{
			map[string]any{"startId": "m00001", "endId": "m00050", "topic": "T", "summary": longSummary},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{hideTestBlock(func(block *CompressionBlock) {
		block.CompressCallID = ptr("call1")
		block.StartRef = ptr("m00001")
		block.EndRef = ptr("m00050")
	})}
	result := HideConsumedCompressCalls(state, []CoreMessage{hideTestCall(string(args), "call1")}, nil)
	if len(result.Messages) != 1 || result.Hidden != 0 {
		t.Fatalf("result = %#v", result)
	}
	var parsed struct {
		Content []struct {
			StartID string `json:"startId"`
			Topic   string `json:"topic"`
			Summary string `json:"summary"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(*result.Messages[0].Text), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Content) != 1 {
		t.Fatalf("content = %#v", parsed.Content)
	}
	summary := parsed.Content[0].Summary
	if utf16Units(summary) != summaryStubChars || !strings.HasSuffix(summary, "…") || !strings.HasPrefix(summary, "xxxx") {
		t.Fatalf("stubbed summary = %q (units %d)", summary, utf16Units(summary))
	}
	if parsed.Content[0].Topic != "T" || parsed.Content[0].StartID != "m00001" {
		t.Fatalf("other fields lost: %#v", parsed.Content[0])
	}
}

func TestHideConsumedLeavesShortSummariesByteIdentical(t *testing.T) {
	text := `{"content":[{"startId":"m00001","endId":"m00050","summary":"short"}]}`
	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{hideTestBlock(func(block *CompressionBlock) {
		block.CompressCallID = ptr("call1")
		block.StartRef = ptr("m00001")
		block.EndRef = ptr("m00050")
	})}
	result := HideConsumedCompressCalls(state, []CoreMessage{hideTestCall(text, "call1")}, nil)
	if len(result.Messages) != 1 || result.Messages[0].Text == nil || *result.Messages[0].Text != text {
		t.Fatalf("text changed: %#v", result.Messages)
	}
}

func TestHideConsumedKeptOrphanLongSummaryIsStubbed(t *testing.T) {
	text := `{"content":[{"startId":"m00001","endId":"m00050","summary":"` + strings.Repeat("y", 4000) + `"}]}`
	result := HideConsumedCompressCalls(CreateInitialState(), []CoreMessage{hideTestCall(text, "orphan")}, nil)
	if len(result.Messages) != 1 {
		t.Fatalf("orphan pair must stay visible: %#v", result)
	}
	var parsed struct {
		Content []struct {
			Summary string `json:"summary"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(*result.Messages[0].Text), &parsed); err != nil {
		t.Fatal(err)
	}
	if utf16Units(parsed.Content[0].Summary) != summaryStubChars {
		t.Fatalf("summary length = %d", utf16Units(parsed.Content[0].Summary))
	}
}

func TestHideConsumedStringifiedContentKeepsShape(t *testing.T) {
	inner, err := json.Marshal([]any{
		map[string]any{"startId": "m1", "endId": "m2", "summary": strings.Repeat("x", 300)},
		map[string]any{"startId": "m3", "endId": "m4", "summary": strings.Repeat("y", 300)},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := json.Marshal(map[string]any{"content": string(inner)})
	if err != nil {
		t.Fatal(err)
	}
	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{
		hideTestBlock(func(block *CompressionBlock) {
			block.CompressCallID = ptr("call-str")
			block.StartRef = ptr("m1")
			block.EndRef = ptr("m2")
		}),
		func() *CompressionBlock {
			block := newTestBlock("b2")
			block.Active = false
			block.CompressCallID = ptr("call-str")
			block.StartRef = ptr("m3")
			block.EndRef = ptr("m4")
			return block
		}(),
	}
	result := HideConsumedCompressCalls(state, []CoreMessage{hideTestCall(string(text), "call-str")}, nil)
	if len(result.Messages) != 1 {
		t.Fatalf("live call kept: %#v", result)
	}
	var parsed struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(*result.Messages[0].Text), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Content == "" {
		t.Fatal("stringified content shape lost")
	}
	var entries []struct {
		StartID string `json:"startId"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(parsed.Content), &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].StartID != "m1" || utf16Units(entries[0].Summary) != summaryStubChars {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestHideConsumedInactivePairAndCounts(t *testing.T) {
	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{hideTestBlock(func(block *CompressionBlock) {
		block.CompressCallID = ptr("dead")
		block.Active = false
	})}
	result := HideConsumedCompressCalls(state, []CoreMessage{
		hideTestCall(`{"content":[{"startId":"m1","endId":"m2","summary":"s"}]}`, "dead"),
		hideTestResult("dead"),
	}, nil)
	if result.Hidden != 2 || len(result.Messages) != 0 {
		t.Fatalf("inactive pair = %#v", result)
	}
}

func TestHideConsumedMCPPredicate(t *testing.T) {
	isMCP := func(name string) bool {
		return name == CompressToolName || name == "mcp__bili__compress"
	}
	text := `{"content":[{"startId":"m1","endId":"m2","summary":"s"}]}`
	call := hideTestCall(text, "tool1")
	call.ToolName = ptr("mcp__bili__compress")

	state := CreateInitialState()
	state.Blocks = []*CompressionBlock{hideTestBlock(func(block *CompressionBlock) {
		block.CompressCallID = ptr("tool1")
		block.Active = false
	})}
	withPredicate := HideConsumedCompressCalls(state, []CoreMessage{call, hideTestResult("tool1")}, isMCP)
	if withPredicate.Hidden != 2 {
		t.Fatalf("mcp inactive pair = %#v", withPredicate)
	}
	withoutPredicate := HideConsumedCompressCalls(state, []CoreMessage{call, hideTestResult("tool1")}, nil)
	if withoutPredicate.Hidden != 0 || len(withoutPredicate.Messages) != 2 {
		t.Fatalf("default predicate must leave foreign names untouched: %#v", withoutPredicate)
	}
}

func TestRefNumVariants(t *testing.T) {
	cases := []struct {
		ref  *string
		want *int
	}{
		{nil, nil},
		{ptr(""), nil},
		{ptr(BlockedRef), nil},
		{ptr("m00012"), ptr(12)},
		{ptr("b5"), ptr(5)},
		{ptr("mX9"), ptr(9)},
		{ptr("abc"), ptr(0)},
	}
	for _, test := range cases {
		got := RefNum(test.ref)
		if test.want == nil {
			if got != nil {
				t.Fatalf("RefNum(%v) = %d, want nil", test.ref, *got)
			}
			continue
		}
		if got == nil || *got != *test.want {
			t.Fatalf("RefNum(%v) = %v, want %d", derefString(test.ref), got, *test.want)
		}
	}
}
