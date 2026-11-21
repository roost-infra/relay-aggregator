package acp

import (
	"strings"
	"testing"
)

// Ports the behavioural assertions of kernel/tests/search.test.ts that are not
// already pinned by testdata/search.json (which covers exact scoring/ranking).

func searchDocsForTest() []SearchDoc {
	return MessageDocs([]MessageInput{
		{Ref: "m00100", Role: RoleUser, Text: "implement jwt refresh endpoint", BlockID: ptr("b1")},
		{Ref: "m00200", Role: RoleTool, Text: "postgres connection string", BlockID: ptr("b2")},
		{Ref: "m00300", Role: RoleUser, Text: "how does auth work", BlockID: ptr("b1")},
	})
}

func TestSearchBlocksCoreBehaviors(t *testing.T) {
	docs := searchDocsForTest()

	if got, err := SearchBlocks(docs, "", SearchOptions{}); err != nil || len(got) != 0 {
		t.Fatalf("empty query: %v %v", got, err)
	}
	if got, err := SearchBlocks(docs, "   ", SearchOptions{}); err != nil || len(got) != 0 {
		t.Fatalf("whitespace query: %v %v", got, err)
	}
	if got, err := SearchBlocks(docs, "jwt", SearchOptions{Algorithm: ptr("nope")}); err != nil || len(got) != 0 {
		t.Fatalf("unknown algorithm: %v %v", got, err)
	}

	found, err := SearchBlocks(docs, "jwt", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Ref != "m00100" || found[0].Kind != SearchDocKindMessage {
		t.Fatalf("jwt search = %#v", found)
	}
	if found[0].BlockID == nil || *found[0].BlockID != "b1" {
		t.Fatalf("message hit must carry the owning block: %#v", found[0])
	}

	many := BlockDocs(&CompressionState{Blocks: func() []*CompressionBlock {
		blocks := make([]*CompressionBlock, 0, 20)
		for index := 0; index < 20; index++ {
			block := testBlock("b" + itoa(index))
			block.Summary = "match match match"
			blocks = append(blocks, block)
		}
		return blocks
	}()})
	limited, err := SearchBlocks(many, "match", SearchOptions{Limit: ptr(5)})
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 5 {
		t.Fatalf("limit honored: got %d results", len(limited))
	}

	ranked, err := SearchBlocks(BlockDocs(&CompressionState{Blocks: []*CompressionBlock{
		withSummary(testBlock("b1"), "one match"),
		withSummary(testBlock("b2"), "match match match match"),
		withSummary(testBlock("b3"), "match match"),
	}}), "match", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranked) < 2 || ranked[0].Ref != "b2" || ranked[0].Score < ranked[1].Score {
		t.Fatalf("ranking = %#v", ranked)
	}
}

func TestSearchRoleWeighting(t *testing.T) {
	docs := MessageDocs([]MessageInput{
		{Ref: "m-tool", Role: RoleTool, Text: "match match here", BlockID: ptr("b1")},
		{Ref: "m-user", Role: RoleUser, Text: "match match here", BlockID: ptr("b1")},
	})
	ranked, err := SearchBlocks(docs, "match", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranked) != 2 || ranked[0].Ref != "m-user" {
		t.Fatalf("user weight must outrank tool: %#v", ranked)
	}
	if ranked[0].Score <= ranked[1].Score {
		t.Fatalf("scores = %v, %v", ranked[0].Score, ranked[1].Score)
	}

	equal, err := SearchBlocks(docs, "match", SearchOptions{
		RoleWeights: &RoleWeights{
			User:      float64Ptr(1),
			Assistant: float64Ptr(1),
			Tool:      float64Ptr(1),
			Block:     float64Ptr(1),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(equal) != 2 || equal[0].Score != equal[1].Score {
		t.Fatalf("equalized weights = %#v", equal)
	}
}

func TestSearchPreviewCentersOnMatch(t *testing.T) {
	docs := MessageDocs([]MessageInput{{
		Ref:     "m1",
		Role:    RoleAssistant,
		Text:    strings.Repeat("padding ", 20) + " NEEDLE found here " + strings.Repeat("more ", 20),
		BlockID: ptr("b1"),
	}})
	got, err := SearchBlocks(docs, "NEEDLE", SearchOptions{PreviewLength: ptr(40)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Preview, "NEEDLE") {
		t.Fatalf("preview = %#v", got)
	}
	if strings.HasPrefix(got[0].Preview, "padding padding") {
		t.Fatalf("preview did not move to the match: %q", got[0].Preview)
	}
}

func TestSearchMinScoreFilters(t *testing.T) {
	docs := MessageDocs([]MessageInput{{Ref: "m1", Role: RoleUser, Text: "faint match", BlockID: ptr("b1")}})
	filtered, err := SearchBlocks(docs, "faint", SearchOptions{MinScore: float64Ptr(2)})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 0 {
		t.Fatalf("minScore must drop weak hits: %#v", filtered)
	}
	kept, err := SearchBlocks(docs, "faint", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 {
		t.Fatalf("default minScore keeps the hit: %#v", kept)
	}
}

func TestSearchCustomAlgorithmRegistration(t *testing.T) {
	RegisterSearchAlgorithm(SyncAlgorithm(SearchAlgorithm{
		Name:        "go-test-prefix",
		Description: "prefix-only scorer",
		Score: func(docs []SearchDoc, query string) []ScoredBlock {
			lowered := strings.ToLower(query)
			scored := make([]ScoredBlock, 0, len(docs))
			for _, doc := range docs {
				score := 0.0
				if strings.HasPrefix(strings.ToLower(doc.Text), lowered) {
					score = 1
				}
				scored = append(scored, ScoredBlock{Ref: doc.Ref, Score: score})
			}
			return scored
		},
	}))
	docs := MessageDocs([]MessageInput{
		{Ref: "m1", Role: RoleUser, Text: "prefix match", BlockID: ptr("b1")},
		{Ref: "m2", Role: RoleUser, Text: "no prefix here", BlockID: ptr("b2")},
	})
	got, err := SearchBlocks(docs, "prefix", SearchOptions{Algorithm: ptr("go-test-prefix")})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ref != "m1" {
		t.Fatalf("custom algorithm results = %#v", got)
	}
}

func TestSearchSyncEntryRejectsAsyncAlgorithm(t *testing.T) {
	algorithm, err := CreateSemanticAlgorithm(SemanticOptions{
		Name: "go-test-async",
		Embed: func(texts []string) ([][]float64, error) {
			vectors := make([][]float64, 0, len(texts))
			for range texts {
				vectors = append(vectors, []float64{1})
			}
			return vectors, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	RegisterSearchAlgorithm(AsyncAlgorithm(algorithm))
	docs := MessageDocs([]MessageInput{{Ref: "m1", Role: RoleUser, Text: "aaa", BlockID: ptr("b1")}})
	if _, err := SearchBlocks(docs, "aaa", SearchOptions{Algorithm: ptr("go-test-async")}); err == nil {
		t.Fatal("expected an async-algorithm error")
	} else if !strings.Contains(err.Error(), "searchBlocksAsync()") {
		t.Fatalf("error = %q", err.Error())
	}
	if got, err := SearchBlocksAsync(docs, "aaa", SearchOptions{Algorithm: ptr("go-test-async")}); err != nil || len(got) != 1 {
		t.Fatalf("async entry = %#v %v", got, err)
	}
}

func TestSearchBlocksDocsPipeline(t *testing.T) {
	state := &CompressionState{Blocks: []*CompressionBlock{
		withTopic(withSummary(testBlock("b1"), "auth token refresh"), "Auth"),
		withSummary(testBlock("b2"), "database pool"),
	}}
	docs := append(BlockDocs(state), MessageDocs([]MessageInput{
		{Ref: "m00500", Role: RoleAssistant, Text: "auth token refresh detail", BlockID: ptr("b1")},
	})...)
	got, err := SearchBlocks(docs, "auth", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	refs := make(map[string]struct{}, len(got))
	for _, hit := range got {
		refs[hit.Ref] = struct{}{}
	}
	if _, ok := refs["b1"]; !ok {
		t.Fatalf("block hit missing: %#v", got)
	}
	if _, ok := refs["m00500"]; !ok {
		t.Fatalf("message hit missing: %#v", got)
	}
}

func TestListSearchAlgorithmsKeepsRegistrationOrder(t *testing.T) {
	names := make([]string, 0)
	for _, algorithm := range ListSearchAlgorithms() {
		names = append(names, algorithm.Name())
	}
	builtins := []string{"substring", "bm25", "fuzzy", "hybrid"}
	if len(names) < len(builtins) {
		t.Fatalf("algorithms = %v", names)
	}
	for index, name := range builtins {
		if names[index] != name {
			t.Fatalf("algorithms = %v, want the builtin prefix %v", names, builtins)
		}
	}
}

func testBlock(blockID string) *CompressionBlock {
	return &CompressionBlock{
		BlockID:             blockID,
		RunID:               "r1",
		Tier:                Tier1,
		Summary:             "summary",
		DirectMessageIDs:    []string{},
		EffectiveMessageIDs: []string{},
		DirectBlockIDs:      []string{},
		Generation:          GenerationYoung,
		Active:              true,
	}
}

func withSummary(block *CompressionBlock, summary string) *CompressionBlock {
	block.Summary = summary
	return block
}

func withTopic(block *CompressionBlock, topic string) *CompressionBlock {
	block.Topic = &topic
	return block
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 4)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}
