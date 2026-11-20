package main

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/registry"
)

func testTokenizerConfig(t *testing.T) config.TokenizerConfig {
	t.Helper()
	tk := config.DefaultTokenizerConfig()
	tk.Enabled = true
	return tk
}

// TestBuildTokenizerRegistryWithoutDatabase verifies the composition root can
// assemble and use the registry with no PostgreSQL and no network. HF tokenizers
// are embedded, so a DeepSeek count is a pure in-process operation.
func TestBuildTokenizerRegistryWithoutDatabase(t *testing.T) {
	reg, err := buildTokenizerRegistry(context.Background(), tokenizerDeps{
		Config:      testTokenizerConfig(t),
		Calibration: registry.NewMemoryCalibrationStore(),
	})
	if err != nil {
		t.Fatalf("buildTokenizerRegistry: %v", err)
	}
	result, err := reg.CountText(context.Background(), "deepseek-chat", "hello 世界")
	if err != nil {
		t.Fatalf("CountText: %v", err)
	}
	if result.Tokens <= 0 {
		t.Fatalf("tokens = %d", result.Tokens)
	}
	if result.Source != tokenize.SourceHF {
		t.Fatalf("source = %s, want hf", result.Source)
	}
	if result.Confidence != tokenize.ConfidenceMedium {
		t.Fatalf("confidence = %s, want medium", result.Confidence)
	}
}

// TestBuildTokenizerRegistryHFAllowlist verifies tokenizer.hf.models narrows the
// embedded families: a model outside the allowlist degrades to the calibrated
// fallback instead of using its HF tokenizer.
func TestBuildTokenizerRegistryHFAllowlist(t *testing.T) {
	tk := testTokenizerConfig(t)
	tk.HF.Models = []string{"qwen"}
	reg, err := buildTokenizerRegistry(context.Background(), tokenizerDeps{
		Config:      tk,
		Calibration: registry.NewMemoryCalibrationStore(),
	})
	if err != nil {
		t.Fatalf("buildTokenizerRegistry: %v", err)
	}
	result, err := reg.CountText(context.Background(), "deepseek-chat", "hello world")
	if err != nil {
		t.Fatalf("CountText: %v", err)
	}
	if result.Source == tokenize.SourceHF {
		t.Fatalf("deepseek used the HF counter despite the allowlist: %+v", result)
	}
	if result.Tokens <= 0 {
		t.Fatalf("fallback tokens = %d", result.Tokens)
	}
}

// TestBuildTokenizerRegistryUntrustedProviderFallsBack exercises the provider
// path without any HTTP call: Anthropic is untrusted by default, so routing
// claude to the provider counter must return ErrUntrusted internally and the
// registry must answer from the calibrated fallback.
func TestBuildTokenizerRegistryUntrustedProviderFallsBack(t *testing.T) {
	tk := testTokenizerConfig(t)
	tk.Overrides = []config.TokenizerOverrideConfig{{Match: "^claude-", Kind: "provider"}}
	reg, err := buildTokenizerRegistry(context.Background(), tokenizerDeps{
		Config:      tk,
		Calibration: registry.NewMemoryCalibrationStore(),
	})
	if err != nil {
		t.Fatalf("buildTokenizerRegistry: %v", err)
	}
	result, err := reg.CountText(context.Background(), "claude-3", "hello world")
	if err != nil {
		t.Fatalf("CountText: %v", err)
	}
	if result.Source == tokenize.SourceProvider {
		t.Fatalf("untrusted provider counter produced a count: %+v", result)
	}
	if result.Tokens <= 0 {
		t.Fatalf("fallback tokens = %d", result.Tokens)
	}
	// claude's default factor is 0.65, so the calibrated fallback must be
	// reported as such.
	if result.Source != tokenize.SourceCalibrated {
		t.Fatalf("source = %s, want calibrated", result.Source)
	}
	if result.Factor != 0.65 {
		t.Fatalf("factor = %v, want 0.65", result.Factor)
	}
}

func TestBuildTokenizerRegistryRejectsInvalidOverride(t *testing.T) {
	tk := testTokenizerConfig(t)
	tk.Overrides = []config.TokenizerOverrideConfig{{Match: "^claude-", Kind: "magic"}}
	if _, err := buildTokenizerRegistry(context.Background(), tokenizerDeps{
		Config:      tk,
		Calibration: registry.NewMemoryCalibrationStore(),
	}); err == nil {
		t.Fatal("invalid override kind was accepted")
	}
}

func TestGeminiConfigured(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	if geminiConfigured() {
		t.Fatal("gemini reported configured without a key")
	}
	t.Setenv("GOOGLE_API_KEY", "test-key")
	if !geminiConfigured() {
		t.Fatal("gemini key in GOOGLE_API_KEY was not detected")
	}
}
