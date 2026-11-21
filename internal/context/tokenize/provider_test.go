package tokenize

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func TestProviderCounterUsesProviderAndCaches(t *testing.T) {
	var calls atomic.Int64
	p := NewProviderCounter(func(text, model string) (int64, error) {
		calls.Add(1)
		return 50, nil
	}, nil, 8)
	for i := 0; i < 3; i++ {
		n, err := p.Count("hello", "model")
		if err != nil || n != 50 {
			t.Fatalf("Count = %d, %v", n, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (cache miss then hits)", got)
	}
	if _, err := p.Count("hello", "other-model"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (model is part of the key)", got)
	}
}

func TestProviderCounterFallsBackOnError(t *testing.T) {
	fallback := NewFallbackCounter()
	var calls atomic.Int64
	p := NewProviderCounter(func(text, model string) (int64, error) {
		calls.Add(1)
		return 0, errors.New("upstream 500")
	}, fallback, 8)

	got, err := p.Count("hello world", "m")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	want, _ := fallback.Count("hello world", "m")
	if got != want {
		t.Fatalf("fallback count = %d, want %d", got, want)
	}
	// A provider failure is not cached, so a transient outage can recover.
	if _, _ = p.Count("hello world", "m"); calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want 2 (errors must not be cached)", calls.Load())
	}
}

func TestProviderCounterFallsBackOnNonPositive(t *testing.T) {
	fallback := NewFallbackCounter()
	p := NewProviderCounter(func(text, model string) (int64, error) {
		return 0, nil
	}, fallback, 8)
	got, err := p.Count("hello", "m")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := fallback.Count("hello", "m")
	if got != want {
		t.Fatalf("count = %d, want fallback %d", got, want)
	}
}

func TestProviderCounterFallbackError(t *testing.T) {
	boom := errors.New("fallback broke")
	p := NewProviderCounter(func(text, model string) (int64, error) {
		return 0, errors.New("provider broke")
	}, &stubCounter{err: boom}, 8)
	if _, err := p.Count("hello", "m"); !errors.Is(err, boom) {
		t.Fatalf("Count error = %v, want fallback cause", err)
	}
}

func TestProviderCounterNilProvider(t *testing.T) {
	fallback := NewFallbackCounter()
	p := NewProviderCounter(nil, fallback, 8)
	got, err := p.Count("hello world", "m")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := fallback.Count("hello world", "m")
	if got != want {
		t.Fatalf("count = %d, want %d", got, want)
	}
}

func TestProviderCounterEmptyText(t *testing.T) {
	var calls atomic.Int64
	p := NewProviderCounter(func(text, model string) (int64, error) {
		calls.Add(1)
		return 99, nil
	}, nil, 8)
	if n, err := p.Count("", "m"); err != nil || n != 0 {
		t.Fatalf("Count empty = %d, %v", n, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("provider called for empty text")
	}
}

func TestProviderCounterCacheEviction(t *testing.T) {
	var calls atomic.Int64
	p := NewProviderCounter(func(text, model string) (int64, error) {
		calls.Add(1)
		return int64(len(text)), nil
	}, nil, 1)
	_, _ = p.Count("aaa", "m")
	_, _ = p.Count("bbbb", "m")
	_, _ = p.Count("aaa", "m")
	if got := calls.Load(); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (capacity 1 evicts aaa)", got)
	}
}

func TestProviderCounterCountMessages(t *testing.T) {
	p := NewProviderCounter(func(text, model string) (int64, error) {
		return 50, nil
	}, nil, 8)
	msgs := []core.Message{{Text: "a"}, {Text: "b"}}
	got, err := p.CountMessages(msgs, "m")
	if err != nil {
		t.Fatal(err)
	}
	// request 3 + 2 * (50 + message 4)
	if want := int64(3 + 2*(50+4)); got != want {
		t.Fatalf("CountMessages = %d, want %d", got, want)
	}
}

func TestProviderCounterConcurrent(t *testing.T) {
	var calls atomic.Int64
	p := NewProviderCounter(func(text, model string) (int64, error) {
		calls.Add(1)
		return 12, nil
	}, nil, 16)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if n, err := p.Count("shared prompt", "m"); err != nil || n != 12 {
					t.Errorf("Count = %d, %v", n, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if got := calls.Load(); got > 32*50 {
		t.Fatalf("provider calls = %d", got)
	}
	if stats := p.CacheStats(); stats.Len != 1 {
		t.Fatalf("cache length = %d, want 1", stats.Len)
	}
}
