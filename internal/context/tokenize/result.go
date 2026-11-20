package tokenize

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Confidence is the tokenizer's self-assessment for a count. It drives the
// billing degradation policy: anything below ConfidenceMedium forces the
// request to be billed as "compressed" rather than as "original".
type Confidence int

const (
	// ConfidenceUnknown means the count carries no trustworthy signal.
	ConfidenceUnknown Confidence = iota
	// ConfidenceLow means heuristic/calibrated fallback territory.
	ConfidenceLow
	// ConfidenceMedium means a model-family tokenizer or a well-sampled
	// calibration produced the count.
	ConfidenceMedium
	// ConfidenceHigh means an exact tokenizer produced the count.
	ConfidenceHigh
)

// String returns the lowercase wire name for c.
func (c Confidence) String() string {
	switch c {
	case ConfidenceLow:
		return "low"
	case ConfidenceMedium:
		return "medium"
	case ConfidenceHigh:
		return "high"
	default:
		return "unknown"
	}
}

// Valid reports whether c is one of the defined confidence levels.
func (c Confidence) Valid() bool {
	return c >= ConfidenceUnknown && c <= ConfidenceHigh
}

// MarshalJSON encodes Confidence as its lowercase name so logs and ledgers stay
// readable and stable.
func (c Confidence) MarshalJSON() ([]byte, error) {
	return json.Marshal(c.String())
}

// UnmarshalJSON accepts both the lowercase name and the numeric form. It never
// panics on malformed input; invalid values are reported as an error.
func (c *Confidence) UnmarshalJSON(data []byte) error {
	if c == nil {
		return nil
	}
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		value, ok := ParseConfidence(name)
		if !ok {
			return fmt.Errorf("tokenize: invalid confidence %q", name)
		}
		*c = value
		return nil
	}
	var number int
	if err := json.Unmarshal(data, &number); err != nil {
		return fmt.Errorf("tokenize: invalid confidence: %w", err)
	}
	value := Confidence(number)
	if !value.Valid() {
		return fmt.Errorf("tokenize: invalid confidence %d", number)
	}
	*c = value
	return nil
}

// ParseConfidence maps a wire name (case-insensitive) to a Confidence.
func ParseConfidence(name string) (Confidence, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "unknown":
		return ConfidenceUnknown, true
	case "low":
		return ConfidenceLow, true
	case "medium":
		return ConfidenceMedium, true
	case "high":
		return ConfidenceHigh, true
	default:
		return ConfidenceUnknown, false
	}
}

// Source identifies the mechanism that produced a token count.
type Source string

const (
	// SourceTikToken is an exact OpenAI tiktoken encoding.
	SourceTikToken Source = "tiktoken"
	// SourceHF is a HuggingFace tokenizer.json BPE count.
	SourceHF Source = "hf"
	// SourceProvider is an upstream provider's count API.
	SourceProvider Source = "provider"
	// SourceFallback is the dependency-free heuristic.
	SourceFallback Source = "fallback"
	// SourceCalibrated is a heuristic count to which a calibration factor was
	// applied.
	SourceCalibrated Source = "calibrated"
)

// String returns the wire name for s.
func (s Source) String() string { return string(s) }

// Valid reports whether s is one of the defined sources.
func (s Source) Valid() bool {
	switch s {
	case SourceTikToken, SourceHF, SourceProvider, SourceFallback, SourceCalibrated:
		return true
	default:
		return false
	}
}

// CountResult is a token count together with everything billing needs to decide
// whether it may be trusted.
type CountResult struct {
	// Tokens is the estimated/measured token count, after Factor is applied.
	Tokens int64 `json:"tokens"`
	// RawTokens is the uncalibrated count before Factor was applied. Calibration
	// observations must use RawTokens, never Tokens.
	RawTokens int64 `json:"raw_tokens"`
	// Confidence is the tokenizer's self-assessment.
	Confidence Confidence `json:"confidence"`
	// Source is the mechanism that produced Tokens.
	Source Source `json:"source"`
	// Factor is the calibration multiplier that was applied (1.0 means none).
	Factor float64 `json:"factor"`
}

// JSON-safe factor normalisation: NaN/Inf/zero and negative factors would make
// json.Marshal fail or produce a nonsensical ledger row.
func normalizeCountFactor(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 1
	}
	return f
}

// MarshalJSON sanitises the struct so any CountResult can be logged or
// persisted as JSON without failing on a bad factor or negative count.
func (r CountResult) MarshalJSON() ([]byte, error) {
	type wireCountResult CountResult
	safe := r
	if safe.Tokens < 0 {
		safe.Tokens = 0
	}
	safe.Factor = normalizeCountFactor(safe.Factor)
	if !safe.Confidence.Valid() {
		safe.Confidence = ConfidenceUnknown
	}
	if !safe.Source.Valid() {
		safe.Source = SourceFallback
	}
	return json.Marshal(wireCountResult(safe))
}

// UnmarshalJSON accepts the MarshalJSON shape and sanitises the same fields.
func (r *CountResult) UnmarshalJSON(data []byte) error {
	type wireCountResult CountResult
	var decoded wireCountResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*r = CountResult(decoded)
	if r.Tokens < 0 {
		r.Tokens = 0
	}
	r.Factor = normalizeCountFactor(r.Factor)
	return nil
}
