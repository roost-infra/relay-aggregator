package tokenize

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// CacheStats is a snapshot of a CountCache.
type CacheStats struct {
	Len    int
	Hits   int64
	Misses int64
}

// CountCache is a bounded, concurrency-safe LRU cache keyed by (model,
// sha256(text)). It stores only the digest, never the prompt text, so cached
// prompts do not become a second copy of conversation content.
//
// A non-positive capacity creates a disabled cache (Get always misses and Put is
// a no-op), which keeps call sites free of nil checks.
type CountCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List // front = most recently used
	entries  map[string]*list.Element
	hits     int64
	misses   int64
}

type cacheEntry struct {
	key   string
	count int64
}

// NewCountCache returns an LRU cache holding at most capacity counts. A
// non-positive capacity disables caching.
func NewCountCache(capacity int) *CountCache {
	if capacity < 0 {
		capacity = 0
	}
	return &CountCache{
		capacity: capacity,
		order:    list.New(),
		entries:  make(map[string]*list.Element, capacity),
	}
}

// Get returns the cached count for (model, text).
func (c *CountCache) Get(model, text string) (int64, bool) {
	if c == nil || c.capacity == 0 {
		return 0, false
	}
	key := countCacheKey(model, text)
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		return 0, false
	}
	c.order.MoveToFront(el)
	c.hits++
	return el.Value.(*cacheEntry).count, true
}

// Put stores count for (model, text), evicting the least recently used entry
// when the cache is full.
func (c *CountCache) Put(model, text string, count int64) {
	if c == nil || c.capacity == 0 {
		return
	}
	key := countCacheKey(model, text)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		el.Value.(*cacheEntry).count = count
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&cacheEntry{key: key, count: count})
	c.entries[key] = el
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*cacheEntry).key)
	}
}

// Len returns the number of cached entries.
func (c *CountCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Stats returns a snapshot of length, hits and misses.
func (c *CountCache) Stats() CacheStats {
	if c == nil {
		return CacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{Len: c.order.Len(), Hits: c.hits, Misses: c.misses}
}

// CountCacheKey returns the stable cache key for (model, text). Only the digest
// of the text is retained, so caches never become a second copy of a prompt.
func CountCacheKey(model, text string) string { return countCacheKey(model, text) }

func countCacheKey(model, text string) string {
	sum := sha256.Sum256([]byte(text))
	return model + "\x00" + hex.EncodeToString(sum[:])
}

// CachedCounter decorates any Counter with the bounded LRU. Count uses the cache
// when the inner counter succeeds; CountMessages is delegated to the inner
// counter so package-specific per-message overhead is preserved.
type CachedCounter struct {
	inner Counter
	cache *CountCache
}

var _ Counter = (*CachedCounter)(nil)

// NewCachedCounter wraps inner with an LRU of at most capacity entries.
func NewCachedCounter(inner Counter, capacity int) *CachedCounter {
	return &CachedCounter{inner: inner, cache: NewCountCache(capacity)}
}

// Count returns the inner count, consulting and filling the cache.
func (c *CachedCounter) Count(text, model string) (int64, error) {
	if n, ok := c.cache.Get(model, text); ok {
		return n, nil
	}
	n, err := c.inner.Count(text, model)
	if err != nil {
		return 0, err
	}
	c.cache.Put(model, text, n)
	return n, nil
}

// CountMessages delegates to the wrapped counter.
func (c *CachedCounter) CountMessages(msgs []core.Message, model string) (int64, error) {
	return c.inner.CountMessages(msgs, model)
}

// CacheStats exposes the cache counters for metrics and tests.
func (c *CachedCounter) CacheStats() CacheStats { return c.cache.Stats() }
