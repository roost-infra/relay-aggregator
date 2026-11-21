package tiktoken_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/tiktoken"
)

// goldenSentence is repeated to build the long-text cases. Counts for long
// inputs are stable because the BPE merges are deterministic.
const goldenSentence = "The quick brown fox jumps over the lazy dog. "

// goldenCases were verified against openai/tiktoken (Python) 0.14.0 with
// enc.encode(text, disallowed_special=()), i.e. the same ordinary-token
// semantics as Encode(text, nil, nil).
var goldenCases = []struct {
	name   string
	text   string
	cl100k int64
	o200k  int64
}{
	{name: "english", text: "hello world", cl100k: 2, o200k: 2},
	{name: "english-sentence", text: "tiktoken is great!", cl100k: 6, o200k: 6},
	{name: "english-word", text: "antidisestablishmentarianism", cl100k: 6, o200k: 6},
	{name: "chinese-punctuation", text: "你好，世界！", cl100k: 7, o200k: 4},
	{name: "chinese-plain", text: "令牌计数测试", cl100k: 7, o200k: 5},
	{name: "chinese-short", text: "你好世界", cl100k: 5, o200k: 2},
	{name: "mixed", text: "Hello, 世界! 123", cl100k: 9, o200k: 6},
	{name: "go-code", text: "func main() {\n\tfmt.Println(\"hello\")\n}", cl100k: 10, o200k: 10},
	{name: "json", text: `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, cl100k: 20, o200k: 21},
	{name: "emoji", text: "👋🌍🚀", cl100k: 9, o200k: 6},
	{name: "emoji-zwj", text: "👨‍👩‍👧‍👦", cl100k: 18, o200k: 11},
	{name: "long-100", text: strings.Repeat(goldenSentence, 100), cl100k: 1001, o200k: 1001},
	{name: "long-10000", text: strings.Repeat(goldenSentence, 10000), cl100k: 100001, o200k: 100001},
}

func TestGoldenCounts(t *testing.T) {
	ctx := context.Background()
	tok := tiktoken.New()

	for _, tc := range goldenCases {
		for _, enc := range []struct {
			model    string
			encoding string
			want     int64
		}{
			{model: "gpt-4-turbo", encoding: tiktoken.EncodingCL100KBase, want: tc.cl100k},
			{model: "gpt-4o-mini", encoding: tiktoken.EncodingO200KBase, want: tc.o200k},
		} {
			got, err := tok.Count(ctx, enc.model, tc.text)
			if err != nil {
				t.Fatalf("%s/%s: Count error: %v", tc.name, enc.encoding, err)
			}
			if got != enc.want {
				t.Errorf("%s/%s: Count = %d, want %d", tc.name, enc.encoding, got, enc.want)
			}
		}
	}
}

func TestCountEmptyText(t *testing.T) {
	ctx := context.Background()
	tok := tiktoken.New()
	// Empty text short-circuits before model resolution, including unknown
	// models. An empty prompt is zero tokens regardless of family.
	for _, model := range []string{"gpt-4o", "gpt-4-turbo", "totally-unknown-model"} {
		n, err := tok.Count(ctx, model, "")
		if err != nil {
			t.Errorf("Count(%q, empty) error = %v, want nil", model, err)
		}
		if n != 0 {
			t.Errorf("Count(%q, empty) = %d, want 0", model, n)
		}
	}
}

func TestCountUnknownModel(t *testing.T) {
	tok := tiktoken.New()
	for _, model := range []string{"llama-3.1-70b", "claude-3-5-sonnet", "deepseek-chat", "o100", "gpt-4x", ""} {
		n, err := tok.Count(context.Background(), model, "hello")
		if n != 0 {
			t.Errorf("Count(%q) = %d, want 0 on error", model, n)
		}
		if !errors.Is(err, tiktoken.ErrUnsupportedModel) {
			t.Errorf("Count(%q) error = %v, want ErrUnsupportedModel", model, err)
		}
	}
}

func TestEncodingFor(t *testing.T) {
	cases := []struct {
		model string
		want  string
		ok    bool
	}{
		{"gpt-4o", tiktoken.EncodingO200KBase, true},
		{"gpt-4o-mini", tiktoken.EncodingO200KBase, true},
		{"gpt-4.1", tiktoken.EncodingO200KBase, true},
		{"gpt-4.1-mini", tiktoken.EncodingO200KBase, true},
		{"gpt-5", tiktoken.EncodingO200KBase, true},
		{"gpt-5.1-codex", tiktoken.EncodingO200KBase, true},
		{"gpt-6", tiktoken.EncodingO200KBase, true},
		{"chatgpt-4o-latest", tiktoken.EncodingO200KBase, true},
		{"o1", tiktoken.EncodingO200KBase, true},
		{"o1-preview", tiktoken.EncodingO200KBase, true},
		{"o3-mini", tiktoken.EncodingO200KBase, true},
		{"o4-mini", tiktoken.EncodingO200KBase, true},
		{"o100", "", false}, // boundary check: not the o1 family
		{"gpt-4", tiktoken.EncodingCL100KBase, true},
		{"gpt-4-turbo", tiktoken.EncodingCL100KBase, true},
		{"gpt-4-0613", tiktoken.EncodingCL100KBase, true},
		{"gpt-3.5-turbo", tiktoken.EncodingCL100KBase, true},
		{"text-embedding-3-small", tiktoken.EncodingCL100KBase, true},
		{"text-embedding-3-large", tiktoken.EncodingCL100KBase, true},
		{"davinci-002", tiktoken.EncodingCL100KBase, true},
		{"GPT-4o", tiktoken.EncodingO200KBase, true}, // case-insensitive
		{"  gpt-4.1  ", tiktoken.EncodingO200KBase, true},
		{"davinci-003", "", false},
		{"gpt-4x", "", false},
		{"", "", false},
	}
	tok := tiktoken.New()
	for _, tc := range cases {
		// The method and the package-level helper must agree for the default
		// mapping (no overrides).
		got, ok := tok.EncodingFor(tc.model)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Tokenizer.EncodingFor(%q) = (%q, %v), want (%q, %v)", tc.model, got, ok, tc.want, tc.ok)
		}
		pkgGot, pkgOK := tiktoken.EncodingFor(tc.model)
		if pkgGot != tc.want || pkgOK != tc.ok {
			t.Errorf("EncodingFor(%q) = (%q, %v), want (%q, %v)", tc.model, pkgGot, pkgOK, tc.want, tc.ok)
		}
	}
}

func TestNewWithEncodingOverrides(t *testing.T) {
	ctx := context.Background()
	overrides := map[string]string{
		"my-o200k-model":       tiktoken.EncodingO200KBase,
		"my-legacy-model":      tiktoken.EncodingCL100KBase,
		"gpt-4o":               tiktoken.EncodingCL100KBase, // force an unusual encoding
		"acme-*":               tiktoken.EncodingO200KBase,
		"acme-legacy-special*": tiktoken.EncodingCL100KBase, // longest prefix wins
		"":                     tiktoken.EncodingCL100KBase, // ignored
	}
	tok := tiktoken.NewWithEncoding(overrides)

	for model, wantEnc := range map[string]string{
		"my-o200k-model":        tiktoken.EncodingO200KBase,
		"my-legacy-model":       tiktoken.EncodingCL100KBase,
		"gpt-4o":                tiktoken.EncodingCL100KBase,
		"acme-chat":             tiktoken.EncodingO200KBase,
		"acme-legacy-special-1": tiktoken.EncodingCL100KBase,
		"acme-legacy-model":     tiktoken.EncodingO200KBase, // only the * prefix matches
	} {
		got, ok := tok.EncodingFor(model)
		if !ok || got != wantEnc {
			t.Errorf("EncodingFor(%q) = (%q, %v), want (%q, true)", model, got, ok, wantEnc)
		}
	}

	// Override for gpt-4o must actually change counts: cl100k gives 9 for this
	// emoji string while o200k gives 6.
	got, err := tok.Count(ctx, "gpt-4o", "👋🌍🚀")
	if err != nil {
		t.Fatalf("Count(overridden gpt-4o) error: %v", err)
	}
	if got != 9 {
		t.Errorf("Count(overridden gpt-4o, emoji) = %d, want 9 (cl100k)", got)
	}

	// Non-overridden models still use the built-in mapping.
	if got, ok := tok.EncodingFor("gpt-4-turbo"); !ok || got != tiktoken.EncodingCL100KBase {
		t.Errorf("EncodingFor(gpt-4-turbo) = (%q, %v), want cl100k_base", got, ok)
	}
	if got, ok := tok.EncodingFor("unknown-model"); ok {
		t.Errorf("EncodingFor(unknown-model) = (%q, true), want unsupported", got)
	}

	// The constructor copies the map.
	overrides["my-o200k-model"] = tiktoken.EncodingCL100KBase
	if got, _ := tok.EncodingFor("my-o200k-model"); got != tiktoken.EncodingO200KBase {
		t.Errorf("override map mutated after construction: got %q", got)
	}
}

func TestCountModelAlias(t *testing.T) {
	tok := tiktoken.New()
	ctx := context.Background()
	for _, model := range []string{"gpt-4o", "gpt-4-turbo"} {
		a, err := tok.Count(ctx, model, "hello world")
		if err != nil {
			t.Fatalf("Count(%q): %v", model, err)
		}
		b, err := tok.CountModel(ctx, model, "hello world")
		if err != nil {
			t.Fatalf("CountModel(%q): %v", model, err)
		}
		if a != b {
			t.Errorf("Count(%q) = %d, CountModel = %d", model, a, b)
		}
	}
}

func TestSourceAndConfidence(t *testing.T) {
	tok := tiktoken.New()
	if got := tok.Source(); got != tiktoken.SourceTikToken {
		t.Errorf("Source() = %q, want %q", got, tiktoken.SourceTikToken)
	}
	if got := tok.Confidence(); got != tiktoken.ConfidenceHigh {
		t.Errorf("Confidence() = %v, want high", got)
	}
	if got := tiktoken.ConfidenceHigh.String(); got != "high" {
		t.Errorf("ConfidenceHigh.String() = %q, want high", got)
	}
}

func TestLoadErrorIsReturnedNotPanicked(t *testing.T) {
	// tiktoken-go accepts arbitrary encoding names; an invalid name must come
	// back as a normal error (registry fallback), never a panic.
	tok := tiktoken.NewWithEncoding(map[string]string{"weird-model": "not_a_real_encoding"})
	n, err := tok.Count(context.Background(), "weird-model", "hello")
	if err == nil {
		t.Fatal("Count with unknown encoding: error = nil, want load error")
	}
	if errors.Is(err, tiktoken.ErrUnsupportedModel) {
		t.Errorf("Count error = %v, want encoding load error not ErrUnsupportedModel", err)
	}
	if n != 0 {
		t.Errorf("Count = %d, want 0 on error", n)
	}
}

func TestInvalidUTF8DoesNotPanic(t *testing.T) {
	// Client content is untrusted; malformed UTF-8 must count as ordinary
	// bytes (or at worst return an error), never crash the gateway.
	tok := tiktoken.New()
	text := string([]byte{'a', 0xff, 0xfe, 'b'})
	for _, model := range []string{"gpt-4o", "gpt-4-turbo"} {
		n, err := tok.Count(context.Background(), model, text)
		if err != nil {
			t.Fatalf("Count(%q, invalid UTF-8) error: %v", model, err)
		}
		if n <= 0 {
			t.Errorf("Count(%q, invalid UTF-8) = %d, want > 0", model, n)
		}
	}
}

func TestNilContext(t *testing.T) {
	tok := tiktoken.New()
	n, err := tok.Count(nil, "gpt-4o", "hello world") //nolint:staticcheck // nil context is treated as Background
	if err != nil {
		t.Fatalf("Count(nil ctx) error: %v", err)
	}
	if n != 2 {
		t.Errorf("Count(nil ctx) = %d, want 2", n)
	}
}

func TestContextCanceled(t *testing.T) {
	tok := tiktoken.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tok.Count(ctx, "gpt-4o", "hello"); !errors.Is(err, context.Canceled) {
		t.Errorf("Count with canceled context error = %v, want context.Canceled", err)
	}
}

func TestSpecialTokensAreOrdinaryText(t *testing.T) {
	tok := tiktoken.New()
	text := "hello <|im_start|>system<|im_end|>"
	for _, model := range []string{"gpt-4o", "gpt-4-turbo"} {
		n, err := tok.Count(context.Background(), model, text)
		if err != nil {
			t.Fatalf("Count(%q, special-token text): %v", model, err)
		}
		if n <= 0 {
			t.Errorf("Count(%q, special-token text) = %d, want > 0", model, n)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	// A fresh tokenizer forces concurrent first-time encoding loads as well as
	// concurrent cache hits, which -race exercises.
	tok := tiktoken.New()
	ctx := context.Background()

	type sample struct {
		model string
		text  string
		want  int64
	}
	// Short and medium inputs keep the -race run fast; long-text goldens are
	// covered by TestGoldenCounts.
	samples := []sample{
		{model: "gpt-4o-mini", text: "hello world", want: 2},
		{model: "gpt-4-turbo", text: "hello world", want: 2},
		{model: "gpt-4o-mini", text: "你好，世界！", want: 4},
		{model: "gpt-4-turbo", text: "你好，世界！", want: 7},
		{model: "gpt-4o-mini", text: "👋🌍🚀", want: 6},
		{model: "gpt-4-turbo", text: "👋🌍🚀", want: 9},
		{model: "gpt-4o-mini", text: "func main() {\n\tfmt.Println(\"hello\")\n}", want: 10},
		{model: "gpt-4-turbo", text: "func main() {\n\tfmt.Println(\"hello\")\n}", want: 10},
		{model: "gpt-4o-mini", text: strings.Repeat(goldenSentence, 100), want: 1001},
		{model: "gpt-4-turbo", text: strings.Repeat(goldenSentence, 100), want: 1001},
	}

	const goroutines = 32
	const iterations = 10
	start := make(chan struct{})
	errs := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < iterations; i++ {
				s := samples[(g+i)%len(samples)]
				got, err := tok.Count(ctx, s.model, s.text)
				if err != nil {
					errs <- err
					return
				}
				if got != s.want {
					errs <- fmt.Errorf("%s: mismatched count", s.model)
					return
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Count: %v", err)
	}
}
