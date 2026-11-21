package registry

import (
	"context"
	"math"
	"strings"
	"sync"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// CalibrationStore persists EWMA calibration keyed by provider|model|protocol.
// The engine/Lead wires a Postgres implementation later; this package only
// depends on the interface so no database code lives here.
//
// Implementations must be safe for concurrent use and should return ok=false
// (rather than blocking, panicking or poisoning the caller) when storage is
// unavailable.
type CalibrationStore interface {
	Load(ctx context.Context, key string) (samples int64, factor float64, ok bool)
	Save(ctx context.Context, key string, samples int64, factor float64) error
}

type calibrationEntry struct {
	samples int64
	factor  float64
}

// MemoryCalibrationStore is the thread-safe in-memory CalibrationStore. It is
// the default until the engine injects a persistent store.
type MemoryCalibrationStore struct {
	mu      sync.RWMutex
	entries map[string]calibrationEntry
}

// NewMemoryCalibrationStore returns an empty in-memory store.
func NewMemoryCalibrationStore() *MemoryCalibrationStore {
	return &MemoryCalibrationStore{entries: make(map[string]calibrationEntry)}
}

var _ CalibrationStore = (*MemoryCalibrationStore)(nil)

// Load implements CalibrationStore. A nil store misses.
func (s *MemoryCalibrationStore) Load(_ context.Context, key string) (int64, float64, bool) {
	if s == nil {
		return 0, 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.entries[key]
	if !ok {
		return 0, 0, false
	}
	return entry.samples, entry.factor, true
}

// Save implements CalibrationStore. Invalid samples/factors are sanitised
// rather than rejected, so a bad observation can never wedge calibration.
func (s *MemoryCalibrationStore) Save(_ context.Context, key string, samples int64, factor float64) error {
	if s == nil {
		return nil
	}
	if samples < 0 {
		samples = 0
	}
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 {
		factor = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]calibrationEntry)
	}
	s.entries[key] = calibrationEntry{samples: samples, factor: factor}
	return nil
}

// CalibrationKey builds the provider|model|protocol key. Components are
// lower-cased and trimmed; the raw provider is not inferred.
func CalibrationKey(provider, model, protocol string) string {
	return normalizeProvider(provider) + "|" +
		strings.ToLower(strings.TrimSpace(model)) + "|" +
		normalizeProtocol(protocol)
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func normalizeProtocol(protocol string) string {
	return strings.ToLower(strings.TrimSpace(protocol))
}

// inferProvider maps a model name to the provider/family key used by
// DefaultFactors. It is best-effort and returns "" when nothing matches.
func inferProvider(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(name, "claude"):
		return "anthropic"
	case strings.HasPrefix(name, "gemini"):
		return "gemini"
	case strings.HasPrefix(name, "gpt"):
		return "openai"
	case strings.HasPrefix(name, "deepseek"):
		return "deepseek"
	case strings.HasPrefix(name, "qwen"):
		return "qwen"
	case strings.HasPrefix(name, "glm"):
		return "glm"
	case len(name) >= 2 && name[0] == 'o' && name[1] >= '1' && name[1] <= '9':
		return "openai"
	default:
		return ""
	}
}

// ObserveActual feeds a completed request into the EWMA calibration. It is a
// no-op unless both estimated and actual are positive (plan §2.2 safety rule).
//
// The observation updates the exact provider|model|protocol key and, when a
// protocol is present, the provider|model| aggregate so CountText (which has no
// provider/protocol parameters) can see the learned factor.
func (r *Registry) ObserveActual(provider, model, protocol string, estimated, actual int64) {
	if r == nil || estimated <= 0 || actual <= 0 {
		return
	}
	provider = normalizeProvider(provider)
	if provider == "" {
		provider = inferProvider(model)
	}
	if provider == "" {
		provider = "unknown"
	}
	protocol = normalizeProtocol(protocol)
	ctx := context.Background()
	observed := map[string]bool{provider: true}
	r.observeKey(ctx, provider, model, protocol, estimated, actual)
	if protocol != "" {
		r.observeKey(ctx, provider, model, "", estimated, actual)
	}
	// CountText/CountMessages infer the provider family from the model name.
	// Mirror the observation onto that key so a deployment that identifies the
	// upstream by id (e.g. "fyt") still feeds the counts those callers read.
	if inferred := inferProvider(model); inferred != "" && !observed[inferred] {
		observed[inferred] = true
		r.observeKey(ctx, inferred, model, protocol, estimated, actual)
		if protocol != "" {
			r.observeKey(ctx, inferred, model, "", estimated, actual)
		}
	}
}

func (r *Registry) observeKey(ctx context.Context, provider, model, protocol string, estimated, actual int64) {
	if r == nil || r.cal == nil {
		return
	}
	key := CalibrationKey(provider, model, protocol)
	samples, factor, ok := r.cal.Load(ctx, key)
	if !ok || samples <= 0 || !validFactor(factor) {
		samples = 0
		factor = r.defaultFactor(provider, model)
	}
	ratio := float64(actual) / float64(estimated)
	next := r.cfg.Alpha*ratio + (1-r.cfg.Alpha)*factor
	next = clampFactor(next, r.cfg.MinFactor, r.cfg.MaxFactor)
	if samples < math.MaxInt64 {
		samples++
	}
	_ = r.cal.Save(ctx, key, samples, next)
}

// Factor returns the calibration factor for (provider, model, protocol). It
// uses context.Background; callers with a request context should use
// FactorContext.
func (r *Registry) Factor(provider, model, protocol string) float64 {
	return r.FactorContext(context.Background(), provider, model, protocol)
}

// Samples returns the number of calibration observations recorded for
// (provider, model, protocol), or 0 for a cold or unavailable key. Billing uses
// it with ConfidenceResult: fewer than MinSamples observations means the
// estimate is not yet trustworthy enough to charge as "original".
//
// It uses context.Background; callers with a request context should use
// SamplesContext.
func (r *Registry) Samples(provider, model, protocol string) int64 {
	return r.SamplesContext(context.Background(), provider, model, protocol)
}

// SamplesContext is the context-aware form of Samples. A missing store, an
// unavailable database or a sanitised (invalid) factor all report 0 samples, so
// a storage failure degrades billing to the conservative path instead of
// pretending the calibration is warm.
func (r *Registry) SamplesContext(ctx context.Context, provider, model, protocol string) int64 {
	if r == nil || r.cal == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	provider = normalizeProvider(provider)
	if provider == "" {
		provider = inferProvider(model)
	}
	if provider == "" {
		provider = "unknown"
	}
	protocol = normalizeProtocol(protocol)
	samples, factor, ok := r.cal.Load(ctx, CalibrationKey(provider, model, protocol))
	if !ok || samples < 0 || !validFactor(factor) {
		return 0
	}
	return samples
}

// FactorContext returns the factor to apply. A cold key (fewer than
// MinSamples observations) returns the provider/family default instead of a
// partially-trained EWMA, which is what keeps early billing conservative.
func (r *Registry) FactorContext(ctx context.Context, provider, model, protocol string) float64 {
	if r == nil {
		return 1
	}
	if ctx == nil {
		ctx = context.Background()
	}
	provider = normalizeProvider(provider)
	if provider == "" {
		provider = inferProvider(model)
	}
	if provider == "" {
		provider = "unknown"
	}
	protocol = normalizeProtocol(protocol)
	if r.cal != nil {
		samples, factor, ok := r.cal.Load(ctx, CalibrationKey(provider, model, protocol))
		if ok && samples >= int64(r.cfg.MinSamples) && validFactor(factor) {
			return clampFactor(factor, r.cfg.MinFactor, r.cfg.MaxFactor)
		}
	}
	return r.defaultFactor(provider, model)
}

// defaultFactor resolves the provider default, then the model-family default,
// then the "unknown" default. Unknown providers therefore never silently bill
// at 1.0.
func (r *Registry) defaultFactor(provider, model string) float64 {
	if r == nil {
		return 1
	}
	factors := r.cfg.DefaultFactors
	provider = normalizeProvider(provider)
	candidates := make([]string, 0, 3)
	if provider != "" && provider != "unknown" {
		candidates = append(candidates, provider)
	}
	if family := inferProvider(model); family != "" && family != provider {
		candidates = append(candidates, family)
	}
	candidates = append(candidates, "unknown")
	for _, candidate := range candidates {
		if factor, ok := factors[candidate]; ok && validFactor(factor) {
			return clampFactor(factor, r.cfg.MinFactor, r.cfg.MaxFactor)
		}
	}
	return clampFactor(0.6, r.cfg.MinFactor, r.cfg.MaxFactor)
}

func validFactor(factor float64) bool {
	return !math.IsNaN(factor) && !math.IsInf(factor, 0) && factor > 0
}

func clampFactor(factor, min, max float64) float64 {
	if math.IsNaN(factor) || math.IsInf(factor, 0) {
		return 1
	}
	if min <= 0 {
		min = DefaultMinFactor
	}
	if max <= 0 || max < min {
		max = DefaultMaxFactor
	}
	if factor < min {
		return min
	}
	if factor > max {
		return max
	}
	return factor
}

// ConfidenceResult applies the plan §5.4 degradation policy. It returns the
// effective confidence and whether billing must force the compressed meter:
//
//   - confidence below Medium,
//   - fewer than MinSamples calibration samples,
//   - |factor-1| > 0.5,
//   - or |estimate-actual|/actual > 0.30.
//
// A drift above the configured Tolerance (default 15%) downgrades confidence to
// Medium without necessarily forcing compression.
func (r *Registry) ConfidenceResult(base tokenize.Confidence, factor float64, samples int64, estimated, actual int64) (tokenize.Confidence, bool) {
	cfg := DefaultConfig()
	if r != nil {
		cfg = r.cfg
	}
	effective := base
	if !effective.Valid() {
		effective = tokenize.ConfidenceUnknown
	}
	degrade := func(level tokenize.Confidence) {
		if level < effective {
			effective = level
		}
	}
	force := false

	if samples < int64(cfg.MinSamples) {
		force = true
		degrade(tokenize.ConfidenceLow)
	}
	if !validFactor(factor) {
		force = true
		degrade(tokenize.ConfidenceLow)
	} else {
		drift := math.Abs(factor - 1)
		if drift > DefaultMaxFactorDrift {
			force = true
			degrade(tokenize.ConfidenceLow)
		} else if drift > cfg.Tolerance {
			degrade(tokenize.ConfidenceMedium)
		}
	}
	if estimated > 0 && actual > 0 {
		ratio := math.Abs(float64(estimated-actual)) / float64(actual)
		if ratio > DefaultDegradeRatio {
			force = true
			degrade(tokenize.ConfidenceLow)
		} else if ratio > cfg.Tolerance {
			degrade(tokenize.ConfidenceMedium)
		}
	}
	if effective < tokenize.ConfidenceMedium {
		force = true
	}
	return effective, force
}
