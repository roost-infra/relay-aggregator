// Package hf implements HuggingFace tokenizer.json token counting for the
// DeepSeek, Qwen and GLM model families.
//
// It is the HF family counter of the tokenizer unification plan (§4.2). The
// implementation is a self-contained pure-Go byte-level BPE encoder: it parses
// the model's vocab and merges, applies the normalizer and pre-tokenizer from
// tokenizer.json, maps UTF-8 bytes through the GPT-2 byte-to-unicode alphabet,
// and returns the number of BPE tokens. No cgo, Rust, Python or network access
// is needed at runtime; the three tokenizer.json files used in production are
// embedded with go:embed under models/.
//
// Counts are for plain user text: no BOS/EOS or other special tokens are added,
// and literal occurrences of special-token strings are encoded as ordinary text
// (special-token recognition is intentionally out of scope; user content is not
// allowed to inject control tokens). Empty text counts as 0. Unknown models
// return ErrUnsupportedModel and oversized input returns ErrTextTooLarge so the
// registry can fall back to its calibrated heuristic instead of spending
// unbounded CPU.
//
// Model routing is by case-insensitive prefix:
//
//	deepseek* -> models/deepseek/tokenizer.json
//	qwen*     -> models/qwen/tokenizer.json
//	glm*      -> models/glm/tokenizer.json
//
// New loads the embedded files. NewWithModels overrides individual families
// with a tokenizer.json path (keys are family names or model prefixes; unknown
// keys are ignored), which is how tests inject synthetic fixtures. Tokenizers
// are parsed lazily on the first Count for a family, retried on failure, and
// cached in a concurrency-safe slot. See README.md and models/README.md for
// sources, licenses and update instructions.
package hf

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// Sentinels returned by Count. Callers should treat all of them as "fall back
// to the next counter"; they are exported so the registry can classify errors.
var (
	// ErrUnsupportedModel means the model prefix is not deepseek, qwen or glm.
	ErrUnsupportedModel = errors.New("hf: unsupported model")
	// ErrTextTooLarge means the text exceeds DefaultMaxTextBytes.
	ErrTextTooLarge = errors.New("hf: text too large")
	// ErrInvalidTokenizer means the tokenizer.json is malformed or uses an
	// unsupported component/model type.
	ErrInvalidTokenizer = errors.New("hf: invalid tokenizer.json")
)

// Family names used by the embedded model set and the override map.
const (
	FamilyDeepSeek = "deepseek"
	FamilyQwen     = "qwen"
	FamilyGLM      = "glm"
)

// DefaultMaxTextBytes bounds a single Count call. Real prompts are far below
// this; the limit exists so a hostile or buggy caller cannot make the BPE
// encoder allocate/merge for hundreds of megabytes. 8 MiB is roughly 2M CJK
// characters (well beyond a 1M-token context).
const DefaultMaxTextBytes = 8 << 20

// Source and Confidence are aliases for the shared tokenize result types, so a
// *Tokenizer satisfies tokenize/registry's FamilyCounter without an adapter
// (the root tokenize package deliberately does not import family packages).
type Source = tokenize.Source

// SourceHF is the source value reported by Tokenizer.Source.
const SourceHF = tokenize.SourceHF

// Confidence is the plan's confidence ladder.
type Confidence = tokenize.Confidence

// Confidence levels, ordered from least to most trustworthy.
const (
	ConfidenceUnknown = tokenize.ConfidenceUnknown
	ConfidenceLow     = tokenize.ConfidenceLow
	ConfidenceMedium  = tokenize.ConfidenceMedium
	ConfidenceHigh    = tokenize.ConfidenceHigh
)

// Counter is the minimal text-count contract this tokenizer satisfies. The
// registry consumes the narrower FamilyCounter interface (CountText plus
// Source/Confidence), so this local copy documents the core operation without
// constraining callers that only need a count.
type Counter interface {
	Count(ctx context.Context, model, text string) (int64, error)
}

var _ Counter = (*Tokenizer)(nil)

// Tokenizer counts text with the embedded HF tokenizers. The zero value uses
// the embedded model set; New/NewWithModels are the conventional constructors.
//
// A Tokenizer is safe for concurrent use. Tokenizer files are parsed lazily per
// family, so constructing one does not pay the ~39 MB JSON parse cost until a
// family is actually used.
type Tokenizer struct {
	files map[string]string // family -> tokenizer.json override path

	mu    sync.Mutex // guards slots
	slots map[string]*tokenizerSlot

	maxTextBytes int // 0 means DefaultMaxTextBytes
}

// tokenizerSlot lazily loads one family. A per-slot mutex allows two families to
// parse concurrently, and a failed parse is not cached so a fixed/replaced file
// is picked up on the next call.
type tokenizerSlot struct {
	mu  sync.Mutex
	tok *tokenizer
}

// New returns a Tokenizer backed by the embedded DeepSeek/Qwen/GLM files.
func New() *Tokenizer {
	return &Tokenizer{
		files: make(map[string]string, 3),
		slots: make(map[string]*tokenizerSlot, 3),
	}
}

// NewWithModels returns a Tokenizer whose per-family file overrides take
// precedence over the embedded files. Keys are family names ("deepseek",
// "qwen", "glm") or model prefixes that route to a family (for example
// "deepseek-v3" or "Qwen3-8B"). If several keys route to the same family, the
// canonical family name wins; otherwise the lexicographically smallest key is
// used, so the result does not depend on Go's map iteration order. Unknown keys
// are ignored. An empty or nil map behaves like New. Later mutation of models
// has no effect because the map is copied.
//
// Files are read lazily on first use; a missing or malformed path surfaces as a
// Count error so the registry can fall back.
func NewWithModels(models map[string]string) *Tokenizer {
	t := New()
	type override struct {
		key       string
		path      string
		canonical bool
	}
	byFamily := make(map[string][]override, 3)
	for key, path := range models {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		family, ok := ModelFamily(key)
		if !ok {
			continue
		}
		normalized := strings.ToLower(strings.TrimSpace(key))
		byFamily[family] = append(byFamily[family], override{
			key:       normalized,
			path:      path,
			canonical: normalized == family,
		})
	}
	for family, overrides := range byFamily {
		sort.Slice(overrides, func(i, j int) bool {
			if overrides[i].canonical != overrides[j].canonical {
				return overrides[i].canonical
			}
			return overrides[i].key < overrides[j].key
		})
		t.files[family] = overrides[0].path
	}
	return t
}

// ModelFamily maps a model id to the embedded tokenizer family. Matching is
// case-insensitive and by prefix: deepseek*, qwen*, glm*.
func ModelFamily(model string) (string, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, FamilyDeepSeek):
		return FamilyDeepSeek, true
	case strings.HasPrefix(m, FamilyQwen):
		return FamilyQwen, true
	case strings.HasPrefix(m, FamilyGLM):
		return FamilyGLM, true
	default:
		return "", false
	}
}

// Families returns the families this Tokenizer can serve.
func (t *Tokenizer) Families() []string {
	return []string{FamilyDeepSeek, FamilyQwen, FamilyGLM}
}

// Source reports the counter family: "hf".
func (t *Tokenizer) Source() Source { return SourceHF }

// Confidence reports ConfidenceMedium: the tokenizer is exact for the family's
// tokenizer.json, but the upstream backend may use a slightly different
// revision, and structural request overhead is added by the registry. The plan
// assigns Medium to HF families; billing calibration handles the remainder.
func (t *Tokenizer) Confidence() Confidence { return ConfidenceMedium }

// ConfidenceFor reports the confidence for model, or ErrUnsupportedModel.
func (t *Tokenizer) ConfidenceFor(model string) (Confidence, error) {
	if _, ok := ModelFamily(model); !ok {
		return ConfidenceUnknown, fmt.Errorf("%w: %q", ErrUnsupportedModel, model)
	}
	return ConfidenceMedium, nil
}

// MaxTextBytes reports the per-call input limit.
func (t *Tokenizer) MaxTextBytes() int {
	if t == nil || t.maxTextBytes <= 0 {
		return DefaultMaxTextBytes
	}
	return t.maxTextBytes
}

// Count returns the number of ordinary tokens in text for model.
//
// Empty text is 0. Unknown models return ErrUnsupportedModel. Input larger than
// DefaultMaxTextBytes returns ErrTextTooLarge. A context cancellation is
// observed before work and periodically while encoding long text. Panics from
// exotic input or a corrupted tokenizer are recovered and returned as errors so
// the gateway never crashes on a count.
func (t *Tokenizer) Count(ctx context.Context, model, text string) (n int64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if t == nil {
		return 0, errors.New("hf: nil tokenizer")
	}

	family, ok := ModelFamily(model)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnsupportedModel, model)
	}
	if text == "" {
		return 0, nil
	}
	if limit := t.MaxTextBytes(); len(text) > limit {
		return 0, fmt.Errorf("%w: model %q text is %d bytes (limit %d)", ErrTextTooLarge, model, len(text), limit)
	}

	defer func() {
		if r := recover(); r != nil {
			n, err = 0, fmt.Errorf("hf: panic while counting model %q: %v", model, r)
		}
	}()

	tok, err := t.tokenizerFor(family)
	if err != nil {
		return 0, err
	}
	n, err = tok.count(ctx, text)
	if err != nil {
		return 0, fmt.Errorf("hf: count model %q: %w", model, err)
	}
	return n, nil
}

// CountModel is an alias for Count, provided for interfaces that name the
// operation CountModel.
func (t *Tokenizer) CountModel(ctx context.Context, model, text string) (int64, error) {
	return t.Count(ctx, model, text)
}

// CountText is an alias for Count, provided for tokenize/registry's
// FamilyCounter interface.
func (t *Tokenizer) CountText(ctx context.Context, model, text string) (int64, error) {
	return t.Count(ctx, model, text)
}

// tokenizerFor returns the lazily parsed tokenizer for family.
func (t *Tokenizer) tokenizerFor(family string) (*tokenizer, error) {
	t.mu.Lock()
	if t.slots == nil {
		t.slots = make(map[string]*tokenizerSlot, 3)
	}
	slot := t.slots[family]
	if slot == nil {
		slot = &tokenizerSlot{}
		t.slots[family] = slot
	}
	t.mu.Unlock()

	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.tok != nil {
		return slot.tok, nil
	}

	data, err := t.sourceFor(family)
	if err != nil {
		return nil, err
	}
	tok, err := parseTokenizer(data)
	if err != nil {
		return nil, fmt.Errorf("hf: family %q: %w", family, err)
	}
	slot.tok = tok
	return tok, nil
}

// sourceFor returns the tokenizer.json bytes for family: an override file when
// configured, otherwise the embedded copy.
func (t *Tokenizer) sourceFor(family string) ([]byte, error) {
	if path, ok := t.files[family]; ok && strings.TrimSpace(path) != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("hf: read %s tokenizer %q: %w", family, path, err)
		}
		return data, nil
	}
	data, ok := embeddedModels[family]
	if !ok {
		return nil, fmt.Errorf("%w: family %q", ErrUnsupportedModel, family)
	}
	return data, nil
}
