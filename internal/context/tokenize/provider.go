package tokenize

import (
	"errors"
	"fmt"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// ProviderFunc is the injected exact-token counter. The engine supplies a
// closure that calls the upstream count_tokens endpoint (Anthropic/FYT) with
// the request's credentials. It must be safe for concurrent use.
type ProviderFunc func(text, model string) (int64, error)

// ProviderCounter prefers an injected exact counter and degrades to a fallback
// Counter on any provider failure. Successful provider counts are cached by
// (model, sha256(text)) in a bounded LRU.
//
// Failure policy (fail-open): a zero/negative provider count, a provider error
// or a nil provider all return the fallback estimate and a nil error. The
// fallback's own error is returned only when it is non-nil, because then there
// is no number to report at all.
type ProviderCounter struct {
	provider ProviderFunc
	fallback Counter
	cache    *CountCache

	messageOverhead int64
	requestOverhead int64
}

var _ Counter = (*ProviderCounter)(nil)

// ProviderOption customises a ProviderCounter.
type ProviderOption func(*providerOptions)

type providerOptions struct {
	messageOverhead int64
	requestOverhead int64
}

// WithProviderMessageOverhead sets the per-message structural tokens used by
// CountMessages (default DefaultMessageOverhead).
func WithProviderMessageOverhead(n int64) ProviderOption {
	return func(o *providerOptions) {
		if n >= 0 {
			o.messageOverhead = n
		}
	}
}

// WithProviderRequestOverhead sets the once-per-transcript structural tokens
// used by CountMessages (default DefaultRequestOverhead).
func WithProviderRequestOverhead(n int64) ProviderOption {
	return func(o *providerOptions) {
		if n >= 0 {
			o.requestOverhead = n
		}
	}
}

// NewProviderCounter returns a counter that calls provider for exact counts.
// fallback may be nil (NewFallbackCounter is used); cacheCapacity <= 0 disables
// caching.
func NewProviderCounter(provider ProviderFunc, fallback Counter, cacheCapacity int, opts ...ProviderOption) *ProviderCounter {
	if fallback == nil {
		fallback = NewFallbackCounter()
	}
	o := providerOptions{messageOverhead: DefaultMessageOverhead, requestOverhead: DefaultRequestOverhead}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &ProviderCounter{
		provider:        provider,
		fallback:        fallback,
		cache:           NewCountCache(cacheCapacity),
		messageOverhead: o.messageOverhead,
		requestOverhead: o.requestOverhead,
	}
}

// Count returns the exact provider count when available, otherwise the fallback
// estimate.
func (c *ProviderCounter) Count(text, model string) (int64, error) {
	if text == "" {
		return 0, nil
	}
	if n, ok := c.cache.Get(model, text); ok {
		return n, nil
	}
	if c.provider != nil {
		n, err := c.provider(text, model)
		if err == nil && n > 0 {
			c.cache.Put(model, text, n)
			return n, nil
		}
		if err != nil {
			return c.fallbackCount(text, model, err)
		}
		// A non-positive count for non-empty text is treated as a provider
		// defect, not a truth worth caching.
		return c.fallbackCount(text, model, errors.New("provider returned a non-positive count"))
	}
	return c.fallback.Count(text, model)
}

func (c *ProviderCounter) fallbackCount(text, model string, cause error) (int64, error) {
	n, err := c.fallback.Count(text, model)
	if err != nil {
		return 0, fmt.Errorf("tokenize: provider failed (%v) and fallback failed: %w", cause, err)
	}
	return n, nil
}

// CountMessages adds structural overhead to the per-message counts. Each message
// is counted independently so the provider cache can be reused across turns.
func (c *ProviderCounter) CountMessages(msgs []core.Message, model string) (int64, error) {
	total := c.requestOverhead
	for _, m := range msgs {
		n, err := c.Count(m.Text, model)
		if err != nil {
			return 0, err
		}
		total += n + c.messageOverhead
	}
	if total < 0 {
		return 0, nil
	}
	return total, nil
}

// CacheStats exposes the cache counters for metrics and tests.
func (c *ProviderCounter) CacheStats() CacheStats { return c.cache.Stats() }
