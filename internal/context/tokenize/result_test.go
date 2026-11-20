package tokenize

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func TestConfidenceNames(t *testing.T) {
	cases := map[Confidence]string{
		ConfidenceUnknown: "unknown",
		ConfidenceLow:     "low",
		ConfidenceMedium:  "medium",
		ConfidenceHigh:    "high",
	}
	for value, want := range cases {
		if got := value.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(value), got, want)
		}
		if !value.Valid() {
			t.Errorf("%d.Valid() = false", int(value))
		}
	}
	if Confidence(-1).Valid() || Confidence(4).Valid() {
		t.Fatal("out-of-range confidence reported valid")
	}
	if Confidence(99).String() != "unknown" {
		t.Fatal("out-of-range confidence did not render as unknown")
	}
}

func TestParseConfidence(t *testing.T) {
	cases := map[string]Confidence{
		"":        ConfidenceUnknown,
		"UNKNOWN": ConfidenceUnknown,
		" low ":   ConfidenceLow,
		"Medium":  ConfidenceMedium,
		"high":    ConfidenceHigh,
	}
	for name, want := range cases {
		got, ok := ParseConfidence(name)
		if !ok || got != want {
			t.Errorf("ParseConfidence(%q) = %v, %v", name, got, ok)
		}
	}
	if _, ok := ParseConfidence("certain"); ok {
		t.Fatal("ParseConfidence accepted an invalid name")
	}
}

func TestSourceValid(t *testing.T) {
	for _, source := range []Source{SourceTikToken, SourceHF, SourceProvider, SourceFallback, SourceCalibrated} {
		if !source.Valid() {
			t.Errorf("%q.Valid() = false", source)
		}
		if source.String() != string(source) {
			t.Errorf("%q.String() = %q", source, source.String())
		}
	}
	if Source("magic").Valid() {
		t.Fatal("unknown source reported valid")
	}
}

func TestCountResultJSONRoundTrip(t *testing.T) {
	in := CountResult{Tokens: 42, Confidence: ConfidenceMedium, Source: SourceHF, Factor: 0.65}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	want := `{"tokens":42,"raw_tokens":0,"confidence":"medium","source":"hf","factor":0.65}`
	if string(data) != want {
		t.Fatalf("Marshal = %s, want %s", data, want)
	}
	var out CountResult
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
}

func TestCountResultJSONSafe(t *testing.T) {
	if _, err := json.Marshal(CountResult{Factor: math.NaN()}); err != nil {
		t.Fatalf("NaN factor broke JSON: %v", err)
	}
	if _, err := json.Marshal(CountResult{Factor: math.Inf(1)}); err != nil {
		t.Fatalf("Inf factor broke JSON: %v", err)
	}
	data, err := json.Marshal(CountResult{Tokens: -10, Factor: -1})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out CountResult
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Tokens != 0 || out.Factor != 1 {
		t.Fatalf("sanitised = %+v, want tokens 0 factor 1", out)
	}
	// Unknown enum values are rejected, not silently accepted.
	if err := json.Unmarshal([]byte(`{"confidence":"certain"}`), &out); err == nil {
		t.Fatal("invalid confidence was accepted")
	}
	if err := json.Unmarshal([]byte(`{"confidence":9}`), &out); err == nil {
		t.Fatal("out-of-range numeric confidence was accepted")
	}
	// Numeric form is accepted for backward compatibility.
	if err := json.Unmarshal([]byte(`{"confidence":3}`), &out); err != nil {
		t.Fatalf("numeric confidence: %v", err)
	}
	if out.Confidence != ConfidenceHigh {
		t.Fatalf("numeric confidence = %v", out.Confidence)
	}
	// An invalid source collapses to fallback rather than emitting an unknown
	// enum downstream.
	data, err = json.Marshal(CountResult{Source: Source("magic")})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Source != SourceFallback {
		t.Fatalf("source = %q, want fallback", out.Source)
	}
}

func TestCounterAdapter(t *testing.T) {
	inner := &stubCounter{}
	adapter := NewModelCounterAdapter(inner)
	n, err := adapter.CountModel(context.Background(), "m", "hello")
	if err != nil || n != 5 {
		t.Fatalf("CountModel = %d, %v", n, err)
	}
	if inner.calls.Load() != 1 {
		t.Fatalf("inner calls = %d, want 1", inner.calls.Load())
	}
	var nilAdapter *CounterAdapter
	if _, err := nilAdapter.CountModel(context.Background(), "m", "x"); err == nil {
		t.Fatal("nil adapter returned no error")
	}
}

func TestModelCounterFunc(t *testing.T) {
	var gotCtx context.Context
	fn := ModelCounterFunc(func(ctx context.Context, model, text string) (int64, error) {
		gotCtx = ctx
		return int64(len(text)), nil
	})
	ctx := context.WithValue(context.Background(), struct{}{}, "value")
	n, err := fn.CountModel(ctx, "m", "abc")
	if err != nil || n != 3 || gotCtx != ctx {
		t.Fatalf("CountModel = %d, %v, ctx=%v", n, err, gotCtx)
	}
	var nilFn ModelCounterFunc
	if _, err := nilFn.CountModel(ctx, "m", "x"); err == nil {
		t.Fatal("nil func returned no error")
	}
}

// ModelCounter must remain satisfiable by FallbackCounter and the adapter.
var (
	_ ModelCounter = (*FallbackCounter)(nil)
	_ ModelCounter = (*CounterAdapter)(nil)
	_ ModelCounter = ModelCounterFunc(nil)
)

func TestFallbackCounterCountModelAndCountText(t *testing.T) {
	c := NewFallbackCounter()
	n, err := c.CountModel(context.Background(), "m", "hello world")
	if err != nil || n != 3 {
		t.Fatalf("CountModel = %d, %v", n, err)
	}
	n, err = c.CountText(context.Background(), "m", "你好世界")
	if err != nil || n != 3 {
		t.Fatalf("CountText = %d, %v", n, err)
	}
	if c.Source() != SourceFallback || c.Confidence() != ConfidenceLow {
		t.Fatalf("source/confidence = %v/%v", c.Source(), c.Confidence())
	}
}

// The legacy Counter contract must keep compiling and behaving.
func TestLegacyCounterContract(t *testing.T) {
	var counter Counter = NewFallbackCounter()
	if _, err := counter.Count("hello", "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := counter.CountMessages([]core.Message{{Text: "hello"}}, "m"); err != nil {
		t.Fatal(err)
	}
}
