package acp

import (
	"errors"
	"math"
	"strconv"
	"unicode/utf16"
)

// OPTIONAL semantic search algorithm (embedding-based), from
// kernel/src/search/algorithms/semantic.ts.
//
// It is NOT registered by default — the kernel stays zero-runtime-deps. It is a
// reference implementation showing how a host plugs in a heavyweight semantic
// retriever: synonyms (login/登录), cross-language (cache/缓存) and paraphrase.
//
// ScoreAsync returns an error instead of rejecting a promise, so use it via
// SearchBlocksAsync.

// EmbedFunc embeds a batch of texts (host-supplied backend).
type EmbedFunc func(texts []string) ([][]float64, error)

// SemanticOptions mirrors SemanticOptions in semantic.ts.
type SemanticOptions struct {
	Embed EmbedFunc
	Name  string
}

// CachedEmbedding is one doc's memoized embedding.
type CachedEmbedding struct {
	Hash string
	Vec  []float64
}

// ErrSemanticEmbedRequired is returned when CreateSemanticAlgorithm is called
// without an embed function. Upstream would fail later at the first score call.
var ErrSemanticEmbedRequired = errors.New("acp: semantic search requires an embed function")

// CreateSemanticAlgorithm mirrors createSemanticAlgorithm(). Embeddings are
// memoized by content hash: docs only re-embed when their summary changes; the
// query embeds fresh each call.
func CreateSemanticAlgorithm(options SemanticOptions) (AsyncSearchAlgorithm, error) {
	if options.Embed == nil {
		return AsyncSearchAlgorithm{}, ErrSemanticEmbedRequired
	}
	name := options.Name
	if name == "" {
		name = "semantic"
	}
	cache := make(map[string]CachedEmbedding)
	return AsyncSearchAlgorithm{
		Name:        name,
		Description: "Embedding cosine similarity (host-supplied embed fn). Catches synonyms/cross-lang lexical algorithms miss.",
		ScoreAsync: func(docs []SearchDoc, query string) ([]ScoredBlock, error) {
			if len(docs) == 0 {
				return []ScoredBlock{}, nil
			}

			type staleDoc struct {
				id   string
				text string
				hash string
			}
			stale := make([]staleDoc, 0)
			for _, doc := range docs {
				hash := hashText(doc.Text)
				cached, ok := cache[doc.Ref]
				if !ok || cached.Hash != hash {
					stale = append(stale, staleDoc{id: doc.Ref, text: doc.Text, hash: hash})
				}
			}

			toEmbed := make([]string, 0, len(stale)+1)
			for _, entry := range stale {
				toEmbed = append(toEmbed, entry.text)
			}
			toEmbed = append(toEmbed, query)
			vectors, err := options.Embed(toEmbed)
			if err != nil {
				return nil, err
			}
			if len(vectors) != len(toEmbed) {
				return zeroScores(docs), nil
			}
			queryVector := vectors[len(vectors)-1]
			for index, entry := range stale {
				cache[entry.id] = CachedEmbedding{Hash: entry.hash, Vec: vectors[index]}
			}

			scored := make([]ScoredBlock, 0, len(docs))
			for _, doc := range docs {
				cached, ok := cache[doc.Ref]
				score := 0.0
				if ok {
					score = cosineSimilarity(queryVector, cached.Vec)
				}
				scored = append(scored, ScoredBlock{Ref: doc.Ref, Score: score})
			}
			return scored, nil
		},
	}, nil
}

// hashText mirrors hashText(): FNV-style 32-bit hash over UTF-16 units, rendered
// as unsigned base36.
func hashText(text string) string {
	var hash uint32 = 0x811c9dc5
	for _, unit := range utf16.Encode([]rune(text)) {
		hash ^= uint32(unit)
		hash *= 0x01000193
	}
	return strconv.FormatUint(uint64(hash), 36)
}

// cosineSimilarity mirrors cosine(): zero when either vector is all zeros.
// Upstream reads a[i] and b[i] for the length of a (vectors are same-length by
// contract).
func cosineSimilarity(a []float64, b []float64) float64 {
	dot := 0.0
	normA := 0.0
	normB := 0.0
	for index := 0; index < len(a); index++ {
		dot += a[index] * b[index]
		normA += a[index] * a[index]
		if index < len(b) {
			normB += b[index] * b[index]
		}
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
