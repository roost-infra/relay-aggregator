package core

// Tests for the ported billion-context fold-reconciliation mechanics
// (src/fold-reconcile.ts, src/affinity-simhash.ts, src/session.ts,
// src/orphan-gc.ts, kernel/src/prune.ts).

import (
	"fmt"
	"strings"
	"testing"
)

func TestNormalizeMessageTextCollapsesFormattingChurn(t *testing.T) {
	base := "line one\nline two has details"
	cases := []string{
		"line one\r\nline two has details",
		"  line one  \n\n line two   has details  ",
		"line\u00a0one\nline two has details",
	}
	for _, candidate := range cases {
		if got := NormalizeMessageText(candidate); got != base {
			t.Fatalf("NormalizeMessageText(%q) = %q, want %q", candidate, got, base)
		}
	}
	// A real edit survives normalization.
	if NormalizeMessageText("line one changed\nline two has details") == base {
		t.Fatal("an edit did not survive normalization")
	}
	// NFC composition must match.
	if NormalizeMessageText("caf\u00e9") != NormalizeMessageText("cafe\u0301") {
		t.Fatal("NFC normalization did not compose")
	}
}

func TestNormalizedIdentityIgnoresFormattingNotContent(t *testing.T) {
	original := testMessage("raw-1", "user", "text", "the  plan\n\nis  settled")
	churned := testMessage("raw-2", "user", "text", "  the plan \r\n is settled   ")
	if NormalizedIdentity(original) != NormalizedIdentity(churned) {
		t.Fatal("formatting churn changed the normalized identity")
	}
	edited := testMessage("raw-3", "user", "text", "the plan is changed")
	if NormalizedIdentity(original) == NormalizedIdentity(edited) {
		t.Fatal("a content edit did not change the normalized identity")
	}
	// The no-tool-id variant differs only when a tool id is present.
	call := testMessage("raw-4", "assistant", "tool-call", `{"a":1}`)
	call.ToolCallID = "tool-1"
	twin := call
	twin.ToolCallID = "tool-1-reminted"
	if NormalizedIdentity(call) == NormalizedIdentity(twin) {
		t.Fatal("tool ids were not part of the normalized identity")
	}
	if NormalizedIdentityNoToolCallID(call) != NormalizedIdentityNoToolCallID(twin) {
		t.Fatal("the twin identity did not ignore the rewritten tool id")
	}
}

func TestCanonicalTextOfSortsJSONKeys(t *testing.T) {
	left := `{"b": 2, "a": [1, 2]}`
	right := `{"a":[1,2],"b":2}`
	if CanonicalTextOf(left) != CanonicalTextOf(right) {
		t.Fatalf("canonical JSON differs: %q vs %q", CanonicalTextOf(left), CanonicalTextOf(right))
	}
	if CanonicalTextOf("plain   text") != "plain text" {
		t.Fatalf("prose canonicalization = %q", CanonicalTextOf("plain   text"))
	}
}

func TestSimhashAndWordBag(t *testing.T) {
	base := "alpha beta gamma delta epsilon zeta eta theta"
	if SimhashHex(base) != SimhashHex(base) {
		t.Fatal("simhash is not deterministic")
	}
	if len(SimhashHex(base)) != 16 {
		t.Fatalf("simhash length = %d", len(SimhashHex(base)))
	}
	// Word-preserving churn keeps the word bag.
	reordered := "theta eta zeta epsilon delta gamma beta alpha"
	if WordBagDigest(base) != WordBagDigest(reordered) {
		t.Fatal("word bag is order dependent")
	}
	// One-word edit changes the bag.
	edited := base + " extra"
	if WordBagDigest(base) == WordBagDigest(edited) {
		t.Fatal("word bag ignored an added word")
	}
	// Near-duplicate survives a small change within the hamming bar.
	near := "alpha beta gamma delta epsilon zeta eta theta!"
	if distance := HammingHex(SimhashHex(base), SimhashHex(near)); distance < 0 || distance > gapSimhashMaxHamming {
		t.Fatalf("near-duplicate distance = %d", distance)
	}
	if HammingHex("bad", SimhashHex(base)) != -1 {
		t.Fatal("malformed sketch did not report -1")
	}
}

func TestFoldCoverageOf(t *testing.T) {
	if _, _, ok := FoldCoverageOf(nil, []string{"a"}); ok {
		t.Fatal("empty coverage reported a gap")
	}
	expected, matched, ok := FoldCoverageOf([]string{"a", "b", "c"}, []string{"a", "b", "x"})
	if !ok || expected != 3 || matched != 2 {
		t.Fatalf("coverage = %d/%d ok=%v", matched, expected, ok)
	}
	if _, _, ok := FoldCoverageOf([]string{"a", "b"}, []string{"a", "b", "c"}); ok {
		t.Fatal("complete coverage reported a gap")
	}
}

func TestDetectUnannouncedHistoryRewrite(t *testing.T) {
	state := State{Blocks: []Block{{BlockID: "b1", Tier: 1, Summary: "s", Active: true, EffectiveMessageIDs: []string{"x"}}}}
	makeKeys := func(prefix string, n int) []string {
		out := make([]string, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("%s-%02d", prefix, i))
		}
		return out
	}

	t.Run("detected", func(t *testing.T) {
		known := makeKeys("old", 30)
		live := append(makeKeys("new", 25), "old-29")
		detection := DetectUnannouncedHistoryRewrite(state, known, live, ReconcileResult{Kind: ReconcileKindUnmatched, Unmatched: 5})
		if !detection.Detected || detection.ChurnExplained {
			t.Fatalf("detection = %+v", detection)
		}
	})

	t.Run("churn explained suppresses the boundary", func(t *testing.T) {
		known := makeKeys("old", 30)
		live := append(makeKeys("new", 25), "old-29")
		detection := DetectUnannouncedHistoryRewrite(state, known, live, ReconcileResult{Kind: ReconcileKindReanchored, Unmatched: 0})
		if detection.Detected || !detection.ChurnExplained {
			t.Fatalf("detection = %+v", detection)
		}
	})

	t.Run("append only is not a rewrite", func(t *testing.T) {
		known := makeKeys("old", 30)
		live := append(makeKeys("old", 30), "new-1", "new-2")
		detection := DetectUnannouncedHistoryRewrite(state, known, live, ReconcileResult{Kind: ReconcileKindResend})
		if detection.Detected {
			t.Fatalf("detection = %+v", detection)
		}
	})

	t.Run("side request is not a rewrite", func(t *testing.T) {
		known := makeKeys("old", 30)
		live := []string{"side-1", "side-2", "side-3"}
		detection := DetectUnannouncedHistoryRewrite(state, known, live, ReconcileResult{Kind: ReconcileKindUnmatched})
		if detection.Detected {
			t.Fatalf("detection = %+v", detection)
		}
	})

	t.Run("young session is not a rewrite", func(t *testing.T) {
		known := makeKeys("old", 5)
		live := makeKeys("new", 12)
		detection := DetectUnannouncedHistoryRewrite(state, known, live, ReconcileResult{Kind: ReconcileKindUnmatched})
		if detection.Detected {
			t.Fatalf("detection = %+v", detection)
		}
	})
}

func TestApplyCompactionArchivePrunesRefsAndPinsFloor(t *testing.T) {
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Tier: 1, Summary: "kept", Active: false, EffectiveMessageIDs: []string{"gone-1"}},
			{BlockID: "b2", Tier: 1, Summary: "live", Active: true, EffectiveMessageIDs: []string{"live-1"}},
		},
		Refs: RefMap{
			ByRaw: map[string]string{"live-1": "m00001", "gone-1": "m00002", "gone-2": "m00003"},
			ByRef: map[string]string{"m00001": "live-1", "m00002": "gone-1", "m00003": "gone-2"},
		},
		Compaction: &CompactionBoundary{At: 1, Pending: true},
	}
	archived := ApplyCompactionArchive(state, []string{"b1"}, []string{"live-1"})
	if archived.Compaction == nil || archived.Compaction.Pending {
		t.Fatalf("boundary = %+v", archived.Compaction)
	}
	if len(archived.Compaction.ArchivedBlocks) != 1 || archived.Compaction.ArchivedBlocks[0] != "b1" {
		t.Fatalf("archived blocks = %v", archived.Compaction.ArchivedBlocks)
	}
	if archived.PreCompactionArchive["b1"].Reason == "" {
		t.Fatal("archive reason missing")
	}
	if _, live := archived.Refs.ByRaw["live-1"]; !live {
		t.Fatal("live ref was pruned")
	}
	if _, gone := archived.Refs.ByRaw["gone-2"]; gone {
		t.Fatal("dead ref survived the prune")
	}
	if _, pinned := archived.Refs.ByRaw[RefFloorRawID]; !pinned {
		t.Fatal("ref floor was not pinned")
	}
	if got := archived.DeadRefs; len(got) != 2 || got[0] != "m00002" || got[1] != "m00003" {
		t.Fatalf("dead refs = %v", got)
	}

	// No pending boundary is a no-op.
	untouched := ApplyCompactionArchive(State{Refs: state.Refs}, nil, nil)
	if len(untouched.Refs.ByRaw) != len(state.Refs.ByRaw) {
		t.Fatal("archive ran without a pending boundary")
	}
}

func TestReconcileNativeCompactionBoundary(t *testing.T) {
	state := State{
		Blocks: []Block{{BlockID: "b1", Tier: 1, Summary: "s", Active: true, EffectiveMessageIDs: []string{"a"}}},
		Refs: RefMap{
			ByRaw: map[string]string{"a": "m00007"},
			ByRef: map[string]string{"m00007": "a"},
		},
		Usage:            &UsageMeter{InputTokens: 9000, InputSource: UsageSourceUpstream},
		NativeCompaction: &CompactionBoundary{At: 1, PendingRebase: true},
		Transcript:       &Transcript{Messages: []Message{testUser("a", "old")}},
		DeadRefs:         []string{"m00004"},
	}
	reset, ok := ReconcileNativeCompactionBoundary(state)
	if !ok {
		t.Fatal("pending rebase was not consumed")
	}
	if len(reset.Blocks) != 0 || reset.Transcript != nil || reset.DeadRefs != nil {
		t.Fatalf("rebase did not reset the compression state: %+v", reset)
	}
	if reset.Refs.ByRaw[RefFloorRawID] != "m00007" {
		t.Fatalf("ref floor = %q", reset.Refs.ByRaw[RefFloorRawID])
	}
	if reset.Usage.InputTokens != 0 || reset.Usage.InputSource != "" {
		t.Fatalf("usage meter = %+v", reset.Usage)
	}
	if reset.NativeCompaction == nil || reset.NativeCompaction.PendingRebase || reset.NativeCompaction.RebasedAt == 0 {
		t.Fatalf("boundary = %+v", reset.NativeCompaction)
	}
	// A second call is a no-op.
	if _, again := ReconcileNativeCompactionBoundary(reset); again {
		t.Fatal("rebase re-ran")
	}
}

func TestReapOrphansStreak(t *testing.T) {
	state := State{
		Blocks: []Block{
			{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"gone-1", "gone-2"}},
			{BlockID: "b2", Active: true, EffectiveMessageIDs: []string{"kept-1", "gone-3"}},
		},
	}
	visible := []Message{testUser("kept-1", "hello")}
	for turn := 1; turn <= orphanThreshold; turn++ {
		var reaped []string
		state, reaped = ReapOrphans(state, visible, nil)
		wantReap := turn == orphanThreshold
		if wantReap != (len(reaped) == 1 && reaped[0] == "b1") {
			t.Fatalf("turn %d reaped = %v", turn, reaped)
		}
	}
	if state.Blocks[0].Active {
		t.Fatal("fully orphaned block stayed active")
	}
	if !state.Blocks[1].Active {
		t.Fatal("partially anchored block was deactivated")
	}
	// Presence resets the streak.
	state, _ = ReapOrphans(state, visible, nil)
	if state.Lineage.OrphanStreak["b1"] != 0 {
		t.Fatalf("inactive block kept a streak: %v", state.Lineage.OrphanStreak)
	}
}

func TestRewriteIDListClaims(t *testing.T) {
	oneToMany := map[string][]string{"old": {"t1", "t2"}}
	got, changed := rewriteIDList([]string{"x", "old", "y"}, oneToMany)
	if !changed {
		t.Fatal("1→N claim not applied")
	}
	if strings.Join(got, ",") != "x,t1,t2,y" {
		t.Fatalf("1→N rewritten = %v", got)
	}
	manyToOne := map[string][]string{"a": {"merged"}, "b": {"merged"}}
	got, changed = rewriteIDList([]string{"a", "b"}, manyToOne)
	if !changed || strings.Join(got, ",") != "merged" {
		t.Fatalf("N→1 rewritten = %v", got)
	}
	if _, changed := rewriteIDList([]string{"a"}, map[string][]string{"zzz": {"q"}}); changed {
		t.Fatal("unrelated claim touched the list")
	}
}

func TestPlanReconciliationChannels(t *testing.T) {
	t.Run("normalized identity k-th", func(t *testing.T) {
		anchors := map[string]anchorEvidence{
			"old-1": anchorFrom(testUser("old-1", "hello   world"), nil),
			"old-2": anchorFrom(testUser("old-2", "hello   world"), nil),
		}
		messages := []Message{
			testUser("new-1", "hello world"),
			testUser("new-2", "hello world"),
			testUser("new-3", "new tail"),
		}
		oldOrder := []string{"old-1", "old-2"}
		plan := planReconciliation(oldOrder, anchors, messages, map[string]bool{"old-1": true, "old-2": true}, nil, nil)
		if plan.byNorm != 2 || len(plan.claims) != 2 {
			t.Fatalf("claims = %v byNorm=%d", plan.claims, plan.byNorm)
		}
		if plan.claims["old-1"][0] != "new-1" || plan.claims["old-2"][0] != "new-2" {
			t.Fatalf("k-th pairing = %v", plan.claims)
		}
	})

	t.Run("tool call id", func(t *testing.T) {
		call := testToolCall("old-call", "toolu_1", "read_file", `{"path":"a"}`)
		anchors := map[string]anchorEvidence{"old-call": anchorFrom(call, nil)}
		rewritten := testToolCall("new-call", "toolu_1", "read_file", `{"path":"a", "mode":"r"}`)
		plan := planReconciliation([]string{"old-call"}, anchors, []Message{rewritten}, map[string]bool{"old-call": true}, nil, nil)
		if plan.byTool != 1 || plan.claims["old-call"][0] != "new-call" {
			t.Fatalf("claims = %v byTool=%d", plan.claims, plan.byTool)
		}
	})

	t.Run("tool id twin", func(t *testing.T) {
		call := testToolResult("old-result", "call_x|fc_0", "read_file", "contents")
		anchors := map[string]anchorEvidence{"old-result": anchorFrom(call, nil)}
		twin := testToolResult("new-result", "call_x_fc_0", "read_file", "contents")
		plan := planReconciliation([]string{"old-result"}, anchors, []Message{twin}, map[string]bool{"old-result": true}, nil, nil)
		if plan.byTwin != 1 || plan.claims["old-result"][0] != "new-result" {
			t.Fatalf("claims = %v byTwin=%d", plan.claims, plan.byTwin)
		}
	})

	t.Run("positional identity with fingerprints", func(t *testing.T) {
		old := []string{"a1", "a2", "a3"}
		first := testUser("a1", "first")
		second := testAssistant("a2", "second")
		third := testUser("a3", "third")
		anchors := map[string]anchorEvidence{"a2": anchorFrom(second, nil)}
		// The inbound history re-mints a2 but keeps the exact bytes.
		incoming := []Message{testUser("b1", "first"), testAssistant("b2", "second"), testUser("b3", "third")}
		positions := &positionCopy{
			ids:   old,
			canon: []string{positionalFingerprint(first), positionalFingerprint(second), positionalFingerprint(third)},
		}
		plan := planReconciliation(old, anchors, incoming, map[string]bool{"a2": true}, positions, nil)
		if plan.byPos != 1 || plan.claims["a2"][0] != "b2" {
			t.Fatalf("claims = %v byPos=%d", plan.claims, plan.byPos)
		}
	})

	t.Run("real edit stays unmatched", func(t *testing.T) {
		anchors := map[string]anchorEvidence{"old-1": anchorFrom(testUser("old-1", "the original instruction"), nil)}
		incoming := []Message{testUser("new-1", "a completely different instruction with other words"), testUser("new-2", "tail")}
		plan := planReconciliation([]string{"old-1"}, anchors, incoming, map[string]bool{"old-1": true}, nil, nil)
		if len(plan.claims) != 0 || len(plan.unmatched) != 1 {
			t.Fatalf("claims = %v unmatched = %v", plan.claims, plan.unmatched)
		}
	})

	t.Run("expected absent ids are not missing", func(t *testing.T) {
		anchors := map[string]anchorEvidence{"old-1": anchorFrom(testUser("old-1", "carrier"), nil)}
		plan := planReconciliation([]string{"old-1"}, anchors, []Message{testUser("new-1", "tail")},
			map[string]bool{"old-1": true}, nil, map[string]bool{"old-1": true})
		if len(plan.unmatched) != 0 || len(plan.claims) != 0 {
			t.Fatalf("plan = %+v", plan)
		}
	})
}

func TestAppendTranscriptWindowAndDigest(t *testing.T) {
	cfg := testConfig()
	cfg.TranscriptMaxBytes = 1 << 20
	state := State{
		Blocks: []Block{{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"keep-1"}}},
	}
	messages := []Message{
		testUser("old-1", "one"),
		testUser("keep-1", "covered"),
		testUser("old-2", "two"),
		testUser("old-3", "three"),
		testUser("old-4", "four"),
		testUser("old-5", "five"),
	}
	state = AppendTranscript(state, messages, cfg)
	if state.Transcript == nil {
		t.Fatal("no transcript recorded")
	}
	digest := state.Transcript.Digest
	// Re-appending the same bytes is a no-op for both rows and digest.
	state = AppendTranscript(state, messages, cfg)
	if state.Transcript.Digest != digest || state.Transcript.Rows != len(messages) {
		t.Fatalf("re-append changed the transcript: rows=%d digest=%s", state.Transcript.Rows, state.Transcript.Digest)
	}
	// The window trims the oldest rows but never a covered one.
	cfg.TranscriptMaxMessages = 3
	state = AppendTranscript(state, messages, cfg)
	if state.Transcript.Rows > 3 {
		t.Fatalf("window not enforced: %d rows", state.Transcript.Rows)
	}
	found := false
	for _, row := range state.Transcript.Messages {
		if row.RawID == "keep-1" {
			found = true
		}
	}
	if !found {
		t.Fatal("covered row was trimmed out of the window")
	}
	// Prefix authority: a changed version of an existing row is NOT adopted (the
	// outbound bytes for a recorded message never change).
	state = AppendTranscript(state, []Message{testUser("keep-1", "covered v2")}, cfg)
	rows := 0
	for _, row := range state.Transcript.Messages {
		if row.RawID == "keep-1" {
			rows++
			if row.Text != "covered" {
				t.Fatalf("stored row was rewritten: %q", row.Text)
			}
		}
	}
	if rows != 1 {
		t.Fatalf("row was duplicated: %d", rows)
	}
	// A refresh append (after a degraded render) adopts the new bytes in place.
	state = AppendTranscriptRefresh(state, []Message{testUser("keep-1", "covered v2")}, cfg)
	rows = 0
	for _, row := range state.Transcript.Messages {
		if row.RawID == "keep-1" {
			rows++
			if row.Text != "covered v2" {
				t.Fatalf("refresh did not adopt the new bytes: %q", row.Text)
			}
		}
	}
	if rows != 1 {
		t.Fatalf("refresh duplicated the row: %d", rows)
	}
}

func TestBuildSnapshotViewCoverageAndTail(t *testing.T) {
	rows := []Message{
		testUser("row-1", "question one"),
		testAssistant("row-2", "answer one"),
		testUser("row-3", "question two"),
		testAssistant("row-4", "answer two"),
	}
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "summary of q1/a1", Topic: "setup",
			DirectMessageIDs: []string{"row-1", "row-2"}, EffectiveMessageIDs: []string{"row-1", "row-2"}, Active: true,
		}},
		Transcript: &Transcript{Messages: rows},
	}
	client := []Message{
		testUser("row-1", "question one"),
		testAssistant("row-2", "answer one"),
		testUser("row-3", "question two"),
		testAssistant("row-4", "answer two"),
		testUser("tail-1", "new question"),
	}
	view := BuildSnapshotView(client, state)
	if !view.Rendered {
		t.Fatalf("view degraded: %s", view.Reason)
	}
	if view.LostTail != 0 {
		t.Fatalf("lost tail = %d", view.LostTail)
	}
	// Covered rows never render; the summary anchor carries the block id.
	for _, message := range view.Messages {
		if message.RawID == "row-1" || message.RawID == "row-2" {
			t.Fatalf("covered row rendered: %+v", message)
		}
	}
	anchor := -1
	for i, message := range view.Messages {
		if message.RawID == SummaryMessageID("b1") {
			anchor = i
		}
	}
	if anchor != 0 {
		t.Fatalf("summary anchor position = %d", anchor)
	}
	// The client's live tail rides verbatim.
	if got := view.Messages[len(view.Messages)-1]; got.RawID != "tail-1" || got.Text != "new question" {
		t.Fatalf("tail = %+v", got)
	}
	// The render is deterministic.
	again := BuildSnapshotView(client, state)
	if fmt.Sprint(view.Messages) != fmt.Sprint(again.Messages) {
		t.Fatal("render is not deterministic")
	}
}

func TestBuildSnapshotViewDegrades(t *testing.T) {
	client := []Message{testUser("c1", "one"), testUser("c2", "two")}
	if view := BuildSnapshotView(client, State{}); view.Rendered || view.Reason != "no-active-blocks" {
		t.Fatalf("view = %+v", view)
	}
	state := State{Blocks: []Block{{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"x"}}}}
	if view := BuildSnapshotView(client, state); view.Rendered || view.Reason != "transcript-empty" {
		t.Fatalf("view = %+v", view)
	}
	// A transcript that shares nothing with the client cannot chain.
	state.Transcript = &Transcript{Messages: []Message{
		testUser("row-1", "unrelated one"),
		testAssistant("row-2", "unrelated two"),
	}}
	state.Blocks = []Block{{BlockID: "b1", Active: true, EffectiveMessageIDs: []string{"row-1"}}}
	if view := BuildSnapshotView(client, state); view.Rendered || view.Reason != "chain-not-started" {
		t.Fatalf("view = %+v", view)
	}
}

func TestReconcileTurnNoopWithoutCoverage(t *testing.T) {
	messages := make([]Message, 0, 12)
	for i := 0; i < 12; i++ {
		messages = append(messages, testUser(fmt.Sprintf("m-%02d", i), "text"))
	}
	state, result := ReconcileTurn(messages, State{}, ReconcileRepair, testConfig())
	if result.Kind != ReconcileKindNoop {
		t.Fatalf("kind = %s", result.Kind)
	}
	// The alignment backbone is recorded even before the first fold.
	if len(state.Lineage.Order) != len(messages) || len(state.Lineage.Positions) != len(messages) {
		t.Fatalf("backbone = %d/%d", len(state.Lineage.Order), len(state.Lineage.Positions))
	}
	// Side requests never roll the backbone.
	short := messages[:3]
	state2, result2 := ReconcileTurn(short, state, ReconcileRepair, testConfig())
	if result2.Kind != ReconcileKindNoop || len(state2.Lineage.Order) != len(messages) {
		t.Fatalf("side request touched the backbone: %+v", state2.Lineage.Order)
	}
}

func TestReconcileTurnReanchorsAndReports(t *testing.T) {
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "s", Active: true,
			EffectiveMessageIDs: []string{"old-1", "old-2"},
		}},
	}
	state.Transcript = &Transcript{Messages: []Message{
		testUser("old-1", "first message"),
		testAssistant("old-2", "second message"),
	}}
	state.Lineage.Order = []string{"old-1", "old-2"}
	state.Lineage.Positions = nil
	messages := []Message{
		testUser("new-1", "first message"),
		testAssistant("new-2", "second  message"),
		testUser("new-3", "tail"),
		testUser("new-4", "tail 4"),
		testUser("new-5", "tail 5"),
		testUser("new-6", "tail 6"),
		testUser("new-7", "tail 7"),
		testUser("new-8", "tail 8"),
		testUser("new-9", "tail 9"),
		testUser("new-10", "tail 10"),
	}
	updated, result := ReconcileTurn(messages, state, ReconcileRepair, testConfig())
	if result.Kind != ReconcileKindReanchored || result.Claims != 2 || result.Unmatched != 0 {
		t.Fatalf("result = %+v", result)
	}
	if strings.Join(updated.Blocks[0].EffectiveMessageIDs, ",") != "new-1,new-2" {
		t.Fatalf("block coverage = %v", updated.Blocks[0].EffectiveMessageIDs)
	}
	if updated.Transcript == nil || len(updated.Transcript.Messages) != 2 {
		t.Fatalf("transcript = %+v", updated.Transcript)
	}
	for _, row := range updated.Transcript.Messages {
		if row.RawID != "new-1" && row.RawID != "new-2" {
			t.Fatalf("transcript row was not re-keyed: %+v", row)
		}
	}
	if updated.Lineage.LastReconcile == nil || updated.Lineage.LastReconcile.Kind != string(ReconcileKindReanchored) {
		t.Fatalf("last reconcile = %+v", updated.Lineage.LastReconcile)
	}
	// Warn mode observes but never rewrites.
	warnState, warnResult := ReconcileTurn(messages, state, ReconcileWarn, testConfig())
	if warnResult.Claims != 2 {
		t.Fatalf("warn result = %+v", warnResult)
	}
	if strings.Join(warnState.Blocks[0].EffectiveMessageIDs, ",") != "old-1,old-2" {
		t.Fatalf("warn mode rewrote coverage: %v", warnState.Blocks[0].EffectiveMessageIDs)
	}
}

func TestReconcileTurnDetectsNativeCompaction(t *testing.T) {
	state := State{
		Blocks: []Block{{
			BlockID: "b1", Tier: 1, Summary: "s", Active: true,
			EffectiveMessageIDs: []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8"},
		}},
		Refs: RefMap{ByRaw: map[string]string{"a1": "m00001"}, ByRef: map[string]string{"m00001": "a1"}},
	}
	messages := []Message{
		{RawID: "c1", Role: "user", ContentType: "text", Text: "<compacted-summary> This is an automatically generated checkpoint condensing an earlier span of the conversation: a1..a8"},
		{RawID: "c2", Role: "assistant", ContentType: "text", Text: "ok"},
		{RawID: "c3", Role: "user", ContentType: "text", Text: "continue"},
	}
	updated, result := ReconcileTurn(messages, state, ReconcileRepair, testConfig())
	if result.Kind != ReconcileKindNativeCompaction {
		t.Fatalf("kind = %s", result.Kind)
	}
	if len(updated.Blocks) != 0 || updated.NativeCompaction == nil {
		t.Fatalf("rebase incomplete: blocks=%v native=%+v", updated.Blocks, updated.NativeCompaction)
	}
	if updated.Refs.ByRaw[RefFloorRawID] != "m00001" {
		t.Fatalf("ref floor = %q", updated.Refs.ByRaw[RefFloorRawID])
	}
}

func TestTranscriptWireGroupingIsRequestScoped(t *testing.T) {
	cfg := testConfig()
	state := State{}
	batchOne := []Message{
		{RawID: "a1", Role: "user", ContentType: "text", Text: "question", Meta: map[string]string{MetaMessageIndex: "0"}},
		{RawID: "a2", Role: "assistant", ContentType: "reasoning", Text: "thinking", Meta: map[string]string{MetaMessageIndex: "1"}},
		{RawID: "a3", Role: "assistant", ContentType: "tool-call", ToolCallID: "t1", ToolName: "read", Text: "{}", Meta: map[string]string{MetaMessageIndex: "1"}},
	}
	state = AppendTranscript(state, batchOne, cfg)
	rows := state.Transcript.Messages
	if len(rows) != 3 {
		t.Fatalf("rows = %d", len(rows))
	}
	// Blocks of one wire message keep sharing an index (they must render as one
	// wire message).
	if rows[1].Meta[MetaMessageIndex] != rows[2].Meta[MetaMessageIndex] {
		t.Fatalf("wire-message blocks lost their grouping: %v vs %v", rows[1].Meta[MetaMessageIndex], rows[2].Meta[MetaMessageIndex])
	}
	// A later request reusing index 1 must NOT join the same group.
	state = AppendTranscript(state, []Message{
		{RawID: "b1", Role: "assistant", ContentType: "text", Text: "another turn", Meta: map[string]string{MetaMessageIndex: "1"}},
	}, cfg)
	rows = state.Transcript.Messages
	if rows[3].Meta[MetaMessageIndex] == rows[2].Meta[MetaMessageIndex] {
		t.Fatalf("rows from different requests share a wire group: %v", rows[3].Meta[MetaMessageIndex])
	}
	// Re-keying a row preserves its group.
	rekeyed := RekeyTranscript(state, map[string][]string{"a3": {"c3"}}, map[string]Message{
		"c3": {RawID: "c3", Role: "assistant", ContentType: "tool-call", ToolCallID: "t1", ToolName: "read", Text: "{}", Meta: map[string]string{MetaMessageIndex: "1"}},
	})
	for _, row := range rekeyed.Transcript.Messages {
		if row.RawID == "c3" {
			if row.Meta[MetaMessageIndex] != rows[2].Meta[MetaMessageIndex] {
				t.Fatalf("re-key moved the wire group: %v vs %v", row.Meta[MetaMessageIndex], rows[2].Meta[MetaMessageIndex])
			}
		}
	}
}
