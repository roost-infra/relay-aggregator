package acpstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

func testState() acp.CompressionState {
	topic := "setup"
	summary := "The user created the repository."
	blockID := "b1"
	return acp.CompressionState{
		Blocks: []*acp.CompressionBlock{{
			BlockID:             blockID,
			RunID:               "r1",
			Tier:                1,
			Topic:               &topic,
			Summary:             summary,
			DirectMessageIDs:    []string{"m1", "m2"},
			EffectiveMessageIDs: []string{"m1", "m2"},
			DirectBlockIDs:      []string{},
			CompressedTokens:    42,
			CreatedAt:           123,
			SurvivedCount:       1,
			Generation:          acp.GenerationYoung,
			Active:              true,
		}},
		MessageRefs: acp.MessageRefMap{
			ByRaw: map[string]string{"raw-1": "m1", "raw-2": "m2"},
			ByRef: map[string]string{"m1": "raw-1", "m2": "raw-2"},
		},
		TokenSnapshot: map[string]int{"m1": 10, "m2": 32},
		Nudge: acp.NudgeState{
			LastPerMessageNudgeTokens: 1,
			LastNudgeShownTokens:      2,
			BaselineTokens:            3,
			Anchors:                   map[string]any{"k": "v", "n": float64(4)},
			LastShownByTier:           map[int]float64{1: 5},
		},
		Stats:      acp.CompressionStats{TokensCompressed: 42, CompressionCount: 1},
		Absorbed:   []acp.AbsorbRecord{},
		Rules:      []acp.RuleRecord{{ID: "rule-1", Text: "be terse"}},
		NextRuleID: 2, NextBlockID: 2, NextRunID: 2,
		HiddenOrphanRefs: []string{},
	}
}

func mustJSON(t *testing.T, state acp.CompressionState) string {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	return string(raw)
}

func TestMemoryStoreSaveLoadDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()
	key, err := NewSessionKey("org-1", "user-1", "session-1")
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	if state, found, err := store.Load(ctx, key); err != nil || found || len(state.Blocks) != 0 {
		t.Fatalf("Load missing = found %v state %+v err %v", found, state, err)
	}

	state := testState()
	wantJSON := mustJSON(t, state)
	if err := store.Save(ctx, key, state, time.Minute); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, found, err := store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("Load = found %v err %v", found, err)
	}
	if got := mustJSON(t, loaded); got != wantJSON {
		t.Fatalf("round trip changed JSON\n got: %s\nwant: %s", got, wantJSON)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, found, err := store.Load(ctx, key); err != nil || found {
		t.Fatalf("Load after Delete = found %v err %v", found, err)
	}
	// Delete is idempotent.
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
}

func TestMemoryStoreCopySemantics(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()
	key, _ := NewSessionKey("org", "user", "session")

	state := testState()
	wantJSON := mustJSON(t, state)
	if err := store.Save(ctx, key, state, time.Minute); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Mutating the caller's value after Save must not leak into the store.
	state.Blocks[0].Summary = "mutated after save"
	state.MessageRefs.ByRaw["raw-1"] = "changed"
	state.Nudge.Anchors["k"] = "changed"
	loaded, found, err := store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("Load = found %v err %v", found, err)
	}
	if got := mustJSON(t, loaded); got != wantJSON {
		t.Fatalf("store aliased the saved state\n got: %s\nwant: %s", got, wantJSON)
	}

	// Mutating a loaded value must not leak into the next Load.
	loaded.Blocks[0].Summary = "mutated after load"
	loaded.MessageRefs.ByRaw["raw-2"] = "changed"
	loaded.TokenSnapshot["m1"] = 999
	again, found, err := store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("second Load = found %v err %v", found, err)
	}
	if got := mustJSON(t, again); got != wantJSON {
		t.Fatalf("store returned an aliased state\n got: %s\nwant: %s", got, wantJSON)
	}
}

func TestMemoryStorePerKeyExpiry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	store := NewMemoryStore(WithMemoryClock(func() time.Time { return now }))
	key, _ := NewSessionKey("org", "user", "session")
	if err := store.Save(ctx, key, testState(), 2*time.Minute); err != nil {
		t.Fatalf("Save: %v", err)
	}

	now = now.Add(90 * time.Second)
	if _, found, err := store.Load(ctx, key); err != nil || !found {
		t.Fatalf("Load before expiry = found %v err %v", found, err)
	}

	now = now.Add(31 * time.Second)
	if _, found, err := store.Load(ctx, key); err != nil || found {
		t.Fatalf("Load at/after expiry = found %v err %v", found, err)
	}
	if got := store.Len(); got != 0 {
		t.Fatalf("expired key retained: Len = %d", got)
	}
}

func TestMemoryStoreDefaultTTLAndCleanup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	store := NewMemoryStore(WithMemoryClock(func() time.Time { return now }))
	key, _ := NewSessionKey("org", "user", "session")
	other, _ := NewSessionKey("org", "user", "other")
	if err := store.Save(ctx, key, testState(), 0); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Save(ctx, other, testState(), time.Second); err != nil {
		t.Fatalf("Save other: %v", err)
	}

	now = now.Add(59 * time.Minute)
	if _, found, err := store.Load(ctx, key); err != nil || !found {
		t.Fatalf("default TTL Load = found %v err %v", found, err)
	}
	now = now.Add(2 * time.Minute)
	if removed := store.Cleanup(); removed != 2 {
		t.Fatalf("Cleanup removed %d, want 2", removed)
	}
	if got := store.Len(); got != 0 {
		t.Fatalf("Len after Cleanup = %d", got)
	}
}

func TestMemoryStoreRejectsInvalidKeyAndCanceledContext(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	invalid := SessionKey{OrgID: "", SessionID: "session"}
	if _, _, err := store.Load(context.Background(), invalid); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Load error = %v, want ErrInvalidKey", err)
	}
	if err := store.Save(context.Background(), invalid, testState(), time.Minute); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Save error = %v, want ErrInvalidKey", err)
	}
	if err := store.Delete(context.Background(), invalid); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Delete error = %v, want ErrInvalidKey", err)
	}

	key, _ := NewSessionKey("org", "user", "session")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := store.Load(ctx, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("Load canceled error = %v", err)
	}
	if err := store.Save(ctx, key, testState(), time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Save canceled error = %v", err)
	}
	if err := store.Delete(ctx, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled error = %v", err)
	}
}

func TestMemoryStoreConcurrentKeys(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	const workers = 16
	var wait sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			key, _ := NewSessionKey("org", "user", fmt.Sprintf("session-%d", worker))
			for iteration := 0; iteration < 50; iteration++ {
				state := testState()
				state.NextBlockID = iteration + 1
				if err := store.Save(context.Background(), key, state, time.Minute); err != nil {
					t.Errorf("worker %d Save: %v", worker, err)
					return
				}
				loaded, found, err := store.Load(context.Background(), key)
				if err != nil || !found {
					t.Errorf("worker %d Load = found %v err %v", worker, found, err)
					return
				}
				if loaded.NextBlockID != iteration+1 {
					t.Errorf("worker %d NextBlockID = %d, want %d", worker, loaded.NextBlockID, iteration+1)
					return
				}
			}
		}(worker)
	}
	wait.Wait()
}

// Two users of one org with the same client session header must not share state.
// The same org/session pair without a user is the legacy bucket, which is also
// distinct from every user-bound key.
func TestMemoryStoreIsolatesUsers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()
	alice, err := NewSessionKey("org", "alice", "session")
	if err != nil {
		t.Fatalf("alice key: %v", err)
	}
	bob, err := NewSessionKey("org", "bob", "session")
	if err != nil {
		t.Fatalf("bob key: %v", err)
	}
	legacy, err := NewLegacySessionKey("org", "session")
	if err != nil {
		t.Fatalf("legacy key: %v", err)
	}

	for index, key := range []SessionKey{alice, bob, legacy} {
		state := testState()
		state.NextBlockID = index + 1
		if err := store.Save(ctx, key, state, time.Minute); err != nil {
			t.Fatalf("Save %+v: %v", key, err)
		}
	}
	for index, key := range []SessionKey{alice, bob, legacy} {
		loaded, found, err := store.Load(ctx, key)
		if err != nil || !found {
			t.Fatalf("Load %+v = found %v err %v", key, found, err)
		}
		if loaded.NextBlockID != index+1 {
			t.Fatalf("Load %+v NextBlockID = %d, want %d", key, loaded.NextBlockID, index+1)
		}
	}

	// Deleting one user's key must leave the other user and the legacy bucket.
	if err := store.Delete(ctx, alice); err != nil {
		t.Fatalf("Delete alice: %v", err)
	}
	if _, found, err := store.Load(ctx, alice); err != nil || found {
		t.Fatalf("alice after Delete = found %v err %v", found, err)
	}
	if _, found, err := store.Load(ctx, bob); err != nil || !found {
		t.Fatalf("bob after alice Delete = found %v err %v", found, err)
	}
	if _, found, err := store.Load(ctx, legacy); err != nil || !found {
		t.Fatalf("legacy after alice Delete = found %v err %v", found, err)
	}
	if got := store.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
}

func TestMemoryStoreVersionFence(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	key, err := NewSessionKey("org", "user", "session")
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.SaveRecord(ctx, key, StateRecord{State: testState(), Version: 0}, time.Minute)
	if err != nil || first.Version != 1 {
		t.Fatalf("insert = %+v err %v", first, err)
	}
	if _, err := store.SaveRecord(ctx, key, StateRecord{State: testState(), Version: 0}, time.Minute); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("second insert err = %v, want conflict", err)
	}
	if _, err := store.SaveRecord(ctx, key, StateRecord{State: testState(), Version: 1}, time.Minute); err != nil {
		t.Fatalf("matching update: %v", err)
	}
	loaded, found, err := store.LoadRecord(ctx, key)
	if err != nil || !found || loaded.Version != 2 {
		t.Fatalf("loaded version = %d found %v err %v", loaded.Version, found, err)
	}
	if _, err := store.SaveRecord(ctx, key, StateRecord{State: testState(), Version: 1}, time.Minute); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale write err = %v, want conflict", err)
	}
	again, _, _ := store.LoadRecord(ctx, key)
	if again.Version != 2 {
		t.Fatalf("conflict overwrote version to %d", again.Version)
	}
}
