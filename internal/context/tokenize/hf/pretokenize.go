package hf

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dlclark/regexp2"
)

// gpt2ByteLevelPattern is the split pattern used by HF's ByteLevel
// pre-tokenizer when use_regex is true (and by GPT-2 originally).
const gpt2ByteLevelPattern = `'s|'t|'re|'ve|'m|'ll|'d| ?\p{L}+| ?\p{N}+| ?[^\s\p{L}\p{N}]+|\s+(?!\S)|\s+`

// regexTimeout bounds a single pre-tokenizer regex run. The patterns come from
// the trusted tokenizer file, but the text is untrusted; this keeps a
// pathological input from pinning a CPU indefinitely.
const regexTimeout = 5 * time.Second

// preTokenizer turns a normalized string into the segments BPE operates on.
type preTokenizer interface {
	preTokenize(text string) ([]string, error)
	usesByteLevel() bool
}

// preTokenizerDoc is the JSON shape shared by the supported components.
type preTokenizerDoc struct {
	Type           string            `json:"type"`
	Pretokenizers  []json.RawMessage `json:"pretokenizers"`
	Pattern        patternDoc        `json:"pattern"`
	Behavior       string            `json:"behavior"`
	Invert         bool              `json:"invert"`
	AddPrefixSpace bool              `json:"add_prefix_space"`
	UseRegex       bool              `json:"use_regex"`
}

type patternDoc struct {
	Regex  string `json:"Regex"`
	String string `json:"String"`
}

// parsePreTokenizer parses ByteLevel, Split and Sequence components.
func parsePreTokenizer(raw json.RawMessage) (preTokenizer, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return identityPreTokenizer{}, nil
	}
	var doc preTokenizerDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: pre_tokenizer: %v", ErrInvalidTokenizer, err)
	}
	switch strings.ToLower(doc.Type) {
	case "bytelevel":
		pt := byteLevelPreTokenizer{addPrefixSpace: doc.AddPrefixSpace}
		if doc.UseRegex {
			re, err := compileRegex(gpt2ByteLevelPattern)
			if err != nil {
				return nil, err
			}
			pt.re = re
		}
		return pt, nil
	case "split":
		pattern := doc.Pattern.Regex
		if pattern == "" && doc.Pattern.String != "" {
			pattern = regexp2.Escape(doc.Pattern.String)
		}
		if pattern == "" {
			return nil, fmt.Errorf("%w: Split pre_tokenizer has no pattern", ErrInvalidTokenizer)
		}
		re, err := compileRegex(pattern)
		if err != nil {
			return nil, err
		}
		return splitPreTokenizer{
			re:       re,
			behavior: normalizeBehavior(doc.Behavior),
			invert:   doc.Invert,
		}, nil
	case "sequence":
		parts := make([]preTokenizer, 0, len(doc.Pretokenizers))
		for i, rawPart := range doc.Pretokenizers {
			part, err := parsePreTokenizer(rawPart)
			if err != nil {
				return nil, fmt.Errorf("%w (Sequence[%d])", err, i)
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 {
			return identityPreTokenizer{}, nil
		}
		return sequencePreTokenizer{parts: parts}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported pre_tokenizer type %q", ErrInvalidTokenizer, doc.Type)
	}
}

// compileRegex compiles a Rust-regex-style HF pattern with regexp2, which
// supports the lookahead and inline flag constructs Go's regexp does not.
func compileRegex(pattern string) (*regexp2.Regexp, error) {
	re, err := regexp2.Compile(pattern, regexp2.None)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid pre_tokenizer regex %q: %v", ErrInvalidTokenizer, pattern, err)
	}
	re.MatchTimeout = regexTimeout
	return re, nil
}

func normalizeBehavior(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "removed":
		return "removed"
	case "mergedwithnext":
		return "mergedwithnext"
	case "contiguous":
		return "contiguous"
	default:
		return "isolated"
	}
}

// identityPreTokenizer performs no splitting.
type identityPreTokenizer struct{}

func (identityPreTokenizer) preTokenize(text string) ([]string, error) {
	if text == "" {
		return nil, nil
	}
	return []string{text}, nil
}
func (identityPreTokenizer) usesByteLevel() bool { return false }

// sequencePreTokenizer applies each component to every segment produced by the
// previous one, mirroring HF's Sequence pre-tokenizer.
type sequencePreTokenizer struct {
	parts []preTokenizer
}

func (s sequencePreTokenizer) preTokenize(text string) ([]string, error) {
	if text == "" {
		return nil, nil
	}
	pieces := []string{text}
	for _, part := range s.parts {
		next := make([]string, 0, len(pieces))
		for _, piece := range pieces {
			if piece == "" {
				continue
			}
			out, err := part.preTokenize(piece)
			if err != nil {
				return nil, err
			}
			next = append(next, out...)
		}
		pieces = next
		if len(pieces) == 0 {
			break
		}
	}
	return pieces, nil
}

func (s sequencePreTokenizer) usesByteLevel() bool {
	for _, part := range s.parts {
		if part.usesByteLevel() {
			return true
		}
	}
	return false
}

// byteLevelPreTokenizer maps bytes to the byte-level alphabet in the BPE step
// and optionally applies the GPT-2 split regex first.
type byteLevelPreTokenizer struct {
	re             *regexp2.Regexp
	addPrefixSpace bool
}

func (b byteLevelPreTokenizer) preTokenize(text string) ([]string, error) {
	if text == "" {
		return nil, nil
	}
	if b.addPrefixSpace && !strings.HasPrefix(text, " ") {
		text = " " + text
	}
	if b.re == nil {
		return []string{text}, nil
	}
	return splitByRegex(b.re, text, "isolated", false)
}
func (byteLevelPreTokenizer) usesByteLevel() bool { return true }

// splitPreTokenizer implements HF's Split component.
type splitPreTokenizer struct {
	re       *regexp2.Regexp
	behavior string
	invert   bool
}

func (s splitPreTokenizer) preTokenize(text string) ([]string, error) {
	if text == "" {
		return nil, nil
	}
	return splitByRegex(s.re, text, s.behavior, s.invert)
}
func (splitPreTokenizer) usesByteLevel() bool { return false }

type runeSpan struct {
	start int
	end   int
}

// splitByRegex applies an HF Split behavior to text. Matches are found with
// regexp2; text between matches becomes its own segment so that characters the
// pattern does not cover are still encoded.
func splitByRegex(re *regexp2.Regexp, text, behavior string, invert bool) ([]string, error) {
	runes := []rune(text)
	spans, err := findSpans(re, runes)
	if err != nil {
		return nil, err
	}
	if invert {
		spans = complementSpans(spans, len(runes))
	}

	var pieces []string
	appendPiece := func(start, end int) {
		if end > start {
			pieces = append(pieces, string(runes[start:end]))
		}
	}

	switch behavior {
	case "removed":
		last := 0
		for _, s := range spans {
			appendPiece(last, s.start)
			last = s.end
		}
		appendPiece(last, len(runes))
	case "mergedwithnext":
		last := 0
		for i, s := range spans {
			appendPiece(last, s.start)
			end := len(runes)
			if i+1 < len(spans) {
				end = spans[i+1].start
			}
			appendPiece(s.start, end)
			last = end
		}
		appendPiece(last, len(runes))
	case "contiguous":
		// Contiguous merges adjacent matches (matches with no gap between
		// them) into one segment; gaps remain separate segments.
		last := 0
		for i := 0; i < len(spans); {
			s := spans[i]
			appendPiece(last, s.start)
			end := s.end
			for i+1 < len(spans) && spans[i+1].start == end {
				i++
				end = spans[i].end
			}
			appendPiece(s.start, end)
			last = end
			i++
		}
		appendPiece(last, len(runes))
	default: // isolated
		last := 0
		for _, s := range spans {
			appendPiece(last, s.start)
			appendPiece(s.start, s.end)
			last = s.end
		}
		appendPiece(last, len(runes))
	}
	return pieces, nil
}

func findSpans(re *regexp2.Regexp, runes []rune) ([]runeSpan, error) {
	var spans []runeSpan
	lastIndex := -1
	m, err := re.FindRunesMatch(runes)
	for m != nil {
		if m.Length == 0 && m.Index == lastIndex {
			break // defensive: a zero-width match did not advance
		}
		lastIndex = m.Index
		if m.Length > 0 {
			spans = append(spans, runeSpan{start: m.Index, end: m.Index + m.Length})
		}
		if m.Index+m.Length >= len(runes) {
			break
		}
		m, err = re.FindNextMatch(m)
		if err != nil {
			return nil, fmt.Errorf("hf: pre_tokenizer regex: %w", err)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("hf: pre_tokenizer regex: %w", err)
	}
	return spans, nil
}

func complementSpans(spans []runeSpan, n int) []runeSpan {
	out := make([]runeSpan, 0, len(spans)+1)
	pos := 0
	for _, s := range spans {
		if s.start > pos {
			out = append(out, runeSpan{start: pos, end: s.start})
		}
		if s.end > pos {
			pos = s.end
		}
	}
	if pos < n {
		out = append(out, runeSpan{start: pos, end: n})
	}
	return out
}
