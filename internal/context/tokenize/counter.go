package tokenize

import (
	"context"
	"errors"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Counter counts tokens for text and for whole transcripts.
//
// Count is used for a single prompt/system/tool payload; CountMessages includes
// the caller's per-message structural overhead and must not simply be the sum of
// Count over message texts. Implementations must be safe for concurrent use and
// must not panic on malformed input (all input is plain UTF-8 from an untrusted
// client).
//
// Counter is the legacy interface kept for backward compatibility with the
// engine. New code should prefer ModelCounter or the Registry.
type Counter interface {
	Count(text string, model string) (int64, error)
	CountMessages(msgs []core.Message, model string) (int64, error)
}

// ModelCounter is the context-aware, text-only interface consumed by the
// registry's family counters. CountModel returns an error to signal "fall
// back"; implementations must not require the caller to construct structural
// overhead (that is the registry's job).
type ModelCounter interface {
	CountModel(ctx context.Context, model, text string) (int64, error)
}

// ModelCounterFunc adapts a function to ModelCounter.
type ModelCounterFunc func(ctx context.Context, model, text string) (int64, error)

// CountModel implements ModelCounter.
func (f ModelCounterFunc) CountModel(ctx context.Context, model, text string) (int64, error) {
	if f == nil {
		return 0, errors.New("tokenize: nil model counter func")
	}
	return f(ctx, model, text)
}

// CounterAdapter exposes a legacy Counter as a ModelCounter. The context is
// accepted for interface compatibility but is not used by the legacy Counter.
type CounterAdapter struct {
	counter Counter
}

var _ ModelCounter = (*CounterAdapter)(nil)

// NewModelCounterAdapter wraps a legacy Counter. A nil counter produces a
// ModelCounter that returns an error instead of panicking.
func NewModelCounterAdapter(counter Counter) *CounterAdapter {
	return &CounterAdapter{counter: counter}
}

// CountModel delegates to the wrapped Counter, ignoring the context.
func (a *CounterAdapter) CountModel(_ context.Context, model, text string) (int64, error) {
	if a == nil || a.counter == nil {
		return 0, errors.New("tokenize: nil counter adapter")
	}
	return a.counter.Count(text, model)
}
