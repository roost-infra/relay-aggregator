package hf

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// normalizer applies the tokenizer's normalization pipeline before
// pre-tokenization. All supported components are deterministic and immutable,
// so a tokenizer is safe for concurrent use.
type normalizer interface {
	normalize(text string) (string, error)
}

type normalizerFunc func(string) (string, error)

func (f normalizerFunc) normalize(text string) (string, error) { return f(text) }

// identityNormalizer is used when tokenizer.json has no normalizer (DeepSeek
// and GLM) or an empty Sequence.
type identityNormalizer struct{}

func (identityNormalizer) normalize(text string) (string, error) { return text, nil }

type normalizerDoc struct {
	Type        string            `json:"type"`
	Normalizers []json.RawMessage `json:"normalizers"`
	Pattern     patternDoc        `json:"pattern"`
	Content     string            `json:"content"`
	Left        *bool             `json:"left"`
	Right       *bool             `json:"right"`
}

// parseNormalizer parses the normalizer subset used by the embedded models:
// NFC/NFD/NFKC/NFKD, Lowercase, Replace, Prepend, Strip and Sequence. Unknown
// components are rejected instead of silently producing an inexact count.
func parseNormalizer(raw json.RawMessage) (normalizer, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return identityNormalizer{}, nil
	}
	var doc normalizerDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: normalizer: %v", ErrInvalidTokenizer, err)
	}
	switch strings.ToLower(doc.Type) {
	case "nfc":
		return normalizerFunc(func(s string) (string, error) { return norm.NFC.String(s), nil }), nil
	case "nfd":
		return normalizerFunc(func(s string) (string, error) { return norm.NFD.String(s), nil }), nil
	case "nfkc":
		return normalizerFunc(func(s string) (string, error) { return norm.NFKC.String(s), nil }), nil
	case "nfkd":
		return normalizerFunc(func(s string) (string, error) { return norm.NFKD.String(s), nil }), nil
	case "lowercase":
		return normalizerFunc(func(s string) (string, error) { return strings.ToLower(s), nil }), nil
	case "prepend":
		prefix := doc.Content
		return normalizerFunc(func(s string) (string, error) { return prefix + s, nil }), nil
	case "strip":
		left, right := true, true
		if doc.Left != nil {
			left = *doc.Left
		}
		if doc.Right != nil {
			right = *doc.Right
		}
		return normalizerFunc(func(s string) (string, error) {
			if left {
				s = strings.TrimLeftFunc(s, unicode.IsSpace)
			}
			if right {
				s = strings.TrimRightFunc(s, unicode.IsSpace)
			}
			return s, nil
		}), nil
	case "replace":
		return parseReplaceNormalizer(doc)
	case "sequence":
		parts := make([]normalizer, 0, len(doc.Normalizers))
		for i, rawPart := range doc.Normalizers {
			part, err := parseNormalizer(rawPart)
			if err != nil {
				return nil, fmt.Errorf("%w (Sequence[%d])", err, i)
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 {
			return identityNormalizer{}, nil
		}
		return normalizerFunc(func(s string) (string, error) {
			var err error
			for _, part := range parts {
				s, err = part.normalize(s)
				if err != nil {
					return "", err
				}
			}
			return s, nil
		}), nil
	default:
		return nil, fmt.Errorf("%w: unsupported normalizer type %q", ErrInvalidTokenizer, doc.Type)
	}
}

func parseReplaceNormalizer(doc normalizerDoc) (normalizer, error) {
	if doc.Pattern.String != "" {
		old := doc.Pattern.String
		return normalizerFunc(func(s string) (string, error) {
			return strings.ReplaceAll(s, old, doc.Content), nil
		}), nil
	}
	if doc.Pattern.Regex == "" {
		return nil, fmt.Errorf("%w: Replace normalizer has no pattern", ErrInvalidTokenizer)
	}
	re, err := compileRegex(doc.Pattern.Regex)
	if err != nil {
		return nil, err
	}
	return normalizerFunc(func(s string) (string, error) {
		out, err := re.Replace(s, doc.Content, -1, -1)
		if err != nil {
			return "", fmt.Errorf("hf: Replace normalizer: %w", err)
		}
		return out, nil
	}), nil
}
