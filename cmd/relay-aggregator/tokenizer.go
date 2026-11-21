package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/hf"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/provider"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/registry"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/tiktoken"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

// tokenizerWarmTimeout bounds the optional background warm-up. The warm-up is
// best-effort: it only pre-fetches tiktoken encoding files so the first real
// request does not pay the download latency.
const tokenizerWarmTimeout = 30 * time.Second

// A *registry.Registry satisfies the engine's local Tokenizer contract, so the
// composition root can pass it to engine.Deps without an adapter.
var _ engine.Tokenizer = (*registry.Registry)(nil)

// tokenizerDeps are the inputs of buildTokenizerRegistry. They are a struct (not
// the process environment) so the builder can be unit-tested without a database,
// network or credentials.
type tokenizerDeps struct {
	Config config.TokenizerConfig
	// Calibration is the persistent calibration store. Nil installs the
	// registry's in-memory store.
	Calibration registry.CalibrationStore
	Logger      observability.Logger
	// GeminiConfigured mounts the Gemini count API. It is false unless a Gemini
	// API key is present in the environment.
	GeminiConfigured bool
	// Warm pre-fetches tiktoken encodings in a background goroutine. It never
	// blocks startup.
	Warm bool
}

// buildTokenizerRegistry assembles the model-family registry described by the
// tokenizer unification plan: exact tiktoken for OpenAI, embedded HF
// tokenizers for DeepSeek/Qwen/GLM, provider count APIs where configured, and
// the calibrated heuristic as the fallback.
//
// It never performs network I/O on the startup path. tiktoken lazily downloads
// its encoding files on first use and provider counters are only called for
// models routed to them; both fail soft into the calibrated fallback.
func buildTokenizerRegistry(ctx context.Context, deps tokenizerDeps) (*registry.Registry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fallback := tokenize.NewFallbackCounter(tokenize.WithCJKWeight(tokenize.DefaultCJKWeight))

	counters := make(map[string]registry.FamilyCounter, 5)
	counters[registry.KindTikToken] = newFamilyCounter(
		tiktoken.New(), tokenize.SourceTikToken, tokenize.ConfidenceHigh, "tiktoken", deps.Logger,
	)
	var hfCounter tokenize.ModelCounter = hf.New()
	if len(deps.Config.HF.Models) > 0 {
		hfCounter = &prefixModelCounter{prefixes: deps.Config.HF.Models, inner: hfCounter}
	}
	counters[registry.KindHF] = newFamilyCounter(
		hfCounter, tokenize.SourceHF, tokenize.ConfidenceMedium, "hf", deps.Logger,
	)

	// Anthropic is constructed even when untrusted: WithTrust(false) returns
	// ErrUntrusted without any HTTP call, which is the documented safe default.
	anthropic := provider.NewAnthropicCounter(provider.WithTrust(deps.Config.Provider.AnthropicTrust))
	var gemini *provider.Counter
	if deps.GeminiConfigured {
		gemini = provider.NewGeminiCounter(provider.WithTrust(deps.Config.Provider.GeminiTrust))
	}
	counters[registry.KindProvider] = newFamilyCounter(
		&providerModelCounter{anthropic: anthropic, gemini: gemini},
		tokenize.SourceProvider, tokenize.ConfidenceMedium, "provider", deps.Logger,
	)
	// The fallback family doubles as the structural-overhead source inside the
	// registry, so overflow and per-message overhead stay consistent.
	counters[registry.KindFallback] = fallback

	options := []registry.Option{registry.WithFallbackCounter(fallback)}
	if deps.Calibration != nil {
		options = append(options, registry.WithCalibrationStore(deps.Calibration))
	}
	reg, err := registry.New(deps.Config.RegistryConfig(), counters, options...)
	if err != nil {
		return nil, fmt.Errorf("tokenizer: %w", err)
	}
	if deps.Warm {
		go warmTokenizer(reg)
	}
	return reg, nil
}

// warmTokenizer pre-loads the tiktoken encodings in the background. Errors are
// intentionally ignored: the registry falls back per request and the family
// adapters log the first failure.
func warmTokenizer(reg *registry.Registry) {
	if reg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), tokenizerWarmTimeout)
	defer cancel()
	for _, model := range []string{"gpt-4o", "gpt-4"} {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_, _ = reg.CountText(ctx, model, "tokenizer warm-up")
	}
}

// familyCounter adapts a tokenize.ModelCounter (tiktoken, HF or provider) to the
// registry's FamilyCounter contract. Those packages deliberately keep local
// Source/Confidence types to stay independent of the registry, so the mapping
// lives here at the composition root.
type familyCounter struct {
	inner      tokenize.ModelCounter
	source     tokenize.Source
	confidence tokenize.Confidence
	kind       string
	logger     observability.Logger
	once       sync.Once
}

var _ registry.FamilyCounter = (*familyCounter)(nil)

func newFamilyCounter(inner tokenize.ModelCounter, source tokenize.Source, confidence tokenize.Confidence, kind string, logger observability.Logger) *familyCounter {
	return &familyCounter{inner: inner, source: source, confidence: confidence, kind: kind, logger: logger}
}

// CountText implements registry.FamilyCounter. A missing model file, an
// untrusted provider or a failed tiktoken download is returned as an error so
// the registry degrades to the calibrated heuristic.
func (c *familyCounter) CountText(ctx context.Context, model, text string) (int64, error) {
	if c == nil || c.inner == nil {
		return 0, errors.New("tokenizer: nil family counter")
	}
	n, err := c.inner.CountModel(ctx, model, text)
	if err != nil {
		c.warnOnce()
		return 0, err
	}
	return n, nil
}

func (c *familyCounter) Source() tokenize.Source         { return c.source }
func (c *familyCounter) Confidence() tokenize.Confidence { return c.confidence }

// warnOnce records the first failure of a family counter. The error text is
// never logged: provider errors may embed upstream diagnostics.
func (c *familyCounter) warnOnce() {
	if c == nil || c.logger == nil {
		return
	}
	c.once.Do(func() {
		c.logger.Log(context.Background(), observability.LevelWarn, "tokenizer family unavailable; falling back", observability.Fields{
			Status:    "tokenizer_fallback",
			ErrorCode: c.kind,
		})
	})
}

// prefixModelCounter serves only models matching one of the configured
// tokenizer.hf.models prefixes. Any other model is reported as unsupported so
// the registry falls back; this is how the operator narrows which families use
// the embedded HF tokenizers.
type prefixModelCounter struct {
	prefixes []string
	inner    tokenize.ModelCounter
}

var _ tokenize.ModelCounter = (*prefixModelCounter)(nil)

func (c *prefixModelCounter) CountModel(ctx context.Context, model, text string) (int64, error) {
	if c == nil || c.inner == nil {
		return 0, errors.New("tokenizer: nil hf counter")
	}
	if len(c.prefixes) == 0 {
		return c.inner.CountModel(ctx, model, text)
	}
	name := strings.ToLower(strings.TrimSpace(model))
	for _, prefix := range c.prefixes {
		prefix = strings.ToLower(strings.TrimSpace(prefix))
		if prefix == "" {
			continue
		}
		if strings.HasPrefix(name, prefix) {
			return c.inner.CountModel(ctx, model, text)
		}
	}
	return 0, fmt.Errorf("tokenizer: model is not in tokenizer.hf.models")
}

// providerModelCounter routes a model to the provider count API that serves it.
// Only routing (never counting) happens here; an unconfigured provider returns
// an error so the registry falls back.
type providerModelCounter struct {
	anthropic tokenize.ModelCounter
	gemini    tokenize.ModelCounter
}

var _ tokenize.ModelCounter = (*providerModelCounter)(nil)

func (c *providerModelCounter) CountModel(ctx context.Context, model, text string) (int64, error) {
	if c == nil {
		return 0, errors.New("tokenizer: nil provider router")
	}
	name := strings.ToLower(strings.TrimSpace(model))
	switch {
	case c.anthropic != nil && strings.HasPrefix(name, "claude"):
		return c.anthropic.CountModel(ctx, model, text)
	case c.gemini != nil && strings.HasPrefix(name, "gemini"):
		return c.gemini.CountModel(ctx, model, text)
	default:
		return 0, fmt.Errorf("tokenizer: no provider counter is configured for this model")
	}
}

// loggingCalibrationStore reports the first failed calibration write and then
// stays quiet. The registry treats persistence as best-effort (a failure falls
// back to the default factor), so this is the only place an operator can see
// that learned calibration is not being saved.
type loggingCalibrationStore struct {
	inner  registry.CalibrationStore
	logger observability.Logger
	once   sync.Once
}

var _ registry.CalibrationStore = (*loggingCalibrationStore)(nil)

func (s *loggingCalibrationStore) Load(ctx context.Context, key string) (int64, float64, bool) {
	return s.inner.Load(ctx, key)
}

func (s *loggingCalibrationStore) Save(ctx context.Context, key string, samples int64, factor float64) error {
	err := s.inner.Save(ctx, key, samples, factor)
	if err != nil && s.logger != nil {
		s.once.Do(func() {
			s.logger.Log(context.Background(), observability.LevelWarn, "tokenizer calibration write failed", observability.Fields{
				Status: "tokenizer_calibration_write_failed", ErrorCode: "store_error",
			})
		})
	}
	return err
}

// geminiConfigured reports whether a Gemini API key is present. The provider
// package reads the same environment variables; this predicate only decides
// whether the counter is mounted, so a deployment without Gemini credentials
// never constructs one.
func geminiConfigured() bool {
	for _, name := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return true
		}
	}
	return false
}
