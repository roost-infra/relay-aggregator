package registry

import (
	"container/list"
	"sync"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// resultCache is a bounded LRU keyed by (model, sha256(text)). It stores the
// raw (uncalibrated) CountResult: calibration factors change frequently and
// must not invalidate a valid token count.
type resultCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	entries  map[string]*list.Element
	hits     int64
	misses   int64
}

type resultCacheEntry struct {
	key    string
	result tokenize.CountResult
}

func newResultCache(capacity int) *resultCache {
	if capacity < 0 {
		capacity = 0
	}
	return &resultCache{
		capacity: capacity,
		order:    list.New(),
		entries:  make(map[string]*list.Element, capacity),
	}
}

func (c *resultCache) get(key string) (tokenize.CountResult, bool) {
	if c == nil || c.capacity == 0 {
		return tokenize.CountResult{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	result, ok := c.lookupLocked(key)
	if !ok {
		c.misses++
		return tokenize.CountResult{}, false
	}
	c.hits++
	return result, true
}

// peek is the singleflight double-check: it looks the key up without touching
// hit/miss statistics, so one logical miss is not counted twice.
func (c *resultCache) peek(key string) (tokenize.CountResult, bool) {
	if c == nil || c.capacity == 0 {
		return tokenize.CountResult{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookupLocked(key)
}

func (c *resultCache) lookupLocked(key string) (tokenize.CountResult, bool) {
	element, ok := c.entries[key]
	if !ok {
		return tokenize.CountResult{}, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*resultCacheEntry).result, true
}

func (c *resultCache) put(key string, result tokenize.CountResult) {
	if c == nil || c.capacity == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[key]; ok {
		element.Value.(*resultCacheEntry).result = result
		c.order.MoveToFront(element)
		return
	}
	element := c.order.PushFront(&resultCacheEntry{key: key, result: result})
	c.entries[key] = element
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*resultCacheEntry).key)
	}
}

func (c *resultCache) stats() CacheStats {
	if c == nil {
		return CacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{Len: c.order.Len(), Hits: c.hits, Misses: c.misses}
}
