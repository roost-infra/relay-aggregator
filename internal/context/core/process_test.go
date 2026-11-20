package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestProcessTurnFullPipeline(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100000
	cfg.FillFloorPct = 0.4
	// Tiny synthetic text: keep the growth step at one token so the first-sight
	// mass rule can arm on the 177-token range.
	cfg.GrowthFloorTokens = 1
	cfg.GrowthEffectiveFloor = 0
	cfg.MinGrowthFloorTokens = 0
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	msgs := []Message{
		testUser("u1", "first request "+strings.Repeat("old ", 100)),
		testAssistant("a1", "answer "+strings.Repeat("detail ", 100)),
		testToolCall("c1", "call-compress", "compress", `{"content":[]}`),
		testToolResult("r1", "call-compress", "compress", "[Compressed]"),
		testUser("u2", "latest request"),
	}
	res := mustProcess(t, msgs, State{}, cfg, 50000)
	if res.Nudge == nil {
		t.Fatal("nudge decision missing")
	}
	if !res.Nudge.ShouldInject {
		t.Fatalf("nudge should inject: %+v", res.Nudge)
	}
	for _, raw := range []string{"c1", "r1"} {
		if _, ok := findMessage(res.Messages, raw); ok {
			t.Fatalf("context tool message %q was not hidden", raw)
		}
	}
	if _, ok := findMessage(res.Messages, "u1"); !ok {
		t.Fatal("first user dropped")
	}
	if _, ok := findMessage(res.Messages, "u2"); !ok {
		t.Fatal("last user dropped")
	}
	if len(res.State.LastComposition) != 5 {
		t.Fatalf("composition=%v", res.State.LastComposition)
	}
	if len(res.State.LastRanges) == 0 {
		t.Fatal("compressible ranges not snapshotted")
	}
	// The first user gets the first ref, and non-assistant messages are tagged.
	if res.Messages[0].Ref != "m00001" {
		t.Fatalf("first ref=%q", res.Messages[0].Ref)
	}
	for _, m := range res.Messages {
		if m.Role == "assistant" {
			continue
		}
		if !strings.HasPrefix(m.Text, "[ref="+m.Ref+"]") {
			t.Fatalf("missing ref tag on %+v", m)
		}
	}
}

func TestProcessTurnDisabledIsConservative(t *testing.T) {
	cfg := testConfig()
	cfg.Enabled = false
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "existing summary", Active: true,
			EffectiveMessageIDs: []string{"u1", "a1"},
		}},
	}
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	res := mustProcess(t, msgs, state, cfg, 100000)
	if res.Nudge != nil {
		t.Fatal("disabled pipeline returned a nudge")
	}
	if len(res.Messages) != 3 {
		t.Fatalf("disabled pipeline altered messages: %+v", res.Messages)
	}
	if len(res.State.Blocks) != 1 || !res.State.Blocks[0].Active {
		t.Fatalf("disabled pipeline altered blocks: %+v", res.State.Blocks)
	}
	if res.Messages[0].Ref != "" {
		t.Fatalf("disabled pipeline assigned a ref: %q", res.Messages[0].Ref)
	}
	if res.Messages[0].Text != "first" {
		t.Fatalf("disabled pipeline rewrote text: %q", res.Messages[0].Text)
	}
}

func TestProcessTurnFiltersInvalidRoles(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "first"),
		{RawID: "bad", Role: "wizard", ContentType: "text", Text: "drop me"},
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	res := mustProcess(t, msgs, State{}, cfg, 10)
	if _, ok := findMessage(res.Messages, "bad"); ok {
		t.Fatalf("invalid role survived: %+v", res.Messages)
	}
}

func TestProcessTurnDeterministic(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "hello"),
		testAssistant("a1", "hi"),
		testUser("u2", "bye"),
	}
	a := mustProcess(t, msgs, State{}, cfg, 100)
	b := mustProcess(t, msgs, State{}, cfg, 100)
	if mustJSON(t, a) != mustJSON(t, b) {
		t.Fatalf("non-deterministic process turn:\n%s\n%s", mustJSON(t, a), mustJSON(t, b))
	}
}

func TestProcessTurnRepeatedIsStable(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "hello"),
		testAssistant("a1", "hi"),
		testUser("u2", "bye"),
	}
	res := mustProcess(t, msgs, State{}, cfg, 100)
	for i := 0; i < 3; i++ {
		res2 := mustProcess(t, res.Messages, res.State, cfg, 100)
		if len(res2.Messages) != len(res.Messages) {
			t.Fatalf("message count changed on pass %d: %d -> %d", i, len(res.Messages), len(res2.Messages))
		}
		for j := range res2.Messages {
			if res2.Messages[j].Text != res.Messages[j].Text {
				t.Fatalf("text changed on pass %d at %d:\n%s\n%s", i, j, res.Messages[j].Text, res2.Messages[j].Text)
			}
		}
	}
}

func TestProcessTurnExistingBlockAndNewMessages(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "follow up"),
		testAssistant("a2", "more"),
		testUser("u3", "new question"),
	}
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Summary: "old summary", Active: true,
		DirectMessageIDs: []string{"a1"}, EffectiveMessageIDs: []string{"u1", "a1"},
	}}}
	res := mustProcess(t, msgs, state, cfg, 100)
	summaryCount := 0
	for _, m := range res.Messages {
		if isRenderedSummary(m) {
			summaryCount++
		}
	}
	if summaryCount != 1 {
		t.Fatalf("summary count=%d: %+v", summaryCount, res.Messages)
	}
	if _, ok := findMessage(res.Messages, "u1"); !ok {
		t.Fatal("first user pin lost")
	}
	for _, raw := range []string{"u2", "a2", "u3"} {
		if _, ok := findMessage(res.Messages, raw); !ok {
			t.Fatalf("new message %q missing", raw)
		}
	}
}

func TestProcessTurnStateJSONRoundTrip(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "hello"),
		testAssistant("a1", "hi"),
		testUser("u2", "bye"),
	}
	res := mustProcess(t, msgs, State{}, cfg, 100)
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded ProcessResult
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(res.State, decoded.State) {
		t.Fatalf("state changed by JSON round trip")
	}
	if len(decoded.Messages) != len(res.Messages) {
		t.Fatalf("messages changed")
	}
}

func TestProcessTurnMalformedInputDoesNotPanic(t *testing.T) {
	cases := []struct {
		name     string
		messages []Message
		state    State
		cfg      Config
	}{
		{"nil", nil, State{}, testConfig()},
		{"empty role", []Message{{RawID: "x", Text: "text"}}, State{}, testConfig()},
		{"bad content type", []Message{{RawID: "x", Role: "user", ContentType: "??", Text: "text"}}, State{}, testConfig()},
		{"nil maps", []Message{testUser("u1", "hi")}, State{}, testConfig()},
		{"self consumed block", []Message{testUser("u1", "hi")}, State{Blocks: []Block{{
			BlockID: "b1", Active: true, DirectBlockIDs: []string{"b1"},
		}}}, testConfig()},
		{"weird block id", []Message{testUser("u1", "hi")}, State{Blocks: []Block{{
			BlockID: "not-a-block", Active: true, EffectiveMessageIDs: []string{"u1"}, Summary: "s",
		}}}, testConfig()},
		{"negative config", []Message{testUser("u1", "hi")}, State{}, Config{Enabled: true, ContextWindow: -1, FillFloorPct: -2}},
		{"huge token count", []Message{testUser("u1", "hi")}, State{}, testConfig()},
		{"block with empty summary", []Message{testUser("u1", "hi")}, State{Blocks: []Block{{
			BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"u1"},
		}}}, testConfig()},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			tokens := int64(10)
			if tt.name == "huge token count" {
				tokens = 1 << 40
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("panicked: %v", r)
					}
				}()
				_ = New().ProcessTurn(tt.messages, tt.state, tt.cfg, tokens)
			}()
		})
	}
}

func TestProcessTurnSummaryContentAndNoRef(t *testing.T) {
	cfg := testConfig()
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Topic: "history", Summary: "summary body", Active: true,
		EffectiveMessageIDs: []string{"u1", "a1"},
	}}}
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	res := mustProcess(t, msgs, state, cfg, 100)
	var summary Message
	for _, m := range res.Messages {
		if isRenderedSummary(m) {
			summary = m
		}
	}
	if summary.RawID != SummaryMessageID("b1") {
		t.Fatalf("summary=%+v", summary)
	}
	if summary.Ref != "" {
		t.Fatalf("summary got a ref: %q", summary.Ref)
	}
	if !strings.Contains(summary.Text, "history") || !strings.Contains(summary.Text, "summary body") {
		t.Fatalf("summary text=%q", summary.Text)
	}
}

func TestProcessTurnAppendOnlyGrowth(t *testing.T) {
	cfg := testConfig()
	base := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	state := State{}
	var lastRefs map[string]string
	for turn := 0; turn < 5; turn++ {
		msgs := append([]Message{}, base...)
		msgs = append(msgs,
			testUser("extra-u"+itoa(turn), "more"),
			testAssistant("extra-a"+itoa(turn), "reply"),
			testUser("tail", "tail "+itoa(turn)),
		)
		res := mustProcess(t, msgs, state, cfg, 100)
		state = res.State
		if lastRefs != nil {
			for raw, ref := range lastRefs {
				if got := state.Refs.ByRaw[raw]; got != ref {
					t.Fatalf("turn %d: ref for %q changed from %q to %q", turn, raw, ref, got)
				}
			}
		}
		lastRefs = make(map[string]string, len(state.Refs.ByRaw))
		for k, v := range state.Refs.ByRaw {
			lastRefs[k] = v
		}
	}
}

func TestValidateConfig(t *testing.T) {
	cfg := testConfig()
	if errs := ValidateConfig(cfg); len(errs) != 0 {
		t.Fatalf("default config invalid: %v", errs)
	}
	bad := Config{
		ContextWindow:          -1,
		FillFloorPct:           2,
		GrowthEffectiveFloor:   -1,
		MaxCompressionRatio:    -1,
		PreserveRecentMessages: -1,
		PreserveRecentTokens:   -1,
		PromotionThreshold:     -1,
		Tier2TriggerTokens:     -1,
	}
	errs := ValidateConfig(bad)
	if len(errs) < 7 {
		t.Fatalf("expected multiple errors: %v", errs)
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.Enabled || cfg.ContextWindow <= 0 || cfg.GrowthFloorTokens <= 0 {
		t.Fatalf("default config=%+v", cfg)
	}
	if cfg.FillFloorPct <= 0 || cfg.FillFloorPct >= 1 {
		t.Fatalf("fill floor=%f", cfg.FillFloorPct)
	}
}

func TestNewAliases(t *testing.T) {
	if New() == nil || NewCore() == nil {
		t.Fatal("constructor returned nil")
	}
	var _ Core = New()
}

func TestProcessTurnEmptyInput(t *testing.T) {
	res := mustProcess(t, nil, State{}, testConfig(), 0)
	if len(res.Messages) != 0 {
		t.Fatalf("messages=%+v", res.Messages)
	}
	if res.Nudge == nil {
		t.Fatal("enabled pipeline should return a nudge decision")
	}
	if res.Nudge.ShouldInject {
		t.Fatal("empty input should not nudge")
	}
}

func TestProcessTurnOverPrunedViewIsStable(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer"),
		testUser("u2", "latest"),
	}
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Summary: "old summary", Active: true,
		DirectMessageIDs: []string{"a1"}, EffectiveMessageIDs: []string{"a1"},
	}}}
	first := mustProcess(t, msgs, state, cfg, 100)
	second := mustProcess(t, first.Messages, first.State, cfg, 100)
	if len(second.Messages) != len(first.Messages) {
		t.Fatalf("message count changed: %d -> %d", len(first.Messages), len(second.Messages))
	}
	summaryCount := 0
	for _, m := range second.Messages {
		if isRenderedSummary(m) {
			summaryCount++
			if strings.Count(m.Text, SummaryHeader) != 1 {
				t.Fatalf("summary duplicated in text: %q", m.Text)
			}
		}
	}
	if summaryCount != 1 {
		t.Fatalf("summary count=%d: %+v", summaryCount, second.Messages)
	}
	for i := range second.Messages {
		if second.Messages[i].Text != first.Messages[i].Text {
			t.Fatalf("message %d changed on pruned-view replay:\n%s\n%s", i, first.Messages[i].Text, second.Messages[i].Text)
		}
	}
}
