package affinity

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

func testScope() session.ChainScope {
	return session.ChainScope{OrgID: "org-1", APIKeyHash: "keyhash-1"}
}

func newTestResolver(t *testing.T) (*Resolver, *session.MemoryStore, session.ChainScope) {
	t.Helper()
	store := session.NewMemoryStore()
	return NewResolver(store, time.Hour), store, testScope()
}

func mustResolve(t *testing.T, r *Resolver, scope session.ChainScope, turns []Turn) Resolution {
	t.Helper()
	res, ok, err := r.Resolve(context.Background(), scope, turns)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !ok {
		t.Fatal("Resolve reported no usable conversation signal")
	}
	return res
}

func mustRecord(t *testing.T, r *Resolver, scope session.ChainScope, res Resolution) {
	t.Helper()
	if err := r.Record(context.Background(), scope, res); err != nil {
		t.Fatalf("Record: %v", err)
	}
}

const chatConversation = `{"model": "gpt-test", "messages": [
	{"role": "system", "content": "You are a coding agent with a long system prompt."},
	{"role": "user", "content": "Please inspect the repository layout and report the top-level directories."},
	{"role": "assistant", "content": null, "tool_calls": [
		{"id": "call_1", "type": "function", "function": {"name": "list_dir", "arguments": "{\"path\": \".\"}"}}
	]},
	{"role": "tool", "tool_call_id": "call_1", "content": "cmd\nconfigs\ninternal"},
	{"role": "assistant", "content": "The repository has three top-level directories."},
	{"role": "user", "content": "Now read the README and summarize the deployment section."}
]}`

// The stateless full-history resend: first request mints a session, the chain is
// recorded after Prepare, and the next identical replay adopts it at the full
// depth.
func TestResolverFullHistoryReplayAdoptsSession(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)

	first := mustResolve(t, r, scope, turns)
	if first.Via != ViaNew {
		t.Fatalf("first via = %q, want %q", first.Via, ViaNew)
	}
	if !strings.HasPrefix(first.SessionID, SessionPrefix) {
		t.Fatalf("minted id %q lacks prefix %q", first.SessionID, SessionPrefix)
	}
	mustRecord(t, r, scope, first)

	second := mustResolve(t, r, scope, turns)
	if second.Via != ViaPrefix {
		t.Fatalf("replay via = %q, want %q", second.Via, ViaPrefix)
	}
	if second.SessionID != first.SessionID {
		t.Fatalf("replay session = %q, want %q", second.SessionID, first.SessionID)
	}
	if second.MatchedDepth != len(turns) {
		t.Fatalf("matched depth = %d, want %d", second.MatchedDepth, len(turns))
	}

	// Appending a turn matches the stored prefix depth and then grows the chain.
	appended := append(append([]Turn(nil), turns...), Turn{Kind: "user", Text: "One more question about deployment."})
	third := mustResolve(t, r, scope, appended)
	if third.SessionID != first.SessionID || third.MatchedDepth != len(turns) {
		t.Fatalf("append match = %+v, want session %q depth %d", third, first.SessionID, len(turns))
	}
	mustRecord(t, r, scope, third)
	fourth := mustResolve(t, r, scope, appended)
	if fourth.MatchedDepth != len(appended) {
		t.Fatalf("grown matched depth = %d, want %d", fourth.MatchedDepth, len(appended))
	}
}

// System, tool definitions and model rotate constantly; they must not change
// the match.
func TestResolverSystemToolsModelChangeDoesNotFork(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	first := mustResolve(t, r, scope, turns)
	mustRecord(t, r, scope, first)

	rotated := `{"model": "claude-opus", "tools": [{"type": "function", "function": {"name": "different"}}], "messages": [
		{"role": "system", "content": "A completely different harness prompt, date and cwd."},
		{"role": "developer", "content": "Another leading instruction."},
		{"role": "user", "content": "Please inspect the repository layout and report the top-level directories."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"id": "call_changed", "type": "function", "function": {"name": "list_dir", "arguments": "{\"path\": \".\"}"}}
		]},
		{"role": "tool", "tool_call_id": "call_changed", "content": "cmd\nconfigs\ninternal"},
		{"role": "assistant", "content": "The repository has three top-level directories."},
		{"role": "user", "content": "Now read the README and summarize the deployment section."}
	]}`
	rotatedTurns := turnsFor(t, core.ProtocolOpenAIChat, rotated)
	second := mustResolve(t, r, scope, rotatedTurns)
	if second.SessionID != first.SessionID || second.Via != ViaPrefix {
		t.Fatalf("rotated environment resolved to %+v, want session %q at prefix", second, first.SessionID)
	}
}

// The same neutral conversation replayed on Anthropic Messages adopts the
// session recorded from the OpenAI Chat render.
func TestResolverCrossProtocolAdoptsSession(t *testing.T) {
	r, _, scope := newTestResolver(t)
	chatTurns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	first := mustResolve(t, r, scope, chatTurns)
	mustRecord(t, r, scope, first)

	anthropic := `{"model": "claude-test", "system": "Different out-of-band system prompt.", "messages": [
		{"role": "user", "content": [{"type": "text", "text": "Please inspect the repository layout and report the top-level directories."}]},
		{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "List the files.", "signature": "sig"},
			{"type": "tool_use", "id": "toolu_1", "name": "list_dir", "input": {"path": "."}}
		]},
		{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "cmd\nconfigs\ninternal"}]},
		{"role": "assistant", "content": [{"type": "text", "text": "The repository has three top-level directories."}]},
		{"role": "user", "content": "Now read the README and summarize the deployment section."}
	]}`
	anthropicTurns := turnsFor(t, core.ProtocolAnthropic, anthropic)
	second := mustResolve(t, r, scope, anthropicTurns)
	if second.SessionID != first.SessionID || second.Via != ViaPrefix {
		t.Fatalf("cross-protocol resolved to %+v, want session %q at prefix", second, first.SessionID)
	}
}

// An edited/branched history must mint a new session and leave the original
// chain intact; a later replay of the unedited history still matches it.
func TestResolverEditedHistoryForksAndKeepsOldChain(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	original := mustResolve(t, r, scope, turns)
	mustRecord(t, r, scope, original)

	edited := append([]Turn(nil), turns...)
	edited[4] = Turn{Kind: "assistant", Text: "I rewrote this assistant turn on the branch."}
	editedRes := mustResolve(t, r, scope, edited)
	if editedRes.SessionID == original.SessionID {
		t.Fatal("edited history adopted the original session")
	}
	if editedRes.Via != ViaNew {
		t.Fatalf("edited via = %q, want %q", editedRes.Via, ViaNew)
	}
	mustRecord(t, r, scope, editedRes)

	replay := mustResolve(t, r, scope, turns)
	if replay.SessionID != original.SessionID || replay.MatchedDepth != len(turns) {
		t.Fatalf("original replay = %+v, want session %q depth %d", replay, original.SessionID, len(turns))
	}
}

// A truncated history (dropped oldest turns) must NOT reattach, even though its
// leading items are a contiguous mid-chain slice. The reference removed
// tail-window adoption for exactly this case.
func TestResolverTruncatedHistoryMintsNewSession(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	original := mustResolve(t, r, scope, turns)
	mustRecord(t, r, scope, original)

	truncated := turns[2:]
	res := mustResolve(t, r, scope, truncated)
	if res.Via != ViaNew {
		t.Fatalf("truncated via = %q, want %q", res.Via, ViaNew)
	}
	if res.SessionID == original.SessionID {
		t.Fatal("truncated history adopted the original session (tail-window matching)")
	}

	// The stored chain is untouched and still serves the full replay.
	replay := mustResolve(t, r, scope, turns)
	if replay.SessionID != original.SessionID {
		t.Fatalf("full replay session = %q, want %q", replay.SessionID, original.SessionID)
	}
}

// Chains are tenant scoped: identical bytes under another org/api key are not
// adopted from another tenant's chain. (The minted content id is the same
// string — identity is content-derived — but the state key adds the tenant, so
// nothing is shared.)
func TestResolverScopeIsolation(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	first := mustResolve(t, r, scope, turns)
	mustRecord(t, r, scope, first)

	other := session.ChainScope{OrgID: "org-2", APIKeyHash: "keyhash-2"}
	res := mustResolve(t, r, other, turns)
	if res.Via != ViaNew || res.MatchedDepth != 0 {
		t.Fatalf("other tenant adopted a chain: %+v", res)
	}
	if res.SessionID != first.SessionID {
		t.Fatalf("content-derived ids differ across tenants: %q vs %q", res.SessionID, first.SessionID)
	}
	// A third tenant with a different code key uses a different scope, but the
	// same content still resolves to a fresh (unadopted) chain.
	res = mustResolve(t, r, session.ChainScope{OrgID: "org-2", APIKeyHash: "keyhash-3"}, turns)
	if res.Via != ViaNew {
		t.Fatalf("third scope adopted a chain: %+v", res)
	}
}

// Without a record, the minted id is still deterministic for an identical
// prefix (a restart before the first record cannot churn the id).
func TestResolverMintIsContentDeterministic(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	a := mustResolve(t, r, scope, turns)
	b := mustResolve(t, r, scope, turns)
	if a.SessionID != b.SessionID {
		t.Fatalf("mint not deterministic: %q vs %q", a.SessionID, b.SessionID)
	}
}

func TestResolverDegenerateRequestsFallThrough(t *testing.T) {
	r, _, scope := newTestResolver(t)
	for name, turns := range map[string][]Turn{
		"empty":        nil,
		"system only":  {{Kind: "system", Text: "You are a helpful assistant."}},
		"assistant":    {{Kind: "assistant", Text: "A prior assistant turn with no user words."}},
		"tool results": {{Kind: "tool", Text: "output"}},
	} {
		if _, ok, err := r.Resolve(context.Background(), scope, turns); err != nil || ok {
			t.Fatalf("%s: Resolve = ok %v, err %v; want false, nil", name, ok, err)
		}
	}
}

type failingChainStore struct{ err error }

func (s failingChainStore) LookupChain(context.Context, session.ChainScope, []string) (session.ChainMatch, bool, error) {
	return session.ChainMatch{}, false, s.err
}
func (s failingChainStore) SaveChain(context.Context, session.ChainScope, session.Chain, time.Duration) error {
	return s.err
}

func TestResolverStoreErrorsAreReturned(t *testing.T) {
	want := errors.New("boom")
	r := NewResolver(failingChainStore{err: want}, time.Hour)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	if _, ok, err := r.Resolve(context.Background(), testScope(), turns); !errors.Is(err, want) || ok {
		t.Fatalf("Resolve = ok %v, err %v; want false, %v", ok, err, want)
	}
}

// A stored chain keeps only its trailing levels; a long full-history replay
// still matches at its true depth because the progressive tail covers the whole
// prefix.
func TestResolverLongChainMatchesDeepestStoredLevel(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := make([]Turn, 0, 300)
	turns = append(turns, Turn{Kind: "user", Text: "Start a long synthetic conversation for chain depth."})
	for i := 0; i < 299; i++ {
		kind := "assistant"
		if i%2 == 1 {
			kind = "user"
		}
		turns = append(turns, Turn{Kind: kind, Text: "synthetic turn number " + strings.Repeat("x", i%7) + strings.TrimSpace(strings.Repeat(" detail", i%3))})
	}
	first := mustResolve(t, r, scope, turns)
	mustRecord(t, r, scope, first)
	if first.IncomingDepth != len(turns) {
		t.Fatalf("depth = %d, want %d", first.IncomingDepth, len(turns))
	}
	replay := mustResolve(t, r, scope, turns)
	if replay.SessionID != first.SessionID || replay.MatchedDepth != len(turns) {
		t.Fatalf("long replay = %+v, want session %q depth %d", replay, first.SessionID, len(turns))
	}
}

func TestResolverConcurrentResolveRecord(t *testing.T) {
	r, _, scope := newTestResolver(t)
	turns := turnsFor(t, core.ProtocolOpenAIChat, chatConversation)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, ok, err := r.Resolve(context.Background(), scope, turns)
			if err != nil || !ok {
				t.Errorf("Resolve = ok %v, err %v", ok, err)
				return
			}
			if err := r.Record(context.Background(), scope, res); err != nil {
				t.Errorf("Record: %v", err)
			}
		}()
	}
	wg.Wait()
}
