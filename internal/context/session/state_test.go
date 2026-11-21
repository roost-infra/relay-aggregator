package session

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func sampleState() core.State {
	return core.State{
		SessionID: "session-1",
		Blocks: []core.Block{{
			BlockID:             "b1",
			RunID:               "r1",
			Tier:                1,
			Topic:               "setup",
			Summary:             "The user configured the project.",
			EffectiveMessageIDs: []string{"m1", "m2"},
			DirectBlockIDs:      []string{},
			Active:              true,
		}},
		Refs: core.RefMap{
			ByRaw: map[string]string{"raw-1": "m1"},
			ByRef: map[string]string{"m1": "raw-1"},
		},
		Nudge:           core.NudgeState{BaselineTokens: 1200, Anchors: map[string]string{"a": "b"}},
		Stats:           core.Stats{TokensCompressed: 900, CompressionCount: 1},
		NextBlockID:     2,
		NextRunID:       2,
		LastComposition: map[string]int64{"text": 10},
	}
}

func lineageState() core.State {
	state := sampleState()
	state.Transcript = &core.Transcript{
		Messages: []core.Message{
			{RawID: "raw-1", Role: "user", ContentType: "text", Text: "hello"},
			{RawID: "raw-2", Role: "assistant", ContentType: "text", Text: "hi"},
		},
		Rows:        2,
		Digest:      "0123456789abcdef",
		UpdatedAt:   1700000000,
		InputTokens: 4023,
	}
	state.Lineage = core.Lineage{
		Order:     []string{"raw-1", "raw-2"},
		Positions: []string{"fp-1", "fp-2"},
		Coverage: map[string]core.BlockCoverage{
			"b1": {Present: 2, Total: 2, EverPresent: true},
		},
		Drift:          core.DriftState{Streak: 1, Since: 1700000000},
		ExpectedRebase: map[string]string{"raw-9": "archived-by-compaction"},
		OrphanStreak:   map[string]int{"b1": 2},
		LastReconcile:  &core.ReconcileSummary{Kind: "resend", Expected: 2, Matched: 2, At: 1700000000},
		LastRewrite:    &core.RewriteDetection{Detected: true, KnownBefore: 30, IncomingTotal: 26, KnownIncoming: 1},
	}
	state.Compaction = &core.CompactionBoundary{At: 1700000000, ArchivedBlocks: []string{"b0"}}
	state.NativeCompaction = &core.CompactionBoundary{At: 1700000001, RebasedAt: 1700000002}
	state.PreCompactionArchive = map[string]core.ArchiveEntry{"b0": {At: 1700000000, Reason: "native compaction"}}
	state.DeadRefs = []string{"m00002"}
	state.Refs.ByRaw[core.RefFloorRawID] = "m00003"
	return state
}

func TestLineageStateSurvivesPersistence(t *testing.T) {
	want := lineageState()
	raw, err := EncodeState(want)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	got, err := DecodeState(raw)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	if got.Transcript == nil || got.Transcript.Rows != 2 || got.Transcript.InputTokens != 4023 {
		t.Fatalf("transcript = %+v", got.Transcript)
	}
	if got.Transcript.Messages[0].RawID != "raw-1" || got.Transcript.Messages[1].Text != "hi" {
		t.Fatalf("transcript rows = %+v", got.Transcript.Messages)
	}
	if len(got.Lineage.Order) != 2 || len(got.Lineage.Positions) != 2 {
		t.Fatalf("backbone = %+v", got.Lineage)
	}
	if got.Lineage.Coverage["b1"].Present != 2 || !got.Lineage.Coverage["b1"].EverPresent {
		t.Fatalf("coverage = %+v", got.Lineage.Coverage)
	}
	if got.Lineage.LastReconcile == nil || got.Lineage.LastReconcile.Kind != "resend" {
		t.Fatalf("last reconcile = %+v", got.Lineage.LastReconcile)
	}
	if got.Lineage.LastRewrite == nil || !got.Lineage.LastRewrite.Detected {
		t.Fatalf("last rewrite = %+v", got.Lineage.LastRewrite)
	}
	if got.Compaction == nil || len(got.Compaction.ArchivedBlocks) != 1 {
		t.Fatalf("compaction = %+v", got.Compaction)
	}
	if got.NativeCompaction == nil || got.NativeCompaction.RebasedAt == 0 {
		t.Fatalf("native compaction = %+v", got.NativeCompaction)
	}
	if got.PreCompactionArchive["b0"].Reason == "" {
		t.Fatalf("archive = %+v", got.PreCompactionArchive)
	}
	if len(got.DeadRefs) != 1 || got.DeadRefs[0] != "m00002" {
		t.Fatalf("dead refs = %+v", got.DeadRefs)
	}
	if got.Refs.ByRaw[core.RefFloorRawID] != "m00003" {
		t.Fatalf("ref floor = %+v", got.Refs.ByRaw)
	}
}

func TestEncodeStateStampsVersion(t *testing.T) {
	raw, err := EncodeState(core.State{SessionID: "s"})
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	st, err := DecodeState(raw)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	if st.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", st.SchemaVersion, CurrentSchemaVersion)
	}
	if CurrentSchemaVersion != 3 {
		t.Fatalf("CurrentSchemaVersion = %d, want 3 (trigger/economics fields)", CurrentSchemaVersion)
	}
}

func TestStateRoundTrip(t *testing.T) {
	want := sampleState()
	raw, err := EncodeState(want)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	got, err := DecodeState(raw)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	if got.SessionID != want.SessionID || len(got.Blocks) != 1 || got.Blocks[0].Summary != want.Blocks[0].Summary {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if got.Refs.ByRef["m1"] != "raw-1" || got.Nudge.Anchors["a"] != "b" {
		t.Fatalf("maps not preserved: %+v", got)
	}
	if got.LastComposition["text"] != 10 {
		t.Fatalf("LastComposition not preserved: %+v", got.LastComposition)
	}
}

func TestEncodeStateRejectsFutureVersion(t *testing.T) {
	_, err := EncodeState(core.State{SchemaVersion: CurrentSchemaVersion + 1})
	if !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("EncodeState error = %v, want ErrUnsupportedSchemaVersion", err)
	}
	if _, err := EncodeState(core.State{SchemaVersion: -1}); !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("negative version error = %v", err)
	}
}

func TestEncodeStateDoesNotMutateInput(t *testing.T) {
	in := sampleState()
	in.SchemaVersion = 0
	if _, err := EncodeState(in); err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	if in.SchemaVersion != 0 {
		t.Fatalf("EncodeState mutated caller state: %d", in.SchemaVersion)
	}
}

func TestDecodeStateRejectsFutureVersion(t *testing.T) {
	raw, err := json.Marshal(core.State{SessionID: "s", SchemaVersion: CurrentSchemaVersion + 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = DecodeState(raw)
	if !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("DecodeState error = %v, want ErrUnsupportedSchemaVersion", err)
	}
}

func TestDecodeStateRejectsNegativeVersion(t *testing.T) {
	raw, err := json.Marshal(core.State{SchemaVersion: -1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeState(raw); !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("DecodeState error = %v, want ErrUnsupportedSchemaVersion", err)
	}
}

func TestDecodeStateAcceptsZeroVersion(t *testing.T) {
	raw, err := json.Marshal(core.State{SessionID: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := DecodeState(raw)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	if st.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = %d, want normalised %d", st.SchemaVersion, CurrentSchemaVersion)
	}
}

func TestDecodeStateRejectsBadJSON(t *testing.T) {
	for _, raw := range [][]byte{nil, {}, []byte("null"), []byte("{"), []byte(`"str"`)} {
		if _, err := DecodeState(raw); err == nil {
			t.Fatalf("DecodeState(%q) succeeded, want error", raw)
		}
	}
}

// v1StateJSON is a representative state blob written by the previous build. It
// contains only the v1 contract fields: no usage meter, system anchors, cache
// marks, composition snapshot, transcript, lineage, compaction bookkeeping or
// dead refs. v2 added all of those without renaming or retyping a v1 field, so
// this fixture is what "old state" means for the migration.
const v1StateJSON = `{
  "session_id": "legacy-session",
  "blocks": [
    {
      "block_id": "b1",
      "run_id": "r1",
      "tier": 1,
      "topic": "setup",
      "summary": "The user configured the project.",
      "direct_message_ids": ["raw-1", "raw-2"],
      "effective_message_ids": ["raw-1", "raw-2"],
      "direct_block_ids": [],
      "created_at": 1700000000,
      "survived_count": 2,
      "generation": "old",
      "active": true
    }
  ],
  "refs": {
    "by_raw": {"raw-1": "m1", "raw-2": "m2"},
    "by_ref": {"m1": "raw-1", "m2": "raw-2"}
  },
  "nudge": {
    "last_per_message_nudge_tokens": 1200,
    "last_nudge_shown_tokens": 1200,
    "baseline_tokens": 1000,
    "last_compression_at": 1700000100,
    "last_compression_tokens": 800,
    "anchors": {"goal": "ship"}
  },
  "stats": {
    "tokens_compressed": 900,
    "compression_count": 1,
    "failed_compressions": 0
  },
  "next_block_id": 2,
  "next_run_id": 2,
  "schema_version": 1
}`

// TestSchemaVersionMatchesCore pins the serializer version to the kernel's
// schema constant: a future additive kernel change bumps one place, and the
// engine's "unsupported state schema version" failure cannot come back.
func TestSchemaVersionMatchesCore(t *testing.T) {
	if CurrentSchemaVersion != core.SchemaVersion {
		t.Fatalf("session.CurrentSchemaVersion = %d, core.SchemaVersion = %d", CurrentSchemaVersion, core.SchemaVersion)
	}
	if CurrentSchemaVersion < 2 {
		t.Fatalf("CurrentSchemaVersion = %d, want >= 2 (v2 added the usage/cache/lineage fields)", CurrentSchemaVersion)
	}
}

// TestDecodeStateUpgradesV1 covers the v1 -> v2 migration: a v1 blob decodes,
// every v1 field survives untouched, every additive v2 field defaults, and the
// result is restamped as v2 when re-encoded.
func TestDecodeStateUpgradesV1(t *testing.T) {
	st, err := DecodeState([]byte(v1StateJSON))
	if err != nil {
		t.Fatalf("DecodeState(v1): %v", err)
	}
	if st.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", st.SchemaVersion, CurrentSchemaVersion)
	}
	if CurrentSchemaVersion != 3 {
		t.Fatalf("CurrentSchemaVersion = %d, want 3 (trigger/economics fields)", CurrentSchemaVersion)
	}
	// v1 fields are preserved byte-for-byte in value.
	if st.SessionID != "legacy-session" || len(st.Blocks) != 1 {
		t.Fatalf("v1 identity lost: %+v", st)
	}
	block := st.Blocks[0]
	if block.BlockID != "b1" || block.Summary != "The user configured the project." ||
		block.Generation != "old" || !block.Active || len(block.EffectiveMessageIDs) != 2 {
		t.Fatalf("v1 block lost: %+v", block)
	}
	if st.Refs.ByRaw["raw-1"] != "m1" || st.Refs.ByRef["m1"] != "raw-1" {
		t.Fatalf("v1 refs lost: %+v", st.Refs)
	}
	if st.Nudge.BaselineTokens != 1000 || st.Nudge.Anchors["goal"] != "ship" || st.Stats.TokensCompressed != 900 {
		t.Fatalf("v1 nudge/stats lost: %+v %+v", st.Nudge, st.Stats)
	}
	if st.NextBlockID != 2 || st.NextRunID != 2 {
		t.Fatalf("v1 counters lost: %d/%d", st.NextBlockID, st.NextRunID)
	}

	// Every additive v2 field defaults to a usable zero value.
	if st.Usage != nil {
		t.Fatalf("v1 state gained a usage meter: %+v", st.Usage)
	}
	if st.CacheMarks != nil || st.SystemAnchors != nil {
		t.Fatalf("v1 state gained cache/anchor data: marks=%v anchors=%v", st.CacheMarks, st.SystemAnchors)
	}
	if st.LastComposition != nil || st.LastRanges != nil {
		t.Fatalf("v1 state gained composition snapshots: %+v %+v", st.LastComposition, st.LastRanges)
	}
	if st.Transcript != nil || st.Compaction != nil || st.NativeCompaction != nil ||
		st.PreCompactionArchive != nil || st.DeadRefs != nil {
		t.Fatalf("v1 state gained v2 lineage fields: %+v", st)
	}

	// Re-encoding stamps v2 and stays lossless across a second decode.
	encoded, err := EncodeState(st)
	if err != nil {
		t.Fatalf("EncodeState(upgraded v1): %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("decode encoded state: %v", err)
	}
	if version, _ := raw["schema_version"].(float64); int(version) != CurrentSchemaVersion {
		t.Fatalf("encoded schema_version = %v, want %d", raw["schema_version"], CurrentSchemaVersion)
	}
	again, err := DecodeState(encoded)
	if err != nil {
		t.Fatalf("DecodeState(round trip): %v", err)
	}
	if again.SessionID != st.SessionID || len(again.Blocks) != len(st.Blocks) ||
		again.Nudge.BaselineTokens != st.Nudge.BaselineTokens {
		t.Fatalf("upgraded state did not round trip: %+v", again)
	}
}

// TestUpgradedV1StateUsableByKernel proves the additive defaults are not just
// decodable but usable: the kernel's ensureState fills the v2 maps old blobs
// never had, and ProcessTurn runs without panicking on the upgraded state.
func TestUpgradedV1StateUsableByKernel(t *testing.T) {
	st, err := DecodeState([]byte(v1StateJSON))
	if err != nil {
		t.Fatalf("DecodeState(v1): %v", err)
	}
	messages := []core.Message{
		{RawID: "raw-1", Role: "user", ContentType: "text", Text: "first"},
		{RawID: "raw-2", Role: "assistant", ContentType: "text", Text: "second"},
		{RawID: "raw-3", Role: "user", ContentType: "text", Text: "third"},
	}
	result := core.New().ProcessTurn(messages, st, core.DefaultConfig(), 1000)
	if result.State.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("kernel restamped schema %d, want %d", result.State.SchemaVersion, CurrentSchemaVersion)
	}
	if result.State.Refs.ByRaw == nil || result.State.Nudge.Anchors == nil {
		t.Fatalf("kernel did not repair v1 maps: %+v", result.State)
	}
	if len(result.Messages) == 0 {
		t.Fatal("kernel returned no messages for upgraded v1 state")
	}
}
