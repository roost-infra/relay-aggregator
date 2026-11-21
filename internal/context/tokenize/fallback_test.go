package tokenize

import (
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func TestFallbackCounterCount(t *testing.T) {
	c := NewFallbackCounter()
	cases := []struct {
		name string
		text string
		want int64
	}{
		{"empty", "", 0},
		{"one ascii", "a", 1},
		{"latin", "hello world", 3},
		{"long latin", strings.Repeat("a", 4000), 1000},
		{"cjk han", "你好世界", 3}, // 4 * 0.7 rounds to 3
		{"cjk mixed", "hello 你好", 3},
		{"cjk punctuation", "。", 1},
		{"fullwidth", "Ａ", 1},
		{"emoji", "😀", 1},
		{"whitespace", "   ", 1},
		{"tool payload", `{"path":"a/b","line":42}`, 6},
	}
	for _, tc := range cases {
		got, err := c.Count(tc.text, "any-model")
		if err != nil {
			t.Fatalf("%s: Count: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: Count(%q) = %d, want %d", tc.name, tc.text, got, tc.want)
		}
	}
}

func TestFallbackCJKWeightDefaultsBelowOne(t *testing.T) {
	if DefaultCJKWeight != 0.7 {
		t.Fatalf("DefaultCJKWeight = %v, want 0.7", DefaultCJKWeight)
	}
	c := NewFallbackCounter()
	if got := c.CJKWeight(); got != 0.7 {
		t.Fatalf("CJKWeight = %v, want 0.7", got)
	}
	// 100 Han runes should be ~70 tokens, never 100 (the old behaviour that
	// overcounted Chinese by ~68%).
	got, err := c.Count(strings.Repeat("你", 100), "m")
	if err != nil {
		t.Fatal(err)
	}
	if got != 70 {
		t.Fatalf("100 CJK runes = %d, want 70", got)
	}
	// The fallback must not systematically overcount: for any CJK run, the
	// estimate must stay below one token per rune.
	text := strings.Repeat("你好世界", 25)
	got, err = c.Count(text, "m")
	if err != nil {
		t.Fatal(err)
	}
	if got > 100 || got < 60 {
		t.Fatalf("100 CJK runes = %d, want roughly 70", got)
	}
}

func TestFallbackCJKWeightOption(t *testing.T) {
	cases := []struct {
		name   string
		weight float64
		want   int64
	}{
		{"zero", 0, 1}, // non-empty text still costs at least one token
		{"half", 0.5, 50},
		{"one", 1.0, 100},
		{"clamped high", 100, 400},
		{"negative clamped", -1, 1},
		{"nan ignored", math.NaN(), 70},
	}
	text := strings.Repeat("你", 100)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewFallbackCounter(WithCJKWeight(tc.weight))
			got, err := c.Count(text, "m")
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("weight %v: Count = %d, want %d (effective %v)", tc.weight, got, tc.want, c.CJKWeight())
			}
		})
	}
}

func TestFallbackCounterCountMessages(t *testing.T) {
	c := NewFallbackCounter()
	msgs := []core.Message{
		{Ref: "m1", Role: "user", Text: "hello world"}, // 3 + 4
		{Ref: "m2", Role: "assistant", Text: "你好"},     // 1 + 4
	}
	got, err := c.CountMessages(msgs, "model")
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(3 + 3 + 4 + 1 + 4); got != want {
		t.Fatalf("CountMessages = %d, want %d", got, want)
	}

	empty, err := c.CountMessages(nil, "model")
	if err != nil {
		t.Fatal(err)
	}
	if empty != DefaultRequestOverhead {
		t.Fatalf("empty transcript = %d, want request overhead %d", empty, DefaultRequestOverhead)
	}
}

func TestFallbackCounterOptions(t *testing.T) {
	c := NewFallbackCounter(
		WithBytesPerToken(1),
		WithMessageOverhead(0),
		WithRequestOverhead(0),
	)
	msgs := []core.Message{{Text: "ab"}, {Text: "你好"}}
	got, err := c.CountMessages(msgs, "m")
	if err != nil {
		t.Fatal(err)
	}
	// "ab" -> 2 bytes/1; "你好" -> 1.4 CJK rounds to 1.
	if want := int64(3); got != want {
		t.Fatalf("CountMessages = %d, want %d", got, want)
	}
	if c.BytesPerToken() != 1 || c.MessageOverhead() != 0 || c.RequestOverhead() != 0 {
		t.Fatalf("getters = %d/%d/%d", c.BytesPerToken(), c.MessageOverhead(), c.RequestOverhead())
	}
}

func TestFallbackCountResult(t *testing.T) {
	res := FallbackCount("你好世界", "unknown-model")
	if res.Tokens != 3 || res.Confidence != ConfidenceLow || res.Source != SourceFallback || res.Factor != 1 {
		t.Fatalf("FallbackCount = %+v", res)
	}
	c := NewFallbackCounter(WithCJKWeight(1))
	if got := c.CountResult("你好", "m"); got.Tokens != 2 {
		t.Fatalf("CountResult = %+v, want 2 tokens", got)
	}
}

func TestFallbackCounterIsModelIndependent(t *testing.T) {
	c := NewFallbackCounter()
	a, _ := c.Count("same text", "model-a")
	b, _ := c.Count("same text", "model-b")
	if a != b {
		t.Fatalf("fallback count depends on the model: %d vs %d", a, b)
	}
}

func TestFallbackCounterConcurrent(t *testing.T) {
	c := NewFallbackCounter()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				n, err := c.Count("hello 你好 world", "m")
				if err != nil || n != 4 {
					t.Errorf("Count = %d, %v", n, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
