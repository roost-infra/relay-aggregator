package tokenize

import (
	"context"
	"math"
	"unicode"
	"unicode/utf8"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Heuristic defaults. ASCII/other text is charged four bytes per token, exactly
// like the gateway's reservation estimator (internal/gateway/request.go).
// Structural overhead is four tokens per message and three tokens per request.
const (
	DefaultBytesPerToken   = 4
	DefaultMessageOverhead = 4
	DefaultRequestOverhead = 3
	// DefaultCJKWeight is deliberately below one token per CJK rune. Claude-class
	// tokenizers average roughly 0.6-0.7 tokens per Han character; one token per
	// character overcounted real traffic by ~68% (plan §1), which must never
	// happen again on the billing path.
	DefaultCJKWeight = 0.7
	// maxCJKWeight caps the configurable weight so a typo cannot silently turn
	// the fallback into an absurd overcounter.
	maxCJKWeight = 4.0
)

// FallbackOption customises a FallbackCounter.
type FallbackOption func(*fallbackOptions)

type fallbackOptions struct {
	bytesPerToken   int
	messageOverhead int64
	requestOverhead int64
	cjkWeight       float64
}

// WithBytesPerToken changes the non-CJK bytes-per-token divisor (minimum 1).
func WithBytesPerToken(n int) FallbackOption {
	return func(o *fallbackOptions) {
		if n > 0 {
			o.bytesPerToken = n
		}
	}
}

// WithMessageOverhead changes the structural tokens added per message.
func WithMessageOverhead(n int64) FallbackOption {
	return func(o *fallbackOptions) {
		if n >= 0 {
			o.messageOverhead = n
		}
	}
}

// WithRequestOverhead changes the structural tokens added once per
// CountMessages call.
func WithRequestOverhead(n int64) FallbackOption {
	return func(o *fallbackOptions) {
		if n >= 0 {
			o.requestOverhead = n
		}
	}
}

// WithCJKWeight sets the tokens charged per East Asian wide rune. The default is
// DefaultCJKWeight (0.7). Values outside [0, maxCJKWeight] are clamped; NaN is
// ignored so a bad config value can never poison counts.
func WithCJKWeight(weight float64) FallbackOption {
	return func(o *fallbackOptions) {
		if math.IsNaN(weight) || math.IsInf(weight, 0) {
			return
		}
		if weight < 0 {
			weight = 0
		}
		if weight > maxCJKWeight {
			weight = maxCJKWeight
		}
		o.cjkWeight = weight
	}
}

// FallbackCounter is the dependency-free Counter. It is safe for concurrent use
// (it has no mutable state after construction).
//
// Count charges CJK runes at cjkWeight each (rounded to the nearest token) and
// every other rune at UTF-8 bytes/4 (rounded up), then floors non-empty text at
// one token. Rounding to nearest keeps the estimator unbiased instead of
// systematically rounding every CJK payload up.
//
// CountMessages adds the per-message and per-request structural overhead.
type FallbackCounter struct {
	bytesPerToken   int
	messageOverhead int64
	requestOverhead int64
	cjkWeight       float64
}

var (
	_ Counter      = (*FallbackCounter)(nil)
	_ ModelCounter = (*FallbackCounter)(nil)
)

// NewFallbackCounter returns a heuristic counter with the default weights.
func NewFallbackCounter(opts ...FallbackOption) *FallbackCounter {
	o := fallbackOptions{
		bytesPerToken:   DefaultBytesPerToken,
		messageOverhead: DefaultMessageOverhead,
		requestOverhead: DefaultRequestOverhead,
		cjkWeight:       DefaultCJKWeight,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &FallbackCounter{
		bytesPerToken:   o.bytesPerToken,
		messageOverhead: o.messageOverhead,
		requestOverhead: o.requestOverhead,
		cjkWeight:       o.cjkWeight,
	}
}

// CJKWeight returns the configured per-rune CJK weight.
func (c *FallbackCounter) CJKWeight() float64 {
	if c == nil {
		return DefaultCJKWeight
	}
	return c.cjkWeight
}

// BytesPerToken returns the non-CJK bytes-per-token divisor.
func (c *FallbackCounter) BytesPerToken() int {
	if c == nil {
		return DefaultBytesPerToken
	}
	return c.bytesPerToken
}

// MessageOverhead returns the structural tokens added per message.
func (c *FallbackCounter) MessageOverhead() int64 {
	if c == nil {
		return DefaultMessageOverhead
	}
	return c.messageOverhead
}

// RequestOverhead returns the structural tokens added once per transcript.
func (c *FallbackCounter) RequestOverhead() int64 {
	if c == nil {
		return DefaultRequestOverhead
	}
	return c.requestOverhead
}

// Count returns the estimated token count of text.
func (c *FallbackCounter) Count(text, _ string) (int64, error) {
	if text == "" {
		return 0, nil
	}
	weight := c.CJKWeight()
	bytesPerToken := int64(c.BytesPerToken())
	if bytesPerToken < 1 {
		bytesPerToken = 1
	}
	var cjkRunes, otherBytes int64
	for _, r := range text {
		if isWideRune(r) {
			cjkRunes++
			continue
		}
		otherBytes += int64(utf8.RuneLen(r))
	}
	otherTokens := (otherBytes + bytesPerToken - 1) / bytesPerToken
	cjkTokens := int64(math.Round(float64(cjkRunes) * weight))
	tokens := otherTokens + cjkTokens
	if tokens < 1 {
		tokens = 1
	}
	return tokens, nil
}

// CountModel implements ModelCounter.
func (c *FallbackCounter) CountModel(_ context.Context, model, text string) (int64, error) {
	return c.Count(text, model)
}

// CountText is the family-counter view of Count; it is what the registry calls.
func (c *FallbackCounter) CountText(_ context.Context, model, text string) (int64, error) {
	return c.Count(text, model)
}

// Source implements the registry family-counter contract.
func (c *FallbackCounter) Source() Source { return SourceFallback }

// Confidence implements the registry family-counter contract.
func (c *FallbackCounter) Confidence() Confidence { return ConfidenceLow }

// CountResult returns the fallback estimate tagged as low-confidence heuristic
// output. The registry applies any calibration factor on top.
func (c *FallbackCounter) CountResult(text, model string) CountResult {
	n, err := c.Count(text, model)
	if err != nil {
		n = 0
	}
	return CountResult{Tokens: n, Confidence: ConfidenceLow, Source: SourceFallback, Factor: 1}
}

// FallbackCount is a package-level convenience for ad-hoc estimates. It uses the
// default heuristic weights.
func FallbackCount(text, model string) CountResult {
	return NewFallbackCounter().CountResult(text, model)
}

// CountMessages estimates a whole transcript: request overhead, then each
// message's content plus its per-message overhead. Role, tool name and content
// type are treated as part of the per-message overhead; the caller's raw text
// is what dominates.
func (c *FallbackCounter) CountMessages(msgs []core.Message, model string) (int64, error) {
	total := c.RequestOverhead()
	for _, m := range msgs {
		n, err := c.Count(m.Text, model)
		if err != nil {
			return 0, err
		}
		total += n + c.MessageOverhead()
	}
	if total < 0 {
		return 0, nil
	}
	return total, nil
}

// isWideRune reports whether r is an East Asian character whose token cost
// tracks the rune count instead of bytes/4.
func isWideRune(r rune) bool {
	if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
		return true
	}
	switch {
	case r >= 0x3000 && r <= 0x303F: // CJK symbols and punctuation
		return true
	case r >= 0x3200 && r <= 0x32FF: // enclosed CJK
		return true
	case r >= 0xFF00 && r <= 0xFFEF: // half-width and full-width forms
		return true
	}
	return false
}
