package acp

import (
	"math"
	"strings"
)

// Builtin search algorithms — kernel/src/search/algorithms/*.ts.

// substringAlgorithm is exact lowercased substring occurrence counting, the
// original baseline: predictable but blind to morphology, typos and CJK word
// boundaries. Kept for backward compat and as a deterministic reference.
var substringAlgorithm = SearchAlgorithm{
	Name:        "substring",
	Description: "Exact substring counting (original baseline). Predictable, no normalization.",
	Score:       scoreSubstring,
}

func scoreSubstring(docs []SearchDoc, query string) []ScoredBlock {
	terms := make([]string, 0)
	for _, term := range splitJSWhitespace(trimJSSpace(strings.ToLower(query))) {
		if term != "" {
			terms = append(terms, term)
		}
	}
	if len(terms) == 0 {
		return zeroScores(docs)
	}
	scored := make([]ScoredBlock, 0, len(docs))
	for _, doc := range docs {
		haystack := ComputeDocFeatures(doc.Text).Lower
		score := 0
		for _, term := range terms {
			score += strings.Count(haystack, term)
		}
		scored = append(scored, ScoredBlock{Ref: doc.Ref, Score: float64(score)})
	}
	return scored
}

// bm25Algorithm is BM25 with stemming + CJK bigram tokenization: k1=1.2, b=0.75
// (standard IR). IDF down-weights terms common across the corpus; length
// normalization prevents long summaries from dominating by raw term count.
var bm25Algorithm = SearchAlgorithm{
	Name:        "bm25",
	Description: "BM25 with stemming + CJK bigram tokenization. IR-standard relevance ranking.",
	Score:       scoreBM25,
}

func scoreBM25(docs []SearchDoc, query string) []ScoredBlock {
	const k1 = 1.2
	const b = 0.75

	type parsedDoc struct {
		ref    string
		tf     map[string]int
		length int
	}

	n := len(docs)
	parsed := make([]parsedDoc, 0, n)
	totalLength := 0
	for _, doc := range docs {
		features := ComputeDocFeatures(doc.Text)
		parsed = append(parsed, parsedDoc{ref: doc.Ref, tf: features.TF, length: features.Len})
		totalLength += features.Len
	}
	divisor := n
	if divisor == 0 {
		divisor = 1
	}
	avgdl := float64(totalLength) / float64(divisor)

	queryTerms := Tokenize(query, TokenizeOptions{Stem: true})
	if len(queryTerms) == 0 {
		return zeroScores(docs)
	}

	uniqueTerms := make([]string, 0, len(queryTerms))
	seen := make(map[string]struct{}, len(queryTerms))
	for _, term := range queryTerms {
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		uniqueTerms = append(uniqueTerms, term)
	}
	idf := make(map[string]float64, len(uniqueTerms))
	for _, term := range uniqueTerms {
		df := 0
		for _, doc := range parsed {
			if _, ok := doc.tf[term]; ok {
				df++
			}
		}
		idf[term] = math.Log(1 + (float64(n-df)+0.5)/(float64(df)+0.5))
	}

	lengthNorm := avgdl
	if lengthNorm == 0 {
		lengthNorm = 1
	}
	scored := make([]ScoredBlock, 0, len(parsed))
	for _, doc := range parsed {
		score := 0.0
		for _, term := range queryTerms {
			frequency := doc.tf[term]
			if frequency == 0 {
				continue
			}
			idfTerm := idf[term]
			score += (idfTerm * (float64(frequency) * (k1 + 1))) /
				(float64(frequency) + k1*(1-b+(b*float64(doc.length))/lengthNorm))
		}
		scored = append(scored, ScoredBlock{Ref: doc.ref, Score: score})
	}
	return scored
}

// fuzzyAlgorithm is character-bigram matching (Jaccard-style). Robust to typos,
// partial words, and uniform across all scripts.
//
// Query-token gate — CJK gets its own length rule; Latin is frozen at >= 4:
//   - length >= 4 (any script)
//   - length >= 2 && CJK (2-char CJK words are atomic units; single chars stay
//     excluded because one char cannot form a bigram).
var fuzzyAlgorithm = SearchAlgorithm{
	Name:        "fuzzy",
	Description: "Character bigram overlap. Typo-tolerant, script-agnostic, high recall.",
	Score:       scoreFuzzy,
}

func scoreFuzzy(docs []SearchDoc, query string) []ScoredBlock {
	queryTokens := make([]string, 0)
	for _, term := range splitJSWhitespaceOrComma(strings.ToLower(query)) {
		if utf16Units(term) >= 4 || (utf16Units(term) >= 2 && hasSearchCJK(term)) {
			queryTokens = append(queryTokens, term)
		}
	}
	if len(queryTokens) == 0 {
		return zeroScores(docs)
	}

	queryGrams := make(map[string]struct{})
	for _, term := range queryTokens {
		for _, gram := range CharBigrams(term) {
			queryGrams[gram] = struct{}{}
		}
	}
	if len(queryGrams) == 0 {
		return zeroScores(docs)
	}

	scored := make([]ScoredBlock, 0, len(docs))
	for _, doc := range docs {
		docGrams := ComputeDocFeatures(doc.Text).Grams
		hits := 0
		for gram := range queryGrams {
			if _, ok := docGrams[gram]; ok {
				hits++
			}
		}
		scored = append(scored, ScoredBlock{Ref: doc.Ref, Score: float64(hits) / float64(len(queryGrams))})
	}
	return scored
}

// hybridAlgorithm is normalized BM25(stem) + fuzzy n-gram, weighted 0.7 / 0.3.
// BM25 supplies precision; fuzzy supplies recall. Each component is
// max-normalized to [0,1] before weighting so their scales are comparable
// regardless of corpus size. This is the default.
var hybridAlgorithm = SearchAlgorithm{
	Name:        "hybrid",
	Description: "Weighted BM25(stem) + fuzzy n-gram. Default — best precision + recall.",
	Score:       scoreHybrid,
}

const (
	hybridBM25Weight  = 0.7
	hybridFuzzyWeight = 0.3
)

func scoreHybrid(docs []SearchDoc, query string) []ScoredBlock {
	bm25 := scoreBM25(docs, query)
	fuzzy := scoreFuzzy(docs, query)
	// reduce, not a max spread: upstream avoids V8's argument limit the same way.
	maxBM25 := 1e-9
	for _, hit := range bm25 {
		if hit.Score > maxBM25 {
			maxBM25 = hit.Score
		}
	}
	maxFuzzy := 1e-9
	for _, hit := range fuzzy {
		if hit.Score > maxFuzzy {
			maxFuzzy = hit.Score
		}
	}
	bm25ByRef := make(map[string]float64, len(bm25))
	for _, hit := range bm25 {
		bm25ByRef[hit.Ref] = hit.Score / maxBM25
	}
	fuzzyByRef := make(map[string]float64, len(fuzzy))
	for _, hit := range fuzzy {
		fuzzyByRef[hit.Ref] = hit.Score / maxFuzzy
	}
	scored := make([]ScoredBlock, 0, len(docs))
	for _, doc := range docs {
		scored = append(scored, ScoredBlock{
			Ref:   doc.Ref,
			Score: hybridBM25Weight*bm25ByRef[doc.Ref] + hybridFuzzyWeight*fuzzyByRef[doc.Ref],
		})
	}
	return scored
}

func zeroScores(docs []SearchDoc) []ScoredBlock {
	scored := make([]ScoredBlock, 0, len(docs))
	for _, doc := range docs {
		scored = append(scored, ScoredBlock{Ref: doc.Ref, Score: 0})
	}
	return scored
}
