package config

import (
	"strings"
	"testing"
)

func TestTokenizerDefaultsFollowCompression(t *testing.T) {
	// The base document has neither context_compression nor tokenizer.
	base := withoutCompressionSection(t)

	cfg, err := Parse(base)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Tokenizer.Enabled {
		t.Fatal("tokenizer enabled without compression")
	}
	defaults := DefaultTokenizerConfig()
	if cfg.Tokenizer.Calibration.Alpha != defaults.Calibration.Alpha ||
		cfg.Tokenizer.Calibration.MinSamples != defaults.Calibration.MinSamples ||
		cfg.Tokenizer.Calibration.Tolerance != defaults.Calibration.Tolerance ||
		cfg.Tokenizer.Calibration.MinFactor != defaults.Calibration.MinFactor ||
		cfg.Tokenizer.Calibration.MaxFactor != defaults.Calibration.MaxFactor {
		t.Fatalf("calibration defaults not applied: %+v", cfg.Tokenizer.Calibration)
	}
	if got := cfg.Tokenizer.Calibration.DefaultFactors["anthropic"]; got != 0.65 {
		t.Fatalf("anthropic default factor = %v, want 0.65", got)
	}
	if got := cfg.Tokenizer.Calibration.DefaultFactors["unknown"]; got != 0.6 {
		t.Fatalf("unknown default factor = %v, want 0.6", got)
	}
	if cfg.Tokenizer.Provider.AnthropicTrust {
		t.Fatal("anthropic_trust should default to false")
	}
	if !cfg.Tokenizer.Provider.GeminiTrust {
		t.Fatal("gemini_trust should default to true")
	}
}

func TestTokenizerEnabledDefaultsToCompressionEnabled(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.ContextCompression.Enabled || !cfg.Tokenizer.Enabled {
		t.Fatalf("compression=%v tokenizer=%v, want both enabled", cfg.ContextCompression.Enabled, cfg.Tokenizer.Enabled)
	}
}

func TestTokenizerExplicitEnabledWins(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
tokenizer:
  enabled: false
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Tokenizer.Enabled {
		t.Fatal("explicit tokenizer.enabled=false was ignored")
	}
}

func TestTokenizerSectionParsesOverridesAndCalibration(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
tokenizer:
  enabled: true
  overrides:
    - match: "^claude-"
      kind: calibrated
    - match: "^gpt-4o"
      kind: tiktoken
  calibration:
    alpha: 0.3
    min_samples: 8
    tolerance: 0.2
    default_factors:
      anthropic: 0.7
      unknown: 0.55
    min_factor: 0.25
    max_factor: 2.5
  hf:
    models: [qwen3, deepseek-v4]
  provider:
    anthropic_trust: true
    gemini_trust: false
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tk := cfg.Tokenizer
	if !tk.Enabled || len(tk.Overrides) != 2 || tk.Overrides[0].Kind != "calibrated" {
		t.Fatalf("overrides = %+v", tk.Overrides)
	}
	if tk.Calibration.Alpha != 0.3 || tk.Calibration.MinSamples != 8 || tk.Calibration.Tolerance != 0.2 {
		t.Fatalf("calibration = %+v", tk.Calibration)
	}
	if tk.Calibration.MinFactor != 0.25 || tk.Calibration.MaxFactor != 2.5 {
		t.Fatalf("factor bounds = %v/%v", tk.Calibration.MinFactor, tk.Calibration.MaxFactor)
	}
	if tk.Calibration.DefaultFactors["anthropic"] != 0.7 || tk.Calibration.DefaultFactors["unknown"] != 0.55 {
		t.Fatalf("default factors = %+v", tk.Calibration.DefaultFactors)
	}
	if len(tk.HF.Models) != 2 || tk.HF.Models[0] != "qwen3" {
		t.Fatalf("hf models = %+v", tk.HF.Models)
	}
	if !tk.Provider.AnthropicTrust || tk.Provider.GeminiTrust {
		t.Fatalf("provider trust = %+v", tk.Provider)
	}

	reg := tk.RegistryConfig()
	if reg.Alpha != 0.3 || reg.MinSamples != 8 || reg.Tolerance != 0.2 {
		t.Fatalf("registry config = %+v", reg)
	}
	if len(reg.Overrides) != 2 || reg.Overrides[0].Match != "^claude-" {
		t.Fatalf("registry overrides = %+v", reg.Overrides)
	}
	if reg.DefaultFactors["anthropic"] != 0.7 {
		t.Fatalf("registry default factors = %+v", reg.DefaultFactors)
	}
}

func TestTokenizerValidation(t *testing.T) {
	base := func() *Config {
		body := string(withoutCompressionSection(t)) + `
tokenizer:
  enabled: true
`
		cfg, err := Parse([]byte(body))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return cfg
	}

	cases := []struct {
		name   string
		mutate func(*TokenizerConfig)
		want   string
	}{
		{"alpha", func(t *TokenizerConfig) { t.Calibration.Alpha = 0 }, "calibration.alpha"},
		{"alpha above one", func(t *TokenizerConfig) { t.Calibration.Alpha = 1.5 }, "calibration.alpha"},
		{"min samples", func(t *TokenizerConfig) { t.Calibration.MinSamples = 0 }, "min_samples"},
		{"tolerance", func(t *TokenizerConfig) { t.Calibration.Tolerance = 0 }, "tolerance"},
		{"min factor", func(t *TokenizerConfig) { t.Calibration.MinFactor = 0 }, "min_factor"},
		{"factor order", func(t *TokenizerConfig) {
			t.Calibration.MinFactor = 4
			t.Calibration.MaxFactor = 3
		}, "must not exceed max_factor"},
		{"default factor", func(t *TokenizerConfig) {
			t.Calibration.DefaultFactors["bad"] = -1
		}, "default_factors"},
		{"override kind", func(t *TokenizerConfig) {
			t.Overrides = []TokenizerOverrideConfig{{Match: "^x", Kind: "magic"}}
		}, "kind"},
		{"override regex", func(t *TokenizerConfig) {
			t.Overrides = []TokenizerOverrideConfig{{Match: "(", Kind: "fallback"}}
		}, "match"},
		{"override empty match", func(t *TokenizerConfig) {
			t.Overrides = []TokenizerOverrideConfig{{Match: " ", Kind: "fallback"}}
		}, "match"},
		{"duplicate hf model", func(t *TokenizerConfig) {
			t.HF.Models = []string{"qwen", "qwen"}
		}, "duplicate model"},
		{"empty hf model", func(t *TokenizerConfig) {
			t.HF.Models = []string{" "}
		}, "hf.models"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg.Tokenizer)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want containing %q", err, tc.want)
			}
		})
	}
}
