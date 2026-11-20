package core

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestStateJSONRoundTrip(t *testing.T) {
	state := State{
		SessionID: "sess-1",
		Blocks: []Block{{
			BlockID:             "b1",
			RunID:               "r1",
			Tier:                1,
			Topic:               "topic",
			Summary:             "summary text",
			DirectMessageIDs:    []string{"u1"},
			EffectiveMessageIDs: []string{"u1", "a1"},
			DirectBlockIDs:      nil,
			CreatedAt:           123,
			SurvivedCount:       2,
			Generation:          "young",
			Active:              true,
		}},
		Refs: RefMap{
			ByRaw: map[string]string{"u1": "m00001", "a1": "m00002"},
			ByRef: map[string]string{"m00001": "u1", "m00002": "a1"},
		},
		Nudge: NudgeState{
			LastPerMessageNudgeTokens: 10,
			LastNudgeShownTokens:      20,
			BaselineTokens:            30,
			LastCompressionAt:         40,
			LastCompressionTokens:     50,
			Anchors:                   map[string]string{"k": "v"},
		},
		Stats:         Stats{TokensCompressed: 100, CompressionCount: 2, FailedCompressions: 1},
		NextBlockID:   2,
		NextRunID:     2,
		SchemaVersion: 1,
		LastComposition: map[string]int64{
			"system": 1, "tool": 2, "summary": 3, "code": 4, "text": 5,
		},
		LastRanges: []RangeStat{{StartRef: "m00001", EndRef: "m00002", Tokens: 9, Messages: 2, ToolRatio: 0.5}},
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded State
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(state, decoded) {
		t.Fatalf("round trip mismatch:\nwant=%#v\ngot =%#v\njson=%s", state, decoded, encoded)
	}
}

func TestMessageJSONRoundTrip(t *testing.T) {
	m := Message{
		Ref:         "m00001",
		RawID:       "raw",
		Role:        "tool",
		ContentType: "tool-result",
		Text:        "out",
		ToolName:    "read",
		ToolCallID:  "call1",
		Pinned:      true,
		Meta:        map[string]string{"k": "v"},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got Message
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(m, got) {
		t.Fatalf("message round trip mismatch: %#v vs %#v", m, got)
	}
	if !json.Valid(b) {
		t.Fatalf("invalid json: %s", b)
	}
}

func TestAllContractTypesAreJSONSerializable(t *testing.T) {
	values := []any{
		ProtocolAnthropic,
		Block{BlockID: "b1", Active: true},
		RefMap{},
		NudgeState{},
		State{},
		Stats{},
		Config{},
		Range{},
		Nudge{},
		RangeStat{},
		ProcessResult{},
		ApplyResult{},
		SearchHit{},
		StatusReport{Composition: map[string]int64{}},
		ParseDiagnostics{},
	}
	for _, v := range values {
		if _, err := json.Marshal(v); err != nil {
			t.Fatalf("%T is not JSON-serializable: %v", v, err)
		}
	}
}

func TestEnsureStateDefaults(t *testing.T) {
	state := State{
		Blocks: []Block{{BlockID: "b7", Active: true}},
	}
	ensureState(&state)
	if state.Refs.ByRaw == nil || state.Refs.ByRef == nil {
		t.Fatal("refs maps not initialized")
	}
	if state.Nudge.Anchors == nil {
		t.Fatal("nudge anchors not initialized")
	}
	if state.NextBlockID != 8 {
		t.Fatalf("NextBlockID=%d want 8", state.NextBlockID)
	}
	if state.NextRunID != 1 {
		t.Fatalf("NextRunID=%d want 1", state.NextRunID)
	}
	if state.SchemaVersion != schemaVersion {
		t.Fatalf("schema version=%d", state.SchemaVersion)
	}
}

func TestCloneStateIsDeep(t *testing.T) {
	state := State{
		Blocks: []Block{{
			BlockID:             "b1",
			DirectMessageIDs:    []string{"a"},
			EffectiveMessageIDs: []string{"a", "b"},
			DirectBlockIDs:      []string{"b0"},
			Active:              true,
		}},
		Refs:            RefMap{ByRaw: map[string]string{"a": "m00001"}, ByRef: map[string]string{"m00001": "a"}},
		Nudge:           NudgeState{Anchors: map[string]string{"k": "v"}},
		LastComposition: map[string]int64{"text": 1},
		LastRanges:      []RangeStat{{StartRef: "m00001"}},
	}
	clone := cloneState(state)
	clone.Blocks[0].DirectMessageIDs[0] = "mutated"
	clone.Blocks[0].EffectiveMessageIDs[0] = "mutated"
	clone.Blocks[0].DirectBlockIDs[0] = "mutated"
	clone.Refs.ByRaw["a"] = "mutated"
	clone.Nudge.Anchors["k"] = "mutated"
	clone.LastComposition["text"] = 99
	clone.LastRanges[0].StartRef = "mutated"
	if state.Blocks[0].DirectMessageIDs[0] != "a" ||
		state.Blocks[0].EffectiveMessageIDs[0] != "a" ||
		state.Blocks[0].DirectBlockIDs[0] != "b0" ||
		state.Refs.ByRaw["a"] != "m00001" ||
		state.Nudge.Anchors["k"] != "v" ||
		state.LastComposition["text"] != 1 ||
		state.LastRanges[0].StartRef != "m00001" {
		t.Fatalf("clone shares mutable state: %#v", state)
	}
}

func TestSyncDeactivatesMissingBlock(t *testing.T) {
	cfg := testConfig()
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "sum", Active: true,
			EffectiveMessageIDs: []string{"gone"},
		}},
	}
	res := mustProcess(t, []Message{testUser("u1", "hello")}, state, cfg, 1)
	if res.State.Blocks[0].Active {
		t.Fatal("block with absent coverage stayed active")
	}
}

func TestSyncKeepsBlockViaSummaryCarrier(t *testing.T) {
	cfg := testConfig()
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "sum", Active: true,
			EffectiveMessageIDs: []string{"gone"},
		}},
	}
	messages := []Message{
		testUser("u1", "hello"),
		{RawID: SummaryMessageID("b1"), Role: "system", ContentType: "text", Text: SummaryHeader + "\nsum"},
		testAssistant("a1", "ok"),
	}
	res := mustProcess(t, messages, state, cfg, 1)
	if !res.State.Blocks[0].Active {
		t.Fatal("block with summary carrier was deactivated")
	}
	// The stale carrier must be replaced, not duplicated.
	count := 0
	for _, m := range res.Messages {
		if m.RawID == SummaryMessageID("b1") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("summary carrier count=%d", count)
	}
}

func TestSyncConsumedChildDeactivates(t *testing.T) {
	cfg := testConfig()
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Tier: 1, Summary: "one", Active: true, EffectiveMessageIDs: []string{"u1"}},
			{BlockID: "b2", Tier: 2, Summary: "two", Active: true, EffectiveMessageIDs: []string{"u1"}, DirectBlockIDs: []string{"b1"}},
		},
	}
	res := mustProcess(t, []Message{testUser("u1", "hello")}, state, cfg, 1)
	if res.State.Blocks[0].Active {
		t.Fatal("consumed child stayed active")
	}
	if !res.State.Blocks[1].Active {
		t.Fatal("parent block was deactivated")
	}
}

func TestSurvivalPromotion(t *testing.T) {
	cfg := testConfig()
	cfg.PromotionThreshold = 3
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "sum", Generation: "young", Active: true,
			EffectiveMessageIDs: []string{"u1"},
		}},
	}
	msgs := []Message{testUser("u1", "hello")}
	for turn := 1; turn <= 3; turn++ {
		res := mustProcess(t, msgs, state, cfg, 10)
		state = res.State
		if turn < 3 && state.Blocks[0].Generation == "old" {
			t.Fatalf("promoted too early on turn %d", turn)
		}
		if turn == 3 && state.Blocks[0].Generation != "old" {
			t.Fatalf("not promoted on turn 3: %+v", state.Blocks[0])
		}
	}
	if state.Blocks[0].SurvivedCount != 3 {
		t.Fatalf("survived count=%d", state.Blocks[0].SurvivedCount)
	}
}

func TestMergeTier2(t *testing.T) {
	cfg := testConfig()
	cfg.Tier2TriggerTokens = 10
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Tier: 1, Topic: "one", Summary: "first summary has enough words", Generation: "old", Active: true, EffectiveMessageIDs: []string{"u1"}},
			{BlockID: "b2", Tier: 1, Topic: "two", Summary: "second summary also has words", Generation: "old", Active: true, EffectiveMessageIDs: []string{"u2"}},
		},
	}
	msgs := []Message{
		testUser("u1", "old one"),
		testAssistant("a1", "reply one"),
		testUser("u2", "old two"),
		testAssistant("a2", "reply two"),
	}
	res := mustProcess(t, msgs, state, cfg, 10)
	var found *Block
	for i := range res.State.Blocks {
		if res.State.Blocks[i].Tier == 2 {
			found = &res.State.Blocks[i]
		}
	}
	if found == nil {
		t.Fatalf("no tier-2 block created: %+v", res.State.Blocks)
	}
	if len(found.DirectBlockIDs) != 2 || found.DirectBlockIDs[0] != "b1" || found.DirectBlockIDs[1] != "b2" {
		t.Fatalf("direct blocks=%v", found.DirectBlockIDs)
	}
	if len(found.EffectiveMessageIDs) != 2 {
		t.Fatalf("effective=%v", found.EffectiveMessageIDs)
	}
	if res.State.Blocks[0].Active || res.State.Blocks[1].Active {
		t.Fatal("children stayed active")
	}
	if found.Summary == "" {
		t.Fatal("merged summary is empty")
	}
}

func TestMergeTier3(t *testing.T) {
	cfg := testConfig()
	cfg.Tier2TriggerTokens = 100000
	cfg.Tier3TriggerTokens = 10
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Tier: 2, Topic: "one", Summary: "first distilled summary text", Active: true, EffectiveMessageIDs: []string{"u1"}},
			{BlockID: "b2", Tier: 2, Topic: "two", Summary: "second distilled summary text", Active: true, EffectiveMessageIDs: []string{"u2"}},
		},
	}
	res := mustProcess(t, []Message{testUser("u1", "a"), testUser("u2", "b")}, state, cfg, 10)
	var found *Block
	for i := range res.State.Blocks {
		if res.State.Blocks[i].Tier == 3 {
			found = &res.State.Blocks[i]
		}
	}
	if found == nil {
		t.Fatalf("no tier-3 block: %+v", res.State.Blocks)
	}
	if found.DirectBlockIDs[0] != "b1" || found.DirectBlockIDs[1] != "b2" {
		t.Fatalf("children=%v", found.DirectBlockIDs)
	}
}

func TestMergeDoesNotFireBelowThreshold(t *testing.T) {
	cfg := testConfig()
	cfg.Tier2TriggerTokens = 100000
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Tier: 1, Summary: "one", Active: true, EffectiveMessageIDs: []string{"u1"}},
			{BlockID: "b2", Tier: 1, Summary: "two", Active: true, EffectiveMessageIDs: []string{"u2"}},
		},
	}
	res := mustProcess(t, []Message{testUser("u1", "a"), testUser("u2", "b")}, state, cfg, 10)
	if len(res.State.Blocks) != 2 {
		t.Fatalf("unexpected merge: %+v", res.State.Blocks)
	}
}

func TestMergeDoesNotFireWithOneChild(t *testing.T) {
	cfg := testConfig()
	cfg.Tier2TriggerTokens = 1
	state := State{
		Blocks: []Block{{BlockID: "b1", Tier: 1, Summary: "one", Active: true, EffectiveMessageIDs: []string{"u1"}}},
	}
	res := mustProcess(t, []Message{testUser("u1", "a")}, state, cfg, 10)
	if len(res.State.Blocks) != 1 {
		t.Fatalf("merge fired with one child: %+v", res.State.Blocks)
	}
}

func TestAllocateBlockAndRunIDs(t *testing.T) {
	state := State{Blocks: []Block{{BlockID: "b9"}}}
	ensureState(&state)
	if id := allocateBlockID(&state); id != "b10" {
		t.Fatalf("block id=%q", id)
	}
	if id := allocateRunID(&state); id != "r1" {
		t.Fatalf("run id=%q", id)
	}
	if id := allocateRunID(&state); id != "r2" {
		t.Fatalf("run id=%q", id)
	}
}

func TestSortBlocksByID(t *testing.T) {
	blocks := []Block{{BlockID: "b10"}, {BlockID: "b2"}, {BlockID: "b1"}, {BlockID: "zx"}}
	sortBlocksByID(blocks)
	if blocks[0].BlockID != "b1" || blocks[1].BlockID != "b2" || blocks[2].BlockID != "b10" {
		t.Fatalf("order=%v", []string{blocks[0].BlockID, blocks[1].BlockID, blocks[2].BlockID})
	}
}

func TestCoveredMessageKeysFirstOwnerWins(t *testing.T) {
	state := State{Blocks: []Block{
		{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"x", "y"}},
		{BlockID: "b2", Active: true, EffectiveMessageIDs: []string{"y", "z"}},
		{BlockID: "b3", Active: false, EffectiveMessageIDs: []string{"w"}},
	}}
	covered := coveredMessageKeys(state)
	if covered["x"] != "b1" || covered["y"] != "b1" || covered["z"] != "b2" {
		t.Fatalf("coverage=%v", covered)
	}
	if _, exists := covered["w"]; exists {
		t.Fatal("inactive block contributed coverage")
	}
}

func TestProcessTurnDoesNotMutateInput(t *testing.T) {
	cfg := testConfig()
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Summary: "s", Active: true, EffectiveMessageIDs: []string{"u1"},
	}}}
	msgs := []Message{testUser("u1", "hello"), testAssistant("a1", "hi")}
	before := mustJSON(t, state)
	beforeMsgs := mustJSON(t, msgs)
	_ = mustProcess(t, msgs, state, cfg, 10)
	if after := mustJSON(t, state); after != before {
		t.Fatalf("input state mutated:\nbefore=%s\nafter =%s", before, after)
	}
	if after := mustJSON(t, msgs); after != beforeMsgs {
		t.Fatalf("input messages mutated:\nbefore=%s\nafter =%s", beforeMsgs, after)
	}
}
