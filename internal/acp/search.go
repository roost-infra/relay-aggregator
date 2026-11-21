package acp

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf16"
)

// SearchDocKind is where a searchable document came from
// (kernel/src/search/types.ts SearchDocKind).
type SearchDocKind string

const (
	SearchDocKindBlock   SearchDocKind = "block"
	SearchDocKindMessage SearchDocKind = "message"
)

// DefaultSearchAlgorithm is the default search algorithm name
// (kernel/src/search/types.ts DEFAULT_ALGORITHM).
const DefaultSearchAlgorithm = "hybrid"

// DefaultRoleWeights are the per-role score multipliers, favouring user intent
// over tool noise (kernel/src/search/types.ts DEFAULT_ROLE_WEIGHTS). Treat the
// pointer fields as read-only.
var DefaultRoleWeights = RoleWeights{
	User:      float64Ptr(1.5),
	Assistant: float64Ptr(1.0),
	Tool:      float64Ptr(0.6),
	Block:     float64Ptr(1.0),
}

func float64Ptr(value float64) *float64 {
	return &value
}

// SearchDoc is a unified searchable document — either a block summary or a
// message (kernel/src/search/types.ts SearchDoc).
type SearchDoc struct {
	Kind SearchDocKind `json:"kind"`
	// Ref is the stable ref for decompress: "b3" for a block, "m00350" for a
	// message.
	Ref string `json:"ref"`
	// Text is scored against (topic+summary for blocks; content for messages).
	Text string `json:"text"`
	// Title is for preview/title display.
	Title string `json:"title"`
	// Role is the message role (messages only); nil for blocks. Drives role
	// weighting. Upstream narrows this to "user" | "assistant" | "tool"; Go's
	// MessageRole also admits "system", which weights as tool at the only read
	// site.
	Role *MessageRole `json:"role,omitempty"`
	// BlockID is the block owning this doc. For blocks: the block itself. For
	// messages: the block that compressed it.
	BlockID *string `json:"blockId,omitempty"`
	// Tier is the tier of the owning block (display + grouping).
	Tier *int `json:"tier,omitempty"`
	// Tokens is the approximate token size ("how big is this" display).
	Tokens *int `json:"tokens,omitempty"`
}

// RoleWeights are per-role weight overrides for SearchOptions.RoleWeights. Nil
// fields keep the DEFAULT_ROLE_WEIGHTS value.
type RoleWeights struct {
	User      *float64 `json:"user,omitempty"`
	Assistant *float64 `json:"assistant,omitempty"`
	Tool      *float64 `json:"tool,omitempty"`
	Block     *float64 `json:"block,omitempty"`
}

// ScoredBlock is one algorithm score (kernel/src/search/types.ts ScoredBlock).
type ScoredBlock struct {
	Ref   string  `json:"ref"`
	Score float64 `json:"score"`
}

// SearchAlgorithm is a sync stateless scorer over a unified SearchDoc[].
type SearchAlgorithm struct {
	Name        string
	Description string
	Score       func(docs []SearchDoc, query string) []ScoredBlock
}

// AsyncSearchAlgorithm is an async scorer (e.g. embedding-based semantic
// retrieval). ScoreAsync returns an error instead of rejecting a promise.
type AsyncSearchAlgorithm struct {
	Name        string
	Description string
	ScoreAsync  func(docs []SearchDoc, query string) ([]ScoredBlock, error)
}

// AnySearchAlgorithm mirrors the TypeScript union SearchAlgorithm |
// AsyncSearchAlgorithm. Exactly one field is set.
type AnySearchAlgorithm struct {
	Sync  *SearchAlgorithm
	Async *AsyncSearchAlgorithm
}

// SyncAlgorithm wraps a sync algorithm for registration.
func SyncAlgorithm(algorithm SearchAlgorithm) AnySearchAlgorithm {
	return AnySearchAlgorithm{Sync: &algorithm}
}

// AsyncAlgorithm wraps an async algorithm for registration.
func AsyncAlgorithm(algorithm AsyncSearchAlgorithm) AnySearchAlgorithm {
	return AnySearchAlgorithm{Async: &algorithm}
}

// Name is the registered algorithm name.
func (algorithm AnySearchAlgorithm) Name() string {
	if algorithm.Sync != nil {
		return algorithm.Sync.Name
	}
	if algorithm.Async != nil {
		return algorithm.Async.Name
	}
	return ""
}

// Description is the human-readable algorithm description.
func (algorithm AnySearchAlgorithm) Description() string {
	if algorithm.Sync != nil {
		return algorithm.Sync.Description
	}
	if algorithm.Async != nil {
		return algorithm.Async.Description
	}
	return ""
}

// SearchResult is one ranked hit (kernel/src/search/types.ts SearchResult).
type SearchResult struct {
	// Kind is "block" or "message".
	Kind SearchDocKind `json:"kind"`
	// Ref is passed to decompress: "b3" or "m00350".
	Ref string `json:"ref"`
	// BlockID is the owning block id (for messages: the block that compressed
	// it).
	BlockID *string      `json:"blockId,omitempty"`
	Tier    int          `json:"tier"`
	Score   float64      `json:"score"`
	Title   string       `json:"title"`
	Preview string       `json:"preview"`
	Role    *MessageRole `json:"role,omitempty"`
	Tokens  *int         `json:"tokens,omitempty"`
}

// SearchOptions mirrors SearchOptions in kernel/src/search/types.ts.
type SearchOptions struct {
	Algorithm     *string      `json:"algorithm,omitempty"`
	Limit         *int         `json:"limit,omitempty"`
	PreviewLength *int         `json:"previewLength,omitempty"`
	MinScore      *float64     `json:"minScore,omitempty"`
	RoleWeights   *RoleWeights `json:"roleWeights,omitempty"`
}

// MessageInput is a host-supplied historical message turned into a message
// SearchDoc (kernel/src/search/types.ts MessageInput).
type MessageInput struct {
	Ref     string      `json:"ref"`
	Role    MessageRole `json:"role"`
	Text    string      `json:"text"`
	Tokens  *int        `json:"tokens,omitempty"`
	BlockID *string     `json:"blockId,omitempty"`
	Tier    *int        `json:"tier,omitempty"`
}

// Registry. Builtins are pre-registered; hosts may register additional
// algorithms (e.g. an embedding-based semantic provider) via
// RegisterSearchAlgorithm and reference them by name in SearchOptions.
//
// The registry is package-global and unsynchronized, exactly like upstream's
// module-level Map: the kernel assumes a single event loop.
var (
	searchAlgorithmOrder = make([]string, 0, 4)
	searchAlgorithmByKey = make(map[string]AnySearchAlgorithm)
)

// RegisterSearchAlgorithm registers (or replaces) an algorithm under its name.
func RegisterSearchAlgorithm(algorithm AnySearchAlgorithm) {
	name := algorithm.Name()
	if _, exists := searchAlgorithmByKey[name]; !exists {
		searchAlgorithmOrder = append(searchAlgorithmOrder, name)
	}
	searchAlgorithmByKey[name] = algorithm
}

// GetSearchAlgorithm returns the algorithm registered under name.
func GetSearchAlgorithm(name string) (AnySearchAlgorithm, bool) {
	algorithm, ok := searchAlgorithmByKey[name]
	return algorithm, ok
}

// registerSearchAlgorithmBuiltins pre-registers the builtin algorithms in
// upstream order (hybrid is the default, see DefaultSearchAlgorithm).
func registerSearchAlgorithmBuiltins() {
	RegisterSearchAlgorithm(SyncAlgorithm(substringAlgorithm))
	RegisterSearchAlgorithm(SyncAlgorithm(bm25Algorithm))
	RegisterSearchAlgorithm(SyncAlgorithm(fuzzyAlgorithm))
	RegisterSearchAlgorithm(SyncAlgorithm(hybridAlgorithm))
}

func init() {
	registerSearchAlgorithmBuiltins()
}

// ListSearchAlgorithms returns every registered algorithm in registration
// order.
func ListSearchAlgorithms() []AnySearchAlgorithm {
	algorithms := make([]AnySearchAlgorithm, 0, len(searchAlgorithmOrder))
	for _, name := range searchAlgorithmOrder {
		algorithms = append(algorithms, searchAlgorithmByKey[name])
	}
	return algorithms
}

// BlockDocs builds SearchDoc[] from all blocks (active AND inactive) of the
// state.
//
// Upstream coalesces an absent tier with `?? 1`; Go's CompressionBlock.Tier is a
// required int, so an absent tier decodes as 0 instead (see doc.go).
func BlockDocs(state *CompressionState) []SearchDoc {
	docs := make([]SearchDoc, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		text := " " + block.Summary
		if block.Topic != nil {
			text = *block.Topic + " " + block.Summary
		}
		title := block.BlockID
		if block.Topic != nil {
			title = *block.Topic
		}
		blockID := block.BlockID
		tier := block.Tier
		tokens := block.CompressedTokens
		docs = append(docs, SearchDoc{
			Kind:    SearchDocKindBlock,
			Ref:     block.BlockID,
			Text:    text,
			Title:   title,
			BlockID: &blockID,
			Tier:    &tier,
			Tokens:  &tokens,
		})
	}
	return docs
}

// MessageDocs builds SearchDoc[] from historical messages supplied by the host.
// The host reads these from the append-only session log — they include the
// original text of messages that compression later folded into block summaries.
//
// blockId maps a message ref to the block that compressed it, so a message hit
// tells the model exactly which block to decompress for detail.
func MessageDocs(messages []MessageInput) []SearchDoc {
	docs := make([]SearchDoc, 0, len(messages))
	for _, message := range messages {
		role := message.Role
		docs = append(docs, SearchDoc{
			Kind:    SearchDocKindMessage,
			Ref:     message.Ref,
			Text:    message.Text,
			Title:   string(message.Role) + ": " + ClampPrefix(message.Text, 60),
			Role:    &role,
			BlockID: message.BlockID,
			Tier:    message.Tier,
			Tokens:  message.Tokens,
		})
	}
	return docs
}

type resolvedRoleWeights struct {
	user      float64
	assistant float64
	tool      float64
	block     float64
}

func resolveRoleWeights(overrides *RoleWeights) resolvedRoleWeights {
	weights := resolvedRoleWeights{
		user:      *DefaultRoleWeights.User,
		assistant: *DefaultRoleWeights.Assistant,
		tool:      *DefaultRoleWeights.Tool,
		block:     *DefaultRoleWeights.Block,
	}
	if overrides == nil {
		return weights
	}
	if overrides.User != nil {
		weights.user = *overrides.User
	}
	if overrides.Assistant != nil {
		weights.assistant = *overrides.Assistant
	}
	if overrides.Tool != nil {
		weights.tool = *overrides.Tool
	}
	if overrides.Block != nil {
		weights.block = *overrides.Block
	}
	return weights
}

func applyRoleWeight(scored []ScoredBlock, docs []SearchDoc, weights resolvedRoleWeights) []ScoredBlock {
	if len(docs) == 0 {
		return scored
	}
	docByRef := make(map[string]SearchDoc, len(docs))
	for _, doc := range docs {
		docByRef[doc.Ref] = doc
	}
	weighted := make([]ScoredBlock, 0, len(scored))
	for _, hit := range scored {
		doc, ok := docByRef[hit.Ref]
		if !ok {
			weighted = append(weighted, hit)
			continue
		}
		weight := weights.block
		if doc.Kind == SearchDocKindMessage {
			switch {
			case doc.Role != nil && *doc.Role == RoleUser:
				weight = weights.user
			case doc.Role != nil && *doc.Role == RoleAssistant:
				weight = weights.assistant
			default:
				weight = weights.tool
			}
		}
		weighted = append(weighted, ScoredBlock{Ref: hit.Ref, Score: hit.Score * weight})
	}
	return weighted
}

func buildSearchResults(docs []SearchDoc, query string, scored []ScoredBlock, limit int, previewLength int, minScore float64, weights resolvedRoleWeights) []SearchResult {
	weighted := applyRoleWeight(scored, docs, weights)
	byRef := make(map[string]SearchDoc, len(docs))
	for _, doc := range docs {
		byRef[doc.Ref] = doc
	}
	results := make([]SearchResult, 0, len(weighted))
	for _, hit := range weighted {
		doc, ok := byRef[hit.Ref]
		if !ok || hit.Score < minScore {
			continue
		}
		result := SearchResult{
			Kind:    doc.Kind,
			Ref:     doc.Ref,
			BlockID: doc.BlockID,
			Tier:    1,
			Score:   hit.Score,
			Title:   doc.Title,
			Preview: makePreview(doc.Text, query, previewLength),
			Role:    doc.Role,
			Tokens:  doc.Tokens,
		}
		if doc.Tier != nil {
			result.Tier = *doc.Tier
		}
		results = append(results, result)
	}
	sort.SliceStable(results, func(left int, right int) bool {
		return results[left].Score > results[right].Score
	})
	end := jsSliceEnd(len(results), limit)
	return results[:end]
}

// searchSettings resolves the option defaults shared by the sync and async
// entry points.
type searchSettings struct {
	limit         int
	previewLength int
	minScore      float64
	algorithm     string
	weights       resolvedRoleWeights
}

func resolveSearchSettings(options SearchOptions) searchSettings {
	settings := searchSettings{
		limit:         10,
		previewLength: 200,
		minScore:      0.01,
		algorithm:     DefaultSearchAlgorithm,
	}
	if options.Limit != nil {
		settings.limit = *options.Limit
	}
	if options.PreviewLength != nil {
		settings.previewLength = *options.PreviewLength
	}
	if options.MinScore != nil {
		settings.minScore = *options.MinScore
	}
	if options.Algorithm != nil {
		settings.algorithm = *options.Algorithm
	}
	settings.weights = resolveRoleWeights(options.RoleWeights)
	return settings
}

// SearchBlocks is the sync entry — it returns an error for async algorithms.
// Pass docs from BlockDocs() + MessageDocs().
func SearchBlocks(docs []SearchDoc, query string, options SearchOptions) ([]SearchResult, error) {
	settings := resolveSearchSettings(options)
	algorithm, ok := GetSearchAlgorithm(settings.algorithm)
	if !ok {
		return []SearchResult{}, nil
	}
	if len(docs) == 0 {
		return []SearchResult{}, nil
	}
	if algorithm.Async != nil {
		return nil, fmt.Errorf(
			`searchBlocks: algorithm %q is async (e.g. semantic). Use searchBlocksAsync() instead.`,
			settings.algorithm,
		)
	}
	scored := algorithm.Sync.Score(docs, query)
	return buildSearchResults(docs, query, scored, settings.limit, settings.previewLength, settings.minScore, settings.weights), nil
}

// SearchBlocksAsync is the async entry — it also supports embedding-based
// semantic algorithms.
func SearchBlocksAsync(docs []SearchDoc, query string, options SearchOptions) ([]SearchResult, error) {
	settings := resolveSearchSettings(options)
	algorithm, ok := GetSearchAlgorithm(settings.algorithm)
	if !ok {
		return []SearchResult{}, nil
	}
	if len(docs) == 0 {
		return []SearchResult{}, nil
	}
	var scored []ScoredBlock
	if algorithm.Async != nil {
		var err error
		scored, err = algorithm.Async.ScoreAsync(docs, query)
		if err != nil {
			return nil, err
		}
	} else {
		scored = algorithm.Sync.Score(docs, query)
	}
	return buildSearchResults(docs, query, scored, settings.limit, settings.previewLength, settings.minScore, settings.weights), nil
}

// makePreview mirrors makePreview(): a preview centered on the first query-term
// hit (case-insensitive), falling back to the head when no term hits.
func makePreview(text string, query string, length int) string {
	if text == "" {
		return ""
	}
	terms := make([]string, 0)
	for _, term := range splitJSWhitespace(trimJSSpace(strings.ToLower(query))) {
		if utf16Units(term) > 1 {
			terms = append(terms, term)
		}
	}
	if len(terms) == 0 {
		return ClampPrefix(text, length)
	}

	lower := strings.ToLower(text)
	hitIndex := -1
	for _, term := range terms {
		if index := utf16IndexOf(lower, term); index >= 0 {
			hitIndex = index
			break
		}
	}
	if hitIndex < 0 {
		return ClampPrefix(text, length)
	}

	total := utf16Units(text)
	half := floorDiv2(length) - 10
	if half < 0 {
		half = 0
	}
	start := hitIndex - half
	if start < 0 {
		start = 0
	}
	end := start + length
	if end > total {
		end = total
	}
	prefix := ""
	if start > 0 {
		prefix = "…"
	}
	suffix := ""
	if end < total {
		suffix = "…"
	}
	units := utf16.Encode([]rune(text))
	return prefix + trimJSSpace(clampWindowUnits(units, start, end)) + suffix
}
