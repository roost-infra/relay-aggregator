package config

import (
	"strings"
	"testing"
	"time"
)

func TestValidateAcceptsMinimalConfiguration(t *testing.T) {
	cfg := mustParse(t, minimalValidYAML)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Config)
		contains string
	}{
		// version
		{name: "version", mutate: func(c *Config) { c.Version = 2 }, contains: "version"},

		// server
		{name: "listen empty", mutate: func(c *Config) { c.Server.Listen = "" }, contains: "server.listen"},
		{name: "listen not an address", mutate: func(c *Config) { c.Server.Listen = "not-an-address" }, contains: "server.listen"},
		{name: "listen bad port", mutate: func(c *Config) { c.Server.Listen = "127.0.0.1:99999" }, contains: "server.listen"},
		{name: "metrics listen not loopback", mutate: func(c *Config) { c.Server.MetricsListen = "0.0.0.0:9090" }, contains: "server.metrics_listen"},
		{name: "metrics listen empty host", mutate: func(c *Config) { c.Server.MetricsListen = ":9090" }, contains: "server.metrics_listen"},
		{name: "metrics listen invalid", mutate: func(c *Config) { c.Server.MetricsListen = "bad" }, contains: "server.metrics_listen"},
		{name: "max body bytes zero", mutate: func(c *Config) { c.Server.MaxBodyBytes = 0 }, contains: "server.max_body_bytes"},
		{name: "request timeout zero", mutate: func(c *Config) { c.Server.RequestTimeout = 0 }, contains: "server.request_timeout"},
		{name: "max in flight zero", mutate: func(c *Config) { c.Server.MaxInFlight = 0 }, contains: "server.max_in_flight"},
		{name: "max in flight per subject zero", mutate: func(c *Config) { c.Server.MaxInFlightPerSubject = 0 }, contains: "server.max_in_flight_per_subject"},

		// platform
		{name: "platform base url empty", mutate: func(c *Config) { c.Platform.BaseURL = "" }, contains: "platform.base_url"},
		{name: "platform base url http", mutate: func(c *Config) { c.Platform.BaseURL = "http://platform.example.invalid" }, contains: "platform.base_url"},
		{name: "platform base url no host", mutate: func(c *Config) { c.Platform.BaseURL = "https://" }, contains: "platform.base_url"},
		{name: "platform base url userinfo", mutate: func(c *Config) { c.Platform.BaseURL = "https://user:pass@platform.example.invalid" }, contains: "platform.base_url"},
		{name: "platform auth timeout zero", mutate: func(c *Config) { c.Platform.AuthTimeout = 0 }, contains: "platform.auth_timeout"},
		{name: "platform billing timeout zero", mutate: func(c *Config) { c.Platform.BillingTimeout = 0 }, contains: "platform.billing_timeout"},
		{name: "platform fail closed false", mutate: func(c *Config) { c.Platform.FailClosed = false }, contains: "platform.fail_closed"},
		{name: "platform path empty", mutate: func(c *Config) { c.Platform.Paths.Introspect = "" }, contains: "platform.paths.introspect"},
		{name: "platform path no slash", mutate: func(c *Config) { c.Platform.Paths.Reserve = "v1/reservations" }, contains: "platform.paths.reserve"},
		{name: "platform path settle no slash", mutate: func(c *Config) { c.Platform.Paths.Settle = "settle" }, contains: "platform.paths.settle"},
		{name: "platform path release no slash", mutate: func(c *Config) { c.Platform.Paths.Release = "release" }, contains: "platform.paths.release"},
		{name: "platform path operation no slash", mutate: func(c *Config) { c.Platform.Paths.Operation = "operation" }, contains: "platform.paths.operation"},

		// billing
		{name: "minor unit scale zero", mutate: func(c *Config) { c.Billing.MinorUnitScale = 0 }, contains: "billing.minor_unit_scale"},
		{name: "rounding wrong", mutate: func(c *Config) { c.Billing.Rounding = "half_even" }, contains: "billing.rounding"},
		{name: "require max tokens without default limit", mutate: func(c *Config) {
			c.Billing.RequireMaxTokens = true
			c.Billing.DefaultMaxOutputTokens = 0
		}, contains: "billing.default_max_output_tokens"},
		{name: "negative default max output tokens", mutate: func(c *Config) {
			c.Billing.RequireMaxTokens = false
			c.Billing.DefaultMaxOutputTokens = -1
		}, contains: "billing.default_max_output_tokens"},
		{name: "headroom bps negative", mutate: func(c *Config) { c.Billing.ReservationHeadroomBPS = -1 }, contains: "billing.reservation_headroom_bps"},
		{name: "headroom bps too large", mutate: func(c *Config) { c.Billing.ReservationHeadroomBPS = 10001 }, contains: "billing.reservation_headroom_bps"},
		{name: "reservation ttl zero", mutate: func(c *Config) { c.Billing.ReservationTTL = 0 }, contains: "billing.reservation_ttl"},
		{name: "degraded balance deduct", mutate: func(c *Config) { c.Billing.AllowDegradedBalanceDeduct = true }, contains: "billing.allow_degraded_balance_deduct"},
		{name: "billing pricing mode invalid", mutate: func(c *Config) { c.Billing.PricingMode = "flat" }, contains: "billing.pricing_mode"},
		{name: "billing pricing mode empty", mutate: func(c *Config) { c.Billing.PricingMode = "" }, contains: "billing.pricing_mode"},

		// routing
		{name: "price source invalid", mutate: func(c *Config) { c.Routing.PriceSource = "upstream_api" }, contains: "routing.price_source"},
		{name: "default strategy invalid", mutate: func(c *Config) { c.Routing.DefaultStrategy = "fastest" }, contains: "routing.default_strategy"},
		{name: "decision budget zero", mutate: func(c *Config) { c.Routing.DecisionBudget = 0 }, contains: "routing.decision_budget"},
		{name: "max attempts zero", mutate: func(c *Config) { c.Routing.MaxAttempts = 0 }, contains: "routing.max_attempts"},
		{name: "overall deadline zero", mutate: func(c *Config) { c.Routing.OverallDeadline = 0 }, contains: "routing.overall_deadline"},
		{name: "switch after send", mutate: func(c *Config) { c.Routing.SwitchAfterSend = true }, contains: "routing.switch_after_send"},
		{name: "stream idle timeout zero", mutate: func(c *Config) { c.Stream.IdleTimeout = 0 }, contains: "stream.idle_timeout"},
		{name: "stream idle timeout negative", mutate: func(c *Config) { c.Stream.IdleTimeout = -time.Second }, contains: "stream.idle_timeout"},
		{name: "no price policy invalid", mutate: func(c *Config) { c.Routing.NoPricePolicy = "allow" }, contains: "routing.no_price_policy"},
		{name: "price snapshot ttl zero", mutate: func(c *Config) { c.Routing.PriceSnapshotTTL = 0 }, contains: "routing.price_snapshot_ttl"},
		{name: "backoff initial zero", mutate: func(c *Config) { c.Routing.BackoffInitial = 0 }, contains: "routing.backoff_initial"},
		{name: "backoff max zero", mutate: func(c *Config) { c.Routing.BackoffMax = 0 }, contains: "routing.backoff_max"},
		{name: "backoff initial exceeds max", mutate: func(c *Config) {
			c.Routing.BackoffInitial = time.Second
			c.Routing.BackoffMax = 200 * time.Millisecond
		}, contains: "routing.backoff_initial"},

		// circuit breaker
		{name: "circuit breaker threshold zero", mutate: func(c *Config) { c.Routing.CircuitBreaker.FailureThreshold = 0 }, contains: "failure_threshold"},
		{name: "circuit breaker ratio negative", mutate: func(c *Config) { c.Routing.CircuitBreaker.FailureRatioBPS = -1 }, contains: "failure_ratio_bps"},
		{name: "circuit breaker ratio too large", mutate: func(c *Config) { c.Routing.CircuitBreaker.FailureRatioBPS = 10001 }, contains: "failure_ratio_bps"},
		{name: "circuit breaker window zero", mutate: func(c *Config) { c.Routing.CircuitBreaker.Window = 0 }, contains: "circuit_breaker.window"},
		{name: "circuit breaker min requests zero", mutate: func(c *Config) { c.Routing.CircuitBreaker.MinRequests = 0 }, contains: "circuit_breaker.min_requests"},
		{name: "circuit breaker cooldown zero", mutate: func(c *Config) { c.Routing.CircuitBreaker.Cooldown = 0 }, contains: "circuit_breaker.cooldown"},
		{name: "circuit breaker half open successes zero", mutate: func(c *Config) { c.Routing.CircuitBreaker.HalfOpenSuccesses = 0 }, contains: "half_open_successes"},

		// latency weights
		{name: "negative latency bps", mutate: func(c *Config) { c.Routing.LatencyWeights.LatencyBPS = -1 }, contains: "latency_bps"},
		{name: "negative price bps", mutate: func(c *Config) { c.Routing.LatencyWeights.PriceBPS = -1 }, contains: "price_bps"},
		{name: "negative default latency", mutate: func(c *Config) { c.Routing.LatencyWeights.DefaultLatency = -time.Millisecond }, contains: "default_latency"},
		{name: "latency aware default without weights", mutate: func(c *Config) {
			c.Routing.DefaultStrategy = StrategyLatencyAware
			c.Routing.LatencyWeights = LatencyWeightsConfig{}
		}, contains: "latency_weights"},
		{name: "latency aware model without weights", mutate: func(c *Config) {
			c.Models[0].Strategy = StrategyLatencyAware
			c.Routing.LatencyWeights = LatencyWeightsConfig{}
		}, contains: "latency_weights"},
		{name: "latency aware missing latency bps", mutate: func(c *Config) {
			c.Routing.DefaultStrategy = StrategyLatencyAware
			c.Routing.LatencyWeights.LatencyBPS = 0
		}, contains: "latency_weights.latency_bps"},
		{name: "latency aware missing price bps", mutate: func(c *Config) {
			c.Routing.DefaultStrategy = StrategyLatencyAware
			c.Routing.LatencyWeights.PriceBPS = 0
		}, contains: "latency_weights.price_bps"},
		{name: "latency aware missing default latency", mutate: func(c *Config) {
			c.Routing.DefaultStrategy = StrategyLatencyAware
			c.Routing.LatencyWeights.DefaultLatency = 0
		}, contains: "latency_weights.default_latency"},

		// storage
		{name: "storage backend invalid", mutate: func(c *Config) { c.Storage.Backend = "redis" }, contains: "storage.backend"},
		{name: "storage backend empty", mutate: func(c *Config) { c.Storage.Backend = "" }, contains: "storage.backend"},
		{name: "postgres dsn empty", mutate: func(c *Config) {
			c.Storage.Backend = StorageBackendPostgres
			c.Storage.PostgresDSNSecretRef = ""
		}, contains: "storage.postgres_dsn_secret_ref"},
		{name: "postgres dsn raw", mutate: func(c *Config) {
			c.Storage.Backend = StorageBackendPostgres
			c.Storage.PostgresDSNSecretRef = "postgres://user:pass@db.example.invalid/relay"
		}, contains: "storage.postgres_dsn_secret_ref"},
		{name: "memory dsn raw", mutate: func(c *Config) {
			c.Storage.Backend = StorageBackendMemory
			c.Storage.PostgresDSNSecretRef = "postgres://db.example.invalid/relay"
		}, contains: "storage.postgres_dsn_secret_ref"},
		{name: "redis ref raw", mutate: func(c *Config) { c.Storage.RedisURLSecretRef = "redis://cache.example.invalid" }, contains: "storage.redis_url_secret_ref"},
		{name: "redis ref malformed", mutate: func(c *Config) { c.Storage.RedisURLSecretRef = "secret://placeholder" }, contains: "storage.redis_url_secret_ref"},

		// upstreams
		{name: "no upstreams", mutate: func(c *Config) { c.Upstreams = nil }, contains: "upstreams"},
		{name: "upstream id empty", mutate: func(c *Config) { c.Upstreams[0].ID = "" }, contains: "upstreams[0].id"},
		{name: "upstream id duplicate", mutate: func(c *Config) { c.Upstreams[1].ID = c.Upstreams[0].ID }, contains: "duplicate upstream id"},
		{name: "upstream base url http", mutate: func(c *Config) { c.Upstreams[0].BaseURL = "http://upstream-a.example.invalid/v1" }, contains: "upstreams[0].base_url"},
		{name: "upstream base url userinfo", mutate: func(c *Config) {
			c.Upstreams[0].BaseURL = "https://user:pass@upstream-a.example.invalid/v1"
		}, contains: "upstreams[0].base_url"},
		{name: "upstream base url no host", mutate: func(c *Config) { c.Upstreams[0].BaseURL = "https://" }, contains: "upstreams[0].base_url"},
		{name: "upstream secret ref empty", mutate: func(c *Config) { c.Upstreams[0].SecretRef = "" }, contains: "upstreams[0].secret_ref"},
		{name: "upstream secret ref raw", mutate: func(c *Config) { c.Upstreams[0].SecretRef = "sk-live-raw" }, contains: "upstreams[0].secret_ref"},
		{name: "upstream timeout zero", mutate: func(c *Config) { c.Upstreams[0].Timeout = 0 }, contains: "upstreams[0].timeout"},
		{name: "upstream no models", mutate: func(c *Config) { c.Upstreams[0].Models = nil }, contains: "upstreams[0].models"},
		{name: "upstream model public name empty", mutate: func(c *Config) { c.Upstreams[0].Models[0].PublicName = "" }, contains: "public_name"},
		{name: "upstream model capability invalid", mutate: func(c *Config) {
			c.Upstreams[0].Models[0].Capabilities = []string{"vision"}
		}, contains: "capabilities"},
		{name: "upstream model no capabilities", mutate: func(c *Config) { c.Upstreams[0].Models[0].Capabilities = nil }, contains: "capabilities"},
		{name: "upstream model currency empty", mutate: func(c *Config) { c.Upstreams[0].Models[0].Currency = "" }, contains: "currency"},
		{name: "upstream input price negative", mutate: func(c *Config) { c.Upstreams[0].Models[0].InputMinorPerMillion = -1 }, contains: "input_minor_per_million"},
		{name: "upstream output price negative", mutate: func(c *Config) { c.Upstreams[0].Models[0].OutputMinorPerMillion = -1 }, contains: "output_minor_per_million"},
		{name: "upstream cache read price negative", mutate: func(c *Config) { c.Upstreams[0].Models[0].CacheReadMinorPerMillion = -1 }, contains: "cache_read_minor_per_million"},
		{name: "upstream cache write price negative", mutate: func(c *Config) { c.Upstreams[0].Models[0].CacheWriteMinorPerMillion = -1 }, contains: "cache_write_minor_per_million"},
		{name: "upstream duplicate model", mutate: func(c *Config) {
			models := c.Upstreams[0].Models
			c.Upstreams[0].Models = append(models, models[0])
		}, contains: "listed twice"},
		{name: "health check enabled path invalid", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck.Enabled = true
			c.Upstreams[0].HealthCheck.Path = "health"
		}, contains: "health_check.path"},
		{name: "health check enabled path empty", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck.Enabled = true
			c.Upstreams[0].HealthCheck.Path = ""
		}, contains: "health_check.path"},
		{name: "health check enabled interval zero", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck.Enabled = true
			c.Upstreams[0].HealthCheck.Interval = 0
		}, contains: "health_check.interval"},
		{name: "health check enabled timeout zero", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck.Enabled = true
			c.Upstreams[0].HealthCheck.Timeout = 0
		}, contains: "health_check.timeout"},
		{name: "health check enabled expect status invalid", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck.Enabled = true
			c.Upstreams[0].HealthCheck.ExpectStatus = 99
		}, contains: "health_check.expect_status"},

		// downstream model catalog
		{name: "no models", mutate: func(c *Config) { c.Models = nil }, contains: "models"},
		{name: "model public name empty", mutate: func(c *Config) { c.Models[0].PublicName = "" }, contains: "models[0].public_name"},
		{name: "model duplicate", mutate: func(c *Config) { c.Models = append(c.Models, c.Models[0]) }, contains: "duplicate public model"},
		{name: "model no capabilities", mutate: func(c *Config) { c.Models[0].Capabilities = nil }, contains: "models[0].capabilities"},
		{name: "model capability invalid", mutate: func(c *Config) { c.Models[0].Capabilities = []string{"vision"} }, contains: "models[0].capabilities"},
		{name: "model pricing mode invalid", mutate: func(c *Config) { c.Models[0].PricingMode = "flat" }, contains: "models[0].pricing_mode"},
		{name: "model multiplier zero", mutate: func(c *Config) { c.Models[0].DownstreamMultiplierBPS = 0 }, contains: "downstream_multiplier_bps"},
		{name: "model spread all zero", mutate: func(c *Config) { c.Models[0].PricingMode = PricingModeSpread }, contains: "spread_minor_per_million"},
		{name: "model commission negative", mutate: func(c *Config) {
			c.Models[0].PricingMode = PricingModeCommission
			c.Models[0].CommissionBPS = -1
		}, contains: "commission_bps"},
		{name: "model strategy invalid", mutate: func(c *Config) { c.Models[0].Strategy = "fastest" }, contains: "models[0].strategy"},
		{name: "model tiers unsorted", mutate: func(c *Config) {
			c.Models[0].Tiers = []PriceTierConfig{
				{MaxInputTokens: 200000, InputMinorPerMillion: 1000},
				{MaxInputTokens: 100000, InputMinorPerMillion: 2000},
			}
		}, contains: "tiers[1].max_input_tokens"},
		{name: "model tiers duplicate boundary", mutate: func(c *Config) {
			c.Models[0].Tiers = []PriceTierConfig{
				{MaxInputTokens: 100000, InputMinorPerMillion: 1000},
				{MaxInputTokens: 100000, InputMinorPerMillion: 2000},
			}
		}, contains: "tiers[1].max_input_tokens"},
		{name: "model unbounded tier not last", mutate: func(c *Config) {
			c.Models[0].Tiers = []PriceTierConfig{
				{MaxInputTokens: 0, InputMinorPerMillion: 1000},
				{MaxInputTokens: 100000, InputMinorPerMillion: 2000},
			}
		}, contains: "unbounded"},
		{name: "model tier negative boundary", mutate: func(c *Config) {
			c.Models[0].Tiers = []PriceTierConfig{{MaxInputTokens: -1, InputMinorPerMillion: 1000}}
		}, contains: "tiers[0].max_input_tokens"},
		{name: "model tier negative price", mutate: func(c *Config) {
			c.Models[0].Tiers = []PriceTierConfig{{MaxInputTokens: 100000, OutputMinorPerMillion: -1}}
		}, contains: "tiers[0].output"},
		{name: "model peak start invalid", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{{
				Weekdays: []int{1}, Start: "9:00", End: "12:00", Timezone: "Asia/Shanghai", MultiplierBPS: 10000,
			}}
		}, contains: "peak_windows[0].start"},
		{name: "model peak end before start", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{{
				Weekdays: []int{1}, Start: "12:00", End: "09:00", Timezone: "Asia/Shanghai", MultiplierBPS: 10000,
			}}
		}, contains: "peak_windows[0].end"},
		{name: "model peak timezone empty", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{{
				Weekdays: []int{1}, Start: "09:00", End: "12:00", Timezone: "", MultiplierBPS: 10000,
			}}
		}, contains: "peak_windows[0].timezone"},
		{name: "model peak timezone unknown", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{{
				Weekdays: []int{1}, Start: "09:00", End: "12:00", Timezone: "Mars/Olympus", MultiplierBPS: 10000,
			}}
		}, contains: "peak_windows[0].timezone"},
		{name: "model peak weekday invalid", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{{
				Weekdays: []int{0, 1}, Start: "09:00", End: "12:00", Timezone: "Asia/Shanghai", MultiplierBPS: 10000,
			}}
		}, contains: "weekdays"},
		{name: "model peak multiplier zero", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{{
				Weekdays: []int{1}, Start: "09:00", End: "12:00", Timezone: "Asia/Shanghai", MultiplierBPS: 0,
			}}
		}, contains: "multiplier_bps"},
		{name: "model not offered by upstream", mutate: func(c *Config) { c.Models[0].PublicName = "placeholder-unknown" }, contains: "not offered by any upstream"},
		{name: "upstream capabilities do not cover model", mutate: func(c *Config) {
			c.Models[0].Capabilities = []string{CapabilityChat, CapabilityEmbeddings}
		}, contains: "does not offer capability"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mustParse(t, minimalValidYAML)
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() error = nil, want an error containing %q", tc.contains)
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("Validate() error = %q, want it to contain %q", err, tc.contains)
			}
		})
	}
}

func TestValidateAcceptsVariants(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "metrics loopback listener", mutate: func(c *Config) { c.Server.MetricsListen = "127.0.0.1:9090" }},
		{name: "metrics localhost listener", mutate: func(c *Config) { c.Server.MetricsListen = "localhost:9090" }},
		{name: "memory storage without dsn", mutate: func(c *Config) {
			c.Storage.Backend = StorageBackendMemory
			c.Storage.PostgresDSNSecretRef = ""
		}},
		{name: "postgres storage with secret ref", mutate: func(c *Config) {
			c.Storage.Backend = StorageBackendPostgres
			c.Storage.PostgresDSNSecretRef = "secret://env/DATABASE_URL"
			c.Storage.RedisURLSecretRef = "secret://env/REDIS_URL"
		}},
		{name: "spread pricing", mutate: func(c *Config) {
			c.Models[0].PricingMode = PricingModeSpread
			c.Models[0].SpreadMinorPerMillion = SpreadComponent{Output: 100}
		}},
		{name: "commission pricing zero", mutate: func(c *Config) {
			c.Models[0].PricingMode = PricingModeCommission
			c.Models[0].CommissionBPS = 0
		}},
		{name: "commission pricing positive", mutate: func(c *Config) {
			c.Models[0].PricingMode = PricingModeCommission
			c.Models[0].CommissionBPS = 1000
		}},
		{name: "priority strategy", mutate: func(c *Config) { c.Routing.DefaultStrategy = StrategyPriority }},
		{name: "stream settings", mutate: func(c *Config) {
			c.Stream = StreamConfig{EnforceIncludeUsage: false, IdleTimeout: 5 * time.Second}
		}},
		{name: "latency aware strategy", mutate: func(c *Config) { c.Routing.DefaultStrategy = StrategyLatencyAware }},
		{name: "latency aware model strategy", mutate: func(c *Config) { c.Models[0].Strategy = StrategyLatencyAware }},
		{name: "circuit breaker disabled ignores parameters", mutate: func(c *Config) {
			c.Routing.CircuitBreaker = CircuitBreakerConfig{Enabled: false}
		}},
		{name: "long-context tiers and peak windows", mutate: func(c *Config) {
			c.Models[0].Tiers = []PriceTierConfig{
				{MaxInputTokens: 272000, InputMinorPerMillion: 1000, OutputMinorPerMillion: 2000},
				{MaxInputTokens: 0, InputMinorPerMillion: 3000, OutputMinorPerMillion: 6000},
			}
			c.Models[0].PeakWindows = []PeakWindowConfig{
				{Weekdays: []int{1, 2, 3, 4, 5}, Start: "09:00", End: "12:00", Timezone: "Asia/Shanghai", MultiplierBPS: 15000},
				{Weekdays: []int{1, 2, 3, 4, 5}, Start: "14:00", End: "18:00", Timezone: "Asia/Shanghai", MultiplierBPS: 15000},
			}
		}},
		{name: "overlapping peak windows resolve by declaration order", mutate: func(c *Config) {
			c.Models[0].PeakWindows = []PeakWindowConfig{
				{Weekdays: []int{1}, Start: "09:00", End: "12:00", Timezone: "Asia/Shanghai", MultiplierBPS: 15000},
				{Weekdays: []int{1}, Start: "11:00", End: "14:00", Timezone: "Asia/Shanghai", MultiplierBPS: 20000},
			}
		}},
		{name: "single flat model without tiers", mutate: func(c *Config) {
			c.Models[0].Tiers = nil
			c.Models[0].PeakWindows = nil
		}},
		{name: "health check disabled with zero parameters", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck = HealthCheckConfig{Enabled: false}
		}},
		{name: "health check enabled", mutate: func(c *Config) {
			c.Upstreams[0].HealthCheck = HealthCheckConfig{
				Enabled:      true,
				Path:         "/health",
				Interval:     30 * time.Second,
				Timeout:      2 * time.Second,
				ExpectStatus: 204,
			}
		}},
		{name: "unused latency weights may be empty", mutate: func(c *Config) {
			c.Routing.LatencyWeights = LatencyWeightsConfig{}
		}},
		{name: "require max tokens false without default", mutate: func(c *Config) {
			c.Billing.RequireMaxTokens = false
			c.Billing.DefaultMaxOutputTokens = 0
		}},
		{name: "extra upstream model not exposed downstream", mutate: func(c *Config) {
			c.Upstreams[0].Models = append(c.Upstreams[0].Models, UpstreamModelConfig{
				PublicName:   "internal-only",
				Capabilities: []string{CapabilityChat},
				Currency:     "CREDIT",
			})
		}},
		{name: "cross upstream currencies differ", mutate: func(c *Config) {
			// The base fixture already has CREDIT for upstream-a and USD for
			// upstream-b; this variant pins the expectation explicitly.
			if c.Upstreams[0].Models[0].Currency == c.Upstreams[1].Models[0].Currency {
				c.Upstreams[1].Models[0].Currency = "USD"
			}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mustParse(t, minimalValidYAML)
			tc.mutate(cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate() error = %v, want nil", err)
			}
		})
	}
}

func TestValidateNilReceiver(t *testing.T) {
	var cfg *Config
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() error = nil for a nil configuration")
	}
}
