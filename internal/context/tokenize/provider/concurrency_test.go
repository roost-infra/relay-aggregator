package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// TestCountersAreSafeForConcurrentUse hammers one Counter from many goroutines
// so `go test -race` can prove that the closure, HTTP client and exported
// fields are only read after construction.
func TestCountersAreSafeForConcurrentUse(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"input_tokens": 17}`)
	}))
	t.Cleanup(srv.Close)

	c := NewAnthropicCounter(WithBaseURL(srv.URL), WithAPIKey("sk-test"), WithTrust(true))
	body := []byte(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"hi"}]}`)

	const (
		goroutines = 32
		iterations = 10
	)
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if n, err := c.CountBody(context.Background(), "claude-3-5-sonnet", body); err != nil {
					errs <- err
					return
				} else if n != 17 {
					errs <- fmt.Errorf("CountBody = %d, want 17", n)
					return
				}
				if n, err := c.Count(context.Background(), "claude-3-5-sonnet", "hi"); err != nil {
					errs <- err
					return
				} else if n != 17 {
					errs <- fmt.Errorf("Count = %d, want 17", n)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent call failed: %v", err)
	}
	if got := calls.Load(); got != goroutines*iterations*2 {
		t.Fatalf("server saw %d calls, want %d", got, goroutines*iterations*2)
	}
}
