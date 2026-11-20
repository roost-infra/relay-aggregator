package tokenize

import (
	"fmt"
	"sync"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Singleflight collapses concurrent computations of the same key into one
// in-flight call. It is a tiny stdlib-only alternative to
// golang.org/x/sync/singleflight and is safe for use as a zero value.
//
// A panic in fn is converted into an error so one bad counter cannot take down
// every waiter.
type Singleflight[V any] struct {
	mu    sync.Mutex
	calls map[string]*singleflightCall[V]
}

type singleflightCall[V any] struct {
	wg  sync.WaitGroup
	val V
	err error
}

// NewSingleflight returns an empty singleflight group.
func NewSingleflight[V any]() *Singleflight[V] {
	return &Singleflight[V]{calls: make(map[string]*singleflightCall[V])}
}

// Do runs fn for key, or waits for the in-flight call with the same key. The
// result of a completed call is not cached; callers that need caching should
// combine this with CountCache.
func (g *Singleflight[V]) Do(key string, fn func() (V, error)) (V, error) {
	if fn == nil {
		var zero V
		return zero, fmt.Errorf("tokenize: singleflight %q has nil func", key)
	}
	if g == nil {
		// A nil group degenerates to a direct call; this keeps instrumentation
		// paths that forgot to construct one working.
		return fn()
	}
	g.mu.Lock()
	if call, ok := g.calls[key]; ok {
		g.mu.Unlock()
		call.wg.Wait()
		return call.val, call.err
	}
	if g.calls == nil {
		g.calls = make(map[string]*singleflightCall[V])
	}
	call := &singleflightCall[V]{}
	call.wg.Add(1)
	g.calls[key] = call
	g.mu.Unlock()

	// Execute outside the lock; waiters block on call.wg.
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				var zero V
				call.val, call.err = zero, fmt.Errorf("tokenize: singleflight panic: %v", recovered)
			}
		}()
		call.val, call.err = fn()
	}()

	g.mu.Lock()
	delete(g.calls, key)
	g.mu.Unlock()
	call.wg.Done()
	return call.val, call.err
}

// SingleflightCounter wraps a legacy Counter with per-(model, text) singleflight
// collapsing. It collapses only in-flight duplicates; pair it with
// CachedCounter (as the inner or outer wrapper) to also memoise results.
type SingleflightCounter struct {
	inner   Counter
	flights Singleflight[int64]
}

var _ Counter = (*SingleflightCounter)(nil)

// NewSingleflightCounter wraps inner. A nil inner makes Count return an error.
func NewSingleflightCounter(inner Counter) *SingleflightCounter {
	return &SingleflightCounter{inner: inner}
}

// Count collapses concurrent identical counts and delegates to the inner
// Counter. CountMessages is delegated unchanged so family-specific overhead is
// preserved.
func (c *SingleflightCounter) Count(text, model string) (int64, error) {
	if c == nil || c.inner == nil {
		return 0, fmt.Errorf("tokenize: nil singleflight counter")
	}
	return c.flights.Do(CountCacheKey(model, text), func() (int64, error) {
		return c.inner.Count(text, model)
	})
}

// CountMessages delegates to the wrapped counter.
func (c *SingleflightCounter) CountMessages(msgs []core.Message, model string) (int64, error) {
	if c == nil || c.inner == nil {
		return 0, fmt.Errorf("tokenize: nil singleflight counter")
	}
	return c.inner.CountMessages(msgs, model)
}
