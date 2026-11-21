package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

type recordingStore struct {
	*session.MemoryStore
	mu      sync.Mutex
	records []session.CompressionRecord
	saveErr error
	loadErr error
}

func newRecordingStore() *recordingStore {
	return &recordingStore{MemoryStore: session.NewMemoryStore()}
}

func (s *recordingStore) Load(ctx context.Context, k session.Key) (core.State, bool, error) {
	if s.loadErr != nil {
		return core.State{}, false, s.loadErr
	}
	return s.MemoryStore.Load(ctx, k)
}

func (s *recordingStore) SaveCompression(ctx context.Context, k session.Key, record session.CompressionRecord) error {
	if err := s.MemoryStore.SaveCompression(ctx, k, record); err != nil {
		return err
	}
	s.mu.Lock()
	s.records = append(s.records, record)
	s.mu.Unlock()
	return nil
}

func (s *recordingStore) compressionRecords() []session.CompressionRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]session.CompressionRecord(nil), s.records...)
}

func testConfig() ContextCompressionConfig {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Shadow = false
	cfg.MinInputTokens = 1
	cfg.ContextWindow = 1_000_000
	cfg.MaxRounds = 2
	cfg.BillingMode = BillingModeOriginal
	cfg.CanaryPct = 100
	// Keep the recent-message window small so the test transcript has a
	// genuinely compressible prefix.
	cfg.PreserveRecentTokens = 1
	// The synthetic transcripts are only a few hundred characters/tokens per
	// range, far below the production ladder (5000-char floor, 50000-token
	// growth step, 45% first-sight band). Those production defaults have
	// dedicated tests; a small, consistent ladder here keeps the other
	// machinery (cache/prefix/fold reuse) observable.
	cfg.MinCompressRangeChars = 0
	cfg.GrowthFloorTokens = 100
	cfg.GrowthRatio = 0
	cfg.GrowthEffectiveFloor = 0.45
	cfg.MinGrowthFloorTokens = 0
	// The cache-economics decision is covered by its own tests; the shared
	// harness credits a long payback horizon so a tiny synthetic transcript
	// (whose summary estimate is bounded by MaxSummaryTokens) still exercises
	// the compression machinery.
	cacheAware := DefaultCacheAwareConfig()
	cacheAware.ExpectedTurns = 1000
	cfg.CacheAware = &cacheAware
	return cfg
}

func testEngine(t *testing.T, cfg ContextCompressionConfig) (*Engine, *recordingStore) {
	t.Helper()
	store := newRecordingStore()
	eng, err := New(Deps{Config: cfg, Store: store})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng, store
}

func longMessages(n int) []map[string]any {
	messages := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("msg-%02d %s", i+1, strings.Repeat("context detail ", 12)),
		})
	}
	return messages
}

func chatRequest(t *testing.T, messages []map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model":    "test-model",
		"messages": messages,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func prepare(t *testing.T, eng *Engine, body []byte, headers http.Header) (*Prepared, error) {
	t.Helper()
	if headers == nil {
		headers = http.Header{}
	}
	return eng.Prepare(context.Background(), PrepareInput{
		Protocol:   core.ProtocolOpenAIChat,
		APIKeyHash: session.HashAPIKey("sk-test"),
		OrgID:      "org-1",
		RequestID:  "req-1",
		Body:       body,
		Headers:    headers,
	})
}

func TestPrepareDisabledIsNoop(t *testing.T) {
	cfg := testConfig()
	cfg.Enabled = false
	eng, _ := testEngine(t, cfg)
	body := chatRequest(t, longMessages(2))
	prepared, err := prepare(t, eng, body, nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared != nil {
		t.Fatalf("disabled engine returned %+v", prepared)
	}
}

func TestPrepareEligibility(t *testing.T) {
	body := chatRequest(t, longMessages(4))

	t.Run("model allowlist", func(t *testing.T) {
		cfg := testConfig()
		cfg.Models = []string{"other-model"}
		eng, _ := testEngine(t, cfg)
		if _, err := prepare(t, eng, body, nil); !errors.Is(err, ErrNotEligible) {
			t.Fatalf("err = %v, want ErrNotEligible", err)
		}
	})

	t.Run("min input tokens", func(t *testing.T) {
		cfg := testConfig()
		cfg.MinInputTokens = 1 << 20
		eng, _ := testEngine(t, cfg)
		if _, err := prepare(t, eng, body, nil); !errors.Is(err, ErrNotEligible) {
			t.Fatalf("err = %v, want ErrNotEligible", err)
		}
	})

	t.Run("canary zero excludes", func(t *testing.T) {
		cfg := testConfig()
		cfg.CanaryPct = 0
		eng, _ := testEngine(t, cfg)
		if _, err := prepare(t, eng, body, nil); !errors.Is(err, ErrNotEligible) {
			t.Fatalf("err = %v, want canary ErrNotEligible", err)
		}
	})

	t.Run("canary full includes", func(t *testing.T) {
		cfg := testConfig()
		cfg.CanaryPct = 100
		eng, _ := testEngine(t, cfg)
		prepared, err := prepare(t, eng, body, nil)
		if err != nil || prepared == nil {
			t.Fatalf("Prepare = %v, %v", prepared, err)
		}
	})

	t.Run("canary is deterministic", func(t *testing.T) {
		cfg := testConfig()
		cfg.CanaryPct = 50
		eng, _ := testEngine(t, cfg)
		_, first := prepare(t, eng, body, nil)
		_, second := prepare(t, eng, body, nil)
		if (first == nil) != (second == nil) {
			t.Fatalf("canary flipped: %v vs %v", first, second)
		}
	})
}

func TestPrepareShadowNeverRewrites(t *testing.T) {
	cfg := testConfig()
	cfg.Shadow = true
	eng, store := testEngine(t, cfg)
	body := chatRequest(t, longMessages(10))
	prepared, err := prepare(t, eng, body, nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared == nil || !prepared.Shadow {
		t.Fatalf("prepared = %+v, want shadow", prepared)
	}
	if string(prepared.Body) != string(body) {
		t.Fatal("shadow mode rewrote the request body")
	}
	if records := store.compressionRecords(); len(records) != 0 {
		t.Fatalf("shadow persisted %d compression records", len(records))
	}
}

func TestPrepareSessionKeyExplicitAndAuto(t *testing.T) {
	cfg := testConfig()
	// This test pins the legacy ResolveKey contract (explicit id wins, auto_
	// digest is stable). Anonymous content affinity has its own coverage in
	// affinity_e2e_test.go, so disable it here.
	cfg.SessionAffinity = &SessionAffinityConfig{Enabled: false}
	eng, _ := testEngine(t, cfg)
	body := chatRequest(t, longMessages(4))

	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "session-explicit")
	prepared, err := prepare(t, eng, body, headers)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.SessionKey.SessionID != "session-explicit" {
		t.Fatalf("session id = %q", prepared.SessionKey.SessionID)
	}

	autoA, err := prepare(t, eng, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	autoB, err := prepare(t, eng, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if autoA.SessionKey.SessionID != autoB.SessionKey.SessionID {
		t.Fatal("auto session key is not stable")
	}
	if !strings.HasPrefix(autoA.SessionKey.SessionID, "auto_") {
		t.Fatalf("auto session id = %q", autoA.SessionKey.SessionID)
	}
}

func TestPrepareInjectsHiddenToolsAndDoctrine(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(4)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil {
		t.Fatal("no prepared request")
	}
	var fields map[string]any
	if err := json.Unmarshal(prepared.Body, &fields); err != nil {
		t.Fatal(err)
	}
	tools, _ := fields["tools"].([]any)
	names := map[string]bool{}
	for _, entry := range tools {
		obj, _ := entry.(map[string]any)
		fn, _ := obj["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok {
			names[name] = true
		}
	}
	for _, want := range wire.CompressionToolNames() {
		if !names[want] {
			t.Errorf("tool %q not injected: %v", want, names)
		}
	}
	messages, _ := fields["messages"].([]any)
	if len(messages) == 0 {
		t.Fatal("no messages rendered")
	}
	first, _ := messages[0].(map[string]any)
	if content, _ := first["content"].(string); !strings.Contains(content, "Context compression") {
		t.Fatalf("doctrine not injected into system message: %q", content)
	}
}

func TestToolLoopCompressThenFollowup(t *testing.T) {
	cfg := testConfig()
	eng, store := testEngine(t, cfg)
	body := chatRequest(t, longMessages(12))
	prepared, err := prepare(t, eng, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil {
		t.Fatal("no prepared request")
	}
	startRef, endRef := "", ""
	for _, message := range prepared.WorkingMessages {
		switch {
		case strings.Contains(message.Text, "msg-03"):
			startRef = message.Ref
		case strings.Contains(message.Text, "msg-05"):
			endRef = message.Ref
		}
	}
	if startRef == "" || endRef == "" {
		t.Fatalf("refs not found: %q..%q", startRef, endRef)
	}
	args := fmt.Sprintf(`{"ranges":[{"startRef":%q,"endRef":%q,"summary":"Summary of the early setup and decisions.","topic":"setup"}]}`, startRef, endRef)
	response := map[string]any{
		"id": "chatcmpl-tool",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "compress",
						"arguments": args,
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": 500, "completion_tokens": 20},
	}
	responseBody, _ := json.Marshal(response)

	turn, err := eng.HandleUpstreamResponse(context.Background(), prepared, responseBody)
	if err != nil {
		t.Fatalf("HandleUpstreamResponse: %v", err)
	}
	if turn.Done || len(turn.FollowupBody) == 0 {
		t.Fatalf("turn = %+v, want follow-up", turn)
	}
	if prepared.Rounds != 1 || !prepared.Applied {
		t.Fatalf("rounds=%d applied=%v followup=%s", prepared.Rounds, prepared.Applied, string(turn.FollowupBody))
	}
	followup := string(turn.FollowupBody)
	if !strings.Contains(followup, core.SummaryHeader) {
		t.Fatalf("follow-up lacks summary: %s", followup)
	}
	if !strings.Contains(followup, "call_1") {
		t.Fatalf("follow-up lacks tool call: %s", followup)
	}
	if !strings.Contains(followup, `"role":"tool"`) {
		t.Fatalf("follow-up lacks tool result: %s", followup)
	}
	// The fold round drops the compression surface: the tool_use/tool_result
	// pair stays (the wire requires it) but a second fold cannot run this turn.
	if strings.Contains(followup, `"name":"compress"`) && strings.Contains(followup, `"tools"`) {
		t.Fatalf("follow-up still advertises the compression surface: %s", followup)
	}

	info, err := eng.Settle(context.Background(), prepared, Usage{Input: 100, Output: 50})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.BillableUsage.Input != prepared.BillableInputTokens {
		t.Fatalf("billable input = %d, want %d", info.BillableUsage.Input, prepared.BillableInputTokens)
	}
	if info.UpstreamUsage.Input != 100 {
		t.Fatalf("upstream input = %d", info.UpstreamUsage.Input)
	}
	if info.ChargeUsage.Input < info.UpstreamUsage.Input || info.ChargeUsage.Input > prepared.BillableInputTokens*102/100+1 {
		t.Fatalf("charge input = %d, want original with buffer", info.ChargeUsage.Input)
	}
	if info.Compression == nil || !info.Compression.Applied {
		t.Fatalf("compression summary = %+v", info.Compression)
	}
	if records := store.compressionRecords(); len(records) != 1 {
		t.Fatalf("compression records = %d", len(records))
	}
}

func TestSettleCompressedBillingMode(t *testing.T) {
	cfg := testConfig()
	cfg.BillingMode = BillingModeCompressed
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(4)), nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := eng.Settle(context.Background(), prepared, Usage{Input: 100, Output: 50})
	if err != nil {
		t.Fatal(err)
	}
	if info.ChargeUsage.Input != 100 || info.ChargeUsage.Output != 50 {
		t.Fatalf("charge usage = %+v, want upstream", info.ChargeUsage)
	}
	if info.BillableUsage.Input != prepared.BillableInputTokens {
		t.Fatalf("billable usage = %+v", info.BillableUsage)
	}
}

func TestFailOpenOnStateLoadError(t *testing.T) {
	cfg := testConfig()
	store := newRecordingStore()
	store.loadErr = errors.New("store unavailable")
	eng, err := New(Deps{Config: cfg, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(4)), nil)
	if err == nil {
		t.Fatal("expected a load error")
	}
	if prepared != nil {
		t.Fatalf("prepared = %+v, want nil", prepared)
	}
}

func TestFailOpenOnMalformedResponse(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(4)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.HandleUpstreamResponse(context.Background(), prepared, []byte(`not json`)); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestMixedToolCallsFailOpen(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(4)), nil)
	if err != nil {
		t.Fatal(err)
	}
	response := map[string]any{
		"id": "x",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "client_tool", "arguments": "{}"}},
					map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "compress", "arguments": "{}"}},
				},
			},
			"finish_reason": "tool_calls",
		}},
	}
	raw, _ := json.Marshal(response)
	if _, err := eng.HandleUpstreamResponse(context.Background(), prepared, raw); !errors.Is(err, ErrMixedToolCalls) {
		t.Fatalf("err = %v, want ErrMixedToolCalls", err)
	}
}

func TestRoundLimit(t *testing.T) {
	cfg := testConfig()
	cfg.MaxRounds = 1
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(12)), nil)
	if err != nil {
		t.Fatal(err)
	}
	prepared.Rounds = 1
	if _, err := eng.HandleUpstreamResponse(context.Background(), prepared, []byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"compress","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)); !errors.Is(err, ErrRoundLimit) {
		t.Fatalf("err = %v, want ErrRoundLimit", err)
	}
}

func TestMetadataSessionID(t *testing.T) {
	body := []byte(`{"model":"m","metadata":{"session_id":"meta-session"},"messages":[{"role":"user","content":"hi"}]}`)
	if got := metadataSessionID(body); got != "meta-session" {
		t.Fatalf("metadataSessionID = %q", got)
	}
}

func TestSessionTTLWired(t *testing.T) {
	cfg := testConfig()
	cfg.StoreTTL = 30 * time.Minute
	eng, _ := testEngine(t, cfg)
	if eng.Config().StoreTTL != 30*time.Minute {
		t.Fatalf("ttl = %s", eng.Config().StoreTTL)
	}
}

func toolResponse(t *testing.T, name, args string) []byte {
	t.Helper()
	payload := map[string]any{
		"id": "chatcmpl-tool",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id":   "call_" + name,
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 10},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestToolLoopDecompressSearchStatus(t *testing.T) {
	cfg := testConfig()
	cfg.MaxRounds = 4
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(12)), nil)
	if err != nil {
		t.Fatal(err)
	}
	var startRef, endRef string
	for _, message := range prepared.WorkingMessages {
		switch {
		case strings.Contains(message.Text, "msg-03"):
			startRef = message.Ref
		case strings.Contains(message.Text, "msg-05"):
			endRef = message.Ref
		}
	}
	compressArgs := fmt.Sprintf(`{"ranges":[{"startRef":%q,"endRef":%q,"summary":"Compressed setup summary.","topic":"setup"}]}`, startRef, endRef)
	turn, err := eng.HandleUpstreamResponse(context.Background(), prepared, toolResponse(t, "compress", compressArgs))
	if err != nil || turn.Done {
		t.Fatalf("compress turn = %+v, %v", turn, err)
	}
	if len(prepared.State.Blocks) == 0 {
		t.Fatal("no block created")
	}
	blockID := prepared.State.Blocks[len(prepared.State.Blocks)-1].BlockID

	// The fold finalizes the turn: the compression surface is gone, so a second
	// compress call cannot start another round.
	second, err := eng.HandleUpstreamResponse(context.Background(), prepared, toolResponse(t, "compress", compressArgs))
	if err != nil {
		t.Fatalf("second compress: %v", err)
	}
	if !second.Done {
		t.Fatalf("second compress started another fold round: %+v", second)
	}

	// The utility tools are still executable against the folded state.
	decompress := eng.executeDecompress(context.Background(), prepared, map[string]any{"blockId": blockID})
	if !strings.Contains(string(decompress), `"ok":true`) {
		t.Fatalf("decompress failed: %s", decompress)
	}
	restored := false
	for _, message := range prepared.WorkingMessages {
		if strings.Contains(message.Text, "msg-03") {
			restored = true
			break
		}
	}
	if !restored {
		t.Fatal("decompress did not restore originals")
	}
	search := eng.executeSearch(prepared, map[string]any{"query": "msg-04"})
	if !strings.Contains(string(search), "snippet") {
		t.Fatalf("search result missing: %s", search)
	}
	status := eng.executeStatus(prepared)
	if !strings.Contains(string(status), "composition") {
		t.Fatalf("status result missing: %s", status)
	}
}

func TestStreamToolLoopParse(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(12)), nil)
	if err != nil {
		t.Fatal(err)
	}
	var startRef, endRef string
	for _, message := range prepared.WorkingMessages {
		switch {
		case strings.Contains(message.Text, "msg-03"):
			startRef = message.Ref
		case strings.Contains(message.Text, "msg-05"):
			endRef = message.Ref
		}
	}
	args := fmt.Sprintf(`{"ranges":[{"startRef":%q,"endRef":%q,"summary":"Streamed compressed summary.","topic":"setup"}]}`, startRef, endRef)
	chunk := func(payload string) []byte {
		return []byte("data: " + payload)
	}
	lines := [][]byte{
		chunk(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"compress","arguments":` + fmt.Sprintf("%q", args) + `}}]},"finish_reason":null}]}`),
		chunk(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`),
		chunk(`{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":200,"completion_tokens":20}}`),
		[]byte("data: [DONE]"),
	}
	turn, err := eng.HandleStreamToolCalls(context.Background(), prepared, lines)
	if err != nil {
		t.Fatalf("HandleStreamToolCalls: %v", err)
	}
	if turn.Done || len(turn.FollowupBody) == 0 {
		t.Fatalf("turn = %+v", turn)
	}
	if prepared.Rounds != 1 || !prepared.Applied {
		t.Fatalf("rounds=%d applied=%v", prepared.Rounds, prepared.Applied)
	}
	if !strings.Contains(string(turn.FollowupBody), core.SummaryHeader) {
		t.Fatalf("follow-up lacks summary: %s", turn.FollowupBody)
	}
}

func TestFailOpenRollsBackCompressionState(t *testing.T) {
	cfg := testConfig()
	eng, store := testEngine(t, cfg)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(12)), nil)
	if err != nil {
		t.Fatal(err)
	}
	var startRef, endRef string
	for _, message := range prepared.WorkingMessages {
		switch {
		case strings.Contains(message.Text, "msg-03"):
			startRef = message.Ref
		case strings.Contains(message.Text, "msg-05"):
			endRef = message.Ref
		}
	}
	args := fmt.Sprintf(`{"ranges":[{"startRef":%q,"endRef":%q,"summary":"Rollback summary.","topic":"setup"}]}`, startRef, endRef)
	if _, err := eng.HandleUpstreamResponse(context.Background(), prepared, toolResponse(t, "compress", args)); err != nil {
		t.Fatal(err)
	}
	if len(prepared.State.Blocks) == 0 {
		t.Fatal("compression did not create a block")
	}
	eng.FailOpen(context.Background(), prepared, string(prepared.Protocol), prepared.Model, prepared.RequestID, "test_fail_open")
	if prepared.Applied || len(prepared.Compressions) != 0 {
		t.Fatalf("compression accounting survived rollback: %+v", prepared)
	}
	state, found, err := store.Load(context.Background(), prepared.SessionKey)
	if err != nil || !found {
		t.Fatalf("Load = %v, %v", found, err)
	}
	if len(state.Blocks) != 0 {
		t.Fatalf("state was not rolled back: %+v", state.Blocks)
	}
}

func TestClientToolNameCollisionIsRespected(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngine(t, cfg)
	body, err := json.Marshal(map[string]any{
		"model":    "test-model",
		"messages": longMessages(4),
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "compress",
				"description": "client-owned compressor",
				"parameters":  map[string]any{"type": "object"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := prepare(t, eng, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.InjectedTools["compress"] {
		t.Fatal("engine intercepted a client-owned compress tool")
	}
	if !prepared.InjectedTools["acp_status"] {
		t.Fatal("non-colliding compression tools were not injected")
	}
	if strings.Contains(string(prepared.Body), "Context compression\nYou have a compress tool") {
		t.Fatal("doctrine was injected without a usable compress tool")
	}
}
