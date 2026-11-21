package registry

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

type fakeCounter struct {
	mu         sync.Mutex
	calls      int64
	tokens     int64
	source     tokenize.Source
	confidence tokenize.Confidence
	err        error
	delay      time.Duration
	panicValue any
	byText     map[string]int64
}

func newFakeCounter(tokens int64) *fakeCounter {
	return &fakeCounter{
		tokens:     tokens,
		source:     tokenize.SourceTikToken,
		confidence: tokenize.ConfidenceHigh,
	}
}

func (f *fakeCounter) CountText(ctx context.Context, model, text string) (int64, error) {
	f.mu.Lock()
	f.calls++
	tokens := f.tokens
	err := f.err
	delay := f.delay
	panicValue := f.panicValue
	if f.byText != nil {
		if value, ok := f.byText[text]; ok {
			tokens = value
		}
	}
	f.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if panicValue != nil {
		panic(panicValue)
	}
	if err != nil {
		return 0, err
	}
	return tokens, nil
}

func (f *fakeCounter) Source() tokenize.Source         { return f.source }
func (f *fakeCounter) Confidence() tokenize.Confidence { return f.confidence }
func (f *fakeCounter) callCount() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestRegistryDefaultFamilyRouting(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"gpt-4o":               KindTikToken,
		"GPT-4.1":              KindTikToken,
		"o3-mini":              KindTikToken,
		"deepseek-chat":        KindHF,
		"qwen3.8-flash":        KindHF,
		"glm-5.3":              KindHF,
		"claude-3-5-sonnet":    KindCalibrated,
		"gemini-2.5-pro":       KindProvider,
		"mystery-model":        KindFallback,
		"":                     KindFallback,
		"open-source/whatever": KindFallback,
	}
	for model, want := range cases {
		if got := r.Family(model); got != want {
			t.Errorf("Family(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestRegistryOverridesWinAndPriorityOrders(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Overrides = []FamilyRule{
		{Match: `^claude-`, Kind: KindFallback, Priority: 0},
		{Match: `^special-`, Kind: KindTikToken, Priority: 1},
		{Match: `^special-`, Kind: KindHF, Priority: 10},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Family("claude-3"); got != KindFallback {
		t.Fatalf("override lost to default: %q", got)
	}
	if got := r.Family("special-model"); got != KindHF {
		t.Fatalf("priority ordering = %q, want hf", got)
	}
	// Unrelated defaults still apply.
	if got := r.Family("qwen3"); got != KindHF {
		t.Fatalf("default routing after overrides = %q", got)
	}
}

func TestRegistryConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"bad regex", Config{Overrides: []FamilyRule{{Match: `[`, Kind: KindHF}}}},
		{"bad kind", Config{Overrides: []FamilyRule{{Match: `^x`, Kind: "magic"}}}},
		{"empty match", Config{Overrides: []FamilyRule{{Match: "  ", Kind: KindHF}}}},
		{"bad default kind", Config{DefaultKind: "magic"}},
		{"alpha too large", Config{Alpha: 2}},
		{"min above max", Config{MinFactor: 4, MaxFactor: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg, nil); err == nil {
				t.Fatal("New accepted invalid config")
			}
		})
	}

	if _, err := New(DefaultConfig(), map[string]FamilyCounter{"magic": newFakeCounter(1)}); err == nil {
		t.Fatal("New accepted an unknown counter kind")
	}
	// The zero value resolves to the plan defaults.
	r, err := New(Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Config().Alpha != DefaultAlpha || r.Config().MinSamples != DefaultMinSamples ||
		r.Config().Tolerance != DefaultTolerance || r.Config().DefaultKind != KindFallback {
		t.Fatalf("zero config resolved to %+v", r.Config())
	}
	if r.Config().DefaultFactors["anthropic"] != 0.65 || r.Config().DefaultFactors["unknown"] != 0.6 {
		t.Fatalf("default factors = %+v", r.Config().DefaultFactors)
	}
}

func TestRegistryCountTextRoutesAndTags(t *testing.T) {
	tik := newFakeCounter(100)
	hf := newFakeCounter(200)
	hf.source = tokenize.SourceHF
	hf.confidence = tokenize.ConfidenceMedium
	provider := newFakeCounter(300)
	provider.source = tokenize.SourceProvider
	provider.confidence = tokenize.ConfidenceHigh
	r, err := New(DefaultConfig(), map[string]FamilyCounter{
		KindTikToken: tik,
		KindHF:       hf,
		KindProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		model      string
		tokens     int64
		source     tokenize.Source
		confidence tokenize.Confidence
	}{
		{"gpt-4o", 100, tokenize.SourceTikToken, tokenize.ConfidenceHigh},
		{"deepseek-chat", 200, tokenize.SourceHF, tokenize.ConfidenceMedium},
		{"gemini-2.5-pro", 300, tokenize.SourceProvider, tokenize.ConfidenceHigh},
	}
	for _, tc := range cases {
		res, err := r.CountText(context.Background(), tc.model, "hello")
		if err != nil {
			t.Fatalf("%s: %v", tc.model, err)
		}
		if res.Tokens != tc.tokens || res.Source != tc.source || res.Confidence != tc.confidence || res.Factor != 1 {
			t.Errorf("%s: result = %+v", tc.model, res)
		}
	}
	if tik.callCount() != 1 || hf.callCount() != 1 || provider.callCount() != 1 {
		t.Fatalf("calls = %d/%d/%d", tik.callCount(), hf.callCount(), provider.callCount())
	}
}

func TestRegistryFallsBackWhenFamilyMissing(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A tiktoken-routed model with no injected counter degrades to fallback.
	res, err := r.CountText(context.Background(), "gpt-4o", "hello world")
	if err != nil {
		t.Fatal(err)
	}
	want := tokenize.FallbackCount("hello world", "gpt-4o")
	if res.Tokens != want.Tokens || res.Source != tokenize.SourceFallback ||
		res.Confidence != tokenize.ConfidenceLow || res.Factor != 1 {
		t.Fatalf("result = %+v, want %+v", res, want)
	}
}

func TestRegistryFallbackCJKAndClaudeCalibration(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("你", 100) // fallback raw = 70
	unknown, err := r.CountText(context.Background(), "mystery-model", text)
	if err != nil {
		t.Fatal(err)
	}
	// 70 * unknown default 0.6 = 42.
	if unknown.Tokens != 42 || unknown.Factor != 0.6 || unknown.Source != tokenize.SourceCalibrated ||
		unknown.Confidence != tokenize.ConfidenceLow {
		t.Fatalf("unknown = %+v", unknown)
	}
	claude, err := r.CountText(context.Background(), "claude-3", text)
	if err != nil {
		t.Fatal(err)
	}
	// 70 * anthropic default 0.65 = 45.5 -> 46.
	if claude.Tokens != 46 || claude.Factor != 0.65 || claude.Source != tokenize.SourceCalibrated {
		t.Fatalf("claude = %+v", claude)
	}
	// OpenAI default factor is 1.0, so the fallback stays uncalibrated.
	openai, err := r.CountText(context.Background(), "gpt-4o", text)
	if err != nil {
		t.Fatal(err)
	}
	if openai.Tokens != 70 || openai.Factor != 1 || openai.Source != tokenize.SourceFallback {
		t.Fatalf("openai = %+v", openai)
	}
}

func TestRegistryDegradesOnFamilyErrors(t *testing.T) {
	tik := newFakeCounter(0)
	tik.err = errors.New("tokenizer missing")
	r, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.CountText(context.Background(), "gpt-4o", "hello")
	if err != nil {
		t.Fatalf("CountText returned an error instead of degrading: %v", err)
	}
	if res.Source != tokenize.SourceFallback || res.Confidence != tokenize.ConfidenceLow || res.Tokens != 2 {
		t.Fatalf("result = %+v", res)
	}

	// A nil error with a non-positive count is also a defect.
	zero := newFakeCounter(0)
	r, err = New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: zero})
	if err != nil {
		t.Fatal(err)
	}
	if res, err = r.CountText(context.Background(), "gpt-4o", "hello"); err != nil || res.Source != tokenize.SourceFallback {
		t.Fatalf("zero count result = %+v, %v", res, err)
	}

	// A panicking injected counter must not propagate.
	panicking := newFakeCounter(10)
	panicking.panicValue = "boom"
	r, err = New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: panicking})
	if err != nil {
		t.Fatal(err)
	}
	if res, err = r.CountText(context.Background(), "gpt-4o", "hello"); err != nil || res.Source != tokenize.SourceFallback {
		t.Fatalf("panic result = %+v, %v", res, err)
	}
}

func TestRegistryCache(t *testing.T) {
	tik := newFakeCounter(10)
	r, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik}, WithCacheCapacity(8))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := r.CountText(ctx, "gpt-4o", "same"); err != nil {
			t.Fatal(err)
		}
	}
	if tik.callCount() != 1 {
		t.Fatalf("calls = %d, want 1", tik.callCount())
	}
	if _, err := r.CountText(ctx, "gpt-4o", "different"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CountText(ctx, "gpt-4.1", "same"); err != nil {
		t.Fatal(err)
	}
	if tik.callCount() != 3 {
		t.Fatalf("calls = %d, want 3 (model is part of the key)", tik.callCount())
	}
	stats := r.CacheStats()
	if stats.Len != 3 || stats.Hits != 2 || stats.Misses != 3 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRegistryCacheBounded(t *testing.T) {
	tik := newFakeCounter(10)
	r, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik}, WithCacheCapacity(1))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _ = r.CountText(ctx, "gpt-4o", "a")
	_, _ = r.CountText(ctx, "gpt-4o", "b")
	if stats := r.CacheStats(); stats.Len != 1 {
		t.Fatalf("cache length = %d, want 1", stats.Len)
	}
	_, _ = r.CountText(ctx, "gpt-4o", "a")
	if tik.callCount() != 3 {
		t.Fatalf("calls = %d, want 3 (a was evicted)", tik.callCount())
	}

	disabled, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik}, WithCacheCapacity(0))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = disabled.CountText(ctx, "gpt-4o", "a")
	_, _ = disabled.CountText(ctx, "gpt-4o", "a")
	if stats := disabled.CacheStats(); stats.Len != 0 {
		t.Fatalf("disabled cache length = %d", stats.Len)
	}
}

func TestRegistrySingleflight(t *testing.T) {
	tik := newFakeCounter(7)
	tik.delay = 40 * time.Millisecond
	r, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 24
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := r.CountText(context.Background(), "gpt-4o", "shared prompt")
			if err != nil || res.Tokens != 7 {
				t.Errorf("CountText = %+v, %v", res, err)
			}
		}()
	}
	wg.Wait()
	if tik.callCount() != 1 {
		t.Fatalf("family calls = %d, want 1", tik.callCount())
	}
}

func TestRegistryCountMessagesOverhead(t *testing.T) {
	tik := newFakeCounter(10)
	r, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik})
	if err != nil {
		t.Fatal(err)
	}
	msgs := []core.Message{{Text: "a"}, {Text: "bb"}}
	res, err := r.CountMessages(context.Background(), "gpt-4o", msgs)
	if err != nil {
		t.Fatal(err)
	}
	// 2 * 10 + request 3 + 2 * message 4 = 31.
	if res.Tokens != 31 || res.Source != tokenize.SourceTikToken ||
		res.Confidence != tokenize.ConfidenceHigh || res.Factor != 1 {
		t.Fatalf("result = %+v, want 31 tiktoken/high", res)
	}

	empty, err := r.CountMessages(context.Background(), "gpt-4o", nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Tokens != tokenize.DefaultRequestOverhead || empty.Source != tokenize.SourceFallback ||
		empty.Confidence != tokenize.ConfidenceLow {
		t.Fatalf("empty = %+v, want request overhead fallback/low", empty)
	}
}

func TestRegistryCountMessagesAppliesFactorOnce(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Empty message texts: only structural overhead remains, 3 + 2*4 = 11.
	// Unknown-model factor 0.6 gives round(6.6) = 7, not round(3*.6)+2*4.
	res, err := r.CountMessages(context.Background(), "mystery-model", []core.Message{{Text: ""}, {Text: ""}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Tokens != 7 || res.Factor != 0.6 || res.Source != tokenize.SourceCalibrated ||
		res.Confidence != tokenize.ConfidenceLow {
		t.Fatalf("result = %+v, want 7 @0.6 calibrated", res)
	}
}

func TestRegistryCountMessagesDegrades(t *testing.T) {
	tik := newFakeCounter(0)
	tik.err = errors.New("broken")
	r, err := New(DefaultConfig(), map[string]FamilyCounter{KindTikToken: tik})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.CountMessages(context.Background(), "gpt-4o", []core.Message{{Text: "a"}, {Text: "bb"}})
	if err != nil {
		t.Fatalf("CountMessages returned an error: %v", err)
	}
	// Fallback per message: 1 + 1, plus request 3 and 2*4 overhead = 13.
	if res.Tokens != 13 || res.Source != tokenize.SourceFallback || res.Confidence != tokenize.ConfidenceLow {
		t.Fatalf("result = %+v", res)
	}
}

func TestRegistryCustomFallbackCounter(t *testing.T) {
	fallback := tokenize.NewFallbackCounter(
		tokenize.WithCJKWeight(1),
		tokenize.WithMessageOverhead(0),
		tokenize.WithRequestOverhead(0),
	)
	r, err := New(DefaultConfig(), nil, WithFallbackCounter(fallback))
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.CountText(context.Background(), "mystery-model", "你好")
	if err != nil {
		t.Fatal(err)
	}
	// Raw 2 * 1 (custom weight) * 0.6 = 1.2 -> 1.
	if res.Tokens != 1 {
		t.Fatalf("tokens = %d, want 1", res.Tokens)
	}
	res, err = r.CountMessages(context.Background(), "mystery-model", []core.Message{{Text: ""}, {Text: ""}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Tokens != 0 {
		t.Fatalf("tokens = %d, want 0 with zero overhead", res.Tokens)
	}
}

func TestRegistryJSONSafe(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.CountText(context.Background(), "claude-3", "hello")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back tokenize.CountResult
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back != res {
		t.Fatalf("round trip = %+v, want %+v", back, res)
	}
	if !strings.Contains(string(data), `"confidence":"low"`) {
		t.Fatalf("JSON = %s", data)
	}
	// A NaN factor must still marshal.
	if _, err := json.Marshal(tokenize.CountResult{Factor: math.NaN()}); err != nil {
		t.Fatalf("NaN factor: %v", err)
	}
}

func TestRegistryNilAndClosedInputs(t *testing.T) {
	var r *Registry
	if _, err := r.CountText(context.Background(), "m", "x"); err == nil {
		t.Fatal("nil registry returned no error")
	}
	if _, err := r.CountMessages(context.Background(), "m", nil); err == nil {
		t.Fatal("nil registry CountMessages returned no error")
	}
	if r.Family("x") != KindFallback || r.Factor("p", "m", "c") != 1 {
		t.Fatal("nil registry helpers are not safe")
	}
	// Nil contexts are tolerated.
	r2, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.CountText(nil, "gpt-4o", "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := r2.CountMessages(nil, "gpt-4o", []core.Message{{Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
}
