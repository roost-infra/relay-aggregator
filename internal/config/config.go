// Package config parses and validates the YAML configuration of
// relay-aggregator.
//
// The configuration shape is fixed by configs/aggregator.example.yaml. Parsing
// is strict: unknown keys are rejected so that a misspelled security or billing
// option cannot silently fall back to a default. There is no option to disable
// TLS verification, and no field accepts secret material: only secret
// references are allowed.
package config

import (
	"time"
)

// Config version accepted by this build.
const SupportedVersion = 1

// SecretRefPrefix is the only scheme accepted for secret references. The
// configuration never contains secret material itself, only a reference that
// the runtime resolves when it needs to call a dependency.
const SecretRefPrefix = "secret://"

// Enum values used across the configuration.
const (
	RoundingHalfAwayFromZero = "half_away_from_zero"

	PricingModeMultiplier = "multiplier"
	PricingModeSpread     = "spread"
	PricingModeCommission = "commission"

	StrategyCheapest     = "cheapest"
	StrategyPriority     = "priority"
	StrategyLatencyAware = "latency-aware"

	PriceSourceConfigured = "configured"
	NoPricePolicyReject   = "reject"

	StorageBackendMemory   = "memory"
	StorageBackendPostgres = "postgres"

	CapabilityChat       = "chat"
	CapabilityEmbeddings = "embeddings"
)

// Config is the whole configuration document.
type Config struct {
	Version   int              `yaml:"version" json:"version"`
	Server    ServerConfig     `yaml:"server" json:"server"`
	Platform  PlatformConfig   `yaml:"platform" json:"platform"`
	Billing   BillingConfig    `yaml:"billing" json:"billing"`
	Routing   RoutingConfig    `yaml:"routing" json:"routing"`
	Storage   StorageConfig    `yaml:"storage" json:"storage"`
	Upstreams []UpstreamConfig `yaml:"upstreams" json:"upstreams"`
	Models    []ModelConfig    `yaml:"models" json:"models"`
}

// ServerConfig is the downstream HTTP listener and its limits.
type ServerConfig struct {
	Listen                string        `yaml:"listen" json:"listen"`
	MaxBodyBytes          int64         `yaml:"max_body_bytes" json:"max_body_bytes"`
	RequestTimeout        time.Duration `yaml:"request_timeout" json:"request_timeout"`
	MaxInFlight           int           `yaml:"max_in_flight" json:"max_in_flight"`
	MaxInFlightPerSubject int           `yaml:"max_in_flight_per_subject" json:"max_in_flight_per_subject"`
	// MetricsListen, when non-empty, is a separate loopback listener serving
	// /metrics. Empty disables the metrics endpoint.
	MetricsListen string `yaml:"metrics_listen" json:"metrics_listen"`
}

// PlatformConfig describes the existing Kamer platform adapter. Every path is
// a proposal from docs/integration-contract.md and has not been confirmed.
type PlatformConfig struct {
	BaseURL        string        `yaml:"base_url" json:"base_url"`
	AuthTimeout    time.Duration `yaml:"auth_timeout" json:"auth_timeout"`
	BillingTimeout time.Duration `yaml:"billing_timeout" json:"billing_timeout"`
	FailClosed     bool          `yaml:"fail_closed" json:"fail_closed"`
	Paths          PlatformPaths `yaml:"paths" json:"paths"`
}

// PlatformPaths holds the proposed platform endpoint templates. Templates use
// {reservation_id} and {idempotency_key}.
type PlatformPaths struct {
	Introspect string `yaml:"introspect" json:"introspect"`
	Reserve    string `yaml:"reserve" json:"reserve"`
	Settle     string `yaml:"settle" json:"settle"`
	Release    string `yaml:"release" json:"release"`
	Operation  string `yaml:"operation" json:"operation"`
}

// BillingConfig is the local billing policy. Amounts are int64 minor units.
type BillingConfig struct {
	MinorUnitScale             int64         `yaml:"minor_unit_scale" json:"minor_unit_scale"`
	Rounding                   string        `yaml:"rounding" json:"rounding"`
	DefaultMaxOutputTokens     int64         `yaml:"default_max_output_tokens" json:"default_max_output_tokens"`
	RequireMaxTokens           bool          `yaml:"require_max_tokens" json:"require_max_tokens"`
	ReservationHeadroomBPS     int64         `yaml:"reservation_headroom_bps" json:"reservation_headroom_bps"`
	ReservationTTL             time.Duration `yaml:"reservation_ttl" json:"reservation_ttl"`
	AllowDegradedBalanceDeduct bool          `yaml:"allow_degraded_balance_deduct" json:"allow_degraded_balance_deduct"`
	PricingMode                string        `yaml:"pricing_mode" json:"pricing_mode"`
}

// RoutingConfig is the routing, retry and health policy.
type RoutingConfig struct {
	PriceSource      string               `yaml:"price_source" json:"price_source"`
	DefaultStrategy  string               `yaml:"default_strategy" json:"default_strategy"`
	DecisionBudget   time.Duration        `yaml:"decision_budget" json:"decision_budget"`
	MaxAttempts      int                  `yaml:"max_attempts" json:"max_attempts"`
	OverallDeadline  time.Duration        `yaml:"overall_deadline" json:"overall_deadline"`
	SwitchAfterSend  bool                 `yaml:"switch_after_send" json:"switch_after_send"`
	RejectStream     bool                 `yaml:"reject_stream" json:"reject_stream"`
	NoPricePolicy    string               `yaml:"no_price_policy" json:"no_price_policy"`
	PriceSnapshotTTL time.Duration        `yaml:"price_snapshot_ttl" json:"price_snapshot_ttl"`
	BackoffInitial   time.Duration        `yaml:"backoff_initial" json:"backoff_initial"`
	BackoffMax       time.Duration        `yaml:"backoff_max" json:"backoff_max"`
	CircuitBreaker   CircuitBreakerConfig `yaml:"circuit_breaker" json:"circuit_breaker"`
	LatencyWeights   LatencyWeightsConfig `yaml:"latency_weights" json:"latency_weights"`
}

// CircuitBreakerConfig configures the per-upstream circuit breaker.
type CircuitBreakerConfig struct {
	Enabled           bool          `yaml:"enabled" json:"enabled"`
	FailureThreshold  int           `yaml:"failure_threshold" json:"failure_threshold"`
	FailureRatioBPS   int64         `yaml:"failure_ratio_bps" json:"failure_ratio_bps"`
	Window            time.Duration `yaml:"window" json:"window"`
	MinRequests       int           `yaml:"min_requests" json:"min_requests"`
	Cooldown          time.Duration `yaml:"cooldown" json:"cooldown"`
	HalfOpenSuccesses int           `yaml:"half_open_successes" json:"half_open_successes"`
}

// LatencyWeightsConfig holds the explicit coefficients required by the
// latency-aware strategy. Both coefficients must be configured; there is no
// implicit fallback to cheapest.
type LatencyWeightsConfig struct {
	LatencyBPS     int64         `yaml:"latency_bps" json:"latency_bps"`
	PriceBPS       int64         `yaml:"price_bps" json:"price_bps"`
	DefaultLatency time.Duration `yaml:"default_latency" json:"default_latency"`
}

// StorageConfig selects the local state store. The memory backend exists for
// simulation and tests only; it does not survive a process restart.
type StorageConfig struct {
	Backend              string `yaml:"backend" json:"backend"`
	PostgresDSNSecretRef string `yaml:"postgres_dsn_secret_ref" json:"postgres_dsn_secret_ref"`
	// RedisURLSecretRef is a proposal: an optional Redis cache/rate-limit
	// store used for health and price snapshots. Redis is never the balance
	// ledger and is not implemented in this phase; there is no Redis client in
	// the repository. It is accepted here so the example configuration keeps
	// its documented shape.
	RedisURLSecretRef string `yaml:"redis_url_secret_ref" json:"redis_url_secret_ref"`
}

// UpstreamConfig is one configured upstream relay.
type UpstreamConfig struct {
	ID          string                `yaml:"id" json:"id"`
	BaseURL     string                `yaml:"base_url" json:"base_url"`
	SecretRef   string                `yaml:"secret_ref" json:"secret_ref"`
	Priority    int                   `yaml:"priority" json:"priority"`
	Weight      int                   `yaml:"weight" json:"weight"`
	MaxInFlight int                   `yaml:"max_in_flight" json:"max_in_flight"`
	Timeout     time.Duration         `yaml:"timeout" json:"timeout"`
	Models      []UpstreamModelConfig `yaml:"models" json:"models"`
	HealthCheck HealthCheckConfig     `yaml:"health_check" json:"health_check"`
}

// HealthCheckConfig configures active probing for one upstream. Probing is off
// by default because it may be charged by the upstream.
type HealthCheckConfig struct {
	Enabled      bool          `yaml:"enabled" json:"enabled"`
	Path         string        `yaml:"path" json:"path"`
	Interval     time.Duration `yaml:"interval" json:"interval"`
	Timeout      time.Duration `yaml:"timeout" json:"timeout"`
	ExpectStatus int           `yaml:"expect_status" json:"expect_status"`
	MayIncurCost bool          `yaml:"may_incur_cost" json:"may_incur_cost"`
}

// UpstreamModelConfig is one model offered by one upstream, with its
// configured price.
type UpstreamModelConfig struct {
	PublicName                string   `yaml:"public_name" json:"public_name"`
	Capabilities              []string `yaml:"capabilities" json:"capabilities"`
	Currency                  string   `yaml:"currency" json:"currency"`
	InputMinorPerMillion      int64    `yaml:"input_minor_per_million" json:"input_minor_per_million"`
	OutputMinorPerMillion     int64    `yaml:"output_minor_per_million" json:"output_minor_per_million"`
	CacheReadMinorPerMillion  int64    `yaml:"cache_read_minor_per_million" json:"cache_read_minor_per_million"`
	CacheWriteMinorPerMillion int64    `yaml:"cache_write_minor_per_million" json:"cache_write_minor_per_million"`
}

// ModelConfig is a downstream public model and its downstream pricing policy.
type ModelConfig struct {
	PublicName              string          `yaml:"public_name" json:"public_name"`
	Capabilities            []string        `yaml:"capabilities" json:"capabilities"`
	PricingMode             string          `yaml:"pricing_mode" json:"pricing_mode"`
	DownstreamMultiplierBPS int64           `yaml:"downstream_multiplier_bps" json:"downstream_multiplier_bps"`
	SpreadMinorPerMillion   SpreadComponent `yaml:"spread_minor_per_million" json:"spread_minor_per_million"`
	CommissionBPS           int64           `yaml:"commission_bps" json:"commission_bps"`
	Strategy                string          `yaml:"strategy" json:"strategy"`
}

// SpreadComponent is a per-component spread in minor units per million tokens.
type SpreadComponent struct {
	Input      int64 `yaml:"input" json:"input"`
	Output     int64 `yaml:"output" json:"output"`
	CacheRead  int64 `yaml:"cache_read" json:"cache_read"`
	CacheWrite int64 `yaml:"cache_write" json:"cache_write"`
}

// Model returns the downstream model with the given public name.
func (c *Config) Model(publicName string) (ModelConfig, bool) {
	for _, m := range c.Models {
		if m.PublicName == publicName {
			return m, true
		}
	}
	return ModelConfig{}, false
}

// UpstreamByID returns the upstream with the given id.
func (c *Config) UpstreamByID(id string) (UpstreamConfig, bool) {
	for _, u := range c.Upstreams {
		if u.ID == id {
			return u, true
		}
	}
	return UpstreamConfig{}, false
}
