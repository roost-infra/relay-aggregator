package acpstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

// MemoryStore is the in-process Store. It is safe for concurrent use and is
// suitable for tests, shadow evaluation and single-replica deployments. It is
// not shared between replicas.
//
// Entries are keyed by the full SessionKey, including UserID: two users of one
// org with the same client session header are distinct entries, and an
// org-scoped legacy key (empty UserID) is distinct from every user-bound key.
//
// State is retained as the exact JSON encoding produced at Save time and
// decoded into a fresh value on every Load. That gives both copy semantics and
// a byte-stable round trip: the JSON marshalled from a loaded state matches the
// JSON marshalled before Save (map ordering is deterministic in encoding/json).
type MemoryStore struct {
	mu      sync.Mutex
	entries map[SessionKey]memoryEntry
	now     func() time.Time
}

type memoryEntry struct {
	state     []byte
	expiresAt time.Time
}

// MemoryOption customizes a MemoryStore.
type MemoryOption func(*MemoryStore)

// WithMemoryClock overrides the clock used for expiry. Tests use it to avoid
// sleeping.
func WithMemoryClock(now func() time.Time) MemoryOption {
	return func(store *MemoryStore) {
		if now != nil {
			store.now = now
		}
	}
}

// NewMemoryStore returns an empty store.
func NewMemoryStore(options ...MemoryOption) *MemoryStore {
	store := &MemoryStore{
		entries: make(map[SessionKey]memoryEntry),
		now:     time.Now,
	}
	for _, option := range options {
		if option != nil {
			option(store)
		}
	}
	return store
}

var _ Store = (*MemoryStore)(nil)

func (store *MemoryStore) currentTime() time.Time {
	if store.now == nil {
		return time.Now()
	}
	return store.now()
}

func (store *MemoryStore) ensureEntries() {
	if store.entries == nil {
		store.entries = make(map[SessionKey]memoryEntry)
	}
}

// Load returns a decoded copy of the stored state. An expired key is removed
// lazily and reported as absent.
func (store *MemoryStore) Load(ctx context.Context, key SessionKey) (acp.CompressionState, bool, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return acp.CompressionState{}, false, err
	}
	normalized, err := key.Normalize()
	if err != nil {
		return acp.CompressionState{}, false, err
	}

	store.mu.Lock()
	store.ensureEntries()
	entry, ok := store.entries[normalized]
	if ok && !store.currentTime().Before(entry.expiresAt) {
		delete(store.entries, normalized)
		ok = false
	}
	var raw []byte
	if ok {
		raw = append([]byte(nil), entry.state...)
	}
	store.mu.Unlock()

	if !ok {
		return acp.CompressionState{}, false, nil
	}
	var state acp.CompressionState
	if err := json.Unmarshal(raw, &state); err != nil {
		return acp.CompressionState{}, false, fmt.Errorf("acpstore: decode memory state: %w", err)
	}
	return state, true, nil
}

// Save stores a JSON snapshot of state and resets the key's TTL.
func (store *MemoryStore) Save(ctx context.Context, key SessionKey, state acp.CompressionState, ttl time.Duration) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	normalized, err := key.Normalize()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("acpstore: encode memory state: %w", err)
	}
	expiresAt := store.currentTime().Add(TTLOrDefault(ttl))

	store.mu.Lock()
	store.ensureEntries()
	store.entries[normalized] = memoryEntry{
		state:     append([]byte(nil), raw...),
		expiresAt: expiresAt,
	}
	store.mu.Unlock()
	return nil
}

// Delete removes the key. Deleting an absent key is not an error.
func (store *MemoryStore) Delete(ctx context.Context, key SessionKey) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	normalized, err := key.Normalize()
	if err != nil {
		return err
	}
	store.mu.Lock()
	store.ensureEntries()
	delete(store.entries, normalized)
	store.mu.Unlock()
	return nil
}

// Cleanup removes every expired key and returns how many were deleted. The
// memory store also expires lazily on Load; Cleanup exists for long-lived test
// processes and embedding hosts.
func (store *MemoryStore) Cleanup() int {
	now := store.currentTime()
	store.mu.Lock()
	defer store.mu.Unlock()
	store.ensureEntries()
	removed := 0
	for key, entry := range store.entries {
		if !now.Before(entry.expiresAt) {
			delete(store.entries, key)
			removed++
		}
	}
	return removed
}

// Len reports the number of retained keys, including not-yet-reclaimed expired
// keys. Tests only.
func (store *MemoryStore) Len() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return len(store.entries)
}
