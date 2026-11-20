package hf

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// tokenizer is an immutable, concurrency-safe byte-level BPE encoder parsed
// from one tokenizer.json. Only what counting needs is retained: normalizer and
// pre-tokenizer programs, merge ranks, and the vocab id of each byte-level
// symbol. The original vocab map is released after parsing.
type tokenizer struct {
	normalizer   normalizer
	preTokenizer preTokenizer
	ranks        map[idPair]mergeInfo
	byteIDs      [256]int32
	// direct holds the vocab for tokenizers with model.ignore_merges=true
	// (GLM). HF then returns a pretoken that is already a vocab token as one
	// token without running merges; the map is nil for the other families.
	direct map[string]struct{}
}

// idPair is a pair of vocab ids used as the BPE merge key. Using ids instead of
// token strings keeps the map small enough for GLM's 318k merges.
type idPair struct {
	left  int32
	right int32
}

// mergeInfo is a merge rule: its priority (lower wins) and the id of the token
// produced by the merge.
type mergeInfo struct {
	rank   int
	result int32
}

// tokenizerDoc is the subset of tokenizer.json this package understands.
type tokenizerDoc struct {
	Normalizer   json.RawMessage `json:"normalizer"`
	PreTokenizer json.RawMessage `json:"pre_tokenizer"`
	Model        modelDoc        `json:"model"`
}

type modelDoc struct {
	Type         string          `json:"type"`
	Vocab        map[string]int  `json:"vocab"`
	Merges       json.RawMessage `json:"merges"`
	IgnoreMerges bool            `json:"ignore_merges"`
	ByteFallback bool            `json:"byte_fallback"`
}

// parseTokenizer parses and validates one tokenizer.json.
func parseTokenizer(data []byte) (*tokenizer, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%w: empty file", ErrInvalidTokenizer)
	}
	var doc tokenizerDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidTokenizer, err)
	}
	if !strings.EqualFold(doc.Model.Type, "BPE") {
		return nil, fmt.Errorf("%w: unsupported model.type %q (only BPE)", ErrInvalidTokenizer, doc.Model.Type)
	}
	if len(doc.Model.Vocab) == 0 {
		return nil, fmt.Errorf("%w: missing model.vocab", ErrInvalidTokenizer)
	}
	if doc.Model.ByteFallback {
		return nil, fmt.Errorf("%w: model.byte_fallback is not supported", ErrInvalidTokenizer)
	}

	norm, err := parseNormalizer(doc.Normalizer)
	if err != nil {
		return nil, err
	}
	pre, err := parsePreTokenizer(doc.PreTokenizer)
	if err != nil {
		return nil, err
	}
	if !pre.usesByteLevel() {
		return nil, fmt.Errorf("%w: pre_tokenizer has no ByteLevel component (only byte-level BPE is supported)", ErrInvalidTokenizer)
	}

	ranks, err := parseMergeRanks(doc.Model.Merges, doc.Model.Vocab)
	if err != nil {
		return nil, err
	}

	var direct map[string]struct{}
	if doc.Model.IgnoreMerges {
		direct = make(map[string]struct{}, len(doc.Model.Vocab))
		for token := range doc.Model.Vocab {
			direct[token] = struct{}{}
		}
	}

	t := &tokenizer{
		normalizer:   norm,
		preTokenizer: pre,
		ranks:        ranks,
		direct:       direct,
	}
	for b := 0; b < 256; b++ {
		id, ok := doc.Model.Vocab[string(gpt2ByteEncoder[b])]
		if !ok {
			t.byteIDs[b] = -1
			continue
		}
		t.byteIDs[b] = int32(id)
	}
	return t, nil
}

// parseMergeRanks converts tokenizer.json merges into id-based merge rules.
// Both formats are accepted: ["a b", ...] (DeepSeek/Qwen) and [["a","b"], ...]
// (GLM). A merge whose operands or result are absent from the vocab is skipped
// defensively; valid HF files never contain one, and skipping keeps encoding
// safe (it can only produce more, never fewer, tokens).
func parseMergeRanks(raw json.RawMessage, vocab map[string]int) (map[idPair]mergeInfo, error) {
	ranks := make(map[idPair]mergeInfo)
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return ranks, nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: model.merges: %v", ErrInvalidTokenizer, err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, fmt.Errorf("%w: model.merges is not an array", ErrInvalidTokenizer)
	}

	position := 0
	for dec.More() {
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return nil, fmt.Errorf("%w: model.merges[%d]: %v", ErrInvalidTokenizer, position, err)
		}
		left, right, err := parseMergeElement(elem, position)
		if err != nil {
			return nil, err
		}
		position++

		leftID, okLeft := vocab[left]
		rightID, okRight := vocab[right]
		resultID, okResult := vocab[left+right]
		if !okLeft || !okRight || !okResult {
			continue
		}
		p := idPair{left: int32(leftID), right: int32(rightID)}
		if _, exists := ranks[p]; exists {
			// Keep the first (highest-priority) occurrence of a duplicate pair.
			continue
		}
		ranks[p] = mergeInfo{rank: position - 1, result: int32(resultID)}
	}
	if _, err := dec.Token(); err != nil { // closing ']'
		return nil, fmt.Errorf("%w: model.merges: %v", ErrInvalidTokenizer, err)
	}
	return ranks, nil
}

// parseMergeElement decodes one merge element in either supported shape.
func parseMergeElement(elem json.RawMessage, position int) (string, string, error) {
	trimmed := bytes.TrimSpace(elem)
	if len(trimmed) == 0 {
		return "", "", fmt.Errorf("%w: model.merges[%d] is empty", ErrInvalidTokenizer, position)
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", "", fmt.Errorf("%w: model.merges[%d]: %v", ErrInvalidTokenizer, position, err)
		}
		// HF splits a string merge at the first space. Byte-level tokens never
		// contain a literal space (they use "Ġ"), so this is unambiguous for the
		// supported tokenizers.
		idx := strings.IndexByte(s, ' ')
		if idx <= 0 || idx == len(s)-1 {
			return "", "", fmt.Errorf("%w: model.merges[%d] %q is not \"left right\"", ErrInvalidTokenizer, position, s)
		}
		return s[:idx], s[idx+1:], nil
	case '[':
		var parts []string
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", "", fmt.Errorf("%w: model.merges[%d]: %v", ErrInvalidTokenizer, position, err)
		}
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", "", fmt.Errorf("%w: model.merges[%d] must have two non-empty strings", ErrInvalidTokenizer, position)
		}
		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("%w: model.merges[%d] must be a string or [string, string]", ErrInvalidTokenizer, position)
	}
}

// count encodes text and returns its token count.
func (t *tokenizer) count(ctx context.Context, text string) (int64, error) {
	normalized, err := t.normalizer.normalize(text)
	if err != nil {
		return 0, err
	}
	pieces, err := t.preTokenizer.preTokenize(normalized)
	if err != nil {
		return 0, err
	}
	var total int64
	for i, piece := range pieces {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		total += t.countPiece(piece)
	}
	return total, nil
}

// countPiece runs byte-level BPE on one pre-token and returns the number of
// resulting symbols. Every byte is one symbol before merges, so even a byte
// missing from the vocab is counted as one token instead of being dropped.
func (t *tokenizer) countPiece(piece string) int64 {
	n := len(piece)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return 1
	}

	if t.direct != nil {
		var b strings.Builder
		b.Grow(n)
		for i := 0; i < n; i++ {
			b.WriteRune(gpt2ByteEncoder[piece[i]])
		}
		if _, ok := t.direct[b.String()]; ok {
			return 1
		}
	}

	tokens := make([]int32, n)
	for i := 0; i < n; i++ {
		tokens[i] = t.byteIDs[piece[i]]
	}
	prev := make([]int32, n)
	next := make([]int32, n)
	alive := make([]bool, n)
	h := make(bpeHeap, 0, n)
	for i := 0; i < n; i++ {
		alive[i] = true
		prev[i] = int32(i - 1)
		if i+1 < n {
			next[i] = int32(i + 1)
		} else {
			next[i] = -1
		}
		if i+1 < n {
			if info, ok := t.ranks[idPair{left: tokens[i], right: tokens[i+1]}]; ok {
				h = append(h, bpeItem{rank: info.rank, left: int32(i)})
			}
		}
	}
	heap.Init(&h)

	for h.Len() > 0 {
		item := heap.Pop(&h).(bpeItem)
		l := item.left
		if l < 0 || int(l) >= n || !alive[l] {
			continue
		}
		r := next[l]
		if r < 0 || int(r) >= n || !alive[r] {
			continue
		}
		info, ok := t.ranks[idPair{left: tokens[l], right: tokens[r]}]
		if !ok || info.rank != item.rank {
			// A stale heap entry whose pair changed or whose rank moved.
			continue
		}

		tokens[l] = info.result
		alive[r] = false
		after := next[r]
		next[l] = after
		if after >= 0 {
			prev[after] = l
		}
		if p := prev[l]; p >= 0 {
			if pi, ok := t.ranks[idPair{left: tokens[p], right: tokens[l]}]; ok {
				heap.Push(&h, bpeItem{rank: pi.rank, left: p})
			}
		}
		if after >= 0 {
			if ai, ok := t.ranks[idPair{left: tokens[l], right: tokens[after]}]; ok {
				heap.Push(&h, bpeItem{rank: ai.rank, left: l})
			}
		}
	}

	var count int64
	for i := 0; i < n; i++ {
		if alive[i] {
			count++
		}
	}
	return count
}

type bpeItem struct {
	rank int
	left int32
}

type bpeHeap []bpeItem

func (h bpeHeap) Len() int { return len(h) }
func (h bpeHeap) Less(i, j int) bool {
	if h[i].rank != h[j].rank {
		return h[i].rank < h[j].rank
	}
	// Left-to-right tie break matches HF's simultaneous merge order for
	// overlapping occurrences of the same pair.
	return h[i].left < h[j].left
}
func (h bpeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *bpeHeap) Push(x any)   { *h = append(*h, x.(bpeItem)) }
func (h *bpeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}
