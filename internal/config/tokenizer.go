package config

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/registry"
)

// TokenizerConfig configures the model-family tokenizer registry used to price
// a request under billing_mode=original (tokenizer-unification-plan.md §5).
//
// The section is optional. Its Enabled default follows context_compression: a
// configuration that enables compression gets the registry automatically, while
// an absent or disabled compression section keeps the historical heuristic
// counter with no extra configuration. The section never contains secret
// material; provider credentials are read from the environment by the provider
// package.
type TokenizerConfig struct {
	// Enabled turns the registry on. When the section omits it, it defaults to
	// context_compression.enabled.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Overrides replace the built-in model-family routing rules. They win over
	// the defaults (see registry.DefaultRules).
	Overrides []TokenizerOverrideConfig `yaml:"overrides" json:"overrides"`
	// Calibration controls the EWMA calibration factors.
	Calibration TokenizerCalibrationConfig `yaml:"calibration" json:"calibration"`
	// HF selects which HuggingFace tokenizer families are served. Empty means
	// every embedded family (deepseek, qwen, glm); entries are matched as
	// case-insensitive model prefixes.
	HF TokenizerHFConfig `yaml:"hf" json:"hf"`
	// Provider controls the optional provider count APIs.
	Provider TokenizerProviderConfig `yaml:"provider" json:"provider"`
}

// TokenizerOverrideConfig is one routing override. Match is a regular
// expression evaluated against the lower-cased model name; Kind is one of
// tiktoken, hf, provider, calibrated or fallback.
type TokenizerOverrideConfig struct {
	Match string `yaml:"match" json:"match"`
	Kind  string `yaml:"kind" json:"kind"`
}

// TokenizerCalibrationConfig is the EWMA calibration policy.
type TokenizerCalibrationConfig struct {
	// Alpha is the EWMA weight of a new observation (default 0.2).
	Alpha float64 `yaml:"alpha" json:"alpha"`
	// MinSamples is the number of observations required before a learned factor
	// replaces the default (default 5).
	MinSamples int `yaml:"min_samples" json:"min_samples"`
	// Tolerance is the relative estimate/actual drift above which confidence is
	// downgraded (default 0.15).
	Tolerance float64 `yaml:"tolerance" json:"tolerance"`
	// DefaultFactors seeds calibration by provider/family. Keys are lower-cased
	// provider or family names.
	DefaultFactors map[string]float64 `yaml:"default_factors" json:"default_factors"`
	// MinFactor and MaxFactor clamp every learned and default factor.
	MinFactor float64 `yaml:"min_factor" json:"min_factor"`
	MaxFactor float64 `yaml:"max_factor" json:"max_factor"`
}

// TokenizerHFConfig selects HuggingFace tokenizer families.
type TokenizerHFConfig struct {
	Models []string `yaml:"models" json:"models"`
}

// TokenizerProviderConfig controls the provider count APIs. Anthropic is not
// trusted by default because the relay's compatibility layer is known to return
// counts unrelated to upstream usage; Gemini is trusted by default but is only
// mounted when its API key is configured.
type TokenizerProviderConfig struct {
	AnthropicTrust bool `yaml:"anthropic_trust" json:"anthropic_trust"`
	GeminiTrust    bool `yaml:"gemini_trust" json:"gemini_trust"`
}

// DefaultTokenizerConfig returns the documented tokenizer defaults. Enabled is
// false here because it follows context_compression.enabled; the loader applies
// that relationship.
func DefaultTokenizerConfig() TokenizerConfig {
	defaults := registry.DefaultConfig()
	factors := make(map[string]float64, len(defaults.DefaultFactors))
	for key, value := range defaults.DefaultFactors {
		factors[key] = value
	}
	return TokenizerConfig{
		Enabled: false,
		Calibration: TokenizerCalibrationConfig{
			Alpha:          defaults.Alpha,
			MinSamples:     defaults.MinSamples,
			Tolerance:      defaults.Tolerance,
			DefaultFactors: factors,
			MinFactor:      defaults.MinFactor,
			MaxFactor:      defaults.MaxFactor,
		},
		Provider: TokenizerProviderConfig{
			AnthropicTrust: false,
			GeminiTrust:    true,
		},
	}
}

// RegistryConfig converts the configuration section into the registry's own
// configuration. The config package owns the YAML shape and the registry owns
// the runtime policy; this is the single mapping between them.
func (t TokenizerConfig) RegistryConfig() registry.Config {
	cfg := registry.DefaultConfig()
	cfg.Alpha = t.Calibration.Alpha
	cfg.MinSamples = t.Calibration.MinSamples
	cfg.Tolerance = t.Calibration.Tolerance
	cfg.MinFactor = t.Calibration.MinFactor
	cfg.MaxFactor = t.Calibration.MaxFactor
	if t.Calibration.DefaultFactors != nil {
		cfg.DefaultFactors = make(map[string]float64, len(t.Calibration.DefaultFactors))
		for key, value := range t.Calibration.DefaultFactors {
			cfg.DefaultFactors[key] = value
		}
	}
	if len(t.Overrides) > 0 {
		cfg.Overrides = make([]registry.FamilyRule, 0, len(t.Overrides))
		for _, rule := range t.Overrides {
			cfg.Overrides = append(cfg.Overrides, registry.FamilyRule{
				Match: strings.TrimSpace(rule.Match),
				Kind:  strings.ToLower(strings.TrimSpace(rule.Kind)),
			})
		}
	}
	return cfg
}

// applyTokenizerDefaults fills every omitted tokenizer field. The section is
// optional: an absent section inherits Enabled from context_compression and is
// otherwise fully defaulted, so existing configurations keep their behaviour.
func applyTokenizerDefaults(c *Config, root *yaml.Node) {
	defaults := DefaultTokenizerConfig()
	if !hasPath(root, "tokenizer") {
		defaults.Enabled = c.ContextCompression.Enabled
		c.Tokenizer = defaults
		return
	}
	t := c.Tokenizer
	if !hasPath(root, "tokenizer", "enabled") {
		// A compression deployment gets model-family counting automatically;
		// compression-disabled deployments stay on the legacy counter.
		t.Enabled = c.ContextCompression.Enabled
	}
	if !hasPath(root, "tokenizer", "calibration", "alpha") {
		t.Calibration.Alpha = defaults.Calibration.Alpha
	}
	if !hasPath(root, "tokenizer", "calibration", "min_samples") {
		t.Calibration.MinSamples = defaults.Calibration.MinSamples
	}
	if !hasPath(root, "tokenizer", "calibration", "tolerance") {
		t.Calibration.Tolerance = defaults.Calibration.Tolerance
	}
	if !hasPath(root, "tokenizer", "calibration", "default_factors") {
		t.Calibration.DefaultFactors = defaults.Calibration.DefaultFactors
	}
	if !hasPath(root, "tokenizer", "calibration", "min_factor") {
		t.Calibration.MinFactor = defaults.Calibration.MinFactor
	}
	if !hasPath(root, "tokenizer", "calibration", "max_factor") {
		t.Calibration.MaxFactor = defaults.Calibration.MaxFactor
	}
	if !hasPath(root, "tokenizer", "provider", "anthropic_trust") {
		t.Provider.AnthropicTrust = defaults.Provider.AnthropicTrust
	}
	if !hasPath(root, "tokenizer", "provider", "gemini_trust") {
		t.Provider.GeminiTrust = defaults.Provider.GeminiTrust
	}
	c.Tokenizer = t
}

// validateTokenizer checks the optional tokenizer section. Defaults have
// already been applied, so every field is present and only operator-written
// values can be invalid.
func (p *problems) validateTokenizer(c *Config) {
	t := c.Tokenizer
	cal := t.Calibration
	if math.IsNaN(cal.Alpha) || cal.Alpha <= 0 || cal.Alpha > 1 {
		p.addf("tokenizer.calibration.alpha: must be within (0, 1], got %v", cal.Alpha)
	}
	if cal.MinSamples <= 0 {
		p.addf("tokenizer.calibration.min_samples: must be > 0, got %d", cal.MinSamples)
	}
	if math.IsNaN(cal.Tolerance) || cal.Tolerance <= 0 || cal.Tolerance > 1 {
		p.addf("tokenizer.calibration.tolerance: must be within (0, 1], got %v", cal.Tolerance)
	}
	if math.IsNaN(cal.MinFactor) || cal.MinFactor <= 0 {
		p.addf("tokenizer.calibration.min_factor: must be > 0, got %v", cal.MinFactor)
	}
	if math.IsNaN(cal.MaxFactor) || cal.MaxFactor <= 0 {
		p.addf("tokenizer.calibration.max_factor: must be > 0, got %v", cal.MaxFactor)
	}
	if cal.MinFactor > 0 && cal.MaxFactor > 0 && cal.MinFactor > cal.MaxFactor {
		p.addf("tokenizer.calibration.min_factor: %v must not exceed max_factor %v", cal.MinFactor, cal.MaxFactor)
	}
	for key, value := range cal.DefaultFactors {
		name := strings.TrimSpace(key)
		if name == "" {
			p.addf("tokenizer.calibration.default_factors: keys must not be empty")
			continue
		}
		if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
			p.addf("tokenizer.calibration.default_factors[%s]: must be a positive finite number, got %v", name, value)
		}
	}
	for i, rule := range t.Overrides {
		field := fmt.Sprintf("tokenizer.overrides[%d]", i)
		match := strings.TrimSpace(rule.Match)
		if match == "" {
			p.addf("%s.match: must not be empty", field)
		} else if _, err := regexp.Compile(match); err != nil {
			p.addf("%s.match: %q is not a valid regular expression: %v", field, match, err)
		}
		if !registry.ValidKind(rule.Kind) {
			p.addf("%s.kind: must be one of %q, %q, %q, %q, %q, got %q",
				field, registry.KindTikToken, registry.KindHF, registry.KindProvider,
				registry.KindCalibrated, registry.KindFallback, rule.Kind)
		}
	}
	seenModels := make(map[string]bool, len(t.HF.Models))
	for i, model := range t.HF.Models {
		name := strings.TrimSpace(model)
		if name == "" {
			p.addf("tokenizer.hf.models[%d]: must not be empty", i)
			continue
		}
		if seenModels[name] {
			p.addf("tokenizer.hf.models: duplicate model %q", name)
		}
		seenModels[name] = true
	}
}
