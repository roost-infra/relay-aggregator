package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func testKey(id string) Key {
	return ResolveKey(id, "org-1", "hash-1", "model-1", "", "")
}

func TestMemorySaveLoadDeepCopiesState(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()
	k := testKey("s1")

	in := sampleState()
	if err := ms.Save(ctx, k, in, time.Hour); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Mutating the caller's copy after Save must not change what was stored.
	in.Blocks[0].Summary = "mutated after save"
	in.Refs.ByRef["m1"] = "mutated"

	got, found, err := ms.Load(ctx, k)
	if err != nil || !found {
		t.Fatalf("Load = found %v, err %v", found, err)
	}
	if got.Blocks[0].Summary != "The user configured the project." {
		t.Fatalf("state aliased caller: %q", got.Blocks[0].Summary)
	}
	// Mutating the loaded copy must not affect the stored copy either.
	got.Blocks[0].Summary = "mutated after load"
	got.Refs.ByRef["m1"] = "mutated"
	got.Nudge.Anchors["a"] = "mutated"

	again, found, err := ms.Load(ctx, k)
	if err != nil || !found {
		t.Fatalf("second Load = found %v, err %v", found, err)
	}
	if again.Blocks[0].Summary != "The user configured the project." ||
		again.Refs.ByRef["m1"] != "raw-1" || again.Nudge.Anchors["a"] != "b" {
		t.Fatalf("stored state was mutated through Load: %+v", again)
	}
}

func TestMemoryLoadMissing(t *testing.T) {
	ms := NewMemoryStore()
	st, found, err := ms.Load(context.Background(), testKey("missing"))
	if err != nil || found || st.SessionID != "" {
		t.Fatalf("Load missing = %+v, %v, %v", st, found, err)
	}
}

func TestMemoryTTLExpiry(t *testing.T) {
	clock := newFakeClock()
	ms := NewMemoryStore(WithMemoryClock(clock.Now))
	ctx := context.Background()
	k := testKey("ttl")
	if err := ms.Save(ctx, k, sampleState(), 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	clock.Advance(50 * time.Millisecond)
	if _, found, _ := ms.Load(ctx, k); !found {
		t.Fatal("session expired too early")
	}
	clock.Advance(60 * time.Millisecond)
	if _, found, _ := ms.Load(ctx, k); found {
		t.Fatal("session did not expire")
	}
	if _, err := ms.LoadMessages(ctx, k); err != nil {
		t.Fatalf("LoadMessages after expiry: %v", err)
	}
}

func TestMemoryAppendSlidesTTL(t *testing.T) {
	clock := newFakeClock()
	ms := NewMemoryStore(WithMemoryClock(clock.Now))
	ctx := context.Background()
	k := testKey("slide")
	if err := ms.Save(ctx, k, sampleState(), 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	clock.Advance(80 * time.Millisecond)
	if err := ms.AppendMessages(ctx, k, []core.Message{{Ref: "m1", Role: "user", Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(80 * time.Millisecond) // past the original expiry, inside the slid one
	if _, found, _ := ms.Load(ctx, k); !found {
		t.Fatal("AppendMessages did not slide the TTL")
	}
	msgs, err := ms.LoadMessages(ctx, k)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("LoadMessages = %v, %v", msgs, err)
	}
	clock.Advance(30 * time.Millisecond)
	if msgs, _ := ms.LoadMessages(ctx, k); len(msgs) != 0 {
		t.Fatalf("messages did not expire: %v", msgs)
	}
}

func TestMemoryMessagesDeepCopy(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()
	k := testKey("msgs")
	in := []core.Message{
		{Ref: "m1", RawID: "r1", Role: "user", ContentType: "text", Text: "hello", Meta: map[string]string{"k": "v"}},
		{Ref: "m2", Role: "assistant", Text: "hi"},
	}
	if err := ms.AppendMessages(ctx, k, in); err != nil {
		t.Fatal(err)
	}
	in[0].Meta["k"] = "mutated"
	in[0].Text = "mutated"
	got, err := ms.LoadMessages(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Text != "hello" || got[0].Meta["k"] != "v" {
		t.Fatalf("steered transcript: %+v", got)
	}
	got[0].Meta["k"] = "again"
	again, _ := ms.LoadMessages(ctx, k)
	if again[0].Meta["k"] != "v" {
		t.Fatalf("LoadMessages aliased internal state: %+v", again)
	}
	if err := ms.AppendMessages(ctx, k, nil); err != nil {
		t.Fatalf("empty append: %v", err)
	}
}

func TestMemoryCompressionRecords(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()
	k := testKey("comp")
	rec := CompressionRecord{
		RequestID:    "req-1",
		Ranges:       []core.Range{{StartRef: "m1", EndRef: "m2", Summary: "s"}},
		BeforeTokens: 100,
		AfterTokens:  20,
	}
	if err := ms.SaveCompression(ctx, k, rec); err != nil {
		t.Fatal(err)
	}
	// The same request id is idempotent.
	if err := ms.SaveCompression(ctx, k, rec); err != nil {
		t.Fatal(err)
	}
	rec.Ranges[0].Summary = "mutated"
	// An empty request id is appended (the durable store rejects it explicitly).
	if err := ms.SaveCompression(ctx, k, CompressionRecord{}); err != nil {
		t.Fatal(err)
	}

	ms.mu.Lock()
	records := append([]CompressionRecord(nil), ms.entries[k].compressions...)
	ms.mu.Unlock()
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	if records[0].Ranges[0].Summary != "s" {
		t.Fatalf("record ranges aliased the caller: %q", records[0].Ranges[0].Summary)
	}
}

func TestMemoryLockTimeout(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore(WithMemoryLockTimeout(200 * time.Millisecond))
	k := testKey("lock")
	unlock, err := ms.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer unlock()

	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := ms.Lock(waitCtx, k, time.Minute); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("second Lock error = %v, want ErrLockTimeout", err)
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Lock error = %v, want the context cause", err)
	}

	unlock()
	unlock() // idempotent
	unlock2, err := ms.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatalf("relock: %v", err)
	}
	unlock2()
}

func TestMemoryLockWaitsForRelease(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()
	k := testKey("wait")
	first, err := ms.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan struct{})
	go func() {
		unlock, err := ms.Lock(ctx, k, time.Minute)
		if err != nil {
			t.Errorf("waiting Lock: %v", err)
			close(acquired)
			return
		}
		close(acquired)
		unlock()
	}()
	select {
	case <-acquired:
		t.Fatal("second Lock acquired while the first was held")
	case <-time.After(50 * time.Millisecond):
	}
	first()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("second Lock did not wake after unlock")
	}
}

func TestMemoryLockLeaseCanBeStolen(t *testing.T) {
	clock := newFakeClock()
	ms := NewMemoryStore(WithMemoryClock(clock.Now), WithMemoryLockTimeout(100*time.Millisecond))
	ctx := context.Background()
	k := testKey("stale")

	oldUnlock, err := ms.Lock(ctx, k, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(200 * time.Millisecond) // lease expired

	newUnlock, err := ms.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatalf("steal expired lock: %v", err)
	}
	// The original holder's unlock must not release the new holder's lock.
	oldUnlock()
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := ms.Lock(waitCtx, k, time.Minute); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("old unlock released the new lock: %v", err)
	}
	newUnlock()
}

func TestMemoryStaleUnlockAfterEntryRecreated(t *testing.T) {
	clock := newFakeClock()
	ms := NewMemoryStore(WithMemoryClock(clock.Now), WithMemoryLockTimeout(50*time.Millisecond))
	ctx := context.Background()
	k := testKey("aba")

	staleUnlock, err := ms.Lock(ctx, k, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(200 * time.Millisecond)

	second, err := ms.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	second() // lock-only entry is deleted on unlock

	ms.mu.Lock()
	remaining := len(ms.entries)
	ms.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("lock-only entry was not cleaned up: %d", remaining)
	}

	third, err := ms.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// The first holder's closure predates the entry's deletion and recreation.
	// It must not release the third holder's lock (ABA guard).
	staleUnlock()
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := ms.Lock(waitCtx, k, time.Minute); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("stale unlock released a recreated entry's lock: %v", err)
	}
	third()
}

func TestMemoryRejectsFutureStateVersion(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()
	k := testKey("future")
	ms.mu.Lock()
	e := ms.newEntryLocked(k)
	e.state = []byte(`{"session_id":"future","schema_version":99}`)
	e.hasState = true
	e.expiresAt = ms.now().Add(time.Hour)
	ms.mu.Unlock()

	_, found, err := ms.Load(ctx, k)
	if found {
		t.Fatal("future state was reported as found")
	}
	if !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("Load error = %v, want ErrUnsupportedSchemaVersion", err)
	}
}

func TestMemoryContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ms := NewMemoryStore()
	k := testKey("cancel")
	if _, _, err := ms.Load(ctx, k); !errors.Is(err, context.Canceled) {
		t.Fatalf("Load error = %v", err)
	}
	if err := ms.Save(ctx, k, sampleState(), time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("Save error = %v", err)
	}
	if err := ms.AppendMessages(ctx, k, []core.Message{{Text: "x"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AppendMessages error = %v", err)
	}
	if err := ms.SaveCompression(ctx, k, CompressionRecord{RequestID: "r"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("SaveCompression error = %v", err)
	}
	if _, err := ms.Lock(ctx, k, time.Minute); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("Lock error = %v", err)
	}
}

func TestMemoryConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore(WithMemoryTTL(time.Minute), WithMemoryLockTimeout(50*time.Millisecond))
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			k := testKey("shared")
			for j := 0; j < 25; j++ {
				_ = ms.Save(ctx, k, sampleState(), time.Minute)
				_, _, _ = ms.Load(ctx, k)
				_ = ms.AppendMessages(ctx, k, []core.Message{{Ref: "m", Role: "user", Text: "x", Meta: map[string]string{"i": "v"}}})
				_, _ = ms.LoadMessages(ctx, k)
				_ = ms.SaveCompression(ctx, k, CompressionRecord{RequestID: "req", BeforeTokens: int64(i)})
				if unlock, err := ms.Lock(ctx, k, time.Minute); err == nil {
					unlock()
				}
			}
		}()
	}
	wg.Wait()
	got, found, err := ms.Load(ctx, testKey("shared"))
	if err != nil || !found {
		t.Fatalf("Load after concurrency = %v, %v", found, err)
	}
	if got.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("unexpected state: %+v", got)
	}
}
