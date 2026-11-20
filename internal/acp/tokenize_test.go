package acp

import (
	"strings"
	"testing"
)

func TestEstimateTokensFast(t *testing.T) {
	cases := map[string]int{
		"":             0,
		"hello world!": 3,
		"你好世界测试":       2,
		"😀😀😀":          2, // 6 UTF-16 code units, ceil(6/4)
	}
	for text, want := range cases {
		if got := EstimateTokensFast(text); got != want {
			t.Fatalf("EstimateTokensFast(%q) = %d, want %d", text, got, want)
		}
	}
	if got := EstimateTokensFast(strings.Repeat("a", 100)); got != 25 {
		t.Fatalf("100 chars = %d, want 25", got)
	}
}

func TestDefaultCountTokensEnglishAndCode(t *testing.T) {
	cases := map[string]int{
		"":                                0,
		"hello world":                     3,
		"function test_fn() {}":           6,
		"camelCase snake_case kebab-case": 8,
		"x = 1":                           2,
	}
	for text, want := range cases {
		if got := DefaultCountTokens(text); got != want {
			t.Fatalf("DefaultCountTokens(%q) = %d, want %d", text, got, want)
		}
	}
	if DefaultCountTokens("12345 67890") <= 0 {
		t.Fatal("digits must be counted")
	}
	if DefaultCountTokens("{ } ( ) [ ] = + - * /") <= 0 {
		t.Fatal("symbols must be counted")
	}
}

func TestDefaultCountTokensCJK(t *testing.T) {
	cases := map[string]int{
		"你好世界":              4,
		"こんにちは":             5,
		"안녕하세요":             5,
		"hello 你好 world 世界": 8,
	}
	for text, want := range cases {
		if got := DefaultCountTokens(text); got != want {
			t.Fatalf("DefaultCountTokens(%q) = %d, want %d", text, got, want)
		}
	}
}

func TestDefaultCountTokensUsesUTF16Units(t *testing.T) {
	// Three astral code points are 6 UTF-16 code units upstream, not 3 runes.
	if got := DefaultCountTokens("😀😀😀"); got != 2 {
		t.Fatalf("emoji count = %d, want 2", got)
	}
}

func TestEstimateMessageTokens(t *testing.T) {
	if got := EstimateMessageTokens(""); got != 0 {
		t.Fatalf("empty = %d", got)
	}
	if got := EstimateMessageTokens("hello world"); got != 3 {
		t.Fatalf("hello world = %d", got)
	}
}

func TestThinkingTokenValue(t *testing.T) {
	if got := ThinkingTokenValue(nil); got != 0 {
		t.Fatalf("nil = %d", got)
	}
	if got := ThinkingTokenValue(ptr(0)); got != 0 {
		t.Fatalf("zero = %d", got)
	}
	if got := ThinkingTokenValue(ptr(-5)); got != 0 {
		t.Fatalf("negative = %d", got)
	}
	if got := ThinkingTokenValue(ptr(7)); got != 7 {
		t.Fatalf("positive = %d, want 7", got)
	}
}

func TestCountMessageTokens(t *testing.T) {
	text := "hello world"
	message := CoreMessage{Text: &text}
	if got := CountMessageTokens(message, nil); got != 3 {
		t.Fatalf("default count = %d, want 3", got)
	}
	message.ThinkingTokens = ptr(11)
	if got := CountMessageTokens(message, nil); got != 14 {
		t.Fatalf("text + thinking = %d, want 14", got)
	}
	message.ThinkingTokens = ptr(0)
	if got := CountMessageTokens(message, nil); got != 3 {
		t.Fatalf("zero thinking = %d, want 3", got)
	}
	// A host-supplied counter replaces the default text count.
	double := func(s string) int { return 2 * DefaultCountTokens(s) }
	if got := CountMessageTokens(message, double); got != 6 {
		t.Fatalf("custom counter = %d, want 6", got)
	}
	if got := CountMessageTokens(CoreMessage{}, nil); got != 0 {
		t.Fatalf("empty message = %d, want 0", got)
	}
}

func TestCreateBPETokenizerFallsBackExactly(t *testing.T) {
	tokenizer := CreateBPETokenizer()
	for _, text := range []string{"", "hello world", "你好世界", "function test_fn() {}", "😀😀😀"} {
		if got, want := tokenizer(text), DefaultCountTokens(text); got != want {
			t.Fatalf("CreateBPETokenizer(%q) = %d, want %d", text, got, want)
		}
	}
}
