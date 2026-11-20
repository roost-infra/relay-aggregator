package tokenize

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// stubCounter is a deterministic Counter that records how often it was called.
type stubCounter struct {
	calls  atomic.Int64
	counts atomic.Int64
	err    error
}

func (s *stubCounter) Count(text, model string) (int64, error) {
	s.calls.Add(1)
	n := int64(len(text)) + s.counts.Load()
	return n, s.err
}

func (s *stubCounter) CountMessages(msgs []core.Message, model string) (int64, error) {
	return 999, s.err
}

func TestCountCacheLRUEviction(t *testing.T) {
	c := NewCountCache(2)
	c.Put("m", "a", 1)
	c.Put("m", "b", 2)
	if n, ok := c.Get("m", "a"); !ok || n != 1 {
		t.Fatalf("Get a = %d, %v", n, ok)
	}
	// b is now the least recently used; inserting c must evict b.
	c.Put("m", "c", 3)
	if _, ok := c.Get("m", "b"); ok {
		t.Fatal("b was not evicted")
	}
	if n, ok := c.Get("m", "c"); !ok || n != 3 {
		t.Fatalf("Get c = %d, %v", n, ok)
	}
	if c.Len() != 2 {
		t.Fatalf("Len = %d, want 2", c.Len())
	}
	stats := c.Stats()
	if stats.Hits != 2 || stats.Misses != 1 {
		t.Fatalf("stats = %+v, want 2 hits / 1 miss", stats)
	}
}

func TestCountCacheModelIsPartOfKey(t *testing.T) {
	c := NewCountCache(4)
	c.Put("model-a", "same", 10)
	c.Put("model-b", "same", 20)
	if n, _ := c.Get("model-a", "same"); n != 10 {
		t.Fatalf("model-a = %d", n)
	}
	if n, _ := c.Get("model-b", "same"); n != 20 {
		t.Fatalf("model-b = %d", n)
	}
}

func TestCountCacheUpdateDoesNotGrow(t *testing.T) {
	c := NewCountCache(2)
	c.Put("m", "a", 1)
	c.Put("m", "a", 2)
	if c.Len() != 1 {
		t.Fatalf("Len = %d, want 1", c.Len())
	}
	if n, ok := c.Get("m", "a"); !ok || n != 2 {
		t.Fatalf("Get = %d, %v", n, ok)
	}
}

func TestCountCacheDisabled(t *testing.T) {
	c := NewCountCache(0)
	c.Put("m", "a", 1)
	if _, ok := c.Get("m", "a"); ok {
		t.Fatal("disabled cache returned a hit")
	}
	if c.Len() != 0 {
		t.Fatalf("Len = %d", c.Len())
	}
	var nilCache *CountCache
	if _, ok := nilCache.Get("m", "a"); ok {
		t.Fatal("nil cache returned a hit")
	}
	nilCache.Put("m", "a", 1)
}

func TestCachedCounter(t *testing.T) {
	inner := &stubCounter{}
	c := NewCachedCounter(inner, 8)
	for i := 0; i < 3; i++ {
		n, err := c.Count("hello", "m")
		if err != nil || n != 5 {
			t.Fatalf("Count = %d, %v", n, err)
		}
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("inner calls = %d, want 1", got)
	}
	// A different model is a different cache entry.
	if _, err := c.Count("hello", "other"); err != nil {
		t.Fatal(err)
	}
	if got := inner.calls.Load(); got != 2 {
		t.Fatalf("inner calls = %d, want 2", got)
	}
	// CountMessages is delegated to preserve overhead semantics.
	if n, err := c.CountMessages(nil, "m"); err != nil || n != 999 {
		t.Fatalf("CountMessages = %d, %v", n, err)
	}
	if stats := c.CacheStats(); stats.Hits != 2 || stats.Misses != 2 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestCountCacheConcurrent(t *testing.T) {
	c := NewCountCache(64)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				text := "text-" + string(rune('a'+j%26))
				c.Put("m", text, int64(j))
				_, _ = c.Get("m", text)
				_ = c.Len()
				_ = c.Stats()
			}
		}(i)
	}
	wg.Wait()
	if c.Len() > 64 {
		t.Fatalf("cache grew past its bound: %d", c.Len())
	}
}
