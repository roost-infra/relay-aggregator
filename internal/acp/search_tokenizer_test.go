package acp

import "testing"

// Ports the Latin/morphology tokenizer assertions of
// kernel/tests/search.test.ts. Exact token sequences are pinned by
// testdata/search_tokenize.json.

func TestTokenizeStemmingMatchesMorphology(t *testing.T) {
	docs := BlockDocs(&CompressionState{Blocks: []*CompressionBlock{
		withTopic(withSummary(newTestBlock("b1"), "the compress utility"), "compress"),
		withTopic(withSummary(newTestBlock("b2"), "completely different caching topic"), "other"),
	}})
	got, err := SearchBlocks(docs, "compressed", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || got[0].Ref != "b1" {
		t.Fatalf("stemming did not match the compress block: %#v", got)
	}
}

func TestTokenizeTypoToleranceViaFuzzy(t *testing.T) {
	docs := MessageDocs([]MessageInput{
		{Ref: "m1", Role: RoleAssistant, Text: "authentication token refresh", BlockID: ptr("b1")},
	})
	got, err := SearchBlocks(docs, "tokan", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ref != "m1" {
		t.Fatalf("fuzzy typo recall failed: %#v", got)
	}
}

func TestTokenizeSingleCharCJKSurvivesFallback(t *testing.T) {
	if got := Tokenize("验", TokenizeOptions{}); len(got) != 1 || got[0] != "验" {
		t.Fatalf("single-char CJK = %v, want [验]", got)
	}
}

// Known parity gap: upstream word-segments CJK through Intl.Segmenter's CLDR
// dictionary (kernel/tests/search.test.ts asserts tokenize("身份验证流程") deep-equals
// ["身份","验证","流程"]). A pure-stdlib Go port has no dictionary, so it applies the
// all-OOV bigram + single-char fallback upstream itself uses for unknown text.
// Recall is preserved (the query terms still hit the doc), ranking granularity is
// not.
func TestTokenizeCJKIsDocumentedGap(t *testing.T) {
	wantUpstream := []string{"身份", "验证", "流程"}
	got := Tokenize("身份验证流程", TokenizeOptions{})
	wantGo := []string{"身份", "份验", "验证", "证流", "流程", "身", "份", "验", "证", "流", "程"}
	if !equalStrings(got, wantGo) {
		t.Fatalf("tokenize(身份验证流程) = %v, want the documented fallback %v", got, wantGo)
	}
	for _, upstreamToken := range wantUpstream {
		if !containsString(got, upstreamToken) {
			t.Fatalf("fallback lost upstream dictionary token %q: %v", upstreamToken, got)
		}
	}
}

func TestTokenizeLatinMorphology(t *testing.T) {
	cases := []struct {
		text   string
		stem   bool
		tokens []string
	}{
		{"Implement JWT refresh endpoints", true, []string{"imple", "jwt", "refresh", "endpoint"}},
		{"UPPER lower MiXeD", true, []string{"upper", "lower", "mix"}},
		{"a b c dd", false, []string{"dd"}},
		{"one2three_four5", false, []string{"one2three_four5"}},
	}
	for _, test := range cases {
		if got := Tokenize(test.text, TokenizeOptions{Stem: test.stem}); !equalStrings(got, test.tokens) {
			t.Fatalf("Tokenize(%q, stem=%v) = %v, want %v", test.text, test.stem, got, test.tokens)
		}
	}
}

func TestStemSuffixRules(t *testing.T) {
	cases := map[string]string{
		"tokens":         "token",
		"running":        "runn",
		"compressed":     "compress",
		"compression":    "compress",
		"authentication": "authenticat",
		"handling":       "handl",
		"subagents":      "subagent",
		"boxes":          "box",
		"churches":       "church",
		"flies":          "fly",
		"studied":        "studi",
		"comfortably":    "comfortab",
		"management":     "manage",
		"happiness":      "happi",
		"class":          "class",
		"is":             "is",
	}
	for word, want := range cases {
		if got := Stem(word); got != want {
			t.Fatalf("Stem(%q) = %q, want %q", word, got, want)
		}
	}
}

func TestCharBigramsSkipsWhitespacePairs(t *testing.T) {
	got := CharBigrams("a b")
	if len(got) != 0 {
		t.Fatalf("CharBigrams(\"a b\") = %v, want none", got)
	}
	got = CharBigrams("auth")
	want := []string{"au", "ut", "th"}
	if !equalStrings(got, want) {
		t.Fatalf("CharBigrams(auth) = %v, want %v", got, want)
	}
}

func equalStrings(got []string, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range want {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
