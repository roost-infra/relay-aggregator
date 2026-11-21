package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestACPPersistRequiresCompletedAttempt(t *testing.T) {
	t.Parallel()
	if acpPersistAllowed(loopResult{}) {
		t.Fatal("empty result was persisted")
	}
	if acpPersistAllowed(loopResult{Stream: &streamOutcome{SawData: true}}) {
		t.Fatal("stream without a completed attempt was persisted")
	}
	if acpPersistAllowed(loopResult{Success: &attemptSuccess{}, Stream: &streamOutcome{SawDone: false}}) {
		t.Fatal("partial stream was persisted")
	}
	if !acpPersistAllowed(loopResult{Success: &attemptSuccess{}}) {
		t.Fatal("completed non-stream result was not persisted")
	}
	if !acpPersistAllowed(loopResult{Success: &attemptSuccess{}, Stream: &streamOutcome{SawDone: true}}) {
		t.Fatal("finished stream was not persisted")
	}
}

func TestACPSessionLocksSerializeSameKey(t *testing.T) {
	t.Parallel()

	locks := newACPSessionLocks()
	key, err := acpstore.NewLegacySessionKey("org-1", "session-1")
	if err != nil {
		t.Fatalf("NewSessionKey: %v", err)
	}
	first, err := locks.acquire(context.Background(), key)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if got := locks.Len(); got != 1 {
		t.Fatalf("Len = %d, want 1", got)
	}

	acquired := make(chan func(), 1)
	go func() {
		release, err := locks.acquire(context.Background(), key)
		if err != nil {
			acquired <- nil
			return
		}
		acquired <- release
	}()

	select {
	case release := <-acquired:
		if release != nil {
			release()
		}
		t.Fatal("second acquire for the same key was not serialized")
	case <-time.After(50 * time.Millisecond):
	}

	first()
	select {
	case release := <-acquired:
		if release == nil {
			t.Fatal("second acquire failed")
		}
		release()
	case <-time.After(2 * time.Second):
		t.Fatal("second acquire did not proceed after release")
	}
	if got := locks.Len(); got != 0 {
		t.Fatalf("Len after both turns = %d, want 0", got)
	}
}

func TestACPSessionLocksDifferentKeysDoNotBlock(t *testing.T) {
	t.Parallel()

	locks := newACPSessionLocks()
	keyA, _ := acpstore.NewLegacySessionKey("org-1", "session-a")
	keyB, _ := acpstore.NewLegacySessionKey("org-1", "session-b")
	releaseA, err := locks.acquire(context.Background(), keyA)
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}
	defer releaseA()
	done := make(chan func(), 1)
	go func() {
		release, err := locks.acquire(context.Background(), keyB)
		if err != nil {
			done <- nil
			return
		}
		done <- release
	}()
	select {
	case release := <-done:
		if release == nil {
			t.Fatal("acquire B failed")
		}
		release()
	case <-time.After(2 * time.Second):
		t.Fatal("different keys blocked each other")
	}
}

func TestACPSessionLocksCanceledWaiter(t *testing.T) {
	t.Parallel()

	locks := newACPSessionLocks()
	key, _ := acpstore.NewLegacySessionKey("org-1", "session-1")
	release, err := locks.acquire(context.Background(), key)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := locks.acquire(ctx, key); err == nil {
		t.Fatal("acquire with canceled context returned no error")
	}
	release()
	if got := locks.Len(); got != 0 {
		t.Fatalf("Len after canceled waiter = %d, want 0", got)
	}
}

func TestNewACPRuntimeRequiresPostgresStore(t *testing.T) {
	t.Parallel()

	cfg := config.ACPConfig{Enabled: true, Store: config.StorageBackendPostgres}
	if _, err := newACPRuntime(cfg, nil); err == nil {
		t.Fatal("postgres runtime accepted a nil store")
	}
	memory, err := newACPRuntime(config.ACPConfig{Enabled: true, Store: config.StorageBackendMemory}, nil)
	if err != nil {
		t.Fatalf("memory runtime: %v", err)
	}
	if memory.store == nil || memory.locks == nil {
		t.Fatal("memory runtime is incomplete")
	}
}

func TestACPConfigOverridesMapping(t *testing.T) {
	t.Parallel()

	limit, preserveMessages, preserveTokens, promotion := 128000, 7, 9000, 6
	tier2, tier3, tiersEnabled := 1200, 2400, false
	cfg := config.ACPConfig{ConfigOverrides: config.ACPConfigOverrides{
		ModelContextLimit:      &limit,
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
		PromotionThreshold:     &promotion,
		Tier2Trigger:           &tier2,
		Tier3Trigger:           &tier3,
		TiersEnabled:           &tiersEnabled,
	}}
	overrides := acpConfigOverrides(cfg)
	if overrides.ModelContextLimit == nil || *overrides.ModelContextLimit != limit {
		t.Fatalf("model context limit = %v", overrides.ModelContextLimit)
	}
	if overrides.PreserveRecentMessages == nil || *overrides.PreserveRecentMessages != preserveMessages {
		t.Fatalf("preserve messages = %v", overrides.PreserveRecentMessages)
	}
	if overrides.PreserveRecentTokens == nil || *overrides.PreserveRecentTokens != preserveTokens {
		t.Fatalf("preserve tokens = %v", overrides.PreserveRecentTokens)
	}
	if overrides.PromotionThreshold == nil || *overrides.PromotionThreshold != promotion {
		t.Fatalf("promotion threshold = %v", overrides.PromotionThreshold)
	}
	if overrides.Tiers == nil || overrides.Tiers.Enabled == nil || *overrides.Tiers.Enabled {
		t.Fatalf("tiers = %+v", overrides.Tiers)
	}
	if overrides.Tiers.Tier2Trigger == nil || *overrides.Tiers.Tier2Trigger != tier2 {
		t.Fatalf("tier2 = %v", overrides.Tiers.Tier2Trigger)
	}

	resolved := acp.DefaultConfig(acpContextLimit(config.ModelConfig{ContextWindow: 32000}, config.ACPConfig{}), overrides)
	if resolved.ModelContextLimit != limit {
		t.Fatalf("resolved ModelContextLimit = %d, want %d", resolved.ModelContextLimit, limit)
	}
	if resolved.PreserveRecentMessages != preserveMessages {
		t.Fatalf("resolved PreserveRecentMessages = %d", resolved.PreserveRecentMessages)
	}
	if resolved.Tiers.Tier2Trigger != tier2 || resolved.Tiers.Tier3Trigger != tier3 {
		t.Fatalf("resolved tiers = %+v", resolved.Tiers)
	}
}

func TestACPContextLimitFallsBackToModelWindow(t *testing.T) {
	t.Parallel()

	if got := acpContextLimit(config.ModelConfig{ContextWindow: 64000}, config.ACPConfig{}); got != 64000 {
		t.Fatalf("context limit = %d, want 64000", got)
	}
	if got := acpContextLimit(config.ModelConfig{}, config.ACPConfig{}); got != acp.DefaultRelayModelContextLimit {
		t.Fatalf("context limit = %d, want default", got)
	}
	override := 4096
	got := acpContextLimit(config.ModelConfig{ContextWindow: 64000}, config.ACPConfig{
		ConfigOverrides: config.ACPConfigOverrides{ModelContextLimit: &override},
	})
	if got != override {
		t.Fatalf("override context limit = %d, want %d", got, override)
	}
}

func TestACPSessionKeyUsesAuthenticatedUser(t *testing.T) {
	t.Parallel()

	bound, err := acpSessionKey("org-1", "user-1", "sk-live", "header-1")
	if err != nil {
		t.Fatalf("user-bound key: %v", err)
	}
	if bound.OrgID != "org-1" || bound.UserID != "user-1" || bound.SessionID != "header-1" {
		t.Fatalf("user-bound key = %+v", bound)
	}
	first, err := acpSessionKey("org-1", "", "sk-one", "header-1")
	if err != nil {
		t.Fatalf("key-scoped key: %v", err)
	}
	second, err := acpSessionKey("org-1", "", "sk-two", "header-1")
	if err != nil {
		t.Fatalf("second key-scoped key: %v", err)
	}
	if first.UserID == "" || second.UserID == "" || first.UserID == second.UserID {
		t.Fatalf("empty user id collapsed keys: %+v %+v", first, second)
	}
	if first.UserID == "user-1" || !strings.HasPrefix(first.UserID, "key:") {
		t.Fatalf("fingerprint user = %q", first.UserID)
	}
	again, err := acpSessionKey("org-1", "", "sk-one", "header-1")
	if err != nil || again.UserID != first.UserID {
		t.Fatalf("fingerprint not stable: %v %+v", err, again)
	}
	if _, err := acpSessionKey("org-1", "", "", "header-1"); err == nil {
		t.Fatal("empty api key was accepted")
	}
	if _, err := acpSessionKey("org-1", "user-1", "sk-live", ""); err == nil {
		t.Fatal("blank header was accepted")
	}
}

func TestInjectACPNudgeAppendsTrailingUser(t *testing.T) {
	t.Parallel()

	const (
		note = "NUDGE <analysis> probe"
		tag  = `<acp tokens="3" type="text">m00001</acp>`
	)
	openAIBody := []byte(`{"model":"m","messages":[{"role":"user","content":"old <acp tokens=\"3\" type=\"text\">m00001</acp>\nraw"},{"role":"user","content":"latest"}]}`)
	responsesBody := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"old"}]}]}`)
	// A tool-result-last turn is the normal agent shape: the nudge must still
	// be deliverable (it is a trailing ephemeral user message, not a rewrite of
	// the latest user message).
	toolLastBody := []byte(`{"model":"m","messages":[{"role":"user","content":"read the log"},{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"log"}]}`)
	googleBody := []byte(`{"model":"m","contents":[{"role":"user","parts":[{"text":"old"}]}]}`)

	cases := []struct {
		name     string
		protocol acp.RelayProtocol
		body     []byte
		wantOK   bool
	}{
		{name: "openai", protocol: acp.RelayProtocolOpenAI, body: openAIBody, wantOK: true},
		{name: "anthropic", protocol: acp.RelayProtocolAnthropic, body: openAIBody, wantOK: true},
		{name: "responses", protocol: acp.RelayProtocolResponses, body: responsesBody, wantOK: true},
		{name: "tool last", protocol: acp.RelayProtocolOpenAI, body: toolLastBody, wantOK: true},
		{name: "google unsupported container", protocol: acp.RelayProtocolGoogle, body: googleBody, wantOK: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			injected, ok, err := injectACPNudge(tc.protocol, tc.body, note)
			if err != nil {
				t.Fatalf("injectACPNudge: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v; body %s", ok, tc.wantOK, injected)
			}
			if !tc.wantOK {
				if string(injected) != string(tc.body) {
					t.Fatalf("failed injection changed the body: %s", injected)
				}
				return
			}
			got := string(injected)
			if !strings.Contains(got, note) {
				t.Fatalf("injected body is missing the literal nudge text: %s", got)
			}
			// <acp> tags and the nudge's own <analysis> mention must stay
			// literal JSON text, or the kernel's tag stripper would miss them
			// and every content-addressed message id would drift.
			if strings.Contains(got, `\u003c`) {
				t.Fatalf("injected body HTML-escaped the rendered tags: %s", got)
			}
			// The nudge is a separate trailing user message: no existing
			// message bytes change (cache prefix preserved).
			field := "messages"
			if tc.protocol == acp.RelayProtocolResponses {
				field = "input"
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(injected, &fields); err != nil {
				t.Fatalf("decode injected body: %v", err)
			}
			var items []map[string]json.RawMessage
			if err := json.Unmarshal(fields[field], &items); err != nil {
				t.Fatalf("decode %s: %v", field, err)
			}
			last := items[len(items)-1]
			if role := strings.ToLower(strings.Trim(string(last["role"]), `"`)); role != "user" {
				t.Fatalf("trailing item role = %q, want user", role)
			}
			content := string(last["content"])
			if !strings.Contains(content, note) {
				t.Fatalf("trailing user message is missing the nudge: %s", content)
			}
			var original map[string]json.RawMessage
			if err := json.Unmarshal(tc.body, &original); err != nil {
				t.Fatalf("decode original: %v", err)
			}
			var originalItems []map[string]json.RawMessage
			if err := json.Unmarshal(original[field], &originalItems); err != nil {
				t.Fatalf("decode original %s: %v", field, err)
			}
			if len(items) != len(originalItems)+1 {
				t.Fatalf("%s = %d, want %d (one appended nudge message)", field, len(items), len(originalItems)+1)
			}
			for i := range originalItems {
				before, _ := json.Marshal(originalItems[i])
				after, _ := json.Marshal(items[i])
				if string(before) != string(after) {
					t.Fatalf("existing message %d was rewritten:\nbefore=%s\nafter=%s", i, before, after)
				}
			}
			escapedTag := strings.ReplaceAll(tag, `"`, `\"`)
			if strings.Contains(string(tc.body), escapedTag) && !strings.Contains(got, escapedTag) {
				t.Fatalf("injected body lost the earlier <acp> tag: %s", got)
			}
		})
	}
}
