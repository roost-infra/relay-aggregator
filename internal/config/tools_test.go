package config

import (
	"strings"
	"testing"
)

const enabledToolsYAML = `
tools:
  enabled: true
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
      secret_ref: "secret://env/DEEPSEEK_API_KEY"
  pricing:
    search:
      unit: call
      cost_usd: 0.00075
      price_minor: 7
  limits:
    max_calls_per_request: 3
    max_rounds: 2
  models: ["placeholder-chat"]
  exclude_models: ["excluded-model"]
`

func TestToolsDefaultsWhenAbsent(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimalValidYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Tools.Enabled {
		t.Fatal("tools enabled by default")
	}
	if cfg.Tools.Providers.DeepSeek.BaseURL != "https://api.deepseek.com" {
		t.Fatalf("base url = %q", cfg.Tools.Providers.DeepSeek.BaseURL)
	}
	if cfg.Tools.Limits.MaxCallsPerRequest != 8 || cfg.Tools.Limits.MaxRounds != 4 {
		t.Fatalf("limits = %d/%d", cfg.Tools.Limits.MaxCallsPerRequest, cfg.Tools.Limits.MaxRounds)
	}
	if cfg.Tools.Providers.DeepSeek.SecretRef != "" {
		t.Fatalf("secret ref = %q", cfg.Tools.Providers.DeepSeek.SecretRef)
	}
}

func TestToolsSectionParses(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimalValidYAML + enabledToolsYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !cfg.Tools.Enabled {
		t.Fatal("tools not enabled")
	}
	if cfg.Tools.Providers.DeepSeek.SecretRef != "secret://env/DEEPSEEK_API_KEY" {
		t.Fatalf("secret ref = %q", cfg.Tools.Providers.DeepSeek.SecretRef)
	}
	if cfg.Tools.Limits.MaxCallsPerRequest != 3 || cfg.Tools.Limits.MaxRounds != 2 {
		t.Fatalf("limits = %d/%d", cfg.Tools.Limits.MaxCallsPerRequest, cfg.Tools.Limits.MaxRounds)
	}
	if len(cfg.Tools.Models) != 1 || cfg.Tools.Models[0] != "placeholder-chat" {
		t.Fatalf("models = %v", cfg.Tools.Models)
	}
	if len(cfg.Tools.ExcludeModels) != 1 || cfg.Tools.ExcludeModels[0] != "excluded-model" {
		t.Fatalf("exclude models = %v", cfg.Tools.ExcludeModels)
	}
	price, ok := cfg.Tools.Pricing["search"]
	if !ok || price.Unit != "call" || price.CostUSD != 0.00075 || price.PriceMinor != 7 {
		t.Fatalf("pricing = %+v", cfg.Tools.Pricing)
	}
}

func TestToolsValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		section string
		want    string
	}{
		{
			name: "missing secret ref",
			section: `
tools:
  enabled: true
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
`,
			want: "secret_ref",
		},
		{
			name: "http base url",
			section: `
tools:
  enabled: true
  providers:
    deepseek:
      base_url: "http://api.deepseek.com"
      secret_ref: "secret://env/DEEPSEEK_API_KEY"
`,
			want: "must use https",
		},
		{
			name: "zero calls",
			section: `
tools:
  enabled: true
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
      secret_ref: "secret://env/DEEPSEEK_API_KEY"
  limits:
    max_calls_per_request: 0
    max_rounds: 4
`,
			want: "max_calls_per_request",
		},
		{
			name: "rounds too high",
			section: `
tools:
  enabled: true
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
      secret_ref: "secret://env/DEEPSEEK_API_KEY"
  limits:
    max_calls_per_request: 8
    max_rounds: 99
`,
			want: "max_rounds",
		},
		{
			name: "bad pricing unit",
			section: `
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
  pricing:
    search:
      unit: token
      cost_usd: 0.1
      price_minor: 1
`,
			want: "tools.pricing.search.unit",
		},
		{
			name: "model in both lists",
			section: `
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
  models: ["m"]
  exclude_models: ["m"]
`,
			want: "also appears",
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(minimalValidYAML + tc.section))
			if err == nil {
				t.Fatalf("parse succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestExampleConfigHasDisabledTools(t *testing.T) {
	t.Parallel()
	cfg, err := LoadFile(exampleConfigPath)
	if err != nil {
		t.Fatalf("load example: %v", err)
	}
	if cfg.Tools.Enabled {
		t.Fatal("example config enables real tool traffic")
	}
	if cfg.Tools.Providers.DeepSeek.SecretRef != "secret://env/DEEPSEEK_API_KEY" {
		t.Fatalf("example secret ref = %q", cfg.Tools.Providers.DeepSeek.SecretRef)
	}
	if len(cfg.Tools.Pricing) == 0 {
		t.Fatal("example pricing placeholder is missing")
	}
}

func TestToolsPricingDefaultsWhenSectionOmitsPricing(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimalValidYAML + `
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, name := range []string{"search", "fetch"} {
		price, ok := cfg.Tools.Pricing[name]
		if !ok {
			t.Fatalf("default price for %q is missing", name)
		}
		if price.EffectiveUnit() != "call" {
			t.Fatalf("%s unit = %q", name, price.EffectiveUnit())
		}
		if price.EffectiveUnitPriceMicro() != 7000 {
			t.Fatalf("%s unit price = %d, want 7000", name, price.EffectiveUnitPriceMicro())
		}
		if price.EffectiveProviderCostMicro() != 750 {
			t.Fatalf("%s provider cost = %d, want 750", name, price.EffectiveProviderCostMicro())
		}
		if !price.EnabledOrDefault() {
			t.Fatalf("%s is disabled", name)
		}
	}
}

func TestToolsPricingExplicitEmptyMapIsFreeMode(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimalValidYAML + `
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
  pricing: {}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cfg.Tools.Pricing) != 0 {
		t.Fatalf("pricing = %+v, want an explicit empty free-mode map", cfg.Tools.Pricing)
	}
}

func TestToolsPricingLegacyFieldsConvertToMicro(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimalValidYAML + enabledToolsYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	price := cfg.Tools.Pricing["search"]
	if got := price.EffectiveUnitPriceMicro(); got != 7000 {
		t.Fatalf("legacy price_minor 7 -> %d micro, want 7000", got)
	}
	if got := price.EffectiveProviderCostMicro(); got != 750 {
		t.Fatalf("legacy cost_usd 0.00075 -> %d micro, want 750", got)
	}
	if !price.EnabledOrDefault() {
		t.Fatal("an entry without enabled must default to enabled")
	}
}

func TestToolsPricingSubMinorMicro(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimalValidYAML + `
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
  pricing:
    ocr:
      unit: page
      unit_price_micro: 200
      provider_cost_micro: 100
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	price := cfg.Tools.Pricing["ocr"]
	if price.EffectiveUnitPriceMicro() != 200 || price.EffectiveUnit() != "page" {
		t.Fatalf("ocr price = %+v", price)
	}
}

func TestToolsPricingValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pricing string
		want    string
	}{
		{
			name: "negative micro price",
			pricing: `
  pricing:
    search:
      unit: call
      unit_price_micro: -1
`,
			want: "unit_price_micro",
		},
		{
			name: "negative provider cost",
			pricing: `
  pricing:
    search:
      unit: call
      unit_price_micro: 7000
      provider_cost_micro: -1
`,
			want: "provider_cost_micro",
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			section := `
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
` + tc.pricing
			_, err := Parse([]byte(minimalValidYAML + section))
			if err == nil {
				t.Fatalf("parse succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}

	// An entry may omit the price or be disabled: it is simply not advertised by
	// the registry, which logs a content-free warning.
	for _, section := range []string{
		`
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
  pricing:
    search:
      enabled: true
`,
		`
tools:
  enabled: false
  providers:
    deepseek:
      base_url: "https://api.deepseek.com"
  pricing:
    search:
      enabled: false
`,
	} {
		if _, err := Parse([]byte(minimalValidYAML + section)); err != nil {
			t.Fatalf("unpriced entry rejected: %v", err)
		}
	}
}

func TestExampleToolPricingIsBillable(t *testing.T) {
	t.Parallel()
	cfg, err := LoadFile(exampleConfigPath)
	if err != nil {
		t.Fatalf("load example: %v", err)
	}
	for _, name := range []string{"search", "fetch"} {
		price, ok := cfg.Tools.Pricing[name]
		if !ok {
			t.Fatalf("example pricing for %q is missing", name)
		}
		if !price.EnabledOrDefault() || price.EffectiveUnitPriceMicro() != 7000 {
			t.Fatalf("example %s pricing = %+v", name, price)
		}
		if price.EffectiveProviderCostMicro() != 750 {
			t.Fatalf("example %s provider cost = %d", name, price.EffectiveProviderCostMicro())
		}
	}
}
