package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/affinity"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// countingChainStore records how often the engine records a chain and can
// inject lookup/save failures without changing the rest of the harness.
type countingChainStore struct {
	*session.MemoryStore
	mu        sync.Mutex
	saves     int
	lookups   int
	saveErr   error
	lookupErr error
}

func (s *countingChainStore) LookupChain(ctx context.Context, scope session.ChainScope, incoming []string) (session.ChainMatch, bool, error) {
	s.mu.Lock()
	s.lookups++
	err := s.lookupErr
	s.mu.Unlock()
	if err != nil {
		return session.ChainMatch{}, false, err
	}
	return s.MemoryStore.LookupChain(ctx, scope, incoming)
}

func (s *countingChainStore) SaveChain(ctx context.Context, scope session.ChainScope, chain session.Chain, ttl time.Duration) error {
	s.mu.Lock()
	s.saves++
	err := s.saveErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.MemoryStore.SaveChain(ctx, scope, chain, ttl)
}

func (s *countingChainStore) saveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves
}

func testEngineWithChains(t *testing.T, cfg ContextCompressionConfig) (*Engine, *countingChainStore) {
	t.Helper()
	store := newRecordingStore()
	chains := &countingChainStore{MemoryStore: session.NewMemoryStore()}
	eng, err := New(Deps{Config: cfg, Store: store, Chains: chains})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng, chains
}

func chatBodyWith(t *testing.T, model, system string, messages []map[string]any) []byte {
	t.Helper()
	all := make([]map[string]any, 0, len(messages)+1)
	if system != "" {
		all = append(all, map[string]any{"role": "system", "content": system})
	}
	all = append(all, messages...)
	body, err := json.Marshal(map[string]any{"model": model, "messages": all})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func testMessages(n int) []map[string]any {
	return longMessages(n)
}

// A stateless client resends the full history under a rotated system prompt and
// model. Affinity must keep one session, and the storage key must not include
// the model (otherwise the state row moves with the model).
func TestPrepareAffinityAdoptsAcrossModelAndSystem(t *testing.T) {
	cfg := testConfig()
	eng, chains := testEngineWithChains(t, cfg)
	messages := testMessages(8)

	turn1, err := prepare(t, eng, chatBodyWith(t, "model-a", "You are agent A, date=2026-01-01, cwd=/a.", messages), nil)
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 Prepare = %+v, %v", turn1, err)
	}
	if turn1.Affinity == nil || turn1.Affinity.Via != affinity.ViaNew {
		t.Fatalf("turn 1 affinity = %+v, want new", turn1.Affinity)
	}
	if !strings.HasPrefix(turn1.SessionKey.SessionID, affinity.SessionPrefix) {
		t.Fatalf("turn 1 session = %q, want %q prefix", turn1.SessionKey.SessionID, affinity.SessionPrefix)
	}
	if turn1.SessionKey.Model != "" {
		t.Fatalf("affinity session key model = %q, want empty", turn1.SessionKey.Model)
	}

	turn2, err := prepare(t, eng, chatBodyWith(t, "model-b", "A completely different prompt, date=2026-11-18, cwd=/b.", messages), nil)
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 Prepare = %+v, %v", turn2, err)
	}
	if turn2.Affinity == nil || turn2.Affinity.Via != affinity.ViaPrefix {
		t.Fatalf("turn 2 affinity = %+v, want prefix", turn2.Affinity)
	}
	if turn2.SessionKey.SessionID != turn1.SessionKey.SessionID {
		t.Fatalf("session split across model/system change: %q -> %q", turn1.SessionKey.SessionID, turn2.SessionKey.SessionID)
	}
	if turn2.SessionKey.StorageKey() != turn1.SessionKey.StorageKey() {
		t.Fatal("storage key changed across model rotation")
	}
	if chains.saveCount() < 2 {
		t.Fatalf("chain saves = %d, want at least 2", chains.saveCount())
	}
}

// The same neutral conversation on Anthropic Messages adopts the session minted
// from the OpenAI Chat render.
func TestPrepareAffinityCrossProtocol(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngineWithChains(t, cfg)
	messages := testMessages(8)

	chatBody := chatBodyWith(t, "gpt-test", "chat system prompt that is not part of identity", messages)
	chatTurn, err := prepare(t, eng, chatBody, nil)
	if err != nil || chatTurn == nil {
		t.Fatalf("chat Prepare = %+v, %v", chatTurn, err)
	}

	anthropicMessages := make([]any, 0, len(messages))
	for _, message := range messages {
		anthropicMessages = append(anthropicMessages, map[string]any{
			"role":    message["role"],
			"content": []any{map[string]any{"type": "text", "text": message["content"]}},
		})
	}
	anthropicBody := anthropicTestBody(t, "anthropic system prompt that is not part of identity", anthropicMessages)
	anthropicTurn, err := prepareAnthropic(t, eng, anthropicBody, nil, "req-anthropic")
	if err != nil || anthropicTurn == nil {
		t.Fatalf("anthropic Prepare = %+v, %v", anthropicTurn, err)
	}
	if anthropicTurn.Affinity == nil || anthropicTurn.Affinity.Via != affinity.ViaPrefix {
		t.Fatalf("anthropic affinity = %+v, want prefix", anthropicTurn.Affinity)
	}
	if anthropicTurn.SessionKey.SessionID != chatTurn.SessionKey.SessionID {
		t.Fatalf("cross-protocol session split: %q -> %q", chatTurn.SessionKey.SessionID, anthropicTurn.SessionKey.SessionID)
	}
}

// An explicit client id always wins over affinity, verbatim.
func TestPrepareExplicitHeaderWinsOverAffinity(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngineWithChains(t, cfg)
	messages := testMessages(6)
	body := chatBodyWith(t, "model-a", "system", messages)

	anonymous, err := prepare(t, eng, body, nil)
	if err != nil || anonymous == nil {
		t.Fatalf("anonymous Prepare = %+v, %v", anonymous, err)
	}
	if !strings.HasPrefix(anonymous.SessionKey.SessionID, affinity.SessionPrefix) {
		t.Fatalf("anonymous session = %q", anonymous.SessionKey.SessionID)
	}

	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "client-session-xyz")
	explicit, err := prepare(t, eng, body, headers)
	if err != nil || explicit == nil {
		t.Fatalf("explicit Prepare = %+v, %v", explicit, err)
	}
	if explicit.SessionKey.SessionID != "client-session-xyz" {
		t.Fatalf("explicit session = %q, want client-session-xyz", explicit.SessionKey.SessionID)
	}
	if explicit.Affinity != nil {
		t.Fatalf("explicit request also resolved affinity: %+v", explicit.Affinity)
	}
}

// A truncated replay mints a new session; the old chain still serves the full
// replay (no tail-window adoption).
func TestPrepareAffinityTruncatedHistoryMintsNewSession(t *testing.T) {
	cfg := testConfig()
	eng, _ := testEngineWithChains(t, cfg)
	messages := testMessages(9)

	full, err := prepare(t, eng, chatBodyWith(t, "model-a", "", messages), nil)
	if err != nil || full == nil {
		t.Fatalf("full Prepare = %+v, %v", full, err)
	}
	truncated, err := prepare(t, eng, chatBodyWith(t, "model-a", "", messages[2:]), nil)
	if err != nil || truncated == nil {
		t.Fatalf("truncated Prepare = %+v, %v", truncated, err)
	}
	if truncated.Affinity == nil || truncated.Affinity.Via != affinity.ViaNew {
		t.Fatalf("truncated affinity = %+v, want new", truncated.Affinity)
	}
	if truncated.SessionKey.SessionID == full.SessionKey.SessionID {
		t.Fatal("truncated replay adopted the original session")
	}
	replay, err := prepare(t, eng, chatBodyWith(t, "model-a", "", messages), nil)
	if err != nil || replay == nil {
		t.Fatalf("replay Prepare = %+v, %v", replay, err)
	}
	if replay.SessionKey.SessionID != full.SessionKey.SessionID {
		t.Fatalf("full replay session = %q, want %q", replay.SessionKey.SessionID, full.SessionKey.SessionID)
	}
}

// Disabled affinity restores the legacy auto_ digest exactly.
func TestPrepareAffinityDisabledFallsBackToLegacy(t *testing.T) {
	cfg := testConfig()
	cfg.SessionAffinity = &SessionAffinityConfig{Enabled: false}
	eng, chains := testEngineWithChains(t, cfg)
	messages := testMessages(6)

	first, err := prepare(t, eng, chatBodyWith(t, "model-a", "system", messages), nil)
	if err != nil || first == nil {
		t.Fatalf("first Prepare = %+v, %v", first, err)
	}
	second, err := prepare(t, eng, chatBodyWith(t, "model-b", "system", messages), nil)
	if err != nil || second == nil {
		t.Fatalf("second Prepare = %+v, %v", second, err)
	}
	if first.Affinity != nil || second.Affinity != nil {
		t.Fatal("affinity resolved while disabled")
	}
	if !strings.HasPrefix(first.SessionKey.SessionID, "auto_") {
		t.Fatalf("legacy session = %q, want auto_ prefix", first.SessionKey.SessionID)
	}
	if first.SessionKey.SessionID == second.SessionKey.SessionID {
		t.Fatal("legacy digest ignored the model change; expected the documented split")
	}
	if chains.saveCount() != 0 {
		t.Fatalf("chain saves = %d, want 0", chains.saveCount())
	}
}

// Shadow mode resolves for observation but never records a chain.
func TestPrepareShadowDoesNotRecordChain(t *testing.T) {
	cfg := testConfig()
	cfg.Shadow = true
	eng, chains := testEngineWithChains(t, cfg)
	body := chatBodyWith(t, "model-a", "system", testMessages(6))

	first, err := prepare(t, eng, body, nil)
	if err != nil || first == nil {
		t.Fatalf("first Prepare = %+v, %v", first, err)
	}
	second, err := prepare(t, eng, body, nil)
	if err != nil || second == nil {
		t.Fatalf("second Prepare = %+v, %v", second, err)
	}
	if first.Affinity == nil || first.Affinity.Via != affinity.ViaNew {
		t.Fatalf("shadow affinity = %+v, want new", first.Affinity)
	}
	if second.SessionKey.SessionID != first.SessionKey.SessionID {
		t.Fatalf("shadow mint is not deterministic: %q vs %q", second.SessionKey.SessionID, first.SessionKey.SessionID)
	}
	if chains.saveCount() != 0 {
		t.Fatalf("shadow recorded %d chains, want 0", chains.saveCount())
	}
}

// A request that never reaches Prepare's save path records nothing.
func TestPrepareIneligibleRequestDoesNotRecordChain(t *testing.T) {
	cfg := testConfig()
	cfg.MinInputTokens = 1 << 40
	eng, chains := testEngineWithChains(t, cfg)
	if _, err := prepare(t, eng, chatBodyWith(t, "model-a", "", testMessages(4)), nil); err == nil {
		t.Fatal("ineligible Prepare succeeded")
	}
	if chains.saveCount() != 0 {
		t.Fatalf("chain saves = %d, want 0", chains.saveCount())
	}
}

// A chain-store write failure must not fail the user request.
func TestPrepareAffinityRecordFailureIsFailOpen(t *testing.T) {
	cfg := testConfig()
	store := newRecordingStore()
	chains := &countingChainStore{MemoryStore: session.NewMemoryStore(), saveErr: errAffinityStore}
	observer := &recordingObserver{}
	eng, err := New(Deps{Config: cfg, Store: store, Chains: chains, Observer: observer})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	prepared, err := prepare(t, eng, chatBodyWith(t, "model-a", "", testMessages(4)), nil)
	if err != nil {
		t.Fatalf("Prepare failed on chain-record error: %v", err)
	}
	if prepared == nil || prepared.Affinity == nil {
		t.Fatalf("prepared = %+v", prepared)
	}
	if _, ok := observer.find("affinity_record"); !ok {
		t.Fatal("affinity_record fail-open event not observed")
	}
}

var errAffinityStore = errors.New("affinity store unavailable")

func TestSessionAffinityEngineConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Shadow = false
	if cfg.SessionAffinity == nil || !cfg.SessionAffinity.Enabled {
		t.Fatalf("default affinity = %+v, want enabled", cfg.SessionAffinity)
	}
	if cfg.SessionAffinity.ChainTTL != DefaultSessionAffinityChainTTL {
		t.Fatalf("default chain ttl = %s, want %s", cfg.SessionAffinity.ChainTTL, DefaultSessionAffinityChainTTL)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config rejected: %v", err)
	}

	// A partially specified struct (the YAML case) keeps the 24h default.
	cfg.SessionAffinity = &SessionAffinityConfig{Enabled: true}
	normalized := cfg.normalize()
	if normalized.SessionAffinity.ChainTTL != DefaultSessionAffinityChainTTL {
		t.Fatalf("normalized chain ttl = %s", normalized.SessionAffinity.ChainTTL)
	}

	bad := cfg.normalize()
	bad.SessionAffinity.ChainTTL = -time.Minute
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "session_affinity.chain_ttl") {
		t.Fatalf("Validate = %v, want chain_ttl error", err)
	}
}
