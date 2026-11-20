package hf

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

type goldenCase struct {
	Text   string `json:"text"`
	Tokens int64  `json:"tokens"`
}

// TestGoldenRealModels compares the Go encoder against counts produced by the
// official Python tokenizers library (tokenizers 0.22.2, which is the same Rust
// implementation used by transformers) for the exact embedded tokenizer.json
// files. Regeneration instructions are in README.md.
func TestGoldenRealModels(t *testing.T) {
	tok := New()
	families := []struct {
		family string
		model  string
	}{
		{FamilyDeepSeek, "deepseek-chat"},
		{FamilyQwen, "qwen3-8b"},
		{FamilyGLM, "glm-4.6"},
	}
	for _, tc := range families {
		t.Run(tc.family, func(t *testing.T) {
			data, err := os.ReadFile("testdata/golden_" + tc.family + ".json")
			if err != nil {
				t.Fatalf("read golden: %v", err)
			}
			var cases []goldenCase
			if err := json.Unmarshal(data, &cases); err != nil {
				t.Fatalf("parse golden: %v", err)
			}
			if len(cases) < 10 {
				t.Fatalf("golden file has %d cases, want >= 10", len(cases))
			}
			for i, c := range cases {
				got, err := tok.Count(context.Background(), tc.model, c.Text)
				if err != nil {
					t.Fatalf("case %d (%q): Count: %v", i, c.Text, err)
				}
				if got != c.Tokens {
					t.Errorf("case %d (%q) = %d tokens, want %d", i, c.Text, got, c.Tokens)
				}
			}
		})
	}
}

// TestGoldenCorpus is a broader regression corpus (713 generated and structured
// strings, including CJK, code, emoji, combining marks, newlines and random
// vocab tokens) with counts from the official Python tokenizers implementation.
// It catches pre-tokenizer/merge regressions that the small golden files may
// miss.
func TestGoldenCorpus(t *testing.T) {
	data, err := os.ReadFile("testdata/golden_corpus.json")
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	var cases []struct {
		Text   string           `json:"text"`
		Counts map[string]int64 `json:"counts"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatalf("parse corpus: %v", err)
	}
	tok := New()
	models := map[string]string{
		FamilyDeepSeek: "deepseek-chat",
		FamilyQwen:     "qwen3-8b",
		FamilyGLM:      "glm-4.6",
	}
	for i, c := range cases {
		for family, model := range models {
			got, err := tok.Count(context.Background(), model, c.Text)
			if err != nil {
				t.Fatalf("case %d %s: Count: %v", i, family, err)
			}
			if got != c.Counts[family] {
				t.Errorf("case %d %s (%q) = %d, want %d", i, family, c.Text, got, c.Counts[family])
			}
		}
	}
}

// TestSyntheticSimpleCounts covers a ByteLevel-only mini tokenizer with known
// BPE merges, including byte-level handling of non-ASCII input.
func TestSyntheticSimpleCounts(t *testing.T) {
	tok := NewWithModels(map[string]string{
		FamilyDeepSeek: "testdata/synthetic_simple.json",
		FamilyQwen:     "testdata/synthetic_simple.json",
		FamilyGLM:      "testdata/synthetic_simple.json",
	})
	cases := []struct {
		text string
		want int64
	}{
		{"", 0},
		{"hello", 1},
		{"hello world", 2},
		{"hellohello", 2},
		{"hello  world", 3},
		{" hello", 2},
		{"world", 5},
		{"hell", 1},
		{"xyz", 3},
		{"😀", 4},
		{"é", 2},
		{"hello!", 2},
		{"h", 1},
		{"hello world hello", 4},
	}
	for _, model := range []string{"deepseek-chat", "qwen3-8b", "glm-4.6"} {
		t.Run(model, func(t *testing.T) {
			for _, c := range cases {
				got, err := tok.Count(context.Background(), model, c.text)
				if err != nil {
					t.Fatalf("Count(%q): %v", c.text, err)
				}
				if got != c.want {
					t.Errorf("Count(%q) = %d, want %d", c.text, got, c.want)
				}
			}
		})
	}
}

// TestSyntheticSplitAndNFC covers a Sequence pre-tokenizer with a Split regex
// plus NFC/Lowercase normalizers.
func TestSyntheticSplitAndNFC(t *testing.T) {
	tok := NewWithModels(map[string]string{
		FamilyDeepSeek: "testdata/synthetic_split_nfc.json",
	})
	cases := []struct {
		text string
		want int64
	}{
		{"", 0},
		{"HELLO", 1},
		{"Hello World", 3},
		{"hello, world", 4},
		{"Hello, World!", 5},
		{"e\u0301", 2}, // NFC composes to é, which is two UTF-8 bytes
		{"é", 2},
		{"1234", 4},
		{"  ", 2},
		{"abc", 3},
		{"hellohello", 2},
	}
	for _, c := range cases {
		got, err := tok.Count(context.Background(), "deepseek-chat", c.text)
		if err != nil {
			t.Fatalf("Count(%q): %v", c.text, err)
		}
		if got != c.want {
			t.Errorf("Count(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

func TestNewWithModelsOverrideAndRouting(t *testing.T) {
	// Override via a model prefix instead of the canonical family name.
	tok := NewWithModels(map[string]string{"Qwen3-8B": "testdata/synthetic_simple.json"})
	// The synthetic tokenizer has no bare "world" merge, so this must be 5;
	// the embedded Qwen tokenizer would count it as 1.
	got, err := tok.Count(context.Background(), "qwen3-8b", "world")
	if err != nil {
		t.Fatal(err)
	}
	if got != 5 {
		t.Fatalf("overridden qwen count = %d, want 5", got)
	}
	// Family routing is case-insensitive and applies to prefixed ids.
	for _, model := range []string{"DeepSeek-V3", "QWEN3-8B", "glm-4.6", "deepseek-ai/DeepSeek-V3"} {
		if _, err := tok.Count(context.Background(), model, "hello"); err != nil {
			t.Errorf("model %q: %v", model, err)
		}
	}

	// When several keys route to one family, the canonical key wins regardless
	// of map iteration order.
	mixed := NewWithModels(map[string]string{
		"qwen":     "testdata/synthetic_split_nfc.json", // "world" is 1 token
		"Qwen3-8B": "testdata/synthetic_simple.json",    // "world" is 5 tokens
	})
	got, err = mixed.Count(context.Background(), "qwen3-8b", "world")
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("canonical override count = %d, want 1", got)
	}
}

func TestUnknownModel(t *testing.T) {
	tok := New()
	for _, model := range []string{"", "gpt-4o", "claude-3-5-sonnet", "llama-3", "  "} {
		_, err := tok.Count(context.Background(), model, "hello")
		if !errors.Is(err, ErrUnsupportedModel) {
			t.Errorf("model %q: err = %v, want ErrUnsupportedModel", model, err)
		}
	}
	if _, err := tok.ConfidenceFor("gpt-4o"); !errors.Is(err, ErrUnsupportedModel) {
		t.Errorf("ConfidenceFor unknown = %v", err)
	}
}

func TestEmptyText(t *testing.T) {
	tok := NewWithModels(map[string]string{FamilyDeepSeek: "testdata/synthetic_simple.json"})
	for _, model := range []string{"deepseek-chat", "qwen3-8b", "glm-4.6"} {
		n, err := tok.Count(context.Background(), model, "")
		if err != nil || n != 0 {
			t.Errorf("Count(%q, empty) = %d, %v; want 0, nil", model, n, err)
		}
	}
}

func TestMalformedTokenizer(t *testing.T) {
	tok := NewWithModels(map[string]string{FamilyDeepSeek: "testdata/malformed.json"})
	_, err := tok.Count(context.Background(), "deepseek-chat", "hello")
	if err == nil {
		t.Fatal("Count succeeded on malformed tokenizer")
	}
	if !errors.Is(err, ErrInvalidTokenizer) {
		t.Fatalf("err = %v, want ErrInvalidTokenizer", err)
	}
}

func TestMissingTokenizerFile(t *testing.T) {
	tok := NewWithModels(map[string]string{FamilyQwen: "testdata/does-not-exist.json"})
	if _, err := tok.Count(context.Background(), "qwen3-8b", "hello"); err == nil {
		t.Fatal("Count succeeded with a missing tokenizer file")
	}
}

func TestLargeTextGuard(t *testing.T) {
	tok := NewWithModels(map[string]string{FamilyDeepSeek: "testdata/synthetic_simple.json"})
	text := strings.Repeat("a", DefaultMaxTextBytes+1)
	_, err := tok.Count(context.Background(), "deepseek-chat", text)
	if !errors.Is(err, ErrTextTooLarge) {
		t.Fatalf("err = %v, want ErrTextTooLarge", err)
	}
}

func TestContextCancellation(t *testing.T) {
	tok := NewWithModels(map[string]string{FamilyDeepSeek: "testdata/synthetic_simple.json"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := tok.Count(ctx, "deepseek-chat", "hello")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// A nil context is treated as Background rather than panicking.
	if n, err := tok.Count(nil, "deepseek-chat", "hello"); err != nil || n != 1 {
		t.Fatalf("nil context Count = %d, %v", n, err)
	}
}

func TestNilTokenizer(t *testing.T) {
	var tok *Tokenizer
	if _, err := tok.Count(context.Background(), "deepseek-chat", "hello"); err == nil {
		t.Fatal("nil Tokenizer Count succeeded")
	}
}

func TestSourceAndConfidence(t *testing.T) {
	tok := New()
	if got := tok.Source(); got != SourceHF {
		t.Fatalf("Source = %q, want %q", got, SourceHF)
	}
	if got := tok.Confidence(); got != ConfidenceMedium {
		t.Fatalf("Confidence = %v, want medium", got)
	}
	if got, err := tok.ConfidenceFor("deepseek-chat"); err != nil || got != ConfidenceMedium {
		t.Fatalf("ConfidenceFor = %v, %v", got, err)
	}
	if got := tok.MaxTextBytes(); got != DefaultMaxTextBytes {
		t.Fatalf("MaxTextBytes = %d, want %d", got, DefaultMaxTextBytes)
	}
	if got := tok.Families(); !slices.Equal(got, []string{FamilyDeepSeek, FamilyQwen, FamilyGLM}) {
		t.Fatalf("Families = %v", got)
	}
}

func TestByteEncoderMapping(t *testing.T) {
	cases := []struct {
		b    byte
		want rune
	}{
		{' ', 'Ġ'},
		{'A', 'A'},
		{0x00, 'Ā'},
		{0xA9, '©'},
		{0xC3, 'Ã'},
		{0xFF, 'ÿ'},
	}
	for _, c := range cases {
		if got := gpt2ByteEncoder[c.b]; got != c.want {
			t.Errorf("byte %#02x -> %q, want %q", c.b, got, c.want)
		}
	}
	seen := make(map[rune]byte, 256)
	for b := 0; b < 256; b++ {
		r := gpt2ByteEncoder[b]
		if other, ok := seen[r]; ok {
			t.Fatalf("bytes %#02x and %#02x map to the same rune %q", b, other, r)
		}
		seen[r] = byte(b)
	}
}

func TestByteFallbackForUnknownSymbols(t *testing.T) {
	// A tokenizer with no byte symbols falls back to one token per byte instead
	// of dropping or panicking on unknown characters.
	tok := &tokenizer{}
	for i := range tok.byteIDs {
		tok.byteIDs[i] = -1
	}
	cases := map[string]int64{
		"":      0,
		"a":     1,
		"abc":   3,
		"😀":     4,
		"é":     2,
		"hello": 5,
	}
	for text, want := range cases {
		if got := tok.countPiece(text); got != want {
			t.Errorf("countPiece(%q) = %d, want %d", text, got, want)
		}
	}
}

func TestSplitBehaviors(t *testing.T) {
	re, err := compileRegex(`\d+`)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		behavior string
		invert   bool
		text     string
		want     []string
	}{
		{"isolated", "isolated", false, "a12b34c", []string{"a", "12", "b", "34", "c"}},
		{"removed", "removed", false, "a12b34c", []string{"a", "b", "c"}},
		{"mergedwithnext", "mergedwithnext", false, "a12b34c", []string{"a", "12b", "34c"}},
		{"contiguous", "contiguous", false, "a12b34c", []string{"a", "12", "b", "34", "c"}},
		{"invert isolated", "isolated", true, "a12b34c", []string{"a", "12", "b", "34", "c"}},
		{"invert removed", "removed", true, "a12b34c", []string{"12", "34"}},
		{"invert mergedwithnext", "mergedwithnext", true, "a12b34c", []string{"a12", "b34", "c"}},
		{"invert contiguous", "contiguous", true, "a12b34c", []string{"a", "12", "b", "34", "c"}},
		{"no match", "isolated", false, "abc", []string{"abc"}},
		{"empty", "isolated", false, "", nil},
	}
	for _, c := range cases {
		got, err := splitByRegex(re, c.text, c.behavior, c.invert)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q -> %q, want %q", c.name, c.text, got, c.want)
		}
	}
}

func TestSplitContiguousAdjacentMatches(t *testing.T) {
	re, err := compileRegex(`\d`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := splitByRegex(re, "a123b", "contiguous", false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "123", "b"}
	if !slices.Equal(got, want) {
		t.Fatalf("contiguous adjacent matches = %q, want %q", got, want)
	}
}

func TestConcurrentCounts(t *testing.T) {
	tok := NewWithModels(map[string]string{
		FamilyDeepSeek: "testdata/synthetic_simple.json",
		FamilyQwen:     "testdata/synthetic_simple.json",
		FamilyGLM:      "testdata/synthetic_simple.json",
	})
	models := []string{"deepseek-chat", "qwen3-8b", "glm-4.6"}
	texts := []string{"hello world", "hello", "world", "😀", "hello  world"}
	wants := []int64{2, 1, 5, 4, 3}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < 100; i++ {
				idx := (g + i) % len(texts)
				model := models[(g+i)%len(models)]
				n, err := tok.Count(context.Background(), model, texts[idx])
				if err != nil {
					t.Errorf("Count: %v", err)
					return
				}
				if n != wants[idx] {
					t.Errorf("Count(%q, %q) = %d, want %d", model, texts[idx], n, wants[idx])
					return
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()
}
