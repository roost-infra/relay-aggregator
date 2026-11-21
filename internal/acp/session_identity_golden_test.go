package acp

import (
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"testing"
)

// Generated from the billion-context proxy with node --import tsx
// (testdata/gen/session_layer.mts): src/session-id.ts, src/session-resolve.ts,
// src/session-self-heal.ts, src/subagent-sessions.ts and the persistence
// snapshot surfaces.

type selfHealRoundFixture struct {
	SelfHeal   *selfHealStateFixture `json:"selfHeal"`
	Suppressed bool                  `json:"suppressed"`
	Degraded   bool                  `json:"degraded"`
}

type selfHealStateFixture struct {
	Detected string `json:"detected"`
	Action   string `json:"action"`
	Since    int64  `json:"since"`
}

func selfHealViewOf(session *Session) *selfHealStateFixture {
	state := selfHealOf(session)
	if state == nil {
		return nil
	}
	return &selfHealStateFixture{Detected: state.Detected, Action: state.Action, Since: state.Since}
}

func applySelfHealInputs(session *Session, inputs struct {
	PluginAgent         *string `json:"pluginAgent"`
	PluginHeaderPresent bool    `json:"pluginHeaderPresent"`
	BiliToolsDeclared   bool    `json:"biliToolsDeclared"`
	NudgeActive         bool    `json:"nudgeActive"`
	BiliToolUses        int     `json:"biliToolUses"`
	DegradeAvailable    bool    `json:"degradeAvailable"`
}) (SelfHealRoundInputs, bool) {
	if inputs.PluginAgent != nil {
		session.Metadata["pluginAgent"] = *inputs.PluginAgent
	}
	return SelfHealRoundInputs{
		PluginHeaderPresent: inputs.PluginHeaderPresent,
		BiliToolsDeclared:   inputs.BiliToolsDeclared,
		NudgeActive:         inputs.NudgeActive,
		BiliToolUses:        inputs.BiliToolUses,
		DegradeAvailable:    inputs.DegradeAvailable,
	}, inputs.PluginAgent != nil
}

func TestSessionGoldenSelfHeal(t *testing.T) {
	var fixture struct {
		SelfHealCases []struct {
			Name   string `json:"name"`
			Inputs struct {
				PluginAgent         *string `json:"pluginAgent"`
				PluginHeaderPresent bool    `json:"pluginHeaderPresent"`
				BiliToolsDeclared   bool    `json:"biliToolsDeclared"`
				NudgeActive         bool    `json:"nudgeActive"`
				BiliToolUses        int     `json:"biliToolUses"`
				DegradeAvailable    bool    `json:"degradeAvailable"`
			} `json:"inputs"`
			Rounds       []selfHealRoundFixture `json:"rounds"`
			ReductionKey string                 `json:"reductionKey"`
		} `json:"selfHealCases"`
		SelfHealRecovery struct {
			Restored   bool `json:"restored"`
			NoHeader   bool `json:"noHeader"`
			CapExpired struct {
				SelfHeal *selfHealStateFixture `json:"selfHeal"`
			} `json:"capExpired"`
			EvidenceResume struct {
				SelfHeal *selfHealStateFixture `json:"selfHeal"`
			} `json:"evidenceResume"`
		} `json:"selfHealRecovery"`
		SelfHealProbes struct {
			Declares []struct {
				Name          string `json:"name"`
				Body          any    `json:"body"`
				Declared      bool   `json:"declared"`
				BiliTools     bool   `json:"biliTools"`
				NamedCompress bool   `json:"namedCompress"`
			} `json:"declares"`
			ToolUses int `json:"toolUses"`
		} `json:"selfHealProbes"`
	}
	loadSessionFixture(t, &fixture)
	previous := SelfHealNowMillis
	SelfHealNowMillis = func() int64 { return sessionFixtureNow }
	t.Cleanup(func() { SelfHealNowMillis = previous })

	for _, test := range fixture.SelfHealCases {
		session := literalSession()
		inputs, _ := applySelfHealInputs(session, test.Inputs)
		rounds := make([]selfHealRoundFixture, 0, len(test.Rounds))
		for index := range test.Rounds {
			if test.Name == "reduction resets" && index == 3 {
				session.State.NextBlockID++
			}
			EvaluateSelfHealRound(session, inputs, nil)
			rounds = append(rounds, selfHealRoundFixture{
				SelfHeal:   selfHealViewOf(session),
				Suppressed: NudgeSuppressed(session),
				Degraded:   PluginLaneDegraded(session),
			})
		}
		if !reflect.DeepEqual(rounds, test.Rounds) {
			gotJSON, _ := json.Marshal(rounds)
			wantJSON, _ := json.Marshal(test.Rounds)
			t.Fatalf("%s: rounds = %s, want %s", test.Name, gotJSON, wantJSON)
		}
		if got := ReductionKeyOf(session); got != test.ReductionKey {
			t.Fatalf("%s: reductionKey = %q, want %q", test.Name, got, test.ReductionKey)
		}
	}

	degraded := literalSession()
	degraded.Metadata["pluginAgent"] = "dsh"
	degraded.Metadata["selfHeal"] = map[string]any{"detected": "plugin-lane-gone", "action": "degrade-to-proxy", "since": float64(sessionFixtureNow - 1000)}
	if got := PluginLaneRestore(degraded, true, nil); got != fixture.SelfHealRecovery.Restored {
		t.Fatalf("pluginLaneRestore = %v, want %v", got, fixture.SelfHealRecovery.Restored)
	}
	if selfHealOf(degraded) != nil {
		t.Fatal("restore must clear the self-heal state")
	}
	noHeader := literalSession()
	noHeader.Metadata["selfHeal"] = map[string]any{"detected": "x", "action": "degrade-to-proxy", "since": float64(1)}
	if got := PluginLaneRestore(noHeader, false, nil); got != fixture.SelfHealRecovery.NoHeader {
		t.Fatalf("pluginLaneRestore(no header) = %v, want %v", got, fixture.SelfHealRecovery.NoHeader)
	}
	expired := literalSession()
	expired.Metadata["selfHeal"] = map[string]any{"detected": "nudge-idle", "action": "suppress-nudge", "since": float64(sessionFixtureNow - 600001)}
	EvaluateSelfHealRound(expired, SelfHealRoundInputs{NudgeActive: true, DegradeAvailable: true}, nil)
	if got := selfHealViewOf(expired); !reflect.DeepEqual(got, fixture.SelfHealRecovery.CapExpired.SelfHeal) {
		t.Fatalf("cap expired = %+v, want %+v", got, fixture.SelfHealRecovery.CapExpired.SelfHeal)
	}
	resume := literalSession()
	resume.Metadata["selfHeal"] = map[string]any{"detected": "nudge-idle", "action": "suppress-nudge", "since": float64(sessionFixtureNow - 1000)}
	EvaluateSelfHealRound(resume, SelfHealRoundInputs{NudgeActive: true, BiliToolUses: 1, DegradeAvailable: true}, nil)
	if got := selfHealViewOf(resume); !reflect.DeepEqual(got, fixture.SelfHealRecovery.EvidenceResume.SelfHeal) {
		t.Fatalf("evidence resume = %+v, want %+v", got, fixture.SelfHealRecovery.EvidenceResume.SelfHeal)
	}

	for _, test := range fixture.SelfHealProbes.Declares {
		if got := DeclaresMcpBiliToolsOnWire(test.Body); got != test.Declared {
			t.Fatalf("%s: declares = %v, want %v", test.Name, got, test.Declared)
		}
		if got := BiliToolsDeclaredOnWire(test.Body, "responses", nil); got != test.BiliTools {
			t.Fatalf("%s: biliTools = %v, want %v", test.Name, got, test.BiliTools)
		}
		named := "compress"
		if got := BiliToolsDeclaredOnWire(test.Body, "responses", &named); got != test.NamedCompress {
			t.Fatalf("%s: named = %v, want %v", test.Name, got, test.NamedCompress)
		}
	}
	uses := CountBiliToolUses([]CoreMessage{
		{ID: "1", ToolName: stringPtr("compress")},
		{ID: "2", ToolName: stringPtr("mcp__bili__decompress")},
		{ID: "3", ToolName: stringPtr("read")},
		{ID: "4"},
	})
	if uses != fixture.SelfHealProbes.ToolUses {
		t.Fatalf("countBiliToolUses = %d, want %d", uses, fixture.SelfHealProbes.ToolUses)
	}
}

func TestSessionGoldenIdentity(t *testing.T) {
	var fixture struct {
		HeaderCases []struct {
			Name           string            `json:"name"`
			Headers        map[string]string `json:"headers"`
			Source         *HeaderSource     `json:"source"`
			Value          *string           `json:"value"`
			Fingerprint    bool              `json:"fingerprint"`
			FingerprintOff bool              `json:"fingerprintOff"`
			PersonaOrder   bool              `json:"personaOrder"`
			DshPersona     bool              `json:"dshPersona"`
		} `json:"headerCases"`
		ZcodeCases []struct {
			Name     string            `json:"name"`
			Parent   string            `json:"parent"`
			Headers  map[string]string `json:"headers"`
			Expected *string           `json:"expected"`
		} `json:"zcodeCases"`
		ClaudeSubagentCases []struct {
			Name    string            `json:"name"`
			Headers map[string]string `json:"headers"`
			System  []string          `json:"system"`
			AgentID *string           `json:"agentId"`
			Split   string            `json:"split"`
		} `json:"claudeSubagentCases"`
		CodexTurnCases []struct {
			Name     string             `json:"name"`
			Headers  map[string]string  `json:"headers"`
			Expected *CodexTurnIdentity `json:"expected"`
		} `json:"codexTurnCases"`
		BodyIdentityCases []struct {
			Name       string         `json:"name"`
			Body       map[string]any `json:"body"`
			SystemText string         `json:"systemText"`
		} `json:"bodyIdentityCases"`
		FirstUserFragCases []struct {
			Name     string `json:"name"`
			Messages any    `json:"messages"`
			Frag     string `json:"frag"`
		} `json:"firstUserFragCases"`
		LaneTokenCases []struct {
			Name     string  `json:"name"`
			Messages any     `json:"messages"`
			Token    *string `json:"token"`
		} `json:"laneTokenCases"`
		IdentityTransforms struct {
			PreferFromFingerprint      *ConversationIdentity `json:"preferFromFingerprint"`
			PreferFromFingerprintEmpty *ConversationIdentity `json:"preferFromFingerprintEmpty"`
			PreferFromHeader           *ConversationIdentity `json:"preferFromHeader"`
			AffinityClient             *string               `json:"affinityClient"`
			AffinityGenerated          *string               `json:"affinityGenerated"`
		} `json:"identityTransforms"`
		PckCases []struct {
			Name      string  `json:"name"`
			Headers   string  `json:"headers"`
			ClientPck *string `json:"clientPck"`
			Routing   string  `json:"routing"`
			SessionID *string `json:"sessionId"`
			Expected  string  `json:"expected"`
		} `json:"pckCases"`
	}
	loadSessionFixture(t, &fixture)

	for _, test := range fixture.HeaderCases {
		if got := ConversationHeaderSource(test.Headers); !reflect.DeepEqual(got, test.Source) {
			t.Fatalf("%s: header source = %+v, want %+v", test.Name, got, test.Source)
		}
		if got := ClientConversationHeader(test.Headers); !reflect.DeepEqual(got, test.Value) {
			t.Fatalf("%s: header = %v, want %v", test.Name, got, test.Value)
		}
		if got := InstructionsFingerprintApplies(test.Headers, false); got != test.Fingerprint {
			t.Fatalf("%s: fingerprint = %v, want %v", test.Name, got, test.Fingerprint)
		}
		if got := InstructionsFingerprintApplies(test.Headers, true); got != test.FingerprintOff {
			t.Fatalf("%s: fingerprint off = %v, want %v", test.Name, got, test.FingerprintOff)
		}
		if got := ClaudeAnthropicPersonaOrderApplies(test.Headers); got != test.PersonaOrder {
			t.Fatalf("%s: persona order = %v, want %v", test.Name, got, test.PersonaOrder)
		}
		if got := DshPersonaFingerprintApplies(test.Headers); got != test.DshPersona {
			t.Fatalf("%s: dsh persona = %v, want %v", test.Name, got, test.DshPersona)
		}
	}
	for _, test := range fixture.ZcodeCases {
		if got := ZcodeMemoryConversation(test.Parent, test.Headers); !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: zcode = %v, want %v", test.Name, got, test.Expected)
		}
	}
	for _, test := range fixture.ClaudeSubagentCases {
		if got := ClaudeSubagentAgentID(test.Headers, test.System); !reflect.DeepEqual(got, test.AgentID) {
			t.Fatalf("%s: agent id = %v, want %v", test.Name, got, test.AgentID)
		}
		if got := ClaudeSubagentSplit("main", test.Headers, test.System); got != test.Split {
			t.Fatalf("%s: split = %q, want %q", test.Name, got, test.Split)
		}
	}
	for _, test := range fixture.CodexTurnCases {
		if got := CodexTurnIdentityOf(test.Headers); !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: codex turn = %+v, want %+v", test.Name, got, test.Expected)
		}
	}
	for _, test := range fixture.BodyIdentityCases {
		if got := OpenAISystemTextForPersona(test.Body); got != test.SystemText {
			t.Fatalf("%s: system text = %q, want %q", test.Name, got, test.SystemText)
		}
	}
	for _, test := range fixture.FirstUserFragCases {
		if got := AnthropicFirstUserFrag(test.Messages); got != test.Frag {
			t.Fatalf("%s: first user frag = %q, want %q", test.Name, got, test.Frag)
		}
	}
	for _, test := range fixture.LaneTokenCases {
		if got := ClaudeSubagentLaneTokenOf(test.Messages); !reflect.DeepEqual(got, test.Token) {
			t.Fatalf("%s: lane token = %v, want %v", test.Name, got, test.Token)
		}
	}
	contentFingerprint := &ConversationIdentity{Value: "fp-1", Source: IdentitySourceContentFingerprint, ClientProvided: false}
	headerIdentity := &ConversationIdentity{Value: "h-1", Source: IdentitySourceHeader, ClientProvided: true}
	if got := PreferPromptCacheKeyIdentity(contentFingerprint, map[string]any{"prompt_cache_key": " pck-1 "}); !reflect.DeepEqual(got, fixture.IdentityTransforms.PreferFromFingerprint) {
		t.Fatalf("prefer fingerprint = %+v, want %+v", got, fixture.IdentityTransforms.PreferFromFingerprint)
	}
	if got := PreferPromptCacheKeyIdentity(contentFingerprint, map[string]any{"prompt_cache_key": "  "}); !reflect.DeepEqual(got, fixture.IdentityTransforms.PreferFromFingerprintEmpty) {
		t.Fatalf("prefer empty = %+v, want %+v", got, fixture.IdentityTransforms.PreferFromFingerprintEmpty)
	}
	if got := PreferPromptCacheKeyIdentity(headerIdentity, map[string]any{"prompt_cache_key": "pck-1"}); !reflect.DeepEqual(got, fixture.IdentityTransforms.PreferFromHeader) {
		t.Fatalf("prefer header = %+v, want %+v", got, fixture.IdentityTransforms.PreferFromHeader)
	}
	if got := AffinityToken(headerIdentity); !reflect.DeepEqual(got, fixture.IdentityTransforms.AffinityClient) {
		t.Fatalf("affinity client = %v, want %v", got, fixture.IdentityTransforms.AffinityClient)
	}
	if got := AffinityToken(contentFingerprint); !reflect.DeepEqual(got, fixture.IdentityTransforms.AffinityGenerated) {
		t.Fatalf("affinity generated = %v, want %v", got, fixture.IdentityTransforms.AffinityGenerated)
	}

	ResetPckProbeForTest()
	for _, test := range fixture.PckCases {
		var client any
		if test.ClientPck != nil {
			client = *test.ClientPck
		}
		got := ResolveRelayAffinityPck(&test.Headers, client, nil, "https://upstream.example.com", PromptCacheRouting(test.Routing), test.SessionID, nil)
		if string(got) != test.Expected {
			t.Fatalf("%s: pck = %q, want %q", test.Name, got, test.Expected)
		}
	}
}

func TestSessionGoldenResolve(t *testing.T) {
	var fixture struct {
		ResolveScenarios []struct {
			Name  string `json:"name"`
			Steps []struct {
				Key             string               `json:"key"`
				Action          string               `json:"action"`
				Reason          *string              `json:"reason"`
				Skeleton        []string             `json:"skeleton"`
				Snapshot        []OrderSkeletonEntry `json:"snapshot"`
				RawID           string               `json:"rawId"`
				History         any                  `json:"history"`
				Tag             *string              `json:"tag"`
				Model           *string              `json:"model"`
				Token           *string              `json:"token"`
				Discriminator   *string              `json:"discriminator"`
				MsgIDs          []string             `json:"msgIds"`
				StoredMsgIDs    []string             `json:"storedMsgIds"`
				HasStoredMsgIDs bool                 `json:"hasStoredMsgIds"`
			} `json:"steps"`
		} `json:"resolveScenarios"`
		OrderSkeleton struct {
			Skeleton   []string `json:"skeleton"`
			PersonaTag *string  `json:"personaTag"`
		} `json:"orderSkeleton"`
	}
	loadSessionFixture(t, &fixture)
	previous := SessionResolveNowMillis
	SessionResolveNowMillis = func() int64 { return sessionFixtureNow }
	t.Cleanup(func() { SessionResolveNowMillis = previous })

	snapshotOf := func() []OrderSkeletonEntry {
		rows := OrderSnapshot()
		for index := range rows {
			rows[index].LastSeen = 0
		}
		return rows
	}
	for _, scenario := range fixture.ResolveScenarios {
		ResetSessionOrderForTest()
		for stepIndex, step := range scenario.Steps {
			var readStored func(string) ([]string, bool)
			if step.HasStoredMsgIDs {
				if step.StoredMsgIDs == nil {
					readStored = func(string) ([]string, bool) { return nil, true }
				} else {
					stored := step.StoredMsgIDs
					readStored = func(key string) ([]string, bool) {
						if key == step.RawID {
							return stored, true
						}
						return nil, false
					}
				}
			}
			got := ResolveSessionOrder(step.RawID, step.History, step.Tag, step.Model, step.Token, step.Discriminator, step.MsgIDs, readStored)
			if got.Key != step.Key || string(got.Action) != step.Action || !reflect.DeepEqual(got.Reason, step.Reason) {
				t.Fatalf("%s step %d: resolution = %+v, want key=%q action=%q reason=%v", scenario.Name, stepIndex, got, step.Key, step.Action, step.Reason)
			}
			if skeleton := SessionOrderSkeletonOf(step.RawID); !reflect.DeepEqual(skeleton, step.Skeleton) {
				t.Fatalf("%s step %d: skeleton = %v, want %v", scenario.Name, stepIndex, skeleton, step.Skeleton)
			}
			if snapshot := snapshotOf(); !reflect.DeepEqual(snapshot, step.Snapshot) {
				t.Fatalf("%s step %d: snapshot = %+v, want %+v", scenario.Name, stepIndex, snapshot, step.Snapshot)
			}
		}
	}

	ResetSessionOrderForTest()
	messages := []any{
		map[string]any{"role": "user", "content": "u1"},
		map[string]any{"role": "assistant", "content": "{}"},
		map[string]any{"role": "tool", "content": "result"},
	}
	if got := OrderSkeletonOf(messages); !reflect.DeepEqual(got, fixture.OrderSkeleton.Skeleton) {
		t.Fatalf("order skeleton = %v, want %v", got, fixture.OrderSkeleton.Skeleton)
	}
	tag := "sysM"
	key := PersonaConversationOrder("conv-m", messages, &tag, nil, nil, nil, nil, nil, nil)
	if !reflect.DeepEqual(&key, fixture.OrderSkeleton.PersonaTag) {
		t.Fatalf("persona key = %q, want %v", key, fixture.OrderSkeleton.PersonaTag)
	}
}

func TestSessionGoldenSubagent(t *testing.T) {
	var fixture struct {
		SubagentCases struct {
			All     []string `json:"all"`
			Partial []string `json:"partial"`
			Note    string   `json:"note"`
		} `json:"subagentCases"`
		SubagentSync struct {
			After    map[string][]string `json:"after"`
			Attached []struct {
				ID   string  `json:"id"`
				Text *string `json:"text"`
			} `json:"attached"`
			Untouched []struct {
				ID   string  `json:"id"`
				Text *string `json:"text"`
			} `json:"untouched"`
		} `json:"subagentSync"`
	}
	loadSessionFixture(t, &fixture)
	messages := []SubagentMessage{
		{ID: "m1", ContentType: "tool-call", ToolName: stringPtr("task"), Text: `{"sessionId":"ses_abc123","prompt":"x"}`},
		{ID: "m2", ContentType: "tool-result", ToolName: stringPtr("task"), Text: "<task id=\"ses_def456\" state=\"completed\">\nbody"},
		{ID: "m3", ContentType: "tool-result", ToolName: stringPtr("subagent"), Text: "<subagent sessionID=\"ses_ghi789\" state=\"completed\">\nbody"},
		{ID: "m4", ContentType: "tool-call", ToolName: stringPtr("task"), Text: `{"sessionId":"bad id"}`},
		{ID: "m5", ContentType: "tool-call", ToolName: stringPtr("other"), Text: `{"sessionId":"ses_ignored"}`},
		{ID: "m6", ContentType: "tool-call", ToolName: stringPtr("task"), Text: "not json"},
	}
	all := map[string]struct{}{}
	partial := map[string]struct{}{}
	for _, id := range []string{"m1", "m2", "m3", "m4", "m5", "m6"} {
		all[id] = struct{}{}
	}
	partial["m1"] = struct{}{}
	partial["m4"] = struct{}{}
	if got := CaptureSubagentSessionIds(messages, all); !reflect.DeepEqual(got, fixture.SubagentCases.All) {
		t.Fatalf("all captures = %v, want %v", got, fixture.SubagentCases.All)
	}
	if got := CaptureSubagentSessionIds(messages, partial); !reflect.DeepEqual(got, fixture.SubagentCases.Partial) {
		t.Fatalf("partial captures = %v, want %v", got, fixture.SubagentCases.Partial)
	}
	if got := SubagentSessionNote("b3", []string{"ses_a", "ses_b"}); got != fixture.SubagentCases.Note {
		t.Fatalf("note = %q, want %q", got, fixture.SubagentCases.Note)
	}

	session := literalSession()
	session.Metadata = map[string]any{"pluginAgent": "opencode", "subagentSessions": map[string]any{"b1": []any{"ses_child"}}}
	session.State.Blocks = []*CompressionBlock{{BlockID: "b1", Active: true}, {BlockID: "b2", Active: true}}
	syncMessage := SubagentMessage{ID: "m1", ContentType: "tool-call", ToolName: stringPtr("task"), Text: `{"sessionId":"ses_new"}`}
	SyncSubagentSessions(session, []SubagentBlock{{BlockID: "b2", EffectiveMessageIDs: []string{"m1"}, DirectBlockIDs: []string{"b1"}}}, []SubagentMessage{syncMessage})
	if got := SubagentSessionsOf(session); !reflect.DeepEqual(got, fixture.SubagentSync.After) {
		t.Fatalf("sync after = %v, want %v", got, fixture.SubagentSync.After)
	}
	attachSession := literalSession()
	attachSession.Metadata = map[string]any{"pluginAgent": "opencode", "subagentSessions": map[string]any{"b2": []any{"ses_new"}}}
	attachSession.State.Blocks = []*CompressionBlock{{BlockID: "b2", Active: true}}
	summary := "summary"
	old := "old"
	plain := "plain"
	attached := AttachSubagentSessions([]CoreMessage{
		{ID: "acp_summary_b2", Text: &summary},
		{ID: "acp_summary_gone", Text: &old},
		{ID: "plain", Text: &plain},
	}, attachSession)
	rows := make([]struct {
		ID   string  `json:"id"`
		Text *string `json:"text"`
	}, 0, len(attached))
	for _, message := range attached {
		rows = append(rows, struct {
			ID   string  `json:"id"`
			Text *string `json:"text"`
		}{message.ID, message.Text})
	}
	if !reflect.DeepEqual(rows, fixture.SubagentSync.Attached) {
		t.Fatalf("attached = %+v, want %+v", rows, fixture.SubagentSync.Attached)
	}
	emptySession := literalSession()
	emptySession.Metadata = map[string]any{"pluginAgent": "opencode", "subagentSessions": map[string]any{}}
	untouched := AttachSubagentSessions([]CoreMessage{{ID: "plain", Text: &plain}}, emptySession)
	if len(untouched) != 1 || untouched[0].Text == nil || *untouched[0].Text != "plain" {
		t.Fatalf("untouched = %+v", untouched)
	}
}

func TestSessionGoldenPersistenceSnapshots(t *testing.T) {
	var fixture struct {
		AffinityPersistence struct {
			Entries          []AffinitySnapshotEntry `json:"entries"`
			Imported         int                     `json:"imported"`
			Exported         []AffinitySnapshotEntry `json:"exported"`
			MalformedEntries []any                   `json:"malformedEntries"`
			Malformed        int                     `json:"malformed"`
			Capped           struct {
				Count          int      `json:"count"`
				ContainsOldest bool     `json:"containsOldest"`
				FirstKept      []string `json:"firstKept"`
				LastKept       []string `json:"lastKept"`
			} `json:"capped"`
		} `json:"affinityPersistence"`
		OrderPersistence struct {
			Entries        []OrderSkeletonEntry `json:"entries"`
			Applied        int                  `json:"applied"`
			Snapshot       []OrderSkeletonEntry `json:"snapshot"`
			ReappliedOlder int                  `json:"reappliedOlder"`
			AfterOlder     []string             `json:"afterOlder"`
			Newer          int                  `json:"newer"`
			AfterNewer     []string             `json:"afterNewer"`
		} `json:"orderPersistence"`
	}
	loadSessionFixture(t, &fixture)

	store := NewAffinityChainStore()
	if got := store.ImportSnapshot(fixture.AffinityPersistence.Entries); got != fixture.AffinityPersistence.Imported {
		t.Fatalf("imported = %d, want %d", got, fixture.AffinityPersistence.Imported)
	}
	exported := SortedAffinitySnapshot(store.ExportSnapshot())
	wantExported := SortedAffinitySnapshot(fixture.AffinityPersistence.Exported)
	if !reflect.DeepEqual(exported, wantExported) {
		t.Fatalf("exported = %+v, want %+v", exported, wantExported)
	}
	malformed := 0
	for _, raw := range fixture.AffinityPersistence.MalformedEntries {
		if _, ok := AffinitySnapshotEntryOf(raw); ok {
			malformed++
		}
	}
	if malformed != fixture.AffinityPersistence.Malformed {
		t.Fatalf("malformed accepted = %d, want %d", malformed, fixture.AffinityPersistence.Malformed)
	}
	capped := NewAffinityChainStore()
	many := make([]AffinitySnapshotEntry, 0, MaxTrackedSessions+2)
	for index := 0; index < MaxTrackedSessions+2; index++ {
		id := "pfa-" + leftPadInt(index, 4)
		many = append(many, AffinitySnapshotEntry{SessionID: id, Depth: 1, TailHash: "tail-" + itoaValue(index), ItemHashes: []string{"i" + itoaValue(index)}, LastSeen: int64(index)})
	}
	capped.ImportSnapshot(many)
	cappedRows := capped.ExportSnapshot()
	if len(cappedRows) != fixture.AffinityPersistence.Capped.Count {
		t.Fatalf("capped count = %d, want %d", len(cappedRows), fixture.AffinityPersistence.Capped.Count)
	}
	ids := make([]string, 0, len(cappedRows))
	for _, row := range cappedRows {
		ids = append(ids, row.SessionID)
	}
	sort.Strings(ids)
	hasOldest := false
	for _, id := range ids {
		if id == "pfa-0000" {
			hasOldest = true
		}
	}
	if hasOldest != fixture.AffinityPersistence.Capped.ContainsOldest {
		t.Fatalf("capped containsOldest = %v, want %v", hasOldest, fixture.AffinityPersistence.Capped.ContainsOldest)
	}
	if !reflect.DeepEqual(ids[:2], fixture.AffinityPersistence.Capped.FirstKept) || !reflect.DeepEqual(ids[len(ids)-2:], fixture.AffinityPersistence.Capped.LastKept) {
		t.Fatalf("capped edges = %v/%v, want %v/%v", ids[:2], ids[len(ids)-2:], fixture.AffinityPersistence.Capped.FirstKept, fixture.AffinityPersistence.Capped.LastKept)
	}

	ResetSessionOrderForTest()
	if got := ApplyOrderSnapshot(fixture.OrderPersistence.Entries); got != fixture.OrderPersistence.Applied {
		t.Fatalf("order applied = %d, want %d", got, fixture.OrderPersistence.Applied)
	}
	snapshot := OrderSnapshot()
	if !reflect.DeepEqual(snapshot, fixture.OrderPersistence.Snapshot) {
		t.Fatalf("order snapshot = %+v, want %+v", snapshot, fixture.OrderPersistence.Snapshot)
	}
	if got := ApplyOrderSnapshot([]OrderSkeletonEntry{{ID: "conv-1", Kinds: []string{"tool"}, Frags: []string{"z"}, TagHash: "t9", LastSeen: 5}}); got != fixture.OrderPersistence.ReappliedOlder {
		t.Fatalf("older applied = %d, want %d", got, fixture.OrderPersistence.ReappliedOlder)
	}
	if got := SessionOrderSkeletonOf("conv-1"); !reflect.DeepEqual(got, fixture.OrderPersistence.AfterOlder) {
		t.Fatalf("after older = %v, want %v", got, fixture.OrderPersistence.AfterOlder)
	}
	if got := ApplyOrderSnapshot([]OrderSkeletonEntry{{ID: "conv-1", Kinds: []string{"tool"}, Frags: []string{"z"}, TagHash: "t9", LastSeen: 30}}); got != fixture.OrderPersistence.Newer {
		t.Fatalf("newer applied = %d, want %d", got, fixture.OrderPersistence.Newer)
	}
	if got := SessionOrderSkeletonOf("conv-1"); !reflect.DeepEqual(got, fixture.OrderPersistence.AfterNewer) {
		t.Fatalf("after newer = %v, want %v", got, fixture.OrderPersistence.AfterNewer)
	}
}

func leftPadInt(value, width int) string {
	text := itoaValue(value)
	for len(text) < width {
		text = "0" + text
	}
	return text
}

func itoaValue(value int) string {
	return strconv.Itoa(value)
}
