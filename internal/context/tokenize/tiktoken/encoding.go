package tiktoken

import (
	"sort"
	"strings"
)

// Encoding names supported by tiktoken-go and used by the OpenAI model
// families. They are the exact strings accepted by tiktoken.GetEncoding.
const (
	// EncodingO200KBase is used by the gpt-6/gpt-5/gpt-4o/gpt-4.1/o-series
	// families.
	EncodingO200KBase = "o200k_base"
	// EncodingCL100KBase is used by the gpt-4/gpt-3.5/text-embedding-3
	// families.
	EncodingCL100KBase = "cl100k_base"
)

// encodingPrefix describes "models starting with prefix use encoding".
// A prefix also matches the exact model name.
type encodingPrefix struct {
	prefix   string
	encoding string
}

// o200kPrefixes must be consulted before cl100kPrefixes: "gpt-4.1" and
// "gpt-4o" both start with "gpt-4", which is a cl100k family.
var o200kPrefixes = []string{
	"gpt-6",
	"gpt-5",
	"gpt-4o",
	"gpt-4.1",
	"chatgpt-4o",
	"o1",
	"o3",
	"o4",
}

var cl100kPrefixes = []string{
	"gpt-4",
	"gpt-3.5",
	"text-embedding-3",
}

// defaultEncodingFor maps a model name to its encoding using the static
// families from the tokenizer unification plan (§4.1). The model name is
// matched case-insensitively. An unknown model reports ok=false so callers can
// fall back to the heuristic counter.
func defaultEncodingFor(model string) (string, bool) {
	m := normalizeModel(model)
	if m == "" {
		return "", false
	}
	// Newer, larger-vocabulary families first.
	for _, p := range o200kPrefixes {
		if matchPrefix(m, p) {
			return EncodingO200KBase, true
		}
	}
	for _, p := range cl100kPrefixes {
		if matchPrefix(m, p) {
			return EncodingCL100KBase, true
		}
	}
	// davinci-002 is an exact model id (the cl100k_base completion-era model).
	if m == "davinci-002" {
		return EncodingCL100KBase, true
	}
	return "", false
}

// EncodingFor reports the default encoding for model without considering any
// per-tokenizer override map. It is the package-level counterpart to
// (*Tokenizer).EncodingFor.
func EncodingFor(model string) (string, bool) {
	return defaultEncodingFor(model)
}

// normalizeModel lowercases and trims a model id. Model ids are ASCII in
// practice; ToLower is safe for UTF-8 anyway.
func normalizeModel(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

// matchPrefix reports whether model begins with prefix at a token boundary.
// The boundary requirement keeps "o1" from matching "o100" and "gpt-4" from
// being reported for a hypothetical unrelated "gpt-4x" model. Dots appear in
// versioned ids (gpt-4.1, gpt-5.1) and are accepted as boundaries.
func matchPrefix(model, prefix string) bool {
	if !strings.HasPrefix(model, prefix) {
		return false
	}
	if len(model) == len(prefix) {
		return true
	}
	switch model[len(prefix)] {
	case '-', '.', ':', '/', '@':
		return true
	}
	return false
}

// overrideLookup resolves an override map entry. Keys are exact model ids or
// prefix patterns ending in "*". Exact matches win over prefix patterns, and
// the longest prefix wins, so the result does not depend on map iteration
// order.
type overrideLookup struct {
	exact    map[string]string
	prefixes []encodingPrefix // sorted longest-first
}

func newOverrideLookup(overrides map[string]string) overrideLookup {
	o := overrideLookup{exact: make(map[string]string, len(overrides))}
	for rawKey, rawEncoding := range overrides {
		key := normalizeModel(rawKey)
		encoding := strings.TrimSpace(rawEncoding)
		if key == "" || encoding == "" {
			continue
		}
		if strings.HasSuffix(key, "*") {
			prefix := strings.TrimSuffix(key, "*")
			if prefix == "" {
				continue
			}
			o.prefixes = append(o.prefixes, encodingPrefix{prefix: prefix, encoding: encoding})
			continue
		}
		o.exact[key] = encoding
	}
	sort.Slice(o.prefixes, func(i, j int) bool {
		if len(o.prefixes[i].prefix) != len(o.prefixes[j].prefix) {
			return len(o.prefixes[i].prefix) > len(o.prefixes[j].prefix)
		}
		return o.prefixes[i].prefix < o.prefixes[j].prefix
	})
	return o
}

// encodingFor resolves model against overrides, then the built-in families.
func (o *overrideLookup) encodingFor(model string) (string, bool) {
	m := normalizeModel(model)
	if m == "" {
		return "", false
	}
	if enc, ok := o.exact[m]; ok {
		return enc, true
	}
	for _, p := range o.prefixes {
		if strings.HasPrefix(m, p.prefix) {
			return p.encoding, true
		}
	}
	return defaultEncodingFor(m)
}
