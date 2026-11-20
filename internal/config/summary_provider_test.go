package config

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestSummaryProviderDefaultsAreDisabled(t *testing.T) {
	cfg, err := Parse(withoutCompressionSection(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	sp := cfg.ContextCompression.Preflight.SummaryProvider
	if sp.Enabled {
		t.Fatal("summary provider must default to disabled")
	}
	if sp.Protocol != SummaryProviderProtocolOpenAI {
		t.Fatalf("protocol = %q, want openai", sp.Protocol)
	}
	if sp.BaseURL != "https://api.deepseek.com" {
		t.Fatalf("base_url = %q", sp.BaseURL)
	}
	if sp.Model != "deepseek-flash" {
		t.Fatalf("model = %q", sp.Model)
	}
	if sp.APIKeyEnv != "DEEPSEEK_API_KEY" {
		t.Fatalf("api_key_env = %q", sp.APIKeyEnv)
	}
	if sp.Timeout != 60*time.Second {
		t.Fatalf("timeout = %s, want 60s", sp.Timeout)
	}
	if sp.FallbackToMain {
		t.Fatal("fallback_to_main must default to false")
	}
	if sp.Price.Currency != "USD" {
		t.Fatalf("currency = %q", sp.Price.Currency)
	}
	if sp.Price.InputPerMillion != 0.15 || sp.Price.OutputPerMillion != 0.6 || sp.Price.CacheReadPerMillion != 0.003 {
		t.Fatalf("off-peak defaults = %+v", sp.Price)
	}
}

func TestSummaryProviderPartialSectionKeepsDefaults(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
    summary_provider:
      enabled: true
      model: deepseek-custom
      price:
        output_per_million: 1.25
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	sp := cfg.ContextCompression.Preflight.SummaryProvider
	if !sp.Enabled {
		t.Fatal("explicit enabled=true was dropped")
	}
	if sp.Model != "deepseek-custom" {
		t.Fatalf("model = %q", sp.Model)
	}
	if sp.Protocol != "openai" || sp.APIKeyEnv != "DEEPSEEK_API_KEY" || sp.Timeout != 60*time.Second {
		t.Fatalf("omitted knobs lost their defaults: %+v", sp)
	}
	if sp.Price.Currency != "USD" || sp.Price.InputPerMillion != 0.15 || sp.Price.CacheReadPerMillion != 0.003 {
		t.Fatalf("omitted price knobs lost their defaults: %+v", sp.Price)
	}
	if sp.Price.OutputPerMillion != 1.25 {
		t.Fatalf("output price = %v, want 1.25", sp.Price.OutputPerMillion)
	}
}

func TestSummaryProviderAcceptsLoopbackHTTP(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
    summary_provider:
      enabled: true
      base_url: http://127.0.0.1:18080
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := cfg.ContextCompression.Preflight.SummaryProvider.BaseURL; got != "http://127.0.0.1:18080" {
		t.Fatalf("base_url = %q", got)
	}
}

func TestSummaryProviderRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"bad protocol", "      protocol: grpc\n", "summary_provider.protocol"},
		{"http non-loopback", "      base_url: http://api.deepseek.com\n", "summary_provider.base_url"},
		{"credentials in url", "      base_url: https://user:pass@api.deepseek.com\n", "userinfo"},
		{"query in url", "      base_url: https://api.deepseek.com?x=1\n", "query"},
		{"empty model", "      model: \"\"\n", "summary_provider.model"},
		{"bad key env", "      api_key_env: \"1 BAD-NAME\"\n", "summary_provider.api_key_env"},
		{"zero timeout", "      timeout: 0s\n", "summary_provider.timeout"},
		{"long timeout", "      timeout: 11m\n", "summary_provider.timeout"},
		{"empty currency", "      price:\n        currency: \"\"\n", "summary_provider.price.currency"},
		{"negative input price", "      price:\n        input_per_million: -0.1\n", "price.input_per_million"},
		{"negative output price", "      price:\n        output_per_million: -1\n", "price.output_per_million"},
		{"negative cache price", "      price:\n        cache_read_per_million: -1\n", "price.cache_read_per_million"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
    summary_provider:
      enabled: true
` + tc.extra
			_, err := Parse([]byte(body))
			if err == nil {
				t.Fatalf("configuration accepted, want a %q error", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestSummaryProviderExplicitDisableSticks(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
    summary_provider:
      enabled: false
      model: deepseek-custom
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	sp := cfg.ContextCompression.Preflight.SummaryProvider
	if sp.Enabled {
		t.Fatal("explicit enabled=false was dropped")
	}
	if sp.Model != "deepseek-custom" {
		t.Fatalf("model = %q", sp.Model)
	}
}

func TestValidateSummaryPriceRejectsNonFinite(t *testing.T) {
	var p problems
	validateSummaryPrice(&p, "input_per_million", math.NaN())
	validateSummaryPrice(&p, "output_per_million", math.Inf(1))
	if err := p.err(); err == nil {
		t.Fatal("non-finite prices must be rejected")
	}
}

func TestSummaryProviderAnthropicWithoutBaseURLUsesAnthropicDefault(t *testing.T) {
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  preflight:
    enabled: true
    summary_provider:
      enabled: true
      protocol: anthropic
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := cfg.ContextCompression.Preflight.SummaryProvider.BaseURL; got != "https://api.deepseek.com/anthropic" {
		t.Fatalf("base_url = %q, want the Anthropic default", got)
	}
}
