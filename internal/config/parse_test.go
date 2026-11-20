package config

import (
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

const exampleConfigPath = "../../configs/aggregator.example.yaml"

// minimalValidYAML is a complete configuration used as the base for the
// validation table. Every field that has no documented default is spelled out.
const minimalValidYAML = `version: 1
server:
  listen: "127.0.0.1:8080"
  max_body_bytes: 1048576
  request_timeout: 60s
  max_in_flight: 128
  max_in_flight_per_subject: 4
  metrics_listen: ""
platform:
  base_url: "https://platform.example.invalid"
  auth_timeout: 2s
  billing_timeout: 3s
  fail_closed: true
  paths:
    introspect: "/v1/introspect"
    reserve: "/v1/reservations"
    settle: "/v1/reservations/{reservation_id}/settle"
    release: "/v1/reservations/{reservation_id}/release"
    operation: "/v1/operations/{idempotency_key}"
billing:
  minor_unit_scale: 1000000
  rounding: half_away_from_zero
  default_max_output_tokens: 4096
  require_max_tokens: true
  reservation_headroom_bps: 500
  reservation_ttl: 15m
  allow_degraded_balance_deduct: false
  pricing_mode: multiplier
routing:
  price_source: configured
  default_strategy: cheapest
  decision_budget: 10ms
  max_attempts: 2
  overall_deadline: 55s
  switch_after_send: false
  no_price_policy: reject
  price_snapshot_ttl: 5m
  backoff_initial: 20ms
  backoff_max: 200ms
  circuit_breaker:
    enabled: true
    failure_threshold: 5
    failure_ratio_bps: 5000
    window: 30s
    min_requests: 10
    cooldown: 30s
    half_open_successes: 2
  latency_weights:
    latency_bps: 7000
    price_bps: 3000
    default_latency: 500ms
stream:
  enforce_include_usage: true
  idle_timeout: 60s
storage:
  backend: memory
  postgres_dsn_secret_ref: ""
  redis_url_secret_ref: ""
upstreams:
  - id: upstream-a
    base_url: "https://upstream-a.example.invalid/v1"
    secret_ref: "secret://placeholder/upstream-a"
    priority: 10
    weight: 100
    timeout: 30s
    max_in_flight: 32
    health_check:
      enabled: false
      path: "/health"
      interval: 30s
      timeout: 2s
      expect_status: 200
      may_incur_cost: false
    models:
      - public_name: placeholder-chat
        capabilities: ["chat"]
        currency: CREDIT
        input_minor_per_million: 1000000
        output_minor_per_million: 2000000
        cache_read_minor_per_million: 100000
        cache_write_minor_per_million: 200000
  - id: upstream-b
    base_url: "https://upstream-b.example.invalid/v1"
    secret_ref: "secret://placeholder/upstream-b"
    priority: 20
    weight: 100
    timeout: 30s
    max_in_flight: 32
    models:
      - public_name: placeholder-chat
        capabilities: ["chat"]
        currency: USD
        input_minor_per_million: 1500000
        output_minor_per_million: 2500000
        cache_read_minor_per_million: 150000
        cache_write_minor_per_million: 250000
models:
  - public_name: placeholder-chat
    capabilities: ["chat"]
    pricing_mode: multiplier
    downstream_multiplier_bps: 12000
    strategy: ""
`

// Blocks used by tests that remove or replace whole sections.
const (
	circuitBreakerBlock = `  circuit_breaker:
    enabled: true
    failure_threshold: 5
    failure_ratio_bps: 5000
    window: 30s
    min_requests: 10
    cooldown: 30s
    half_open_successes: 2
`
	latencyWeightsBlock = `  latency_weights:
    latency_bps: 7000
    price_bps: 3000
    default_latency: 500ms
`
	storageBlock = `storage:
  backend: memory
  postgres_dsn_secret_ref: ""
  redis_url_secret_ref: ""
`
	streamBlock = `stream:
  enforce_include_usage: true
  idle_timeout: 60s
`
	healthCheckBlock = `    health_check:
      enabled: false
      path: "/health"
      interval: 30s
      timeout: 2s
      expect_status: 200
      may_incur_cost: false
`
)

func mustParse(t *testing.T, document string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(document))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return cfg
}

func replaceOnce(t *testing.T, document, old, replacement string) string {
	t.Helper()
	if !strings.Contains(document, old) {
		t.Fatalf("test fixture does not contain %q", old)
	}
	return strings.Replace(document, old, replacement, 1)
}

func removeOnce(t *testing.T, document, block string) string {
	t.Helper()
	return replaceOnce(t, document, block, "")
}

func TestLoadFileExample(t *testing.T) {
	cfg, err := LoadFile(exampleConfigPath)
	if err != nil {
		t.Fatalf("LoadFile(%q) error = %v", exampleConfigPath, err)
	}
	if cfg.Version != SupportedVersion {
		t.Errorf("Version = %d, want %d", cfg.Version, SupportedVersion)
	}
	if cfg.Server.Listen != "127.0.0.1:8080" {
		t.Errorf("Server.Listen = %q", cfg.Server.Listen)
	}
	if cfg.Server.MetricsListen != "" {
		t.Errorf("Server.MetricsListen = %q, want empty (disabled)", cfg.Server.MetricsListen)
	}
	if cfg.Storage.Backend != StorageBackendPostgres {
		t.Errorf("Storage.Backend = %q, want %q", cfg.Storage.Backend, StorageBackendPostgres)
	}
	if !cfg.Routing.CircuitBreaker.Enabled {
		t.Error("Routing.CircuitBreaker.Enabled = false, want true in the example")
	}
	if cfg.Routing.LatencyWeights.LatencyBPS != 7000 || cfg.Routing.LatencyWeights.PriceBPS != 3000 {
		t.Errorf("Routing.LatencyWeights = %+v", cfg.Routing.LatencyWeights)
	}
	if len(cfg.Upstreams) != 2 {
		t.Errorf("len(Upstreams) = %d, want 2", len(cfg.Upstreams))
	}
	if len(cfg.Models) != 1 {
		t.Errorf("len(Models) = %d, want 1", len(cfg.Models))
	}
	if cfg.Models[0].PublicName != "placeholder-chat" {
		t.Errorf("Models[0].PublicName = %q", cfg.Models[0].PublicName)
	}
	sum, err := cfg.Checksum()
	if err != nil {
		t.Fatalf("Checksum() error = %v", err)
	}
	if len(sum) != sha256HexLength {
		t.Errorf("Checksum() length = %d, want %d", len(sum), sha256HexLength)
	}
}

func TestLoadFileMissing(t *testing.T) {
	_, err := LoadFile(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	if err == nil {
		t.Fatal("LoadFile() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Errorf("LoadFile() error = %q, want it to mention read", err)
	}
}

func TestParseRejectsUnknownKeys(t *testing.T) {
	cases := []struct {
		name     string
		document string
	}{
		{
			name:     "top-level",
			document: minimalValidYAML + "unknown_option: true\n",
		},
		{
			name:     "server",
			document: replaceOnce(t, minimalValidYAML, "  max_body_bytes: 1048576\n", "  max_body_bytes: 1048576\n  tls_skip_verify: true\n"),
		},
		{
			name:     "billing",
			document: replaceOnce(t, minimalValidYAML, "  allow_degraded_balance_deduct: false\n", "  allow_degraded_balance_deduct: false\n  stack: true\n"),
		},
		{
			name:     "routing",
			document: replaceOnce(t, minimalValidYAML, "  switch_after_send: false\n", "  switch_after_send: false\n  switch_on_5xx: true\n"),
		},
		{
			name:     "upstream",
			document: replaceOnce(t, minimalValidYAML, "    timeout: 30s\n    max_in_flight: 32\n    health_check:", "    timeout: 30s\n    max_in_flight: 32\n    insecure_skip_verify: true\n    health_check:"),
		},
		{
			name:     "upstream model",
			document: replaceOnce(t, minimalValidYAML, "        cache_write_minor_per_million: 200000\n", "        cache_write_minor_per_million: 200000\n        vision: true\n"),
		},
		{
			name:     "model",
			document: replaceOnce(t, minimalValidYAML, "    strategy: \"\"\n", "    strategy: \"\"\n    stack: true\n"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.document)); err == nil {
				t.Fatal("Parse() error = nil, want unknown field error")
			} else if !strings.Contains(err.Error(), "not found in type") {
				t.Fatalf("Parse() error = %q, want a field-not-found error", err)
			}
		})
	}
}

func TestParseRejectsMalformedInput(t *testing.T) {
	cases := []struct {
		name     string
		document string
	}{
		{name: "empty", document: ""},
		{name: "whitespace only", document: " \n\t\n"},
		{name: "unparsable", document: "version: [\n"},
		{name: "wrong scalar type", document: replaceOnce(t, minimalValidYAML, "  max_body_bytes: 1048576\n", "  max_body_bytes: not-a-number\n")},
		{name: "integer is not a duration", document: replaceOnce(t, minimalValidYAML, "  request_timeout: 60s\n", "  request_timeout: 60\n")},
		{name: "unparsable duration", document: replaceOnce(t, minimalValidYAML, "  request_timeout: 60s\n", "  request_timeout: soon\n")},
		{name: "multiple documents", document: minimalValidYAML + "---\nversion: 1\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.document)); err == nil {
				t.Fatal("Parse() error = nil, want an error")
			}
		})
	}
}

func TestParseValidates(t *testing.T) {
	// Parse must call Validate: a well-formed document with a bad version is
	// still rejected.
	document := replaceOnce(t, minimalValidYAML, "version: 1\n", "version: 99\n")
	if _, err := Parse([]byte(document)); err == nil {
		t.Fatal("Parse() error = nil, want validation error for version 99")
	}
}

func TestParseAppliesDefaults(t *testing.T) {
	t.Run("fail_closed", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, "  fail_closed: true\n"))
		if !cfg.Platform.FailClosed {
			t.Error("Platform.FailClosed = false, want default true")
		}
	})
	t.Run("require_max_tokens", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, "  require_max_tokens: true\n"))
		if !cfg.Billing.RequireMaxTokens {
			t.Error("Billing.RequireMaxTokens = false, want default true")
		}
	})
	t.Run("rounding", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, "  rounding: half_away_from_zero\n"))
		if cfg.Billing.Rounding != RoundingHalfAwayFromZero {
			t.Errorf("Billing.Rounding = %q", cfg.Billing.Rounding)
		}
	})
	t.Run("price_source", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, "  price_source: configured\n"))
		if cfg.Routing.PriceSource != PriceSourceConfigured {
			t.Errorf("Routing.PriceSource = %q", cfg.Routing.PriceSource)
		}
	})
	t.Run("default_strategy", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, "  default_strategy: cheapest\n"))
		if cfg.Routing.DefaultStrategy != StrategyCheapest {
			t.Errorf("Routing.DefaultStrategy = %q", cfg.Routing.DefaultStrategy)
		}
	})
	t.Run("stream", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, streamBlock))
		if !cfg.Stream.EnforceIncludeUsage {
			t.Error("Stream.EnforceIncludeUsage = false, want default true")
		}
		if cfg.Stream.IdleTimeout != defaultStreamIdleTimeout {
			t.Errorf("Stream.IdleTimeout = %s, want default %s", cfg.Stream.IdleTimeout, defaultStreamIdleTimeout)
		}
	})
	t.Run("no_price_policy", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, "  no_price_policy: reject\n"))
		if cfg.Routing.NoPricePolicy != NoPricePolicyReject {
			t.Errorf("Routing.NoPricePolicy = %q", cfg.Routing.NoPricePolicy)
		}
	})
	t.Run("storage backend", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, storageBlock))
		if cfg.Storage.Backend != StorageBackendMemory {
			t.Errorf("Storage.Backend = %q, want default %q", cfg.Storage.Backend, StorageBackendMemory)
		}
	})
	t.Run("circuit breaker", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, circuitBreakerBlock))
		cb := cfg.Routing.CircuitBreaker
		if !cb.Enabled {
			t.Error("CircuitBreaker.Enabled = false, want default true")
		}
		if cb.FailureThreshold != 5 || cb.FailureRatioBPS != 5000 || cb.Window != 30*time.Second ||
			cb.MinRequests != 10 || cb.Cooldown != 30*time.Second || cb.HalfOpenSuccesses != 2 {
			t.Errorf("CircuitBreaker defaults = %+v", cb)
		}
	})
	t.Run("empty latency weights are allowed when unused", func(t *testing.T) {
		cfg := mustParse(t, removeOnce(t, minimalValidYAML, latencyWeightsBlock))
		if cfg.Routing.LatencyWeights != (LatencyWeightsConfig{}) {
			t.Errorf("Routing.LatencyWeights = %+v, want zero value", cfg.Routing.LatencyWeights)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v, want nil", err)
		}
	})
}

func TestParseRespectsExplicitValues(t *testing.T) {
	// Defaults must never overwrite a value the operator wrote, even when it
	// is the zero value.
	t.Run("explicit zero circuit breaker threshold", func(t *testing.T) {
		document := replaceOnce(t, minimalValidYAML, "    failure_threshold: 5\n", "    failure_threshold: 0\n")
		if _, err := Parse([]byte(document)); err == nil {
			t.Fatal("Parse() error = nil, want failure_threshold: 0 to be rejected")
		}
	})
	t.Run("explicit false require_max_tokens", func(t *testing.T) {
		document := replaceOnce(t, minimalValidYAML, "  require_max_tokens: true\n", "  require_max_tokens: false\n")
		cfg := mustParse(t, document)
		if cfg.Billing.RequireMaxTokens {
			t.Error("Billing.RequireMaxTokens = true, want explicit false to be kept")
		}
	})
	t.Run("explicit false fail_closed is rejected", func(t *testing.T) {
		document := replaceOnce(t, minimalValidYAML, "  fail_closed: true\n", "  fail_closed: false\n")
		if _, err := Parse([]byte(document)); err == nil {
			t.Fatal("Parse() error = nil, want fail_closed: false to be rejected")
		}
	})
	t.Run("explicit stream options are kept", func(t *testing.T) {
		document := replaceOnce(t, minimalValidYAML, "  enforce_include_usage: true\n", "  enforce_include_usage: false\n")
		document = replaceOnce(t, document, "  idle_timeout: 60s\n", "  idle_timeout: 5s\n")
		cfg := mustParse(t, document)
		if cfg.Stream.EnforceIncludeUsage {
			t.Error("Stream.EnforceIncludeUsage = true, want explicit false to be kept")
		}
		if cfg.Stream.IdleTimeout != 5*time.Second {
			t.Errorf("Stream.IdleTimeout = %s, want 5s", cfg.Stream.IdleTimeout)
		}
	})
}

const sha256HexLength = 64

func TestChecksum(t *testing.T) {
	t.Run("stable across loads", func(t *testing.T) {
		first, err := LoadFile(exampleConfigPath)
		if err != nil {
			t.Fatalf("LoadFile() error = %v", err)
		}
		second, err := LoadFile(exampleConfigPath)
		if err != nil {
			t.Fatalf("LoadFile() error = %v", err)
		}
		firstSum, err := first.Checksum()
		if err != nil {
			t.Fatalf("Checksum() error = %v", err)
		}
		secondSum, err := second.Checksum()
		if err != nil {
			t.Fatalf("Checksum() error = %v", err)
		}
		if firstSum != secondSum {
			t.Errorf("Checksum() = %q and %q, want stable", firstSum, secondSum)
		}
		if len(firstSum) != sha256HexLength {
			t.Errorf("Checksum() length = %d, want %d", len(firstSum), sha256HexLength)
		}
		if _, err := hex.DecodeString(firstSum); err != nil {
			t.Errorf("Checksum() = %q is not hex: %v", firstSum, err)
		}
	})
	t.Run("sensitive to changes", func(t *testing.T) {
		original := mustParse(t, minimalValidYAML)
		originalSum, err := original.Checksum()
		if err != nil {
			t.Fatalf("Checksum() error = %v", err)
		}
		changed := mustParse(t, minimalValidYAML)
		changed.Billing.ReservationHeadroomBPS = 600
		changedSum, err := changed.Checksum()
		if err != nil {
			t.Fatalf("Checksum() error = %v", err)
		}
		if originalSum == changedSum {
			t.Error("Checksum() did not change after a configuration change")
		}
	})
	t.Run("equal after defaulting", func(t *testing.T) {
		explicit := mustParse(t, minimalValidYAML)
		explicitSum, err := explicit.Checksum()
		if err != nil {
			t.Fatalf("Checksum() error = %v", err)
		}
		defaulted := mustParse(t, removeOnce(t, minimalValidYAML, "  require_max_tokens: true\n"))
		defaultedSum, err := defaulted.Checksum()
		if err != nil {
			t.Fatalf("Checksum() error = %v", err)
		}
		if explicitSum != defaultedSum {
			t.Errorf("Checksum() differs for semantically equal configs: %q vs %q", explicitSum, defaultedSum)
		}
	})
	t.Run("rejects invalid configuration", func(t *testing.T) {
		if _, err := (&Config{}).Checksum(); err == nil {
			t.Fatal("Checksum() error = nil for an empty configuration")
		}
		var nilConfig *Config
		if _, err := nilConfig.Checksum(); err == nil {
			t.Fatal("Checksum() error = nil for a nil configuration")
		}
	})
}

func TestLookupHelpers(t *testing.T) {
	cfg := mustParse(t, minimalValidYAML)
	model, ok := cfg.Model("placeholder-chat")
	if !ok {
		t.Fatal("Model(placeholder-chat) not found")
	}
	if model.PricingMode != PricingModeMultiplier {
		t.Errorf("Model().PricingMode = %q", model.PricingMode)
	}
	if _, ok := cfg.Model("missing"); ok {
		t.Error("Model(missing) found, want not found")
	}
	upstream, ok := cfg.UpstreamByID("upstream-b")
	if !ok {
		t.Fatal("UpstreamByID(upstream-b) not found")
	}
	if upstream.Priority != 20 {
		t.Errorf("UpstreamByID().Priority = %d, want 20", upstream.Priority)
	}
	if _, ok := cfg.UpstreamByID("missing"); ok {
		t.Error("UpstreamByID(missing) found, want not found")
	}
}

// TestParseLongContextTiersAndPeakWindows proves the optional pricing keys are
// accepted by the strict decoder and decoded into ModelConfig.
func TestParseLongContextTiersAndPeakWindows(t *testing.T) {
	document := replaceOnce(t, minimalValidYAML, `    downstream_multiplier_bps: 12000
    strategy: ""
`, `    downstream_multiplier_bps: 12000
    strategy: ""
    tiers:
      - max_input_tokens: 272000
        input_minor_per_million: 1000000
        output_minor_per_million: 2000000
        cache_read_minor_per_million: 100000
        cache_write_minor_per_million: 200000
      - max_input_tokens: 0
        input_minor_per_million: 3000000
        output_minor_per_million: 6000000
        cache_read_minor_per_million: 300000
        cache_write_minor_per_million: 600000
    peak_windows:
      - weekdays: [1, 2, 3, 4, 5]
        start: "09:00"
        end: "12:00"
        timezone: "Asia/Shanghai"
        multiplier_bps: 15000
      - weekdays: [6, 7]
        start: "14:00"
        end: "18:00"
        timezone: "Asia/Shanghai"
        multiplier_bps: 12500
`)
	cfg := mustParse(t, document)
	if len(cfg.Models) != 1 {
		t.Fatalf("len(Models) = %d, want 1", len(cfg.Models))
	}
	model := cfg.Models[0]
	if len(model.Tiers) != 2 {
		t.Fatalf("len(Tiers) = %d, want 2", len(model.Tiers))
	}
	first := model.Tiers[0]
	if first.MaxInputTokens != 272000 || first.InputMinorPerMillion != 1000000 ||
		first.OutputMinorPerMillion != 2000000 || first.CacheReadMinorPerMillion != 100000 ||
		first.CacheWriteMinorPerMillion != 200000 {
		t.Fatalf("Tiers[0] = %+v", first)
	}
	if last := model.Tiers[1]; last.MaxInputTokens != 0 || last.InputMinorPerMillion != 3000000 {
		t.Fatalf("Tiers[1] = %+v", last)
	}
	if len(model.PeakWindows) != 2 {
		t.Fatalf("len(PeakWindows) = %d, want 2", len(model.PeakWindows))
	}
	window := model.PeakWindows[0]
	if len(window.Weekdays) != 5 || window.Start != "09:00" || window.End != "12:00" ||
		window.Timezone != "Asia/Shanghai" || window.MultiplierBPS != 15000 {
		t.Fatalf("PeakWindows[0] = %+v", window)
	}
	if weekend := model.PeakWindows[1]; weekend.MultiplierBPS != 12500 || len(weekend.Weekdays) != 2 {
		t.Fatalf("PeakWindows[1] = %+v", weekend)
	}
}

// TestParseRejectsUnknownTierKeys keeps the nested structs under strict
// decoding: a misspelled tier key must not silently fall back to a flat price.
func TestParseRejectsUnknownTierKeys(t *testing.T) {
	document := replaceOnce(t, minimalValidYAML, `    downstream_multiplier_bps: 12000
`, `    downstream_multiplier_bps: 12000
    tiers:
      - max_input_tokens: 272000
        input_minor_per_million_typo: 1
`)
	if _, err := Parse([]byte(document)); err == nil {
		t.Fatal("Parse() error = nil, want an unknown-key rejection")
	} else if !strings.Contains(err.Error(), "input_minor_per_million_typo") {
		t.Fatalf("Parse() error = %q, want it to mention the unknown tier key", err)
	}
}

// roostConfigPath is the live FYT-facing configuration. The test keeps the
// long-context tiers and peak windows from fyt-prices.json loadable and wired
// to the catalog base price.
const roostConfigPath = "../../configs/fixtures/long-context.yaml"

func TestLoadFileRoostLongContextPricing(t *testing.T) {
	cfg, err := LoadFile(roostConfigPath)
	if err != nil {
		t.Fatalf("LoadFile(%q) error = %v", roostConfigPath, err)
	}
	baseFor := func(name string) (pricing.Price, bool) {
		for _, up := range cfg.Upstreams {
			for _, m := range up.Models {
				if m.PublicName == name {
					return pricing.Price{
						Currency:   m.Currency,
						Input:      m.InputMinorPerMillion,
						Output:     m.OutputMinorPerMillion,
						CacheRead:  m.CacheReadMinorPerMillion,
						CacheWrite: m.CacheWriteMinorPerMillion,
					}, true
				}
			}
		}
		return pricing.Price{}, false
	}
	peakStart := time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC) // Monday 09:30 Asia/Shanghai
	offPeak := time.Date(2026, time.January, 5, 5, 0, 0, 0, time.UTC)    // Monday 13:00 Asia/Shanghai

	// gpt-6-astra: two tiers at the 272k boundary.
	astra, ok := cfg.Model("gpt-6-astra")
	if !ok {
		t.Fatal("gpt-6-astra is missing from configs/roost.yaml")
	}
	if len(astra.Tiers) != 2 || astra.Tiers[0].MaxInputTokens != 272000 || astra.Tiers[1].MaxInputTokens != 0 {
		t.Fatalf("gpt-6-astra tiers = %+v", astra.Tiers)
	}
	astraBase, ok := baseFor("gpt-6-astra")
	if !ok {
		t.Fatal("gpt-6-astra has no upstream price")
	}
	astraCard, err := astra.RateCard(astraBase)
	if err != nil {
		t.Fatalf("gpt-6-astra rate card: %v", err)
	}
	short, err := astraCard.PriceFor(272000, peakStart)
	if err != nil {
		t.Fatalf("gpt-6-astra PriceFor short: %v", err)
	}
	if short.Input != 1496000 || short.Output != 7480000 || short.CacheRead != 149600 || short.CacheWrite != 1870000 {
		t.Fatalf("gpt-6-astra short tier = %+v", short)
	}
	long, err := astraCard.PriceFor(272001, peakStart)
	if err != nil {
		t.Fatalf("gpt-6-astra PriceFor long: %v", err)
	}
	if long.Input != 2992000 || long.Output != 11220000 || long.CacheRead != 299200 || long.CacheWrite != 3740000 {
		t.Fatalf("gpt-6-astra long tier = %+v", long)
	}

	// gemini-3.1-pro: the manifest switches at 200k.
	gemini, ok := cfg.Model("gemini-3.1-pro")
	if !ok {
		t.Fatal("gemini-3.1-pro is missing from configs/roost.yaml")
	}
	geminiBase, _ := baseFor("gemini-3.1-pro")
	geminiCard, err := gemini.RateCard(geminiBase)
	if err != nil {
		t.Fatalf("gemini-3.1-pro rate card: %v", err)
	}
	at199999, _ := geminiCard.PriceFor(199999, peakStart)
	at200000, _ := geminiCard.PriceFor(200000, peakStart)
	if at199999.Input != 1496000 || at200000.Input != 2992000 {
		t.Fatalf("gemini boundary prices = %d / %d, want 1496000 / 2992000", at199999.Input, at200000.Input)
	}

	// The other FYT models with two manifest rows use the same strictly
	// increasing boundary rule; a single-price model stays flat below.
	for _, tc := range []struct {
		name       string
		boundary   int64
		shortInput int64
		longInput  int64
	}{
		{"gpt-5.6-terra", 272000, 1496000, 2992000},
		{"claude-haiku-5-5", 99999, 22400, 112200},
	} {
		model, ok := cfg.Model(tc.name)
		if !ok {
			t.Fatalf("%s is missing from configs/roost.yaml", tc.name)
		}
		base, ok := baseFor(tc.name)
		if !ok {
			t.Fatalf("%s has no upstream price", tc.name)
		}
		card, err := model.RateCard(base)
		if err != nil {
			t.Fatalf("%s rate card: %v", tc.name, err)
		}
		short, _ := card.PriceFor(tc.boundary, peakStart)
		long, _ := card.PriceFor(tc.boundary+1, peakStart)
		if short.Input != tc.shortInput || long.Input != tc.longInput {
			t.Fatalf("%s boundary prices = %d / %d, want %d / %d",
				tc.name, short.Input, long.Input, tc.shortInput, tc.longInput)
		}
	}

	// deepseek-v4-pro: two weekday peak windows in Asia/Shanghai, 2x.
	deepseek, ok := cfg.Model("deepseek-v4-pro")
	if !ok {
		t.Fatal("deepseek-v4-pro is missing from configs/roost.yaml")
	}
	if len(deepseek.PeakWindows) != 2 {
		t.Fatalf("deepseek-v4-pro peak windows = %+v", deepseek.PeakWindows)
	}
	deepseekBase, _ := baseFor("deepseek-v4-pro")
	if deepseekBase.Input != 197500 || deepseekBase.Output != 592400 || deepseekBase.CacheRead != 6600 {
		t.Fatalf("deepseek-v4-pro base = %+v, want the off-peak manifest price", deepseekBase)
	}
	deepseekCard, err := deepseek.RateCard(deepseekBase)
	if err != nil {
		t.Fatalf("deepseek-v4-pro rate card: %v", err)
	}
	atPeak, _ := deepseekCard.PriceFor(1000, peakStart)
	atOffPeak, _ := deepseekCard.PriceFor(1000, offPeak)
	if atPeak.Input != 395000 || atPeak.Output != 1184800 || atPeak.CacheRead != 13200 {
		t.Fatalf("deepseek-v4-pro peak price = %+v", atPeak)
	}
	if atOffPeak.Input != 197500 || atOffPeak.Output != 592400 {
		t.Fatalf("deepseek-v4-pro off-peak price = %+v", atOffPeak)
	}

	// A single-price model stays flat.
	flat, ok := cfg.Model("claude-fable-5-1")
	if !ok {
		t.Fatal("claude-fable-5-1 is missing from configs/roost.yaml")
	}
	if len(flat.Tiers) != 0 || len(flat.PeakWindows) != 0 {
		t.Fatalf("claude-fable-5-1 should stay flat: tiers=%+v peak=%+v", flat.Tiers, flat.PeakWindows)
	}
}
