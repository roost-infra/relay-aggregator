package registry

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

func TestMemoryCalibrationStoreRoundTrip(t *testing.T) {
	store := NewMemoryCalibrationStore()
	ctx := context.Background()
	if _, _, ok := store.Load(ctx, "missing"); ok {
		t.Fatal("empty store reported a hit")
	}
	if err := store.Save(ctx, "k", 3, 0.75); err != nil {
		t.Fatal(err)
	}
	samples, factor, ok := store.Load(ctx, "k")
	if !ok || samples != 3 || factor != 0.75 {
		t.Fatalf("Load = %d, %v, %v", samples, factor, ok)
	}
	// Invalid saves are sanitised, never panicking.
	if err := store.Save(ctx, "bad", -1, math.NaN()); err != nil {
		t.Fatal(err)
	}
	samples, factor, ok = store.Load(ctx, "bad")
	if !ok || samples != 0 || factor != 1 {
		t.Fatalf("sanitised Load = %d, %v, %v", samples, factor, ok)
	}
	var nilStore *MemoryCalibrationStore
	if _, _, ok := nilStore.Load(ctx, "k"); ok {
		t.Fatal("nil store reported a hit")
	}
	if err := nilStore.Save(ctx, "k", 1, 1); err != nil {
		t.Fatal(err)
	}
}

func TestCalibrationKey(t *testing.T) {
	got := CalibrationKey(" Anthropic ", "Claude-3", "Messages")
	if want := "anthropic|claude-3|messages"; got != want {
		t.Fatalf("CalibrationKey = %q, want %q", got, want)
	}
}

func TestFactorColdStartDefaults(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		provider string
		model    string
		want     float64
	}{
		{"anthropic", "claude-3", 0.65},
		{"", "claude-3", 0.65}, // inferred from the model
		{"openai", "gpt-4o", 1.0},
		{"", "deepseek-chat", 1.0},
		{"", "qwen3", 1.0},
		{"", "glm-5", 1.0},
		{"", "gemini-2.5", 1.0},
		{"mystery", "mystery-model", 0.6},
		{"", "", 0.6},
	}
	for _, tc := range cases {
		if got := r.Factor(tc.provider, tc.model, "chat"); got != tc.want {
			t.Errorf("Factor(%q, %q) = %v, want %v", tc.provider, tc.model, got, tc.want)
		}
	}
	var nilRegistry *Registry
	if got := nilRegistry.Factor("p", "m", "c"); got != 1 {
		t.Fatalf("nil registry factor = %v", got)
	}
}

func TestObserveActualEWMAAndColdStart(t *testing.T) {
	store := NewMemoryCalibrationStore()
	r, err := New(DefaultConfig(), nil, WithCalibrationStore(store))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const provider, model, protocol = "anthropic", "claude-x", "messages"

	r.ObserveActual(provider, model, protocol, 100, 50)
	samples, factor, ok := store.Load(ctx, CalibrationKey(provider, model, protocol))
	if !ok || samples != 1 {
		t.Fatalf("after one observation: samples=%d ok=%v", samples, ok)
	}
	// 0.2 * (50/100) + 0.8 * 0.65 = 0.62.
	if math.Abs(factor-0.62) > 1e-9 {
		t.Fatalf("factor = %v, want 0.62", factor)
	}
	// The aggregate key is updated in lockstep so CountText can see it later.
	aggSamples, aggFactor, ok := store.Load(ctx, CalibrationKey(provider, model, ""))
	if !ok || aggSamples != 1 || math.Abs(aggFactor-0.62) > 1e-9 {
		t.Fatalf("aggregate = %d/%v/%v", aggSamples, aggFactor, ok)
	}
	// Still cold: fewer than MinSamples, so the default wins.
	if got := r.Factor(provider, model, protocol); got != 0.65 {
		t.Fatalf("cold factor = %v, want default 0.65", got)
	}

	want := 0.62
	for i := 0; i < DefaultMinSamples-1; i++ {
		r.ObserveActual(provider, model, protocol, 100, 50)
		want = DefaultAlpha*0.5 + (1-DefaultAlpha)*want
	}
	samples, factor, ok = store.Load(ctx, CalibrationKey(provider, model, protocol))
	if !ok || samples != int64(DefaultMinSamples) {
		t.Fatalf("samples = %d, want %d", samples, DefaultMinSamples)
	}
	if math.Abs(factor-want) > 1e-9 {
		t.Fatalf("factor = %v, want %v", factor, want)
	}
	// Warm: Factor returns the learned value and CountText uses the aggregate.
	if got := r.Factor(provider, model, protocol); math.Abs(got-want) > 1e-9 {
		t.Fatalf("warm factor = %v, want %v", got, want)
	}
	if got := r.Factor("", model, ""); math.Abs(got-want) > 1e-9 {
		t.Fatalf("aggregate factor = %v, want %v", got, want)
	}
	res, err := r.CountText(ctx, model, strings.Repeat("你", 100))
	if err != nil {
		t.Fatal(err)
	}
	if wantTokens := int64(math.Round(70 * want)); res.Tokens != wantTokens {
		t.Fatalf("calibrated count = %d, want %d", res.Tokens, wantTokens)
	}
	if res.Source != tokenize.SourceCalibrated {
		t.Fatalf("source = %q, want calibrated", res.Source)
	}
}

func TestObserveActualClampsFactor(t *testing.T) {
	store := NewMemoryCalibrationStore()
	r, err := New(DefaultConfig(), nil, WithCalibrationStore(store))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	r.ObserveActual("mystery", "claude-free", "chat", 1, 1000)
	_, factor, ok := store.Load(ctx, CalibrationKey("mystery", "claude-free", "chat"))
	if !ok || factor != DefaultMaxFactor {
		t.Fatalf("high factor = %v, want %v", factor, DefaultMaxFactor)
	}

	cfg := DefaultConfig()
	cfg.Alpha = 1 // a single observation reaches the ratio directly
	r, err = New(cfg, nil, WithCalibrationStore(store))
	if err != nil {
		t.Fatal(err)
	}
	r.ObserveActual("mystery", "expensive", "chat", 1000, 1)
	_, factor, ok = store.Load(ctx, CalibrationKey("mystery", "expensive", "chat"))
	if !ok || factor != DefaultMinFactor {
		t.Fatalf("low factor = %v, want %v", factor, DefaultMinFactor)
	}
}

func TestObserveActualIgnoresNonPositive(t *testing.T) {
	store := NewMemoryCalibrationStore()
	r, err := New(DefaultConfig(), nil, WithCalibrationStore(store))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r.ObserveActual("anthropic", "claude-x", "messages", 0, 10)
	r.ObserveActual("anthropic", "claude-x", "messages", 10, 0)
	r.ObserveActual("anthropic", "claude-x", "messages", -1, -1)
	if _, _, ok := store.Load(ctx, CalibrationKey("anthropic", "claude-x", "messages")); ok {
		t.Fatal("invalid observation was stored")
	}
	if _, _, ok := store.Load(ctx, CalibrationKey("anthropic", "claude-x", "")); ok {
		t.Fatal("invalid aggregate observation was stored")
	}
}

func TestObserveActualInfersProvider(t *testing.T) {
	store := NewMemoryCalibrationStore()
	r, err := New(DefaultConfig(), nil, WithCalibrationStore(store))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < DefaultMinSamples; i++ {
		r.ObserveActual("", "claude-3", "messages", 100, 50)
	}
	if _, _, ok := store.Load(ctx, CalibrationKey("anthropic", "claude-3", "messages")); !ok {
		t.Fatal("provider was not inferred from the model")
	}
	// Unknown provider falls back to the unknown key rather than an empty one.
	r.ObserveActual("", "mystery", "chat", 100, 50)
	if _, _, ok := store.Load(ctx, CalibrationKey("unknown", "mystery", "chat")); !ok {
		t.Fatal("empty provider was not mapped to unknown")
	}
}

func TestConfidenceResultDegradationTable(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		base       tokenize.Confidence
		factor     float64
		samples    int64
		estimated  int64
		actual     int64
		wantConf   tokenize.Confidence
		wantForced bool
	}{
		{"exact high", tokenize.ConfidenceHigh, 1, 10, 100, 100, tokenize.ConfidenceHigh, false},
		{"exact medium", tokenize.ConfidenceMedium, 1, 10, 100, 100, tokenize.ConfidenceMedium, false},
		{"base low", tokenize.ConfidenceLow, 1, 10, 100, 100, tokenize.ConfidenceLow, true},
		{"base unknown", tokenize.ConfidenceUnknown, 1, 10, 100, 100, tokenize.ConfidenceUnknown, true},
		{"cold samples", tokenize.ConfidenceHigh, 1, 4, 100, 100, tokenize.ConfidenceLow, true},
		{"factor high drift", tokenize.ConfidenceHigh, 1.6, 10, 100, 100, tokenize.ConfidenceLow, true},
		{"factor low drift", tokenize.ConfidenceHigh, 0.4, 10, 100, 100, tokenize.ConfidenceLow, true},
		{"factor within tolerance", tokenize.ConfidenceHigh, 1.1, 10, 100, 100, tokenize.ConfidenceHigh, false},
		{"factor mild drift", tokenize.ConfidenceHigh, 1.3, 10, 100, 100, tokenize.ConfidenceMedium, false},
		{"ratio within tolerance", tokenize.ConfidenceHigh, 1, 10, 100, 90, tokenize.ConfidenceHigh, false},
		{"ratio mild drift", tokenize.ConfidenceHigh, 1, 10, 100, 80, tokenize.ConfidenceMedium, false},
		{"ratio over 30%", tokenize.ConfidenceHigh, 1, 10, 100, 60, tokenize.ConfidenceLow, true},
		{"zero actual skips ratio", tokenize.ConfidenceHigh, 1, 10, 100, 0, tokenize.ConfidenceHigh, false},
		{"negative samples", tokenize.ConfidenceHigh, 1, -1, 100, 100, tokenize.ConfidenceLow, true},
		{"nan factor", tokenize.ConfidenceHigh, math.NaN(), 10, 100, 100, tokenize.ConfidenceLow, true},
		{"zero factor", tokenize.ConfidenceHigh, 0, 10, 100, 100, tokenize.ConfidenceLow, true},
		{"invalid base", tokenize.Confidence(99), 1, 10, 100, 100, tokenize.ConfidenceUnknown, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotConf, gotForced := r.ConfidenceResult(tc.base, tc.factor, tc.samples, tc.estimated, tc.actual)
			if gotConf != tc.wantConf || gotForced != tc.wantForced {
				t.Fatalf("ConfidenceResult = %v/%v, want %v/%v", gotConf, gotForced, tc.wantConf, tc.wantForced)
			}
		})
	}
}

func TestConfidenceResultUsesConfiguredTolerance(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Tolerance = 0.5
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	conf, forced := r.ConfidenceResult(tokenize.ConfidenceHigh, 1.3, 10, 100, 100)
	if conf != tokenize.ConfidenceHigh || forced {
		t.Fatalf("tolerance 0.5: %v/%v, want high/false", conf, forced)
	}
}

func TestObserveActualStoreErrorsAreIgnored(t *testing.T) {
	r, err := New(DefaultConfig(), nil, WithCalibrationStore(brokenStore{}))
	if err != nil {
		t.Fatal(err)
	}
	// Must not panic even though Load/Save fail.
	r.ObserveActual("anthropic", "claude-3", "messages", 100, 50)
	if got := r.Factor("anthropic", "claude-3", "messages"); got != 0.65 {
		t.Fatalf("factor = %v, want cold default", got)
	}
}

type brokenStore struct{}

func (brokenStore) Load(context.Context, string) (int64, float64, bool) {
	return 0, 0, false
}

func (brokenStore) Save(context.Context, string, int64, float64) error {
	return errors.New("storage unavailable")
}

func TestRegistryConcurrentCalibrationAndCounting(t *testing.T) {
	r, err := New(DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				r.ObserveActual("anthropic", "claude-live", "messages", 100, 65)
				if factor := r.Factor("anthropic", "claude-live", "messages"); factor <= 0 {
					t.Errorf("factor = %v", factor)
					return
				}
				res, err := r.CountText(context.Background(), "claude-live", "hello 你好")
				if err != nil || res.Tokens <= 0 {
					t.Errorf("CountText = %+v, %v", res, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
