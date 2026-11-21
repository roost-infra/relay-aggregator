package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

// Generated from the billion-context proxy with node --import tsx
// (testdata/gen/session_layer.mts): src/session.ts (effective config, status
// baselines, nudge stamps, anchors, transient notes), src/session-gc.ts and the
// persistence snapshot surfaces. The generator pins Date.now and points the
// config file at a nonexistent path.

const sessionFixtureNow int64 = 1_700_000_000_000

type configView struct {
	ModelContextLimit      int      `json:"modelContextLimit"`
	PreserveRecentMessages int      `json:"preserveRecentMessages"`
	PreserveRecentTokens   int      `json:"preserveRecentTokens"`
	MinCompressRange       int      `json:"minCompressRange"`
	MaxSummaryLength       int      `json:"maxSummaryLength"`
	MinSummaryLength       int      `json:"minSummaryLength"`
	NudgeGrowthFloor       float64  `json:"nudgeGrowthFloor"`
	NudgeGrowthCap         float64  `json:"nudgeGrowthCap"`
	MaxContextLimitPct     float64  `json:"maxContextLimitPct"`
	EmergencyThresholdPct  float64  `json:"emergencyThresholdPct"`
	TruncateThreshold      float64  `json:"truncateThreshold"`
	ProtectedTools         []string `json:"protectedTools"`
}

func configViewOf(config Config) configView {
	return configView{
		ModelContextLimit:      config.ModelContextLimit,
		PreserveRecentMessages: config.PreserveRecentMessages,
		PreserveRecentTokens:   config.PreserveRecentTokens,
		MinCompressRange:       config.Compress.MinCompressRange,
		MaxSummaryLength:       config.Compress.MaxSummaryLength,
		MinSummaryLength:       config.Compress.MinSummaryLength,
		NudgeGrowthFloor:       config.Nudge.GrowthFloor,
		NudgeGrowthCap:         config.Nudge.GrowthCap,
		MaxContextLimitPct:     config.Nudge.MaxContextLimitPct,
		EmergencyThresholdPct:  config.Nudge.EmergencyThresholdPct,
		TruncateThreshold:      config.Truncate.Threshold,
		ProtectedTools:         config.ProtectedTools,
	}
}

func literalSession() *Session {
	session := &Session{
		ID:                "sess",
		Stats:             ZeroStats(),
		Metadata:          map[string]any{"biliVersion": "fixture"},
		State:             CreateInitialState(),
		Transient:         &SessionTransient{},
		BlockContents:     NewLazyBlockContents("sess", nil, nil),
		PendingRetrievals: []PendingRetrieval{},
		CreatedAt:         sessionFixtureNow,
		LastSeen:          sessionFixtureNow,
	}
	return session
}

func TestSessionGoldenEffectiveConfig(t *testing.T) {
	data, err := os.ReadFile("testdata/session_layer.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ConfigResolution struct {
			EpochMatches  bool       `json:"epochMatches"`
			Stored        configView `json:"stored"`
			Resolved      configView `json:"resolved"`
			StaleResolved configView `json:"staleResolved"`
			Unstamped     configView `json:"unstamped"`
			MetadataKeys  []string   `json:"metadataKeys"`
		} `json:"configResolution"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	previous := ConfigFileEpoch
	ConfigFileEpoch = func() string { return "" }
	t.Cleanup(func() { ConfigFileEpoch = previous })

	configured := DefaultConfig(200000, ConfigOverrides{
		PreserveRecentMessages: intPtr(7),
		Nudge: &NudgeConfigOverrides{
			GrowthFloor: floatPtr(21000),
			GrowthCap:   floatPtr(31000),
		},
	})
	fallback := DefaultConfig(100000, ConfigOverrides{PreserveRecentMessages: intPtr(9)})

	session := literalSession()
	StoreEffectiveConfig(session, configured)
	keys := make([]string, 0, len(session.Metadata))
	for key := range session.Metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, fixture.ConfigResolution.MetadataKeys) {
		t.Fatalf("metadata keys = %v, want %v", keys, fixture.ConfigResolution.MetadataKeys)
	}
	if got := configViewOf(configured); !reflect.DeepEqual(got, fixture.ConfigResolution.Stored) {
		t.Fatalf("stored view = %+v, want %+v", got, fixture.ConfigResolution.Stored)
	}
	resolved := EffectiveConfig(session, fallback)
	if got := configViewOf(resolved); !reflect.DeepEqual(got, fixture.ConfigResolution.Resolved) {
		t.Fatalf("resolved view = %+v, want %+v", got, fixture.ConfigResolution.Resolved)
	}
	session.Metadata["effectiveConfigEpoch"] = "definitely-stale-epoch"
	stale := EffectiveConfig(session, fallback)
	if got := configViewOf(stale); !reflect.DeepEqual(got, fixture.ConfigResolution.StaleResolved) {
		t.Fatalf("stale view = %+v, want %+v", got, fixture.ConfigResolution.StaleResolved)
	}
	unstamped := EffectiveConfig(literalSession(), fallback)
	if got := configViewOf(unstamped); !reflect.DeepEqual(got, fixture.ConfigResolution.Unstamped) {
		t.Fatalf("unstamped view = %+v, want %+v", got, fixture.ConfigResolution.Unstamped)
	}
}

type baselineExpected struct {
	Evidence   float64      `json:"evidence"`
	CycleStale bool         `json:"cycleStale"`
	Status     float64      `json:"status"`
	StaleSmall *float64     `json:"staleSmall"`
	Best       *ContextBest `json:"best"`
}

func TestSessionGoldenBaselines(t *testing.T) {
	var fixture struct {
		BaselineCases []struct {
			Name     string           `json:"name"`
			Stats    SessionStats     `json:"stats"`
			Expected baselineExpected `json:"expected"`
		} `json:"baselineCases"`
		BestCases []struct {
			Name     string         `json:"name"`
			Stats    SessionStats   `json:"stats"`
			Metadata map[string]any `json:"metadata"`
			Expected *ContextBest   `json:"expected"`
		} `json:"bestCases"`
	}
	loadSessionFixture(t, &fixture)
	for _, test := range fixture.BaselineCases {
		session := literalSession()
		session.Stats = test.Stats
		staleSmall, _ := StaleSmallAnchorFallback(test.Stats, test.Stats.LastInputTokens)
		got := baselineExpected{
			Evidence:   EvidenceInputBaseline(test.Stats),
			CycleStale: UsageAnchorCycleStale(test.Stats),
			Status:     StatusInputBaseline(session),
			Best:       DisplayContextBest(ContextBestSource{Stats: test.Stats, Metadata: map[string]any{"contextTokensAt": float64(sessionFixtureNow)}}),
		}
		if staleSmall != 0 {
			got.StaleSmall = &staleSmall
		}
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: baseline = %+v, want %+v", test.Name, got, test.Expected)
		}
	}
	for _, test := range fixture.BestCases {
		got := DisplayContextBest(ContextBestSource{Stats: test.Stats, Metadata: test.Metadata})
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: displayContextBest = %+v, want %+v", test.Name, got, test.Expected)
		}
	}
}

func TestSessionGoldenNudgeAndAnchors(t *testing.T) {
	var fixture struct {
		NudgeStamps struct {
			Stamps   NudgeStamps `json:"stamps"`
			Restored NudgeStamps `json:"restored"`
			Rejected struct {
				Shown  float64         `json:"shown"`
				ByTier map[int]float64 `json:"byTier"`
				Held   bool            `json:"held"`
			} `json:"rejected"`
			AfterRelease struct {
				Held bool `json:"held"`
			} `json:"afterRelease"`
		} `json:"nudgeStamps"`
		PostRebuildAnchor struct {
			Steps []struct {
				Step     string             `json:"step"`
				Tokens   float64            `json:"tokens"`
				Stamp    *PostRebuildAnchor `json:"stamp"`
				HasStamp *bool              `json:"hasStamp"`
			} `json:"steps"`
			CorruptTokens float64 `json:"corruptTokens"`
			MapTokens     float64 `json:"mapTokens"`
			Negative      struct {
				Tokens   float64 `json:"tokens"`
				HasStamp bool    `json:"hasStamp"`
			} `json:"negative"`
		} `json:"postRebuildAnchor"`
	}
	loadSessionFixture(t, &fixture)

	session := literalSession()
	session.State.Nudge.LastPerMessageNudgeTokens = 1000
	session.State.Nudge.LastNudgeShownTokens = 1234
	session.State.Nudge.LastShownByTier = map[int]float64{1: 100, 2: 200}
	stamps := NudgeStampsOf(session)
	if !reflect.DeepEqual(stamps, fixture.NudgeStamps.Stamps) {
		t.Fatalf("stamps = %+v, want %+v", stamps, fixture.NudgeStamps.Stamps)
	}
	session.State.Nudge.LastNudgeShownTokens = 9999
	session.State.Nudge.LastShownByTier = map[int]float64{3: 300}
	RestoreNudgeStamps(session, stamps)
	restored := NudgeStampsOf(session)
	if !reflect.DeepEqual(restored, fixture.NudgeStamps.Restored) {
		t.Fatalf("restored = %+v, want %+v", restored, fixture.NudgeStamps.Restored)
	}
	RejectNudge(session, restored, 400, nil)
	rejected := struct {
		Shown  float64
		ByTier map[int]float64
		Held   bool
	}{session.State.Nudge.LastNudgeShownTokens, session.State.Nudge.LastShownByTier, session.Transient.NudgeHeldAfterReject}
	if !reflect.DeepEqual(rejected, struct {
		Shown  float64
		ByTier map[int]float64
		Held   bool
	}{fixture.NudgeStamps.Rejected.Shown, fixture.NudgeStamps.Rejected.ByTier, fixture.NudgeStamps.Rejected.Held}) {
		t.Fatalf("rejected = %+v, want %+v", rejected, fixture.NudgeStamps.Rejected)
	}
	ReleaseNudgeHold(session)
	if session.Transient.NudgeHeldAfterReject {
		t.Fatal("releaseNudgeHold must clear the hold")
	}

	type anchorStep struct {
		Step     string
		Tokens   float64
		Stamp    *PostRebuildAnchor
		HasStamp *bool
	}
	anchorSession := literalSession()
	capture := func(step string) anchorStep {
		record := anchorStep{Step: step, Tokens: PostRebuildAnchorTokens(anchorSession)}
		if raw, exists := anchorSession.Metadata["postRebuildAnchor"]; exists {
			anchor, _ := postRebuildAnchorOf(anchorSession)
			_ = raw
			record.Stamp = &anchor
		} else {
			no := false
			record.HasStamp = &no
		}
		return record
	}
	steps := []anchorStep{}
	SetPostRebuildAnchor(anchorSession, 4321)
	steps = append(steps, capture("set"))
	TickPostRebuildAnchor(anchorSession)
	steps = append(steps, capture("tick1"))
	TickPostRebuildAnchor(anchorSession)
	TickPostRebuildAnchor(anchorSession)
	steps = append(steps, capture("tick3"))
	SetPostRebuildAnchor(anchorSession, 100)
	ClearPostRebuildAnchor(anchorSession)
	steps = append(steps, capture("cleared"))
	if len(steps) != len(fixture.PostRebuildAnchor.Steps) {
		t.Fatalf("anchor steps = %d, want %d", len(steps), len(fixture.PostRebuildAnchor.Steps))
	}
	for index, want := range fixture.PostRebuildAnchor.Steps {
		got := steps[index]
		if got.Step != want.Step || got.Tokens != want.Tokens {
			t.Fatalf("anchor step %d = %+v, want %+v", index, got, want)
		}
		if want.Stamp != nil {
			if got.Stamp == nil || !reflect.DeepEqual(*got.Stamp, *want.Stamp) {
				t.Fatalf("anchor step %d stamp = %+v, want %+v", index, got.Stamp, want.Stamp)
			}
		}
		if want.HasStamp != nil {
			if got.HasStamp == nil || *got.HasStamp != *want.HasStamp {
				t.Fatalf("anchor step %d hasStamp = %v, want %v", index, got.HasStamp, want.HasStamp)
			}
		}
	}
	corrupt := literalSession()
	corrupt.Metadata["postRebuildAnchor"] = map[string]any{"tokens": "bad"}
	if got := PostRebuildAnchorTokens(corrupt); got != fixture.PostRebuildAnchor.CorruptTokens {
		t.Fatalf("corrupt tokens = %v, want %v", got, fixture.PostRebuildAnchor.CorruptTokens)
	}
	mapped := literalSession()
	mapped.Metadata["postRebuildAnchor"] = map[string]any{"tokens": 5.0}
	if got := PostRebuildAnchorTokens(mapped); got != fixture.PostRebuildAnchor.MapTokens {
		t.Fatalf("map tokens = %v, want %v", got, fixture.PostRebuildAnchor.MapTokens)
	}
	negative := literalSession()
	SetPostRebuildAnchor(negative, -1)
	_, hasStamp := negative.Metadata["postRebuildAnchor"]
	if PostRebuildAnchorTokens(negative) != fixture.PostRebuildAnchor.Negative.Tokens || hasStamp != fixture.PostRebuildAnchor.Negative.HasStamp {
		t.Fatalf("negative anchor = %v/%v, want %+v", PostRebuildAnchorTokens(negative), hasStamp, fixture.PostRebuildAnchor.Negative)
	}
}

func TestSessionGoldenTransientNotes(t *testing.T) {
	var fixture struct {
		TransientNotes struct {
			Truncated struct {
				Fresh               *TruncatedUpstream `json:"fresh"`
				NonConsuming        *TruncatedUpstream `json:"nonConsuming"`
				Expired             *TruncatedUpstream `json:"expired"`
				ExpiredStampDropped bool               `json:"expiredStampDropped"`
				Empty               *TruncatedUpstream `json:"empty"`
			} `json:"truncated"`
			Aborted struct {
				Pending   AbortReanchor `json:"pending"`
				Unchanged struct {
					Fired bool       `json:"fired"`
					Nudge NudgeState `json:"nudge"`
				} `json:"unchanged"`
				Absorbed struct {
					Pending AbortReanchor `json:"pending"`
					Nudge   NudgeState    `json:"nudge"`
					Flag    bool          `json:"flag"`
				} `json:"absorbed"`
				Expired struct {
					Flag  bool       `json:"flag"`
					Nudge NudgeState `json:"nudge"`
				} `json:"expired"`
				ZeroMeterStamped bool `json:"zeroMeterStamped"`
			} `json:"aborted"`
		} `json:"transientNotes"`
		Diagnostics struct {
			Warned     *bool `json:"warned"`
			NoMetadata *bool `json:"noMetadata"`
		} `json:"diagnostics"`
	}
	loadSessionFixture(t, &fixture)
	now := sessionFixtureNow

	truncated := literalSession()
	NoteTruncatedUpstreamAt(truncated, "anthropic", TruncatedCauseEOF, now)
	if got := TruncatedUpstreamOfAt(truncated, now); !reflect.DeepEqual(got, fixture.TransientNotes.Truncated.Fresh) {
		t.Fatalf("fresh truncated = %+v, want %+v", got, fixture.TransientNotes.Truncated.Fresh)
	}
	if got := TruncatedUpstreamOfAt(truncated, now); !reflect.DeepEqual(got, fixture.TransientNotes.Truncated.NonConsuming) {
		t.Fatalf("non-consuming read = %+v, want %+v", got, fixture.TransientNotes.Truncated.NonConsuming)
	}
	expired := literalSession()
	expired.Transient.TruncatedUpstream = &TruncatedUpstream{At: now - 300001, Protocol: "openai", Cause: TruncatedCauseReadError}
	if got := TruncatedUpstreamOfAt(expired, now); !reflect.DeepEqual(got, fixture.TransientNotes.Truncated.Expired) {
		t.Fatalf("expired truncated = %+v", got)
	}
	if (expired.Transient.TruncatedUpstream == nil) != fixture.TransientNotes.Truncated.ExpiredStampDropped {
		t.Fatal("expired truncated stamp must be dropped on read")
	}
	if got := TruncatedUpstreamOfAt(literalSession(), now); !reflect.DeepEqual(got, fixture.TransientNotes.Truncated.Empty) {
		t.Fatalf("empty truncated = %+v", got)
	}

	aborted := literalSession()
	aborted.Stats.LastInputTokens = 50000
	NoteAbortedTurnAt(aborted, now)
	pending := *aborted.Transient.AbortReanchor
	if !reflect.DeepEqual(pending, fixture.TransientNotes.Aborted.Pending) {
		t.Fatalf("pending abort = %+v, want %+v", pending, fixture.TransientNotes.Aborted.Pending)
	}
	AbsorbAbortedTurnGrowthAt(aborted, 50000, now, nil)
	unchanged := struct {
		Fired bool
		Nudge NudgeState
	}{aborted.Transient.AbortReanchor != nil, aborted.State.Nudge}
	if !reflect.DeepEqual(unchanged, struct {
		Fired bool
		Nudge NudgeState
	}{fixture.TransientNotes.Aborted.Unchanged.Fired, fixture.TransientNotes.Aborted.Unchanged.Nudge}) {
		t.Fatalf("unchanged abort = %+v, want %+v", unchanged, fixture.TransientNotes.Aborted.Unchanged)
	}
	AbsorbAbortedTurnGrowthAt(aborted, 51000, now, nil)
	absorbed := struct {
		Pending AbortReanchor
		Nudge   NudgeState
		Flag    bool
	}{pending, aborted.State.Nudge, aborted.Transient.AbortReanchor != nil}
	wantAbsorbed := struct {
		Pending AbortReanchor
		Nudge   NudgeState
		Flag    bool
	}{fixture.TransientNotes.Aborted.Absorbed.Pending, fixture.TransientNotes.Aborted.Absorbed.Nudge, fixture.TransientNotes.Aborted.Absorbed.Flag}
	if !reflect.DeepEqual(absorbed, wantAbsorbed) {
		t.Fatalf("absorbed = %+v, want %+v", absorbed, wantAbsorbed)
	}
	expiredAbort := literalSession()
	expiredAbort.Transient.AbortReanchor = &AbortReanchor{Anchor: 100, At: now - 1800001}
	expiredAbort.Stats.LastInputTokens = 100
	AbsorbAbortedTurnGrowthAt(expiredAbort, 200, now, nil)
	expiredGot := struct {
		Flag  bool
		Nudge NudgeState
	}{expiredAbort.Transient.AbortReanchor != nil, expiredAbort.State.Nudge}
	if !reflect.DeepEqual(expiredGot, struct {
		Flag  bool
		Nudge NudgeState
	}{fixture.TransientNotes.Aborted.Expired.Flag, fixture.TransientNotes.Aborted.Expired.Nudge}) {
		t.Fatalf("expired abort = %+v", expiredGot)
	}
	zeroMeter := literalSession()
	NoteAbortedTurnAt(zeroMeter, now)
	if (zeroMeter.Transient.AbortReanchor != nil) != fixture.TransientNotes.Aborted.ZeroMeterStamped {
		t.Fatal("zero meter must not stamp an abort re-anchor")
	}

	diagnostic := literalSession()
	diagnostic.Stats.LastInputTokens = 1234
	source := "usage"
	diagnostic.Stats.LastInputTokensSource = &source
	DiagnoseSuccessWithoutUsage(diagnostic, "openai", nil)
	if got := diagnostic.Metadata["warnedNoUsage"]; !reflect.DeepEqual(got, true) {
		t.Fatalf("warnedNoUsage = %v", got)
	}
	DiagnoseSuccessWithoutUsage(diagnostic, "openai", nil)
	DiagnoseSuccessWithoutUsage(&Session{ID: "x", Stats: ZeroStats()}, "x", nil)
	if diagnostic.Metadata["warnedNoUsage"] != true {
		t.Fatal("diagnostic warning must stay set")
	}
}

type gcFileViewFixture struct {
	ID             *string  `json:"id"`
	SavedAt        *float64 `json:"savedAt"`
	ContextTokens  *float64 `json:"contextTokens"`
	EverCompressed *bool    `json:"everCompressed"`
	RawInputTokens *float64 `json:"rawInputTokens"`
	StoredTokens   *float64 `json:"storedTokens"`
}

func fileViewFixtureOf(view *FileView) *gcFileViewFixture {
	if view == nil {
		return nil
	}
	out := &gcFileViewFixture{ID: view.ID}
	savedAt := float64(view.SavedAt)
	contextTokens := view.ContextTokens
	everCompressed := view.EverCompressed
	out.SavedAt = &savedAt
	out.ContextTokens = &contextTokens
	out.EverCompressed = &everCompressed
	out.RawInputTokens = view.RawInputTokens
	out.StoredTokens = view.StoredTokens
	return out
}

type gcResultFixture struct {
	Removed           int   `json:"removed"`
	Kept              int   `json:"kept"`
	Unreadable        int   `json:"unreadable"`
	BytesFreed        int64 `json:"bytesFreed"`
	CompanionsRemoved int   `json:"companionsRemoved"`
	ImgDirsRemoved    int   `json:"imgDirsRemoved"`
}

func TestSessionGoldenGcDecisions(t *testing.T) {
	var fixture struct {
		GcViews []struct {
			Name string             `json:"name"`
			View *gcFileViewFixture `json:"view"`
		} `json:"gcViews"`
		StoreDocs []struct {
			Name   string `json:"name"`
			Tokens *int   `json:"tokens"`
		} `json:"storeDocs"`
		GcEligibility []struct {
			Name     string `json:"name"`
			Eligible bool   `json:"eligible"`
		} `json:"gcEligibility"`
		GcConfigs []struct {
			Name   string   `json:"name"`
			Config GCConfig `json:"config"`
		} `json:"gcConfigs"`
		GcSweep struct {
			Result         gcResultFixture `json:"result"`
			RemainingFiles []string        `json:"remainingFiles"`
			ImageDirs      []string        `json:"imageDirs"`
		} `json:"gcSweep"`
	}
	loadSessionFixture(t, &fixture)

	parsedCases := []any{
		map[string]any{"id": "s1", "savedAt": 1000.0, "payload": map[string]any{"state": map[string]any{"blocks": []any{}}, "blockContents": map[string]any{}, "stats": map[string]any{"contextTokens": 100.0}, "metadata": map[string]any{"rawInputTokens": 200.0}}},
		map[string]any{"id": "s2", "savedAt": 2000.0, "contextTokens": 300.0},
		map[string]any{"savedAt": 3000.0, "state": map[string]any{"blocks": []any{map[string]any{"blockId": "b1"}}}},
		map[string]any{"savedAt": 3000.0, "blockContents": map[string]any{"b1": map[string]any{}}},
		map[string]any{"state": map[string]any{}},
		map[string]any{"savedAt": "x"},
		map[string]any{"savedAt": 1.0, "state": []any{}},
		map[string]any{"savedAt": 1.0, "state": map[string]any{"blocks": map[string]any{}}},
		map[string]any{"savedAt": 1.0, "stats": 5.0},
		map[string]any{"savedAt": 1.0, "stats": map[string]any{"contextTokens": -1.0}},
		map[string]any{"savedAt": 1.0, "metadata": map[string]any{"rawInputTokens": "5"}},
		map[string]any{"savedAt": "12", "state": map[string]any{"blocks": []any{}}},
	}
	for index, test := range fixture.GcViews {
		if index >= len(parsedCases) {
			t.Fatalf("unexpected gc view %q", test.Name)
		}
		got := fileViewFixtureOf(ViewFromParsed(parsedCases[index]))
		if !reflect.DeepEqual(got, test.View) {
			t.Fatalf("%s: view = %+v, want %+v", test.Name, got, test.View)
		}
	}

	storeDocs := []any{
		map[string]any{"version": 1.0, "byHash": map[string]any{"h1": "hello", "h2": "世界"}, "byRef": map[string]any{"m1": map[string]any{"hash": "h1"}}},
		map[string]any{"version": 2.0, "byHash": map[string]any{}, "byRef": map[string]any{}},
		map[string]any{"version": 1.0, "byHash": map[string]any{}},
		map[string]any{"version": 1.0, "byHash": map[string]any{"h1": 5.0}, "byRef": map[string]any{}},
		map[string]any{"version": 1.0, "byHash": map[string]any{}, "byRef": map[string]any{}},
		[]any{},
	}
	for index, test := range fixture.StoreDocs {
		got := ContentStoreTokens(storeDocs[index])
		if !reflect.DeepEqual(got, test.Tokens) {
			t.Fatalf("%s: store tokens = %v, want %v", test.Name, got, test.Tokens)
		}
	}

	eligibility := []struct {
		view FileView
		now  int64
		cfg  GCConfig
	}{
		{FileView{SavedAt: 1000, ContextTokens: 500, RawInputTokens: floatPtr(700), StoredTokens: floatPtr(100)}, 10_000_000_000, GCConfig{MaxAgeMs: 604800000, MaxTokens: 1000}},
		{FileView{SavedAt: 9_999_999_000, ContextTokens: 500}, 10_000_000_000, GCConfig{MaxAgeMs: 604800000, MaxTokens: 1000}},
		{FileView{SavedAt: 1000, ContextTokens: 500, EverCompressed: true}, 10_000_000_000, GCConfig{MaxAgeMs: 604800000, MaxTokens: 1000}},
		{FileView{SavedAt: 1000, ContextTokens: 10, RawInputTokens: floatPtr(2000)}, 10_000_000_000, GCConfig{MaxAgeMs: 604800000, MaxTokens: 1000}},
		{FileView{SavedAt: 1000, ContextTokens: 900}, 10_000_000_000, GCConfig{MaxAgeMs: 604800000, MaxTokens: 1000}},
		{FileView{SavedAt: 1000, ContextTokens: 900, StoredTokens: floatPtr(200)}, 10_000_000_000, GCConfig{MaxAgeMs: 604800000, MaxTokens: 1000}},
	}
	for index, test := range fixture.GcEligibility {
		if got := IsGcEligible(&eligibility[index].view, eligibility[index].now, eligibility[index].cfg); got != test.Eligible {
			t.Fatalf("%s: eligible = %v, want %v", test.Name, got, test.Eligible)
		}
	}

	configCases := []map[string]string{
		{},
		{"BILI_SESSION_GC": "1"},
		{"BILI_SESSION_GC": "TRUE"},
		{"BILI_SESSION_GC": "yes"},
		{"BILI_SESSION_GC": "on", "BILI_SESSION_GC_MAX_AGE_DAYS": "3", "BILI_SESSION_GC_MAX_TOKENS": "500000", "BILI_SESSION_GC_INTERVAL_MS": "60000"},
		{"BILI_SESSION_GC": "1", "BILI_SESSION_GC_MAX_AGE_DAYS": "0", "BILI_SESSION_GC_MAX_TOKENS": "-4", "BILI_SESSION_GC_INTERVAL_MS": "abc"},
	}
	keys := []string{"BILI_SESSION_GC", "BILI_SESSION_GC_MAX_AGE_DAYS", "BILI_SESSION_GC_MAX_TOKENS", "BILI_SESSION_GC_INTERVAL_MS"}
	for index, test := range fixture.GcConfigs {
		for _, key := range keys {
			t.Setenv(key, "")
			os.Unsetenv(key)
		}
		for key, value := range configCases[index] {
			os.Setenv(key, value)
		}
		got := GCConfigFromEnv()
		for _, key := range keys {
			os.Unsetenv(key)
		}
		if !reflect.DeepEqual(got, test.Config) {
			t.Fatalf("%s: config = %+v, want %+v", test.Name, got, test.Config)
		}
	}

	// Replay the sweep the generator ran, using this port's pure decisions.
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	imgRoot := filepath.Join(root, "img")
	now := sessionFixtureNow
	old := time.UnixMilli(now - 30*86_400_000)
	write := func(rel string, value any, mtime time.Time) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(full, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	oldSmall := map[string]any{"id": "sess-old-small", "savedAt": float64(now - 30*86_400_000), "state": map[string]any{"blocks": []any{}}, "metadata": map[string]any{"rawInputTokens": 100.0}}
	write("anthropic/old-small.json", oldSmall, old)
	write("anthropic/old-compressed.json", map[string]any{"savedAt": float64(now - 30*86_400_000), "state": map[string]any{"blocks": []any{map[string]any{"blockId": "b1"}}}}, old)
	write("anthropic/old-with-store.json", map[string]any{"savedAt": float64(now - 30*86_400_000), "state": map[string]any{"blocks": []any{}}, "metadata": map[string]any{"rawInputTokens": 100.0}}, old)
	write("anthropic/old-with-store.content-store.json", map[string]any{"version": 1.0, "byHash": map[string]any{"h1": "hello"}, "byRef": map[string]any{"m1": map[string]any{"hash": "h1"}}}, old)
	write("anthropic/young.json", map[string]any{"savedAt": float64(now - 86_400_000), "state": map[string]any{"blocks": []any{}}}, time.UnixMilli(now-86_400_000))
	write("anthropic/orphan.content-store.json", map[string]any{"version": 1.0, "byHash": map[string]any{"h1": "orphan"}, "byRef": map[string]any{"m1": map[string]any{"hash": "h1"}}}, old)
	write("anthropic/referenced.content-store.json", map[string]any{"version": 1.0, "byHash": map[string]any{"h1": "referenced"}, "byRef": map[string]any{"m1": map[string]any{"hash": "h1"}}}, old)
	write("anthropic/referenced.json", map[string]any{"savedAt": float64(now - 30*86_400_000), "state": map[string]any{"blocks": []any{map[string]any{"blockId": "b9"}}}}, old)
	write("anthropic/unreadable.json", "not-json-object", old)
	write(".hidden.json", map[string]any{"savedAt": float64(now - 30*86_400_000)}, old)
	if err := os.MkdirAll(filepath.Join(imgRoot, "sess-old-small"), 0o755); err != nil {
		t.Fatal(err)
	}
	staleDir := filepath.Join(imgRoot, "stale-dir")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staleDir, old, old); err != nil {
		t.Fatal(err)
	}

	cfg := GCConfig{Enabled: true, MaxAgeMs: 7 * GCDayMs, MaxTokens: 1_000_000}
	result := gcResultFixture{}
	var sessionFiles []string
	var companions []string
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name := entry.Name()
		if !hasSuffix(name, ".json") || hasPrefix(name, ".") || contains(name, ".tmp-") {
			return nil
		}
		if hasSuffix(name, ".content-store.json") {
			companions = append(companions, path)
		} else {
			sessionFiles = append(sessionFiles, path)
		}
		return nil
	})
	sort.Strings(sessionFiles)
	lookup := SessionSuffixLookup(sessionFiles)
	deleted := map[string]struct{}{}
	var remove []string
	for _, file := range sessionFiles {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(file)
		var parsed any
		if err == nil {
			err = json.Unmarshal(data, &parsed)
		}
		var view *FileView
		if err == nil {
			view = ViewFromParsed(parsed)
		}
		companionPath := trimSuffix(file, ".json") + ".content-store.json"
		var companion *GCCompanion
		if info, err := os.Stat(companionPath); err == nil && !info.IsDir() {
			companion = &GCCompanion{Path: companionPath, Size: info.Size()}
			if parsed, err := readJSONFile(companionPath); err == nil {
				companion.Tokens = ContentStoreTokens(parsed)
			}
		}
		hasTwin := false
		if view != nil && view.ID != nil {
			stem := trimSuffix(filepath.Base(file), ".json")
			for _, candidate := range lookup(stem) {
				if candidate != file {
					if _, gone := deleted[candidate]; !gone {
						hasTwin = true
					}
				}
			}
		}
		decision := DecideSessionGc(GCSessionCandidate{
			Path: file, Size: info.Size(), MTimeMs: info.ModTime().UnixMilli(),
			View: view, Companion: companion, HasSurvivingTwin: hasTwin,
		}, nil, cfg, now)
		switch decision.Kind {
		case GCDecisionUnreadable:
			result.Unreadable++
		case GCDecisionKeep:
			result.Kept++
		case GCDecisionRemove:
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			result.Removed++
			deleted[file] = struct{}{}
			remove = append(remove, file)
			if decision.CoDeleteCompanion && companion != nil {
				if err := os.Remove(companion.Path); err == nil {
					result.CompanionsRemoved++
				}
			}
			if decision.RemoveImageDir {
				os.RemoveAll(filepath.Join(imgRoot, "sess-old-small"))
				result.ImgDirsRemoved++
			}
		}
	}
	for _, companion := range companions {
		info, err := os.Stat(companion)
		if err != nil {
			continue
		}
		stem := trimSuffix(filepath.Base(companion), ".content-store.json")
		referenced := false
		for _, candidate := range lookup(stem) {
			if _, gone := deleted[candidate]; !gone {
				referenced = true
			}
		}
		decision := DecideOrphanCompanion(GCCompanion{Path: companion, Size: info.Size()}, info.ModTime().UnixMilli(), referenced, cfg, now)
		if decision.Kind == GCDecisionKeep {
			result.Kept++
		} else if decision.Kind == GCDecisionRemove {
			if err := os.Remove(companion); err == nil {
				result.CompanionsRemoved++
			}
		}
	}
	for _, entry := range mustReadDir(t, imgRoot) {
		if entry == "stale-dir" {
			info, err := os.Stat(filepath.Join(imgRoot, entry))
			if err == nil && now-info.ModTime().UnixMilli() >= cfg.MaxAgeMs {
				os.RemoveAll(filepath.Join(imgRoot, entry))
				result.ImgDirsRemoved++
			}
		}
	}
	var remaining []string
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, _ := filepath.Rel(dir, path)
		remaining = append(remaining, relative)
		return nil
	})
	sort.Strings(remaining)
	want := fixture.GcSweep.Result
	if result.Removed != want.Removed || result.Kept != want.Kept || result.Unreadable != want.Unreadable || result.CompanionsRemoved != want.CompanionsRemoved || result.ImgDirsRemoved != want.ImgDirsRemoved {
		t.Fatalf("sweep = %+v, want %+v", result, want)
	}
	wantRemaining := append([]string{}, fixture.GcSweep.RemainingFiles...)
	sort.Strings(wantRemaining)
	if !reflect.DeepEqual(remaining, wantRemaining) {
		t.Fatalf("remaining = %v, want %v", remaining, wantRemaining)
	}
}

func hasSuffix(value, suffix string) bool {
	return len(value) >= len(suffix) && value[len(value)-len(suffix):] == suffix
}
func hasPrefix(value, prefix string) bool {
	return len(value) >= len(prefix) && value[:len(prefix)] == prefix
}
func contains(value, needle string) bool {
	for index := 0; index+len(needle) <= len(value); index++ {
		if value[index:index+len(needle)] == needle {
			return true
		}
	}
	return false
}
func trimSuffix(value, suffix string) string {
	if hasSuffix(value, suffix) {
		return value[:len(value)-len(suffix)]
	}
	return value
}
func readJSONFile(path string) (any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}
func mustReadDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	return out
}

func loadSessionFixture(t *testing.T, target any) {
	t.Helper()
	data, err := os.ReadFile("testdata/session_layer.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}
