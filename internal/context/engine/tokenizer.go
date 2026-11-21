package engine

import (
	"context"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// BillingFallbackTokenizerLowConfidence is the BillingFallback reason recorded
// when the tokenizer registry cannot vouch for its estimate and settlement
// therefore charges the compressed upstream usage instead of the original
// estimate.
const BillingFallbackTokenizerLowConfidence = "tokenizer_low_confidence"

// Tokenizer is the engine-local view of the tokenizer registry.
//
// It is deliberately an interface declared here instead of importing
// internal/context/tokenize/registry: the engine must stay usable (and testable)
// without the registry, its calibration store or its model-file dependencies,
// and a fake can be injected in tests. *registry.Registry satisfies this
// interface structurally, so the composition root can pass it directly.
//
// Implementations must be safe for concurrent use.
type Tokenizer interface {
	// CountMessages counts a whole transcript, including the per-message and
	// per-request structural overhead and any calibration factor. Callers must
	// not add the same overhead a second time.
	CountMessages(ctx context.Context, model string, msgs []core.Message) (tokenize.CountResult, error)
	// CountText counts one text (system prompt, serialized tools, ...). It does
	// not add message/request overhead.
	CountText(ctx context.Context, model, text string) (tokenize.CountResult, error)
	// ObserveActual feeds one completed, uncompressed request into calibration.
	// provider may be empty so the registry can infer it from model.
	ObserveActual(provider, model, protocol string, estimated, actual int64)
	// Factor returns the calibration factor for the (provider, model, protocol)
	// key; 1.0 means none.
	Factor(provider, model, protocol string) float64
	// Samples returns the number of calibration observations for the key.
	Samples(provider, model, protocol string) int64
	// ConfidenceResult applies the billing-degradation policy and reports
	// whether billing must fall back to the compressed meter.
	ConfidenceResult(base tokenize.Confidence, factor float64, samples int64, estimated, actual int64) (tokenize.Confidence, bool)
}

// fallbackTokenizer is the default Tokenizer used when Deps.Tokenizer is nil.
//
// It preserves the engine's historical behaviour exactly: the dependency-free
// heuristic counter with the default CJK weight, its per-message overhead and
// no calibration factor. ObserveActual is a no-op and ConfidenceResult never
// forces the compressed meter, so a programmatic Engine or an existing test
// keeps its previous accounting. Production wiring injects a
// *registry.Registry instead, which adds model-family routing, calibration and
// the low-confidence degradation policy.
type fallbackTokenizer struct {
	counter tokenize.Counter
}

func newFallbackTokenizer() *fallbackTokenizer {
	return &fallbackTokenizer{
		counter: tokenize.NewCachedCounter(tokenize.NewFallbackCounter(), 4096),
	}
}

func (t *fallbackTokenizer) CountMessages(_ context.Context, model string, msgs []core.Message) (tokenize.CountResult, error) {
	n, err := t.counter.CountMessages(msgs, model)
	if err != nil {
		return tokenize.CountResult{}, err
	}
	return tokenize.CountResult{
		Tokens:     n,
		Confidence: tokenize.ConfidenceLow,
		Source:     tokenize.SourceFallback,
		Factor:     1,
	}, nil
}

func (t *fallbackTokenizer) CountText(_ context.Context, model, text string) (tokenize.CountResult, error) {
	n, err := t.counter.Count(text, model)
	if err != nil {
		return tokenize.CountResult{}, err
	}
	return tokenize.CountResult{
		Tokens:     n,
		Confidence: tokenize.ConfidenceLow,
		Source:     tokenize.SourceFallback,
		Factor:     1,
	}, nil
}

// ObserveActual is a no-op: the default tokenizer has no calibration store.
func (t *fallbackTokenizer) ObserveActual(string, string, string, int64, int64) {}

// Factor returns 1: no calibration is applied by the default tokenizer.
func (t *fallbackTokenizer) Factor(string, string, string) float64 { return 1 }

// Samples returns 0: the default tokenizer never records observations.
func (t *fallbackTokenizer) Samples(string, string, string) int64 { return 0 }

// ConfidenceResult never forces the compressed meter for the default
// tokenizer, so an injected-free engine keeps its existing billing behaviour.
func (t *fallbackTokenizer) ConfidenceResult(base tokenize.Confidence, _ float64, _ int64, _ int64, _ int64) (tokenize.Confidence, bool) {
	return base, false
}

// calibrationProtocol maps the engine's protocol identifier onto the
// provider-facing protocol label used as the calibration key (chat / messages /
// responses), matching the tokenizer unification plan §2.2.
func calibrationProtocol(p core.Protocol) string {
	switch p {
	case core.ProtocolAnthropic:
		return "messages"
	case core.ProtocolOpenAIResponses:
		return "responses"
	default:
		return "chat"
	}
}
