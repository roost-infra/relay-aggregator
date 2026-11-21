package acp

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Generated from kernel/src/search.ts + kernel/src/search/* with node --import
// tsx. Scores are compared with a relative tolerance: V8's fdlibm Math.log and
// Go's libm can differ in the last ULP, so byte-exact float equality would be a
// false failure. Every other field (rank order, refs, titles, previews) must
// match exactly.
type searchGoldenCase struct {
	Name     string         `json:"name"`
	Docs     []SearchDoc    `json:"docs"`
	Query    string         `json:"query"`
	Options  SearchOptions  `json:"options"`
	Expected []SearchResult `json:"expected"`
}

type searchGoldenFixture struct {
	BlockDocCases []struct {
		Name     string           `json:"name"`
		State    CompressionState `json:"state"`
		Expected []SearchDoc      `json:"expected"`
	} `json:"blockDocCases"`
	MessageDocCases []struct {
		Name     string         `json:"name"`
		Messages []MessageInput `json:"messages"`
		Expected []SearchDoc    `json:"expected"`
	} `json:"messageDocCases"`
	SearchCases        []searchGoldenCase `json:"searchCases"`
	PreviewCases       []searchGoldenCase `json:"previewCases"`
	AsyncCases         []searchGoldenCase `json:"asyncCases"`
	AsyncSyncError     string             `json:"asyncSyncError"`
	MismatchResult     []SearchResult     `json:"mismatchResult"`
	DefaultAlgorithm   string             `json:"defaultAlgorithm"`
	DefaultRoleWeights RoleWeights        `json:"defaultRoleWeights"`
	BuiltinNames       []string           `json:"builtinNames"`
}

func loadSearchGolden(t *testing.T) searchGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/search.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture searchGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.SearchCases) == 0 || len(fixture.AsyncCases) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func scoresClose(got float64, want float64) bool {
	if math.IsNaN(got) || math.IsNaN(want) {
		return math.IsNaN(got) && math.IsNaN(want)
	}
	if got == want {
		return true
	}
	scale := math.Max(1, math.Max(math.Abs(got), math.Abs(want)))
	return math.Abs(got-want) <= 1e-9*scale
}

func searchResultsMatch(t *testing.T, caseName string, got []SearchResult, want []SearchResult) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d results, want %d\n got: %#v\nwant: %#v", caseName, len(got), len(want), got, want)
	}
	for index := range want {
		gotHit := got[index]
		wantHit := want[index]
		if !scoresClose(gotHit.Score, wantHit.Score) {
			t.Fatalf("%s: result %d score = %v, want %v", caseName, index, gotHit.Score, wantHit.Score)
		}
		gotHit.Score = 0
		wantHit.Score = 0
		if !reflect.DeepEqual(gotHit, wantHit) {
			t.Fatalf("%s: result %d = %#v, want %#v", caseName, index, got[index], wantHit)
		}
	}
}

func searchTestEmbed(texts []string) ([][]float64, error) {
	vectors := make([][]float64, 0, len(texts))
	for _, text := range texts {
		vectors = append(vectors, []float64{float64(utf16Units(text)), float64(strings.Count(text, "a"))})
	}
	return vectors, nil
}

func TestSearchBlocksGoldenFixtureFromTypeScript(t *testing.T) {
	fixture := loadSearchGolden(t)
	if DefaultSearchAlgorithm != fixture.DefaultAlgorithm {
		t.Fatalf("default algorithm = %q, want %q", DefaultSearchAlgorithm, fixture.DefaultAlgorithm)
	}
	if !reflect.DeepEqual(DefaultRoleWeights, fixture.DefaultRoleWeights) {
		t.Fatalf("default role weights = %#v, want %#v", DefaultRoleWeights, fixture.DefaultRoleWeights)
	}
	names := make([]string, 0, len(fixture.BuiltinNames))
	for _, algorithm := range ListSearchAlgorithms() {
		names = append(names, algorithm.Name())
	}
	if len(names) < len(fixture.BuiltinNames) || !reflect.DeepEqual(names[:len(fixture.BuiltinNames)], fixture.BuiltinNames) {
		t.Fatalf("builtin algorithms = %v, want prefix %v", names, fixture.BuiltinNames)
	}

	for _, test := range fixture.BlockDocCases {
		state := test.State
		if got := BlockDocs(&state); !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: block docs = %#v, want %#v", test.Name, got, test.Expected)
		}
	}
	for _, test := range fixture.MessageDocCases {
		if got := MessageDocs(test.Messages); !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: message docs = %#v, want %#v", test.Name, got, test.Expected)
		}
	}

	allCases := make([]searchGoldenCase, 0, len(fixture.SearchCases)+len(fixture.PreviewCases))
	allCases = append(allCases, fixture.SearchCases...)
	allCases = append(allCases, fixture.PreviewCases...)
	for _, test := range allCases {
		got, err := SearchBlocks(test.Docs, test.Query, test.Options)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", test.Name, err)
		}
		searchResultsMatch(t, test.Name, got, test.Expected)
	}

}

func TestSearchSemanticGoldenFixtureFromTypeScript(t *testing.T) {
	fixture := loadSearchGolden(t)

	algorithm, err := CreateSemanticAlgorithm(SemanticOptions{Name: "semantic-test", Embed: searchTestEmbed})
	if err != nil {
		t.Fatal(err)
	}
	RegisterSearchAlgorithm(AsyncAlgorithm(algorithm))
	mismatch, err := CreateSemanticAlgorithm(SemanticOptions{
		Name:  "semantic-mismatch",
		Embed: func(texts []string) ([][]float64, error) { return [][]float64{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	RegisterSearchAlgorithm(AsyncAlgorithm(mismatch))

	for _, test := range fixture.AsyncCases {
		got, err := SearchBlocksAsync(test.Docs, test.Query, test.Options)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", test.Name, err)
		}
		searchResultsMatch(t, test.Name, got, test.Expected)
	}

	mismatchResult, err := SearchBlocksAsync(
		[]SearchDoc{{Kind: SearchDocKindMessage, Ref: "m9", Text: "login", Title: "user: login", Role: rolePtr(RoleUser)}},
		"login",
		SearchOptions{Algorithm: ptr("semantic-mismatch")},
	)
	if err != nil {
		t.Fatal(err)
	}
	searchResultsMatch(t, "embedding count mismatch scores zero", mismatchResult, fixture.MismatchResult)

	_, syncErr := SearchBlocks(
		[]SearchDoc{{Kind: SearchDocKindMessage, Ref: "m9", Text: "aaa", Title: "user: aaa", Role: rolePtr(RoleUser)}},
		"aaa",
		SearchOptions{Algorithm: ptr("semantic-test")},
	)
	if syncErr == nil {
		t.Fatal("expected an async-algorithm error from SearchBlocks")
	}
	if syncErr.Error() != fixture.AsyncSyncError {
		t.Fatalf("sync error = %q, want %q", syncErr.Error(), fixture.AsyncSyncError)
	}
}

func rolePtr(role MessageRole) *MessageRole {
	return &role
}
