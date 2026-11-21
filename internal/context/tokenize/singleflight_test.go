package tokenize

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func TestSingleflightCollapsesConcurrentCalls(t *testing.T) {
	var group Singleflight[int64]
	var calls atomic.Int64
	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]int64, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = group.Do("shared", func() (int64, error) {
				calls.Add(1)
				time.Sleep(40 * time.Millisecond)
				return 7, nil
			})
		}(i)
	}
	close(start)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("fn calls = %d, want 1", got)
	}
	for i := range results {
		if errs[i] != nil || results[i] != 7 {
			t.Fatalf("worker %d: result = %d, %v", i, results[i], errs[i])
		}
	}
}

func TestSingleflightSeparatesKeys(t *testing.T) {
	group := NewSingleflight[int64]()
	var calls atomic.Int64
	fn := func() (int64, error) {
		calls.Add(1)
		return calls.Load(), nil
	}
	a, err := group.Do("a", fn)
	if err != nil {
		t.Fatal(err)
	}
	b, err := group.Do("b", fn)
	if err != nil {
		t.Fatal(err)
	}
	if a != 1 || b != 2 || calls.Load() != 2 {
		t.Fatalf("a=%d b=%d calls=%d", a, b, calls.Load())
	}
}

func TestSingleflightErrorIsNotMemoised(t *testing.T) {
	group := NewSingleflight[int64]()
	boom := errors.New("boom")
	var calls atomic.Int64
	if _, err := group.Do("k", func() (int64, error) {
		calls.Add(1)
		return 0, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	n, err := group.Do("k", func() (int64, error) {
		calls.Add(1)
		return 9, nil
	})
	if err != nil || n != 9 {
		t.Fatalf("second call = %d, %v", n, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestSingleflightRecoversPanic(t *testing.T) {
	group := NewSingleflight[int64]()
	_, err := group.Do("panic", func() (int64, error) {
		panic("bad counter")
	})
	if err == nil {
		t.Fatal("panic was not converted to an error")
	}
	// The group must remain usable after a panic.
	n, err := group.Do("ok", func() (int64, error) { return 3, nil })
	if err != nil || n != 3 {
		t.Fatalf("post-panic call = %d, %v", n, err)
	}
}

func TestSingleflightNilFunc(t *testing.T) {
	group := NewSingleflight[int64]()
	if _, err := group.Do("k", nil); err == nil {
		t.Fatal("nil func returned no error")
	}
	var nilGroup *Singleflight[int64]
	if n, err := nilGroup.Do("k", func() (int64, error) { return 5, nil }); err != nil || n != 5 {
		t.Fatalf("nil group = %d, %v", n, err)
	}
}

func TestSingleflightCounter(t *testing.T) {
	inner := &blockingCounter{value: 11}
	counter := NewSingleflightCounter(inner)
	const workers = 24
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n, err := counter.Count("same", "m"); err != nil || n != 11 {
				t.Errorf("Count = %d, %v", n, err)
			}
		}()
	}
	wg.Wait()
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("inner calls = %d, want 1", got)
	}
	if n, err := counter.CountMessages(nil, "m"); err != nil || n != 3 {
		t.Fatalf("CountMessages = %d, %v", n, err)
	}
	var nilCounter *SingleflightCounter
	if _, err := nilCounter.Count("x", "m"); err == nil {
		t.Fatal("nil counter returned no error")
	}
	if _, err := nilCounter.CountMessages(nil, "m"); err == nil {
		t.Fatal("nil counter CountMessages returned no error")
	}
}

type blockingCounter struct {
	value int64
	calls atomic.Int64
}

func (b *blockingCounter) Count(text, model string) (int64, error) {
	b.calls.Add(1)
	time.Sleep(20 * time.Millisecond)
	return b.value, nil
}

func (b *blockingCounter) CountMessages(msgs []core.Message, model string) (int64, error) {
	total := int64(3)
	for range msgs {
		total += 4
	}
	return total, nil
}

func TestSingleflightConcurrentDifferentKeys(t *testing.T) {
	group := NewSingleflight[string]()
	var calls atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("k%d", i%5)
			got, err := group.Do(key, func() (string, error) {
				calls.Add(1)
				return key, nil
			})
			if err != nil || got != key {
				t.Errorf("key %s: %q, %v", key, got, err)
			}
		}(i)
	}
	wg.Wait()
	if got := calls.Load(); got < 1 {
		t.Fatalf("calls = %d, want at least one", got)
	}
}
