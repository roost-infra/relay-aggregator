// Package tiktoken implements exact token counting for OpenAI-family models
// with github.com/pkoukk/tiktoken-go.
//
// It is the OpenAI Family Counter of the tokenizer unification plan (§4.1):
// models are mapped to the o200k_base or cl100k_base BPE encoding, the text is
// encoded and the token slice length is returned. Counts are exact for plain
// text, never treat special-token spellings (<|im_start|>, <|endoftext|>, ...)
// as specials (they are encoded as ordinary text, which is what the caller's
// prompt should be charged for), and memoise one encoding object per encoding
// name.
//
// Unknown models return ErrUnsupportedModel so the registry can fall back to
// the heuristic/calibrated counter. The zero value works and uses the built-in
// mapping; New or NewWithEncoding are the conventional constructors. All
// methods are safe for concurrent use.
//
// The tiktoken-go encoding files are fetched from OpenAI's public blob storage
// on first use and cached on disk (see the package README); a load failure is
// returned as an error so callers can fall back rather than fail a request.
package tiktoken

import (
	"context"
	"errors"
	"fmt"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
	"sync"

	tk "github.com/pkoukk/tiktoken-go"
)

// ErrUnsupportedModel is returned by Count for a model with no encoding
// mapping. Callers should treat it as "fall back to the next counter".
var ErrUnsupportedModel = errors.New("tiktoken: unsupported model")

// Source identifies this counter in registry results and metrics.
type Source = tokenize.Source

// SourceTikToken is the source value reported by Tokenizer.Source.
const SourceTikToken = tokenize.SourceTikToken

// Confidence is the shared confidence ladder from the tokenize package.
type Confidence = tokenize.Confidence

// Confidence levels, ordered from least to most trustworthy.
const (
	ConfidenceUnknown = tokenize.ConfidenceUnknown
	ConfidenceLow     = tokenize.ConfidenceLow
	ConfidenceMedium  = tokenize.ConfidenceMedium
	ConfidenceHigh    = tokenize.ConfidenceHigh
)

// Counter is the text-count contract this tokenizer satisfies. It is
// structurally identical to the registry's Counter interface; keeping a local
// copy documents the contract and lets the package compile independently of
// the in-progress parent package.
type Counter interface {
	Count(ctx context.Context, model, text string) (int64, error)
}

var _ Counter = (*Tokenizer)(nil)

// Tokenizer counts text with tiktoken encodings. The zero value uses the
// built-in model mapping; use New or NewWithEncoding to obtain one.
type Tokenizer struct {
	overrides overrideLookup

	mu    sync.Mutex // guards slots
	slots map[string]*encodingSlot
}

// encodingSlot lazily loads one encoding. The per-slot mutex keeps two
// families from serialising on a slow first download while still allowing a
// failed load to be retried on the next call (sync.Once would poison it).
type encodingSlot struct {
	mu  sync.Mutex
	enc *tk.Tiktoken
}

// New returns a Tokenizer with the built-in OpenAI model→encoding mapping.
func New() *Tokenizer {
	return &Tokenizer{slots: make(map[string]*encodingSlot)}
}

// NewWithEncoding returns a Tokenizer whose override map takes precedence over
// the built-in mapping. Keys are exact model ids (case-insensitive) or prefix
// patterns ending in "*"; values are tiktoken encoding names such as
// EncodingO200KBase or EncodingCL100KBase. An empty or nil map behaves like
// New. The map is copied, so later mutation by the caller has no effect.
func NewWithEncoding(overrides map[string]string) *Tokenizer {
	t := New()
	t.overrides = newOverrideLookup(overrides)
	return t
}

// EncodingFor reports the encoding this tokenizer will use for model,
// considering its override map first and then the built-in families. ok is
// false for unsupported models (Count then returns ErrUnsupportedModel).
func (t *Tokenizer) EncodingFor(model string) (string, bool) {
	if t == nil {
		return "", false
	}
	return t.overrides.encodingFor(model)
}

// Source reports the counter family: "tiktoken".
func (t *Tokenizer) Source() Source { return SourceTikToken }

// Confidence reports ConfidenceHigh: BPE token counting is exact for the
// mapped OpenAI models, modulo per-message/request structural overhead that is
// added by the registry.
func (t *Tokenizer) Confidence() Confidence { return ConfidenceHigh }

// Count returns the number of ordinary tokens in text for model.
//
// Empty text is 0. An unknown model returns ErrUnsupportedModel. Special
// tokens are not counted (Encode is called with no allowed/disallowed special
// tokens), matching the plan's "special tokens are not user text" rule. Any
// panic from Encode is recovered and returned as a normal error, so the
// registry can fall back instead of crashing the gateway.
func (t *Tokenizer) Count(ctx context.Context, model, text string) (n int64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if text == "" {
		return 0, nil
	}

	defer func() {
		if r := recover(); r != nil {
			n, err = 0, fmt.Errorf("tiktoken: panic while counting model %q: %v", model, r)
		}
	}()

	encoding, ok := t.EncodingFor(model)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnsupportedModel, model)
	}
	enc, err := t.encoder(encoding)
	if err != nil {
		return 0, err
	}
	return int64(len(enc.Encode(text, nil, nil))), nil
}

// CountModel is an alias for Count, provided for interfaces that name the
// operation CountModel.
func (t *Tokenizer) CountText(ctx context.Context, model, text string) (int64, error) {
	return t.Count(ctx, model, text)
}

func (t *Tokenizer) CountModel(ctx context.Context, model, text string) (int64, error) {
	return t.Count(ctx, model, text)
}

// encoder returns the loaded encoding, loading it on first use. Only the slot
// mutex is held during a load, so a first-use download of o200k_base does not
// block cl100k_base.
func (t *Tokenizer) encoder(name string) (*tk.Tiktoken, error) {
	t.mu.Lock()
	if t.slots == nil {
		t.slots = make(map[string]*encodingSlot)
	}
	slot := t.slots[name]
	if slot == nil {
		slot = &encodingSlot{}
		t.slots[name] = slot
	}
	t.mu.Unlock()

	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.enc != nil {
		return slot.enc, nil
	}
	enc, err := tk.GetEncoding(name)
	if err != nil {
		return nil, fmt.Errorf("tiktoken: load encoding %q: %w", name, err)
	}
	if enc == nil {
		return nil, fmt.Errorf("tiktoken: load encoding %q: nil encoding", name)
	}
	slot.enc = enc
	return enc, nil
}
