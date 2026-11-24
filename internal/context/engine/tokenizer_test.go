package engine

import (
	"context"
	"sync"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// observation is one ObserveActual call captured by fakeTokenizer.
type observation struct {
	provider  string
	model     string
	protocol  string
	estimated int64
	actual    int64
}

// fakeTokenizer is a scriptable Tokenizer. It lets the engine tests drive the
// registry contract (CountMessages/CountText/ConfidenceResult/ObserveActual)
// without any tokenizer files or calibration storage.
type fakeTokenizer struct {
	mu       sync.Mutex
	messages tokenize.CountResult
	text     tokenize.CountResult
	samples  int64
	factor   float64
	force    bool

	observations []observation
}

var _ Tokenizer = (*fakeTokenizer)(nil)

func (f *fakeTokenizer) CountMessages(context.Context, string, []core.Message) (tokenize.CountResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messages, nil
}

func (f *fakeTokenizer) CountText(context.Context, string, string) (tokenize.CountResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text, nil
}

func (f *fakeTokenizer) ObserveActual(provider, model, protocol string, estimated, actual int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observations = append(f.observations, observation{
		provider: provider, model: model, protocol: protocol,
		estimated: estimated, actual: actual,
	})
}

func (f *fakeTokenizer) Factor(string, string, string) float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.factor <= 0 {
		return 1
	}
	return f.factor
}

func (f *fakeTokenizer) Samples(string, string, string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.samples
}

func (f *fakeTokenizer) ConfidenceResult(base tokenize.Confidence, _ float64, _ int64, _ int64, _ int64) (tokenize.Confidence, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return base, f.force
}

func (f *fakeTokenizer) capturedObservations() []observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]observation(nil), f.observations...)
}

func newFakeEngine(t *testing.T, fake *fakeTokenizer) *Engine {
	t.Helper()
	eng, err := New(Deps{
		Config:    testConfig(),
		Store:     newRecordingStore(),
		Tokenizer: fake,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// appliedPrepared builds a Prepared value that says compression was applied, so
// Settle can be exercised without running the tool loop.
func appliedPrepared(input int64, source tokenize.Source, confidence tokenize.Confidence, factor float64) *Prepared {
	return &Prepared{
		Protocol:            core.ProtocolOpenAIChat,
		Model:               "claude-test",
		SessionKey:          session.ResolveKey("req-tokenizer", "org-1", "hash-1", "claude-test", "sys", "user"),
		BillableInputTokens: input,
		TokenSource:         source,
		TokenConfidence:     confidence,
		TokenFactor:         factor,
		BillingMode:         BillingModeOriginal,
		Applied:             true,
	}
}

func TestSettleHighConfidenceChargesOriginal(t *testing.T) {
	fake := &fakeTokenizer{
		messages: tokenize.CountResult{Tokens: 1000, Confidence: tokenize.ConfidenceHigh, Source: tokenize.SourceTikToken, Factor: 1},
		samples:  12,
		factor:   1,
		force:    false,
	}
	eng := newFakeEngine(t, fake)
	p := appliedPrepared(1000, tokenize.SourceTikToken, tokenize.ConfidenceHigh, 1)

	info, err := eng.Settle(context.Background(), p, Usage{Input: 400, Output: 50})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.ChargeUsage.Input != 865 {
		t.Fatalf("charge input = %d, want original 1000 + buffer - 25%% savings", info.ChargeUsage.Input)
	}
	if info.BillingMode != BillingModeOriginal {
		t.Fatalf("billing mode = %q", info.BillingMode)
	}
	if info.BillingFallback != "" {
		t.Fatalf("billing fallback = %q, want empty", info.BillingFallback)
	}
	if info.TokenizerSource != tokenize.SourceTikToken || info.TokenizerConfidence != tokenize.ConfidenceHigh {
		t.Fatalf("tokenizer provenance = %s/%s", info.TokenizerSource, info.TokenizerConfidence)
	}
	if info.TokenizerFactor != 1 || info.TokenizerSamples != 12 {
		t.Fatalf("factor/samples = %v/%d", info.TokenizerFactor, info.TokenizerSamples)
	}
	if got := fake.capturedObservations(); len(got) != 0 {
		t.Fatalf("compressed request fed calibration: %+v", got)
	}
}

func TestSettleLowConfidenceChargesOriginalWithBuffer(t *testing.T) {
	fake := &fakeTokenizer{
		messages: tokenize.CountResult{Tokens: 1000, Confidence: tokenize.ConfidenceLow, Source: tokenize.SourceCalibrated, Factor: 0.65},
		samples:  2,
		factor:   0.65,
		force:    true,
	}
	eng := newFakeEngine(t, fake)
	p := appliedPrepared(1000, tokenize.SourceCalibrated, tokenize.ConfidenceLow, 0.65)

	info, err := eng.Settle(context.Background(), p, Usage{Input: 400, Output: 50})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.ChargeUsage.Input != 865 {
		t.Fatalf("charge input = %d, want original 1000 + buffer - 25%% savings", info.ChargeUsage.Input)
	}
	if info.BillingFallback != "" {
		t.Fatalf("billing fallback = %q, want empty", info.BillingFallback)
	}
	// The billable view still reports the original estimate; only the charge
	// degrades to the compressed meter.
	if info.BillableUsage.Input != 1000 {
		t.Fatalf("billable input = %d, want 1000", info.BillableUsage.Input)
	}
	if info.Compression == nil || !info.Compression.Applied {
		t.Fatalf("compression summary = %+v", info.Compression)
	}
}

func TestSettleBillingModeCompressedUnchanged(t *testing.T) {
	fake := &fakeTokenizer{
		messages: tokenize.CountResult{Tokens: 1000, Confidence: tokenize.ConfidenceLow, Source: tokenize.SourceCalibrated, Factor: 0.65},
		samples:  1,
		factor:   0.65,
		force:    true,
	}
	eng := newFakeEngine(t, fake)
	p := appliedPrepared(1000, tokenize.SourceCalibrated, tokenize.ConfidenceLow, 0.65)
	p.BillingMode = BillingModeCompressed

	info, err := eng.Settle(context.Background(), p, Usage{Input: 400, Output: 50})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.ChargeUsage.Input != 400 {
		t.Fatalf("charge input = %d, want 400", info.ChargeUsage.Input)
	}
	// billing_mode=compressed already charges upstream; there is nothing to
	// degrade and no fallback reason to record.
	if info.BillingFallback != "" {
		t.Fatalf("billing fallback = %q, want empty", info.BillingFallback)
	}
}

func TestSettleObservesActualForUncompressedRequest(t *testing.T) {
	fake := &fakeTokenizer{
		messages: tokenize.CountResult{Tokens: 900, Confidence: tokenize.ConfidenceHigh, Source: tokenize.SourceHF, Factor: 1},
		samples:  7,
		factor:   1,
	}
	eng := newFakeEngine(t, fake)
	prepared, err := prepare(t, eng, chatRequest(t, longMessages(3)), nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared == nil {
		t.Fatal("no prepared request")
	}
	if prepared.BillableInputTokens != 900 {
		t.Fatalf("billable input = %d, want the fake tokenizer count 900", prepared.BillableInputTokens)
	}

	info, err := eng.Settle(context.Background(), prepared, Usage{Input: 850, Output: 20})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.ChargeUsage.Input != 900 {
		t.Fatalf("charge input = %d, want 900", info.ChargeUsage.Input)
	}
	captured := fake.capturedObservations()
	want := observation{provider: "", model: "test-model", protocol: "chat", estimated: 900, actual: 850}
	if len(captured) != 1 || captured[0] != want {
		t.Fatalf("observations = %+v, want [%+v]", captured, want)
	}
	if info.BillingFallback != "" {
		t.Fatalf("billing fallback = %q, want empty", info.BillingFallback)
	}
}

func TestSettleDefaultTokenizerKeepsOriginalBilling(t *testing.T) {
	// No Tokenizer dependency: the engine keeps its historical heuristic and
	// must never force the compressed meter (that policy belongs to the
	// registry, which is not present).
	eng, _ := testEngine(t, testConfig())
	p := appliedPrepared(1000, tokenize.SourceFallback, tokenize.ConfidenceLow, 1)

	info, err := eng.Settle(context.Background(), p, Usage{Input: 400, Output: 50})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if info.ChargeUsage.Input != 865 {
		t.Fatalf("charge input = %d, want original 1000 + buffer - 25%% savings", info.ChargeUsage.Input)
	}
	if info.BillingFallback != "" {
		t.Fatalf("billing fallback = %q, want empty", info.BillingFallback)
	}
}

func TestCountRequestTokensDoesNotDoubleCountOverhead(t *testing.T) {
	fake := &fakeTokenizer{
		messages: tokenize.CountResult{Tokens: 100, Confidence: tokenize.ConfidenceHigh, Source: tokenize.SourceTikToken, Factor: 1},
		text:     tokenize.CountResult{Tokens: 50, Confidence: tokenize.ConfidenceMedium, Source: tokenize.SourceHF, Factor: 1},
	}
	eng := newFakeEngine(t, fake)
	req := &wire.Request{
		Model:    "test-model",
		System:   "system prompt",
		Messages: []core.Message{{Role: "user", ContentType: "text", Text: "hello"}},
		Tools:    []wire.ToolDef{{Name: "lookup"}},
	}
	result, err := eng.countRequestTokens(context.Background(), req)
	if err != nil {
		t.Fatalf("countRequestTokens: %v", err)
	}
	// CountMessages already includes per-message/per-request overhead; the
	// system prompt and tools are extra text counted with CountText.
	if result.Tokens != 200 {
		t.Fatalf("tokens = %d, want 100 + 50 + 50", result.Tokens)
	}
	if result.Confidence != tokenize.ConfidenceMedium {
		t.Fatalf("confidence = %s, want medium (minimum of the components)", result.Confidence)
	}
	if result.Factor != 1 {
		t.Fatalf("factor = %v, want 1", result.Factor)
	}
}
