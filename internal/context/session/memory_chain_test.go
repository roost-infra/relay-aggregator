package session

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func testHashes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "hash-" + strconv.Itoa(i+1)
	}
	return out
}

func newChainTestStore(now *time.Time, ttl time.Duration) *MemoryStore {
	clock := func() time.Time { return *now }
	return NewMemoryStore(WithMemoryClock(clock), WithMemoryTTL(ttl))
}

func TestMemoryChainLookupRequiresFullStoredDepth(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newChainTestStore(&now, time.Hour)
	scope := ChainScope{OrgID: "org", APIKeyHash: "key"}
	hashes := testHashes(4)
	if err := store.SaveChain(context.Background(), scope, Chain{SessionID: "aff_full", Depth: 4, Hashes: hashes}, time.Hour); err != nil {
		t.Fatalf("SaveChain: %v", err)
	}

	// Full replay matches at depth 4.
	match, found, err := store.LookupChain(context.Background(), scope, hashes)
	if err != nil || !found || match.SessionID != "aff_full" || match.Depth != 4 {
		t.Fatalf("full lookup = %+v, %v, %v", match, found, err)
	}
	// A strict shorter prefix is a branch, not a replay: the stored chain is
	// never adopted at a shallower depth than it was recorded at.
	if match, found, err := store.LookupChain(context.Background(), scope, hashes[:3]); err != nil || found {
		t.Fatalf("truncated lookup = %+v, %v, %v; want no match", match, found, err)
	}
	// An edited tail shares the full-depth position but not the hash.
	edited := append([]string(nil), hashes...)
	edited[3] = "other"
	if match, found, err := store.LookupChain(context.Background(), scope, edited); err != nil || found {
		t.Fatalf("edited lookup = %+v, %v, %v; want no match", match, found, err)
	}
}

func TestMemoryChainLongestDepthWins(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newChainTestStore(&now, time.Hour)
	scope := ChainScope{OrgID: "org", APIKeyHash: "key"}
	hashes := testHashes(5)

	if err := store.SaveChain(context.Background(), scope, Chain{SessionID: "aff_short", Depth: 3, Hashes: hashes[:3]}, time.Hour); err != nil {
		t.Fatalf("save short: %v", err)
	}
	if err := store.SaveChain(context.Background(), scope, Chain{SessionID: "aff_long", Depth: 5, Hashes: hashes}, time.Hour); err != nil {
		t.Fatalf("save long: %v", err)
	}
	match, found, err := store.LookupChain(context.Background(), scope, hashes)
	if err != nil || !found || match.SessionID != "aff_long" || match.Depth != 5 {
		t.Fatalf("lookup = %+v, %v, %v; want aff_long/5", match, found, err)
	}
	// The shorter conversation still matches its own stored depth (the longer
	// chain's depth-3 row is not a full-depth anchor).
	match, found, err = store.LookupChain(context.Background(), scope, hashes[:3])
	if err != nil || !found || match.SessionID != "aff_short" || match.Depth != 3 {
		t.Fatalf("short lookup = %+v, %v, %v; want aff_short/3", match, found, err)
	}
}

func TestMemoryChainScopeIsolation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newChainTestStore(&now, time.Hour)
	hashes := testHashes(3)
	scope := ChainScope{OrgID: "org-a", APIKeyHash: "key-a"}
	if err := store.SaveChain(context.Background(), scope, Chain{SessionID: "aff", Depth: 3, Hashes: hashes}, time.Hour); err != nil {
		t.Fatalf("SaveChain: %v", err)
	}
	for _, other := range []ChainScope{
		{OrgID: "org-b", APIKeyHash: "key-a"},
		{OrgID: "org-a", APIKeyHash: "key-b"},
		{OrgID: "", APIKeyHash: ""},
	} {
		if _, found, err := store.LookupChain(context.Background(), other, hashes); err != nil || found {
			t.Fatalf("scope %+v matched: found=%v err=%v", other, found, err)
		}
	}
}

func TestMemoryChainTTLAndIdempotentSave(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newChainTestStore(&now, time.Hour)
	scope := ChainScope{OrgID: "org", APIKeyHash: "key"}
	hashes := testHashes(3)
	chain := Chain{SessionID: "aff", Depth: 3, Hashes: hashes}

	for i := 0; i < 3; i++ {
		if err := store.SaveChain(context.Background(), scope, chain, time.Hour); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}
	if match, found, err := store.LookupChain(context.Background(), scope, hashes); err != nil || !found || match.Depth != 3 {
		t.Fatalf("after idempotent saves = %+v, %v, %v", match, found, err)
	}

	now = now.Add(61 * time.Minute)
	if match, found, err := store.LookupChain(context.Background(), scope, hashes); err != nil || found {
		t.Fatalf("expired chain = %+v, %v, %v; want no match", match, found, err)
	}
}

func TestMemoryChainReplacesOldLevels(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newChainTestStore(&now, time.Hour)
	scope := ChainScope{OrgID: "org", APIKeyHash: "key"}
	hashes := testHashes(4)
	if err := store.SaveChain(context.Background(), scope, Chain{SessionID: "aff", Depth: 4, Hashes: hashes}, time.Hour); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Re-anchoring on an edited (different) prefix replaces the old rows.
	edited := append([]string(nil), hashes...)
	edited[2] = "edited"
	edited[3] = "edited-tail"
	if err := store.SaveChain(context.Background(), scope, Chain{SessionID: "aff", Depth: 4, Hashes: edited}, time.Hour); err != nil {
		t.Fatalf("re-save: %v", err)
	}
	if _, found, err := store.LookupChain(context.Background(), scope, hashes); err != nil || found {
		t.Fatalf("old chain still matches: found=%v err=%v", found, err)
	}
	if match, found, err := store.LookupChain(context.Background(), scope, edited); err != nil || !found || match.Depth != 4 {
		t.Fatalf("new chain = %+v, %v, %v", match, found, err)
	}
}

func TestChainLevelWindowBounded(t *testing.T) {
	hashes := testHashes(300)
	levels, base := ChainLevelWindow(hashes)
	if len(levels) != MaxStoredChainLevels {
		t.Fatalf("levels = %d, want %d", len(levels), MaxStoredChainLevels)
	}
	if base != 300-MaxStoredChainLevels {
		t.Fatalf("base = %d, want %d", base, 300-MaxStoredChainLevels)
	}
	if levels[len(levels)-1] != hashes[len(hashes)-1] {
		t.Fatal("window does not end at the true tail")
	}
	short, shortBase := ChainLevelWindow(testHashes(3))
	if len(short) != 3 || shortBase != 0 {
		t.Fatalf("short window = %d/%d", len(short), shortBase)
	}
}

func TestMemoryChainRejectsInvalid(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newChainTestStore(&now, time.Hour)
	scope := ChainScope{OrgID: "org", APIKeyHash: "key"}
	cases := []Chain{
		{},
		{SessionID: "aff"},
		{SessionID: "aff", Depth: 2, Hashes: testHashes(1)},
	}
	for _, chain := range cases {
		if err := store.SaveChain(context.Background(), scope, chain, time.Hour); err == nil {
			t.Fatalf("SaveChain(%+v) succeeded", chain)
		}
	}
}
