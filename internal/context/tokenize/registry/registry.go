// Package registry routes token counting by model family, applies calibration
// factors and enforces the confidence/degradation policy from the tokenizer
// unification plan.
//
// It depends on the root tokenize package only (never the reverse). Family
// counters (tiktoken, HF, provider) are injected by the Lead/engine through the
// FamilyCounter interface, which keeps this package free of network and
// tokenizer-file dependencies.
package registry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// Family kinds. A FamilyRule/Config names one of these strings; the registry
// maps it to an injected FamilyCounter.
const (
	KindTikToken   = "tiktoken"
	KindHF         = "hf"
	KindProvider   = "provider"
	KindCalibrated = "calibrated"
	KindFallback   = "fallback"
)

// Defaults from tokenizer-unification-plan.md §2.2/§5.4.
const (
	DefaultAlpha          = 0.2
	DefaultMinSamples     = 5
	DefaultTolerance      = 0.15
	DefaultMaxFactor      = 3.0
	DefaultMinFactor      = 0.3
	DefaultCacheCapacity  = 4096
	DefaultDegradeRatio   = 0.30
	DefaultMaxFactorDrift = 0.50
)

// FamilyRule overrides the default routing for models matching Match (a
// regular expression, evaluated against the lower-cased model name). Higher
// Priority wins; config overrides always win over built-in defaults.
type FamilyRule struct {
	Match    string `json:"match" yaml:"match"`
	Kind     string `json:"kind" yaml:"kind"`
	Priority int    `json:"priority,omitempty" yaml:"priority,omitempty"`
}

// Config controls routing and calibration. The zero value is valid: New fills
// in the plan defaults.
type Config struct {
	// Overrides are operator-supplied routing rules. They take precedence over
	// the built-in family rules.
	Overrides []FamilyRule `json:"overrides,omitempty" yaml:"overrides,omitempty"`
	// DefaultKind is the family used when nothing matches (default fallback).
	DefaultKind string `json:"default_kind,omitempty" yaml:"default_kind,omitempty"`
	// Alpha is the EWMA weight of a new observation (default 0.2).
	Alpha float64 `json:"alpha,omitempty" yaml:"alpha,omitempty"`
	// MinSamples is the number of observations required before a learned factor
	// replaces the default (default 5).
	MinSamples int `json:"min_samples,omitempty" yaml:"min_samples,omitempty"`
	// Tolerance is the relative estimate/actual drift above which confidence is
	// downgraded (default 0.15).
	Tolerance float64 `json:"tolerance,omitempty" yaml:"tolerance,omitempty"`
	// DefaultFactors seeds calibration by provider/family. Keys are lower-cased
	// provider or family names (anthropic, openai, deepseek, qwen, glm, gemini,
	// unknown).
	DefaultFactors map[string]float64 `json:"default_factors,omitempty" yaml:"default_factors,omitempty"`
	// MaxFactor/MinFactor clamp every learned and default factor (default
	// 3.0/0.3).
	MaxFactor float64 `json:"max_factor,omitempty" yaml:"max_factor,omitempty"`
	MinFactor float64 `json:"min_factor,omitempty" yaml:"min_factor,omitempty"`
}

// DefaultConfig returns the plan defaults.
func DefaultConfig() Config {
	return Config{
		DefaultKind: KindFallback,
		Alpha:       DefaultAlpha,
		MinSamples:  DefaultMinSamples,
		Tolerance:   DefaultTolerance,
		DefaultFactors: map[string]float64{
			"anthropic": 0.65,
			"openai":    1.0,
			"deepseek":  1.0,
			"qwen":      1.0,
			"glm":       1.0,
			"gemini":    1.0,
			"unknown":   0.6,
		},
		MaxFactor: DefaultMaxFactor,
		MinFactor: DefaultMinFactor,
	}
}

// ValidKind reports whether kind is a known family kind.
func ValidKind(kind string) bool {
	switch normalizeKind(kind) {
	case KindTikToken, KindHF, KindProvider, KindCalibrated, KindFallback:
		return true
	default:
		return false
	}
}

func normalizeKind(kind string) string {
	return strings.ToLower(strings.TrimSpace(kind))
}

// DefaultRules returns the built-in model-family routing table from the plan.
// The returned slice is a copy and may be modified freely.
func DefaultRules() []FamilyRule {
	return []FamilyRule{
		{Match: `^claude-`, Kind: KindCalibrated, Priority: 100},
		{Match: `^gemini-`, Kind: KindProvider, Priority: 100},
		{Match: `^deepseek-`, Kind: KindHF, Priority: 90},
		{Match: `^qwen`, Kind: KindHF, Priority: 90},
		{Match: `^glm-`, Kind: KindHF, Priority: 90},
		{Match: `^gpt-`, Kind: KindTikToken, Priority: 80},
		{Match: `^o[1-9]`, Kind: KindTikToken, Priority: 80},
	}
}

// FamilyCounter is the injected per-family implementation. CountText counts
// text only; the registry adds structural overhead for CountMessages and
// applies the calibration factor. Implementations must be safe for concurrent
// use and must not panic (the registry does recover panics, but treating them
// as a bug is preferable).
type FamilyCounter interface {
	CountText(ctx context.Context, model, text string) (int64, error)
	Source() tokenize.Source
	Confidence() tokenize.Confidence
}

// CacheStats is a snapshot of the registry result cache.
type CacheStats struct {
	Len    int
	Hits   int64
	Misses int64
}

type compiledRule struct {
	re       *regexp.Regexp
	kind     string
	priority int
}

// Registry is the thread-safe tokenizer router. The zero value is not usable;
// call New.
type Registry struct {
	cfg       Config
	overrides []compiledRule
	defaults  []compiledRule
	counters  map[string]FamilyCounter
	fallback  FamilyCounter
	overhead  *tokenize.FallbackCounter
	cal       CalibrationStore
	cache     *resultCache
	flights   tokenize.Singleflight[tokenize.CountResult]
}

// Option customises a Registry.
type Option func(*registryOptions)

type registryOptions struct {
	calibration   CalibrationStore
	cacheCapacity int
	fallback      *tokenize.FallbackCounter
}

// WithCalibrationStore injects persistent calibration (the default is an
// in-memory store).
func WithCalibrationStore(store CalibrationStore) Option {
	return func(o *registryOptions) {
		if store != nil {
			o.calibration = store
		}
	}
}

// WithCacheCapacity sets the bounded result cache size. A non-positive value
// disables caching.
func WithCacheCapacity(capacity int) Option {
	return func(o *registryOptions) {
		o.cacheCapacity = capacity
	}
}

// WithFallbackCounter customises the heuristic used when a family counter is
// missing, fails or returns a non-positive count. It also supplies the
// per-message/per-request overhead used by CountMessages.
func WithFallbackCounter(counter *tokenize.FallbackCounter) Option {
	return func(o *registryOptions) {
		if counter != nil {
			o.fallback = counter
		}
	}
}

// New builds a registry. counters maps family kind ("tiktoken", "hf",
// "provider", "calibrated", "fallback") to an implementation; nil/missing
// entries degrade to the fallback heuristic. A nil counters map is valid.
func New(cfg Config, counters map[string]FamilyCounter, opts ...Option) (*Registry, error) {
	normalized, err := cfg.normalize()
	if err != nil {
		return nil, err
	}
	options := registryOptions{
		calibration:   NewMemoryCalibrationStore(),
		cacheCapacity: DefaultCacheCapacity,
		fallback:      tokenize.NewFallbackCounter(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.cacheCapacity < 0 {
		options.cacheCapacity = 0
	}

	injected := make(map[string]FamilyCounter, len(counters))
	for kind, counter := range counters {
		if counter == nil {
			continue
		}
		normalizedKind := normalizeKind(kind)
		if !ValidKind(normalizedKind) {
			return nil, fmt.Errorf("registry: unknown family kind %q", kind)
		}
		if _, exists := injected[normalizedKind]; exists {
			return nil, fmt.Errorf("registry: duplicate family counter for %q", normalizedKind)
		}
		injected[normalizedKind] = counter
	}

	overrides := append([]FamilyRule(nil), normalized.Overrides...)
	overrideRules, err := compileRules(overrides)
	if err != nil {
		return nil, err
	}
	defaultRules, err := compileRules(DefaultRules())
	if err != nil {
		// Built-in rules are constants; this can only happen after a code change.
		return nil, err
	}
	fallback := injected[KindFallback]
	if fallback == nil {
		fallback = options.fallback
	}
	return &Registry{
		cfg:       normalized,
		overrides: overrideRules,
		defaults:  defaultRules,
		counters:  injected,
		fallback:  fallback,
		overhead:  options.fallback,
		cal:       options.calibration,
		cache:     newResultCache(options.cacheCapacity),
	}, nil
}

func compileRules(rules []FamilyRule) ([]compiledRule, error) {
	compiled := make([]compiledRule, 0, len(rules))
	for _, rule := range rules {
		re, err := regexp.Compile(rule.Match)
		if err != nil {
			return nil, fmt.Errorf("registry: invalid family rule %q: %w", rule.Match, err)
		}
		kind := normalizeKind(rule.Kind)
		if !ValidKind(kind) {
			return nil, fmt.Errorf("registry: invalid family kind %q in rule %q", rule.Kind, rule.Match)
		}
		compiled = append(compiled, compiledRule{re: re, kind: kind, priority: rule.Priority})
	}
	sort.SliceStable(compiled, func(i, j int) bool {
		return compiled[i].priority > compiled[j].priority
	})
	return compiled, nil
}

func (c Config) normalize() (Config, error) {
	defaults := DefaultConfig()
	if strings.TrimSpace(c.DefaultKind) == "" {
		c.DefaultKind = defaults.DefaultKind
	} else {
		c.DefaultKind = normalizeKind(c.DefaultKind)
	}
	if !ValidKind(c.DefaultKind) {
		return Config{}, fmt.Errorf("registry: invalid default kind %q", c.DefaultKind)
	}
	if math.IsNaN(c.Alpha) || c.Alpha <= 0 {
		c.Alpha = defaults.Alpha
	}
	if c.Alpha > 1 {
		return Config{}, fmt.Errorf("registry: alpha %v must be in (0,1]", c.Alpha)
	}
	if c.MinSamples <= 0 {
		c.MinSamples = defaults.MinSamples
	}
	if math.IsNaN(c.Tolerance) || c.Tolerance <= 0 {
		c.Tolerance = defaults.Tolerance
	}
	if c.Tolerance > 1 {
		c.Tolerance = 1
	}
	if math.IsNaN(c.MaxFactor) || c.MaxFactor <= 0 {
		c.MaxFactor = defaults.MaxFactor
	}
	if math.IsNaN(c.MinFactor) || c.MinFactor <= 0 {
		c.MinFactor = defaults.MinFactor
	}
	if c.MinFactor > c.MaxFactor {
		return Config{}, fmt.Errorf("registry: min factor %v exceeds max factor %v", c.MinFactor, c.MaxFactor)
	}

	factors := make(map[string]float64, len(defaults.DefaultFactors)+len(c.DefaultFactors))
	for key, value := range defaults.DefaultFactors {
		factors[key] = value
	}
	for key, value := range c.DefaultFactors {
		name := normalizeKind(key)
		if name == "" || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
			continue
		}
		factors[name] = clampFactor(value, c.MinFactor, c.MaxFactor)
	}
	c.DefaultFactors = factors

	if len(c.Overrides) > 0 {
		overrides := make([]FamilyRule, 0, len(c.Overrides))
		for _, rule := range c.Overrides {
			match := strings.TrimSpace(rule.Match)
			if match == "" {
				return Config{}, errors.New("registry: family rule has an empty match")
			}
			kind := normalizeKind(rule.Kind)
			if !ValidKind(kind) {
				return Config{}, fmt.Errorf("registry: invalid family kind %q in rule %q", rule.Kind, match)
			}
			if _, err := regexp.Compile(match); err != nil {
				return Config{}, fmt.Errorf("registry: invalid family rule %q: %w", match, err)
			}
			overrides = append(overrides, FamilyRule{Match: match, Kind: kind, Priority: rule.Priority})
		}
		c.Overrides = overrides
	}
	return c, nil
}

// Config returns a copy of the resolved configuration. The default-factor map
// and the override slice are cloned so callers cannot mutate registry state by
// accident.
func (r *Registry) Config() Config {
	if r == nil {
		return DefaultConfig()
	}
	cfg := r.cfg
	cfg.Overrides = append([]FamilyRule(nil), r.cfg.Overrides...)
	cfg.DefaultFactors = make(map[string]float64, len(r.cfg.DefaultFactors))
	for key, value := range r.cfg.DefaultFactors {
		cfg.DefaultFactors[key] = value
	}
	return cfg
}

// Family resolves the family kind for model. Config overrides are evaluated
// first (highest priority first), then the built-in rules.
func (r *Registry) Family(model string) string {
	if r == nil {
		return KindFallback
	}
	name := strings.ToLower(strings.TrimSpace(model))
	if kind, ok := matchRules(r.overrides, name); ok {
		return kind
	}
	if kind, ok := matchRules(r.defaults, name); ok {
		return kind
	}
	return r.cfg.DefaultKind
}

func matchRules(rules []compiledRule, model string) (string, bool) {
	for _, rule := range rules {
		if rule.re.MatchString(model) {
			return rule.kind, true
		}
	}
	return "", false
}

func (r *Registry) familyCounter(kind string) FamilyCounter {
	if r == nil {
		return nil
	}
	if kind != KindFallback {
		if counter := r.counters[kind]; counter != nil {
			return counter
		}
	}
	if counter := r.counters[KindFallback]; counter != nil {
		return counter
	}
	return r.fallback
}

func (r *Registry) overheadCounter() *tokenize.FallbackCounter {
	if r == nil {
		return nil
	}
	if counter, ok := r.familyCounter(KindFallback).(*tokenize.FallbackCounter); ok && counter != nil {
		return counter
	}
	return r.overhead
}

// CountText counts text for model, applying the model-family calibration
// factor. A missing/failing family counter degrades to the fallback heuristic
// and never fails the request unless even the heuristic is unusable.
func (r *Registry) CountText(ctx context.Context, model, text string) (tokenize.CountResult, error) {
	if r == nil {
		return tokenize.CountResult{}, errors.New("registry: nil registry")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := r.rawCount(ctx, model, text)
	if err != nil {
		return tokenize.CountResult{}, err
	}
	return applyFactor(raw, r.FactorContext(ctx, "", model, "")), nil
}

// CountMessages counts a transcript: every message's text through the family
// router plus the fallback counter's per-message/per-request structural
// overhead, then applies the calibration factor once to the total.
func (r *Registry) CountMessages(ctx context.Context, model string, msgs []core.Message) (tokenize.CountResult, error) {
	if r == nil {
		return tokenize.CountResult{}, errors.New("registry: nil registry")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var total int64
	confidence := tokenize.ConfidenceHigh
	source := tokenize.SourceFallback
	counted := false
	for _, message := range msgs {
		raw, err := r.rawCount(ctx, model, message.Text)
		if err != nil {
			return tokenize.CountResult{}, err
		}
		total = addTokens(total, raw.Tokens)
		if message.Text == "" {
			continue
		}
		if !counted {
			source = raw.Source
			counted = true
		} else {
			source = mergeSource(source, raw.Source)
		}
		if raw.Confidence < confidence {
			confidence = raw.Confidence
		}
	}
	overhead := r.overheadCounter()
	if overhead == nil {
		overhead = tokenize.NewFallbackCounter()
	}
	total = addTokens(total, overhead.RequestOverhead())
	for range msgs {
		total = addTokens(total, overhead.MessageOverhead())
	}
	if !counted {
		confidence = tokenize.ConfidenceLow
		source = tokenize.SourceFallback
	}
	if total < 0 {
		total = 0
	}
	raw := tokenize.CountResult{Tokens: total, Confidence: confidence, Source: source, Factor: 1}
	return applyFactor(raw, r.FactorContext(ctx, "", model, "")), nil
}

func (r *Registry) rawCount(ctx context.Context, model, text string) (tokenize.CountResult, error) {
	if text == "" {
		return tokenize.CountResult{Tokens: 0, Confidence: tokenize.ConfidenceHigh, Source: tokenize.SourceFallback, Factor: 1}, nil
	}
	key := tokenize.CountCacheKey(model, text)
	if cached, ok := r.cache.get(key); ok {
		return cached, nil
	}
	return r.flights.Do(key, func() (tokenize.CountResult, error) {
		if cached, ok := r.cache.peek(key); ok {
			return cached, nil
		}
		result, err := r.compute(ctx, model, text)
		if err != nil {
			return tokenize.CountResult{}, err
		}
		r.cache.put(key, result)
		return result, nil
	})
}

func (r *Registry) compute(ctx context.Context, model, text string) (tokenize.CountResult, error) {
	kind := r.Family(model)
	if counter := r.familyCounter(kind); counter != nil {
		if n, source, confidence, err := invokeFamily(ctx, counter, model, text); err == nil && n > 0 {
			return normalizeResult(n, source, confidence), nil
		}
	}
	fallback := r.familyCounter(KindFallback)
	if fallback != nil {
		if n, source, confidence, err := invokeFamily(ctx, fallback, model, text); err == nil && n > 0 {
			return normalizeResult(n, source, confidence), nil
		}
	}
	// Last resort: the built-in heuristic. This path is only reachable when a
	// custom fallback counter is nil or defective.
	heuristic := r.overhead
	if heuristic == nil {
		heuristic = tokenize.NewFallbackCounter()
	}
	n, err := heuristic.Count(text, model)
	if err != nil {
		return tokenize.CountResult{}, fmt.Errorf("registry: fallback counter failed: %w", err)
	}
	if n < 1 {
		n = 1
	}
	return normalizeResult(n, tokenize.SourceFallback, tokenize.ConfidenceLow), nil
}

// invokeFamily isolates a potentially panicking injected counter. A panic is
// converted into an error so the registry can degrade to the fallback.
func invokeFamily(ctx context.Context, counter FamilyCounter, model, text string) (n int64, source tokenize.Source, confidence tokenize.Confidence, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			n, source, confidence, err = 0, tokenize.SourceFallback, tokenize.ConfidenceUnknown,
				fmt.Errorf("registry: family counter panic: %v", recovered)
		}
	}()
	if counter == nil {
		return 0, tokenize.SourceFallback, tokenize.ConfidenceUnknown, errors.New("registry: nil family counter")
	}
	n, err = counter.CountText(ctx, model, text)
	if err != nil {
		return 0, tokenize.SourceFallback, tokenize.ConfidenceUnknown, err
	}
	return n, counter.Source(), counter.Confidence(), nil
}

func normalizeResult(tokens int64, source tokenize.Source, confidence tokenize.Confidence) tokenize.CountResult {
	if tokens < 1 {
		tokens = 1
	}
	if !source.Valid() {
		source = tokenize.SourceFallback
	}
	if !confidence.Valid() {
		confidence = tokenize.ConfidenceUnknown
	}
	return tokenize.CountResult{Tokens: tokens, Confidence: confidence, Source: source, Factor: 1}
}

func applyFactor(result tokenize.CountResult, factor float64) tokenize.CountResult {
	if result.RawTokens <= 0 {
		result.RawTokens = result.Tokens
	}
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 {
		factor = 1
	}
	result.Factor = factor
	if result.Tokens <= 0 || math.Abs(factor-1) <= 1e-9 {
		return result
	}
	scaled := math.Round(float64(result.Tokens) * factor)
	var tokens int64
	if scaled >= float64(math.MaxInt64) {
		tokens = math.MaxInt64
	} else {
		tokens = int64(scaled)
	}
	if tokens < 1 {
		tokens = 1
	}
	result.Tokens = tokens
	// A calibrated heuristic is a distinct, weaker provenance than the raw
	// heuristic; exact tokenizers keep their source and only expose the factor.
	if result.Source == tokenize.SourceFallback {
		result.Source = tokenize.SourceCalibrated
	}
	return result
}

func mergeSource(a, b tokenize.Source) tokenize.Source {
	if a == b {
		return a
	}
	if a == tokenize.SourceFallback {
		return b
	}
	if b == tokenize.SourceFallback {
		return a
	}
	return tokenize.SourceCalibrated
}

func addTokens(total, n int64) int64 {
	if n <= 0 {
		return total
	}
	if total > math.MaxInt64-n {
		return math.MaxInt64
	}
	return total + n
}

// CacheStats exposes the result-cache counters for metrics and tests.
func (r *Registry) CacheStats() CacheStats {
	if r == nil || r.cache == nil {
		return CacheStats{}
	}
	return r.cache.stats()
}
