package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/search/{tokenizer,stemmer,doc-cache}.ts with node
// --import tsx.
type searchTokenizeGoldenFixture struct {
	TokenCases []struct {
		Text   string   `json:"text"`
		Stem   bool     `json:"stem"`
		Tokens []string `json:"tokens"`
	} `json:"tokenCases"`
	StemCases []struct {
		Word    string `json:"word"`
		Stemmed string `json:"stemmed"`
	} `json:"stemCases"`
	BigramCases []struct {
		Text  string   `json:"text"`
		Grams []string `json:"grams"`
	} `json:"bigramCases"`
	CacheCases []struct {
		Name  string `json:"name"`
		Steps []struct {
			Op    string `json:"op"`
			Value *int   `json:"value"`
			Text  string `json:"text"`
		} `json:"steps"`
		Expected []struct {
			Op       string        `json:"op"`
			Value    *int          `json:"value"`
			Info     DocCacheStats `json:"info"`
			Features *struct {
				TF    [][]any  `json:"tf"`
				Len   int      `json:"len"`
				Lower string   `json:"lower"`
				Grams []string `json:"grams"`
			} `json:"features"`
		} `json:"expected"`
	} `json:"cacheCases"`
}

func loadSearchTokenizeGolden(t *testing.T) searchTokenizeGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/search_tokenize.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture searchTokenizeGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.TokenCases) == 0 || len(fixture.CacheCases) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestTokenizeGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadSearchTokenizeGolden(t).TokenCases {
		got := Tokenize(test.Text, TokenizeOptions{Stem: test.Stem})
		if len(got) == 0 && len(test.Tokens) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, test.Tokens) {
			t.Fatalf("Tokenize(%q, stem=%v) = %v, want %v", test.Text, test.Stem, got, test.Tokens)
		}
	}
}

func TestStemGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadSearchTokenizeGolden(t).StemCases {
		if got := Stem(test.Word); got != test.Stemmed {
			t.Fatalf("Stem(%q) = %q, want %q", test.Word, got, test.Stemmed)
		}
	}
}

func TestCharBigramsGoldenFixtureFromTypeScript(t *testing.T) {
	for _, test := range loadSearchTokenizeGolden(t).BigramCases {
		got := CharBigrams(test.Text)
		if len(got) == 0 && len(test.Grams) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, test.Grams) {
			t.Fatalf("CharBigrams(%q) = %v, want %v", test.Text, got, test.Grams)
		}
	}
}

func TestDocCacheGoldenFixtureFromTypeScript(t *testing.T) {
	fixture := loadSearchTokenizeGolden(t)
	t.Cleanup(func() {
		ClearDocFeatures()
		SetDocCacheCap(defaultDocCacheCapChars)
	})
	for _, test := range fixture.CacheCases {
		ClearDocFeatures()
		SetDocCacheCap(defaultDocCacheCapChars)
		if len(test.Steps) != len(test.Expected) {
			t.Fatalf("%s: fixture step/expected count mismatch", test.Name)
		}
		for index, step := range test.Steps {
			want := test.Expected[index]
			switch step.Op {
			case "clear":
				ClearDocFeatures()
			case "cap":
				if step.Value == nil {
					t.Fatalf("%s: cap step without a value", test.Name)
				}
				SetDocCacheCap(*step.Value)
			case "features":
				features := ComputeDocFeatures(step.Text)
				if info := DocCacheInfo(); !reflect.DeepEqual(info, want.Info) {
					t.Fatalf("%s step %d: cache info = %#v, want %#v", test.Name, index, info, want.Info)
				}
				if want.Features == nil {
					t.Fatalf("%s step %d: fixture has no feature snapshot", test.Name, index)
				}
				if features.Len != want.Features.Len || features.Lower != want.Features.Lower {
					t.Fatalf("%s step %d: features = %#v, want %#v", test.Name, index, features, want.Features)
				}
				wantTF := make(map[string]int, len(want.Features.TF))
				for _, pair := range want.Features.TF {
					if len(pair) != 2 {
						t.Fatalf("%s step %d: malformed tf pair", test.Name, index)
					}
					key, ok := pair[0].(string)
					if !ok {
						t.Fatalf("%s step %d: tf key is not a string", test.Name, index)
					}
					count, ok := pair[1].(float64)
					if !ok {
						t.Fatalf("%s step %d: tf value is not a number", test.Name, index)
					}
					wantTF[key] = int(count)
				}
				if !reflect.DeepEqual(features.TF, wantTF) {
					t.Fatalf("%s step %d: tf = %v, want %v", test.Name, index, features.TF, wantTF)
				}
				wantGrams := make(map[string]struct{}, len(want.Features.Grams))
				for _, gram := range want.Features.Grams {
					wantGrams[gram] = struct{}{}
				}
				if !reflect.DeepEqual(features.Grams, wantGrams) {
					t.Fatalf("%s step %d: grams = %v, want %v", test.Name, index, features.Grams, wantGrams)
				}
				continue
			default:
				t.Fatalf("%s step %d: unknown op %q", test.Name, index, step.Op)
			}
			if info := DocCacheInfo(); !reflect.DeepEqual(info, want.Info) {
				t.Fatalf("%s step %d: cache info = %#v, want %#v", test.Name, index, info, want.Info)
			}
		}
	}
}
