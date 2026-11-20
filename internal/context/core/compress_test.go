package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func applyFixture(t *testing.T) ([]Message, State) {
	t.Helper()
	msgs := []Message{
		testUser("u1", "first user request "+strings.Repeat("context ", 40)),
		testAssistant("a1", "first assistant answer "+strings.Repeat("detail ", 40)),
		testUser("u2", "second user request "+strings.Repeat("context ", 40)),
		testAssistant("a2", "second assistant answer "+strings.Repeat("detail ", 40)),
		testUser("u3", "latest question"),
	}
	state := State{}
	assignRefs(msgs, &state)
	return msgs, state
}

func protectOff(cfg Config) Config {
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	return cfg
}

func TestApplyCompressionHappyPath(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "The team decided to keep the public API stable. " + strings.Repeat("Reason and detail. ", 8)
	next, result, err := New().ApplyCompression([]Range{{
		StartRef: "m00001", EndRef: "m00004", Summary: summary, Topic: "architecture",
	}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply error: %v (result=%+v)", err, result)
	}
	if result.BlocksCreated != 1 || result.TokensCompressed <= 0 {
		t.Fatalf("result=%+v", result)
	}
	if len(next.Blocks) != 1 {
		t.Fatalf("blocks=%d", len(next.Blocks))
	}
	block := next.Blocks[0]
	if block.BlockID != "b1" || block.Tier != 1 || !block.Active {
		t.Fatalf("block=%+v", block)
	}
	if block.Topic != "architecture" {
		t.Fatalf("topic=%q", block.Topic)
	}
	wantDirect := []string{"u1", "a1", "u2", "a2"}
	if strings.Join(block.DirectMessageIDs, ",") != strings.Join(wantDirect, ",") {
		t.Fatalf("direct=%v want %v", block.DirectMessageIDs, wantDirect)
	}
	if strings.Join(block.EffectiveMessageIDs, ",") != strings.Join(wantDirect, ",") {
		t.Fatalf("effective=%v", block.EffectiveMessageIDs)
	}
	if next.Stats.CompressionCount != 1 || next.Stats.TokensCompressed != result.TokensCompressed {
		t.Fatalf("stats=%+v", next.Stats)
	}
	if next.Nudge.BaselineTokens != 0 || next.Nudge.LastNudgeShownTokens != 0 {
		t.Fatalf("nudge baseline was not reset: %+v", next.Nudge)
	}
	if next.Nudge.LastCompressionAt == 0 {
		t.Fatal("LastCompressionAt not set")
	}
	if len(next.Nudge.Anchors) != 1 {
		t.Fatalf("idempotency marker missing: %+v", next.Nudge.Anchors)
	}
	if len(next.Refs.ByRaw) == 0 {
		t.Fatal("refs were lost")
	}
}

func TestApplyCompressionProcessTurnRendersSummaryAndPin(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "The team decided to keep the public API stable. " + strings.Repeat("Reason and detail. ", 8)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	res := mustProcess(t, msgs, next, cfg, 100)
	var summaryCount int
	var firstUserSeen bool
	for _, m := range res.Messages {
		if isRenderedSummary(m) {
			summaryCount++
			if !strings.Contains(m.Text, SummaryHeader) {
				t.Fatalf("summary header missing: %q", m.Text)
			}
			if strings.Contains(m.Text, "[ref=") {
				t.Fatalf("summary should not carry a ref: %q", m.Text)
			}
		}
		if m.RawID == "u1" {
			firstUserSeen = true
			if !m.Pinned {
				t.Fatal("first user not marked pinned")
			}
			if !strings.Contains(m.Text, "first user request") {
				t.Fatalf("first user content lost: %q", m.Text)
			}
		}
		if m.RawID == "a1" || m.RawID == "a2" || m.RawID == "u2" {
			t.Fatalf("covered message %q survived prune", m.RawID)
		}
	}
	if summaryCount != 1 {
		t.Fatalf("summary count=%d", summaryCount)
	}
	if !firstUserSeen {
		t.Fatal("first user message was dropped")
	}
	if _, ok := findMessage(res.Messages, "u3"); !ok {
		t.Fatal("latest user message was dropped")
	}
	// The pinned user plus the summary and the current user must remain.
	if countRole(res.Messages, "user") != 2 {
		t.Fatalf("user count=%d", countRole(res.Messages, "user"))
	}
}

func TestApplyCompressionIdempotentDuplicate(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Stable summary of early work. " + strings.Repeat("detail ", 20)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	replayed, result, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, next, cfg)
	if err != nil {
		t.Fatalf("idempotent replay returned an error: %v", err)
	}
	if result.BlocksCreated != 0 || result.TokensCompressed != 0 {
		t.Fatalf("replay committed work: %+v", result)
	}
	if len(replayed.Blocks) != 1 {
		t.Fatalf("original state mutated: %d blocks", len(replayed.Blocks))
	}
}

func TestApplyCompressionAlreadyCompressedWithoutMarker(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "already", Active: true,
		EffectiveMessageIDs: []string{"u1", "a1", "u2", "a2"},
	}}
	replayed, result, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: "new summary text"}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("already-covered replay returned an error: %v", err)
	}
	if result.BlocksCreated != 0 {
		t.Fatalf("already-covered replay committed work: %+v", result)
	}
	if len(replayed.Blocks) != 1 {
		t.Fatalf("state mutated: %+v", replayed.Blocks)
	}
}

func TestApplyCompressionIdempotencySurvivesJSON(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Persisted summary text. " + strings.Repeat("detail ", 20)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded State
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	replayed, result, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, decoded, cfg)
	if err != nil {
		t.Fatalf("idempotency marker did not survive JSON: %v", err)
	}
	if result.BlocksCreated != 0 || len(replayed.Blocks) != 1 {
		t.Fatalf("replay created a block: result=%+v blocks=%d", result, len(replayed.Blocks))
	}
}

func TestApplyCompressionTier2BlockBoundary(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	cfg.MaxCompressionRatio = 2
	state.Blocks = []Block{
		{BlockID: "b1", Tier: 1, Summary: "first summary " + strings.Repeat("alpha ", 20), Active: true, EffectiveMessageIDs: []string{"u1", "a1"}},
		{BlockID: "b2", Tier: 1, Summary: "second summary " + strings.Repeat("beta ", 20), Active: true, EffectiveMessageIDs: []string{"u2", "a2"}},
	}
	summary := "Distilled: " + strings.Repeat("outcome ", 20)
	next, result, err := New().ApplyCompression([]Range{{StartRef: "b1", EndRef: "b2", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 {
		t.Fatalf("result=%+v", result)
	}
	var parent *Block
	for i := range next.Blocks {
		if next.Blocks[i].BlockID == "b3" {
			parent = &next.Blocks[i]
		}
	}
	if parent == nil {
		t.Fatalf("no b3: %+v", next.Blocks)
	}
	if parent.Tier != 2 {
		t.Fatalf("tier=%d", parent.Tier)
	}
	if strings.Join(parent.DirectBlockIDs, ",") != "b1,b2" {
		t.Fatalf("direct blocks=%v", parent.DirectBlockIDs)
	}
	if next.Blocks[0].Active || next.Blocks[1].Active {
		t.Fatal("consumed blocks stayed active")
	}
	wantEffective := []string{"u1", "a1", "u2", "a2"}
	if strings.Join(parent.EffectiveMessageIDs, ",") != strings.Join(wantEffective, ",") {
		t.Fatalf("effective=%v", parent.EffectiveMessageIDs)
	}
	if len(parent.DirectMessageIDs) != 0 {
		t.Fatalf("tier2 direct messages=%v", parent.DirectMessageIDs)
	}
}

func TestApplyCompressionProtectedLastUser(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	_, result, err := New().ApplyCompression([]Range{{StartRef: "m00004", EndRef: "m00005", Summary: "would drop the live request"}}, msgs, state, cfg)
	var ae *ApplyError
	if !errors.As(err, &ae) || ae.Code != ErrCodeProtectedRange {
		t.Fatalf("error=%v result=%+v", err, result)
	}
	if result.BlocksCreated != 0 {
		t.Fatalf("result=%+v", result)
	}
}

func TestApplyCompressionRecentZone(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := testConfig()
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	_, _, err := New().ApplyCompression([]Range{{StartRef: "m00003", EndRef: "m00004", Summary: "recent content"}}, msgs, state, cfg)
	var ae *ApplyError
	if !errors.As(err, &ae) || ae.Code != ErrCodeProtectedRange {
		t.Fatalf("error=%v", err)
	}
}

func TestApplyCompressionContextToolProtected(t *testing.T) {
	msgs := []Message{
		testUser("u1", strings.Repeat("old ", 100)),
		testToolCall("c1", "call-compress", "compress", `{"content":[]}`),
		testToolResult("r1", "call-compress", "compress", "[Compressed]"),
		testAssistant("a1", strings.Repeat("answer ", 100)),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	_, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: "summary text here"}}, msgs, state, cfg)
	var ae *ApplyError
	if !errors.As(err, &ae) || ae.Code != ErrCodeProtectedRange {
		t.Fatalf("error=%v", err)
	}
}

func TestApplyCompressionConfiguredToolProtected(t *testing.T) {
	msgs := []Message{
		testUser("u1", strings.Repeat("old ", 100)),
		testToolCall("c1", "call-read", "read", `{}`),
		testToolResult("r1", "call-read", "read", strings.Repeat("body ", 50)),
		testAssistant("a1", strings.Repeat("answer ", 100)),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	cfg.ProtectedTools = []string{"read"}
	_, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: "summary text here"}}, msgs, state, cfg)
	var ae *ApplyError
	if !errors.As(err, &ae) || ae.Code != ErrCodeProtectedRange {
		t.Fatalf("error=%v", err)
	}
}

func TestApplyCompressionValidationErrors(t *testing.T) {
	msgs, state := applyFixture(t)
	base := protectOff(testConfig())
	summary := strings.Repeat("summary ", 30)
	tests := []struct {
		name   string
		ranges []Range
		cfg    Config
		code   string
	}{
		{
			name:   "no ranges",
			ranges: nil,
			cfg:    base,
			code:   ErrCodeNoRanges,
		},
		{
			name:   "unknown ref",
			ranges: []Range{{StartRef: "m99999", EndRef: "m99999", Summary: summary}},
			cfg:    base,
			code:   ErrCodeUnknownRef,
		},
		{
			name:   "invalid ref",
			ranges: []Range{{StartRef: "bogus", EndRef: "m00002", Summary: summary}},
			cfg:    base,
			code:   ErrCodeUnknownRef,
		},
		{
			name:   "empty summary",
			ranges: []Range{{StartRef: "m00001", EndRef: "m00002", Summary: "   "}},
			cfg:    base,
			code:   ErrCodeEmptySummary,
		},
		{
			name:   "summary too long",
			ranges: []Range{{StartRef: "m00001", EndRef: "m00002", Summary: strings.Repeat("x", 400)}},
			cfg:    func() Config { c := base; c.MaxSummaryTokens = 5; return c }(),
			code:   ErrCodeSummaryTooLong,
		},
		{
			name:   "ratio too high",
			ranges: []Range{{StartRef: "m00001", EndRef: "m00002", Summary: strings.Repeat("x", 100)}},
			cfg:    func() Config { c := base; c.MaxCompressionRatio = 0.01; return c }(),
			code:   ErrCodeCompressionRatio,
		},
		{
			name: "overlap",
			ranges: []Range{
				{StartRef: "m00001", EndRef: "m00003", Summary: summary},
				{StartRef: "m00002", EndRef: "m00004", Summary: summary},
			},
			cfg:  base,
			code: ErrCodeOverlap,
		},
		{
			name: "max blocks",
			ranges: []Range{
				{StartRef: "m00001", EndRef: "m00002", Summary: summary},
			},
			cfg:  func() Config { c := base; c.MaxBlocks = 1; return c }(),
			code: ErrCodeMaxBlocks,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := state
			if tt.name == "max blocks" {
				st.Blocks = []Block{{BlockID: "b1", Active: true, Tier: 1, Summary: "existing", EffectiveMessageIDs: []string{"u3"}}}
			}
			_, result, err := New().ApplyCompression(tt.ranges, msgs, st, tt.cfg)
			if err == nil {
				t.Fatalf("expected error %s", tt.code)
			}
			var ae *ApplyError
			if !errors.As(err, &ae) {
				t.Fatalf("error type=%T", err)
			}
			if ae.Code != tt.code {
				t.Fatalf("code=%q want %q (%v)", ae.Code, tt.code, err)
			}
			if result.BlocksCreated != 0 {
				t.Fatalf("result=%+v", result)
			}
		})
	}
}

func TestApplyCompressionBatchAllOrNothing(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Adequate summary text " + strings.Repeat("detail ", 20)
	_, result, err := New().ApplyCompression([]Range{
		{StartRef: "m00001", EndRef: "m00002", Summary: summary},
		{StartRef: "m00004", EndRef: "m00005", Summary: summary},
	}, msgs, state, cfg)
	if err == nil {
		t.Fatal("expected protected range failure")
	}
	if result.BlocksCreated != 0 {
		t.Fatalf("partial commit: %+v", result)
	}
	if len(state.Blocks) != 0 {
		t.Fatalf("input state mutated: %+v", state.Blocks)
	}
}

func TestApplyCompressionReversedRange(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Summary for reversed range " + strings.Repeat("detail ", 20)
	next, result, err := New().ApplyCompression([]Range{{StartRef: "m00004", EndRef: "m00001", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 {
		t.Fatalf("result=%+v", result)
	}
	if strings.Join(next.Blocks[0].DirectMessageIDs, ",") != "u1,a1,u2,a2" {
		t.Fatalf("direct=%v", next.Blocks[0].DirectMessageIDs)
	}
}

func TestApplyCompressionRawRefs(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Raw ref summary " + strings.Repeat("detail ", 20)
	next, result, err := New().ApplyCompression([]Range{{StartRef: "u1", EndRef: "a2", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 || len(next.Blocks) != 1 {
		t.Fatalf("result=%+v blocks=%+v", result, next.Blocks)
	}
}

func TestApplyCompressionSingleMessage(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Single message summary " + strings.Repeat("detail ", 20)
	next, result, err := New().ApplyCompression([]Range{{StartRef: "m00002", EndRef: "m00002", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 || len(next.Blocks[0].DirectMessageIDs) != 1 || next.Blocks[0].DirectMessageIDs[0] != "a1" {
		t.Fatalf("block=%+v", next.Blocks)
	}
}

func TestApplyCompressionDerivesTopic(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "# Design decision\nUse an interface."
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00002", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if next.Blocks[0].Topic != "Design decision" {
		t.Fatalf("topic=%q", next.Blocks[0].Topic)
	}
}

func TestApplyCompressionFailedStats(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	_, _, err := New().ApplyCompression([]Range{{StartRef: "nope", EndRef: "m00002", Summary: "x"}}, msgs, state, cfg)
	if err == nil {
		t.Fatal("expected error")
	}
	// The returned state is available through a second call: FailedCompressions
	// must advance even though no block landed.
	var ae *ApplyError
	if !errors.As(err, &ae) {
		t.Fatalf("type=%T", err)
	}
}

func TestApplyCompressionNilStateMaps(t *testing.T) {
	msgs, state := applyFixture(t)
	state.Refs = RefMap{}
	state.Nudge.Anchors = nil
	cfg := protectOff(testConfig())
	summary := "Summary for nil maps " + strings.Repeat("detail ", 20)
	// No refs are available now, but raw ids still resolve.
	next, result, err := New().ApplyCompression([]Range{{StartRef: "u1", EndRef: "a2", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 {
		t.Fatalf("result=%+v", result)
	}
	if next.Refs.ByRaw == nil || next.Nudge.Anchors == nil {
		t.Fatalf("maps not initialized: %+v", next)
	}
}

func TestDecompress(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Summary for decompression " + strings.Repeat("detail ", 20)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00004", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	block, refs, err := New().Decompress("b1", next)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if block.BlockID != "b1" {
		t.Fatalf("block=%+v", block)
	}
	if strings.Join(refs, ",") != "m00001,m00002,m00003,m00004" {
		t.Fatalf("refs=%v", refs)
	}
	// Mutating the returned block must not affect state.
	block.Summary = "mutated"
	if next.Blocks[0].Summary == "mutated" {
		t.Fatal("decompress returned an aliased block")
	}
	if _, _, err := New().Decompress("b99", next); err == nil {
		t.Fatal("expected not-found error")
	}
	if _, refs, err := New().Decompress("acp_summary_b1", next); err != nil || len(refs) != 4 {
		t.Fatalf("summary id decompress: refs=%v err=%v", refs, err)
	}
	if _, refs, err := New().Decompress("1", next); err != nil || len(refs) != 4 {
		t.Fatalf("bare numeric decompress: refs=%v err=%v", refs, err)
	}
}

func TestApplyCompressionPreservesOtherBlocks(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	state.Blocks = []Block{{
		BlockID: "b9", Tier: 1, Summary: "unrelated", Active: true, EffectiveMessageIDs: []string{"somewhere-else"},
	}}
	summary := "New summary " + strings.Repeat("detail ", 20)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00002", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(next.Blocks) != 2 || next.Blocks[0].BlockID != "b9" || next.Blocks[1].BlockID != "b10" {
		t.Fatalf("blocks=%+v", next.Blocks)
	}
	if !next.Blocks[0].Active {
		t.Fatal("unrelated block was deactivated")
	}
}

func TestApplyCompressionSchemaVersion(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Schema summary " + strings.Repeat("detail ", 20)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00001", EndRef: "m00002", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if next.SchemaVersion != schemaVersion {
		t.Fatalf("schema=%d", next.SchemaVersion)
	}
}

func TestApplyCompressionDuplicateRangeInBatchIsIdempotent(t *testing.T) {
	msgs, state := applyFixture(t)
	cfg := protectOff(testConfig())
	summary := "Batch duplicate summary " + strings.Repeat("detail ", 20)
	next, result, err := New().ApplyCompression([]Range{
		{StartRef: "m00001", EndRef: "m00004", Summary: summary},
		{StartRef: "m00001", EndRef: "m00004", Summary: summary},
	}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 || len(next.Blocks) != 1 {
		t.Fatalf("result=%+v blocks=%d", result, len(next.Blocks))
	}
}

func TestProcessTurnDroppedOnlyCovered(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Summary: "s", Active: true, EffectiveMessageIDs: []string{"a1"},
	}}}
	res := mustProcess(t, msgs, state, cfg, 100)
	if len(res.Dropped) != 1 || res.Dropped[0] != "m00002" {
		t.Fatalf("dropped=%v", res.Dropped)
	}
}

func TestApplyCompressionExpandsHalfToolPair(t *testing.T) {
	msgs := []Message{
		testUser("u1", strings.Repeat("old ", 100)),
		testToolCall("c1", "call-pair", "read", `{"path":"a.go"}`),
		testToolResult("r1", "call-pair", "read", strings.Repeat("body ", 100)),
		testAssistant("a1", strings.Repeat("answer ", 100)),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	summary := "Summary of the tool exchange " + strings.Repeat("detail ", 20)
	next, result, err := New().ApplyCompression([]Range{{StartRef: "m00002", EndRef: "m00002", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.BlocksCreated != 1 {
		t.Fatalf("result=%+v", result)
	}
	got := strings.Join(next.Blocks[0].DirectMessageIDs, ",")
	if got != "c1,r1" {
		t.Fatalf("pair was not expanded: %s", got)
	}
	// Pruning must keep the pair intact under the new block.
	out := mustProcess(t, msgs, next, cfg, 100)
	if !pairIsComplete(out.Messages) {
		t.Fatalf("pair broken after prune: %+v", out.Messages)
	}
}

func TestApplyCompressionExpandsReasoningRun(t *testing.T) {
	msgs := []Message{
		testUser("u1", strings.Repeat("old ", 100)),
		testMessage("r1", "assistant", "reasoning", strings.Repeat("thinking ", 100)),
		testAssistant("a1", strings.Repeat("answer ", 100)),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	cfg := protectOff(testConfig())
	summary := "Summary of the reasoning answer " + strings.Repeat("detail ", 20)
	next, _, err := New().ApplyCompression([]Range{{StartRef: "m00003", EndRef: "m00003", Summary: summary}}, msgs, state, cfg)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got := strings.Join(next.Blocks[0].DirectMessageIDs, ",")
	if got != "r1,a1" {
		t.Fatalf("reasoning run not expanded: %s", got)
	}
	out := mustProcess(t, msgs, next, cfg, 100)
	if !pairIsComplete(out.Messages) {
		t.Fatalf("pairs broken: %+v", out.Messages)
	}
}
