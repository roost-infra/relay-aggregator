package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// Validate checks semantic constraints. It is called by Parse and LoadFile.
//
// The receiver is never mutated: defaults for omitted keys are applied while
// parsing, so an explicitly written zero (for example
// routing.circuit_breaker.failure_threshold: 0) stays an error. Validate
// reports every violation it finds in one error, joined with "; ".
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("config: nil configuration")
	}
	var p problems
	p.validateVersion(c)
	p.validateServer(c)
	p.validatePlatform(c)
	p.validateBilling(c)
	p.validateRouting(c)
	p.validateCacheIdentity(c)
	p.validateStream(c)
	p.validateStorage(c)
	p.validateContextCompression(c)
	p.validateACP(c)
	p.validateTokenizer(c)
	p.validateTools(c)
	p.validateMemory(c)
	p.validateUpstreams(c)
	p.validateModels(c)
	return p.err()
}

// problems accumulates validation failures.
type problems struct {
	messages []string
}

func (p *problems) addf(format string, args ...any) {
	p.messages = append(p.messages, fmt.Sprintf(format, args...))
}

func (p *problems) err() error {
	if len(p.messages) == 0 {
		return nil
	}
	return fmt.Errorf("config: invalid configuration: %s", strings.Join(p.messages, "; "))
}

func (p *problems) validateVersion(c *Config) {
	if c.Version != SupportedVersion {
		p.addf("version: must be %d, got %d", SupportedVersion, c.Version)
	}
}

func (p *problems) validateServer(c *Config) {
	s := c.Server
	validateListenAddr(p, "server.listen", s.Listen, false)
	if s.MetricsListen != "" {
		validateListenAddr(p, "server.metrics_listen", s.MetricsListen, true)
	}
	if s.MaxBodyBytes <= 0 {
		p.addf("server.max_body_bytes: must be > 0, got %d", s.MaxBodyBytes)
	}
	if s.RequestTimeout <= 0 {
		p.addf("server.request_timeout: must be > 0, got %s", s.RequestTimeout)
	}
	if s.MaxInFlight <= 0 {
		p.addf("server.max_in_flight: must be > 0, got %d", s.MaxInFlight)
	}
	if s.MaxInFlightPerSubject <= 0 {
		p.addf("server.max_in_flight_per_subject: must be > 0, got %d", s.MaxInFlightPerSubject)
	}
}

func (p *problems) validatePlatform(c *Config) {
	pl := c.Platform
	validateHTTPSURL(p, "platform.base_url", pl.BaseURL)
	if pl.RelayPreferences && pl.ServiceTokenSecretRef == "" {
		p.addf("platform.service_token_secret_ref: required when relay_preferences is enabled")
	}
	if pl.AuthTimeout <= 0 {
		p.addf("platform.auth_timeout: must be > 0, got %s", pl.AuthTimeout)
	}
	if pl.BillingTimeout <= 0 {
		p.addf("platform.billing_timeout: must be > 0, got %s", pl.BillingTimeout)
	}
	if !pl.FailClosed {
		p.addf("platform.fail_closed: must be true; fail-closed is the only supported policy")
	}
	paths := []struct {
		field string
		value string
	}{
		{"platform.paths.introspect", pl.Paths.Introspect},
		{"platform.paths.reserve", pl.Paths.Reserve},
		{"platform.paths.settle", pl.Paths.Settle},
		{"platform.paths.release", pl.Paths.Release},
		{"platform.paths.operation", pl.Paths.Operation},
	}
	for _, path := range paths {
		switch {
		case path.value == "":
			p.addf("%s: must not be empty", path.field)
		case !strings.HasPrefix(path.value, "/"):
			p.addf("%s: %q must start with /", path.field, path.value)
		}
	}
}

func (p *problems) validateBilling(c *Config) {
	b := c.Billing
	if b.MinorUnitScale <= 0 {
		p.addf("billing.minor_unit_scale: must be > 0, got %d", b.MinorUnitScale)
	}
	if b.Rounding != RoundingHalfAwayFromZero {
		p.addf("billing.rounding: must be %q, got %q", RoundingHalfAwayFromZero, b.Rounding)
	}
	if b.RequireMaxTokens {
		if b.DefaultMaxOutputTokens <= 0 {
			p.addf("billing.default_max_output_tokens: must be > 0 when billing.require_max_tokens is true, got %d", b.DefaultMaxOutputTokens)
		}
	} else if b.DefaultMaxOutputTokens < 0 {
		p.addf("billing.default_max_output_tokens: must be >= 0, got %d", b.DefaultMaxOutputTokens)
	}
	if b.ReservationHeadroomBPS < 0 || b.ReservationHeadroomBPS > 10000 {
		p.addf("billing.reservation_headroom_bps: must be within [0, 10000], got %d", b.ReservationHeadroomBPS)
	}
	if b.ReservationTTL <= 0 {
		p.addf("billing.reservation_ttl: must be > 0, got %s", b.ReservationTTL)
	}
	if b.AllowDegradedBalanceDeduct {
		p.addf("billing.allow_degraded_balance_deduct: must be false; degraded balance deduction is not supported")
	}
	if !validPricingMode(b.PricingMode) {
		p.addf("billing.pricing_mode: must be one of %q, %q, %q, got %q",
			PricingModeMultiplier, PricingModeSpread, PricingModeCommission, b.PricingMode)
	}
}

func (p *problems) validateRouting(c *Config) {
	r := c.Routing
	if r.PriceSource != PriceSourceConfigured {
		p.addf("routing.price_source: must be %q, got %q", PriceSourceConfigured, r.PriceSource)
	}
	if !validStrategy(r.DefaultStrategy) {
		p.addf("routing.default_strategy: must be one of %q, %q, %q, got %q",
			StrategyCheapest, StrategyPriority, StrategyLatencyAware, r.DefaultStrategy)
	}
	if r.DecisionBudget <= 0 {
		p.addf("routing.decision_budget: must be > 0, got %s", r.DecisionBudget)
	}
	if r.MaxAttempts < 1 {
		p.addf("routing.max_attempts: must be >= 1, got %d", r.MaxAttempts)
	}
	if r.OverallDeadline <= 0 {
		p.addf("routing.overall_deadline: must be > 0, got %s", r.OverallDeadline)
	}
	if r.SwitchAfterSend {
		p.addf("routing.switch_after_send: must be false; switching upstream after the request was sent is not supported")
	}
	if r.NoPricePolicy != NoPricePolicyReject {
		p.addf("routing.no_price_policy: must be %q, got %q", NoPricePolicyReject, r.NoPricePolicy)
	}
	if r.PriceSnapshotTTL <= 0 {
		p.addf("routing.price_snapshot_ttl: must be > 0, got %s", r.PriceSnapshotTTL)
	}
	if r.BackoffInitial <= 0 {
		p.addf("routing.backoff_initial: must be > 0, got %s", r.BackoffInitial)
	}
	if r.BackoffMax <= 0 {
		p.addf("routing.backoff_max: must be > 0, got %s", r.BackoffMax)
	}
	if r.BackoffInitial > r.BackoffMax {
		p.addf("routing.backoff_initial: %s must not exceed routing.backoff_max %s", r.BackoffInitial, r.BackoffMax)
	}
	p.validateCircuitBreaker(&r.CircuitBreaker)
	p.validateLatencyWeights(c)
}

// validateCacheIdentity checks the cache-identity rollout knobs.
func (p *problems) validateCacheIdentity(c *Config) {
	ci := c.CacheIdentity
	if ci.PrefixMessages < 1 || ci.PrefixMessages > 512 {
		p.addf("cache_identity.prefix_messages: must be within [1, 512], got %d", ci.PrefixMessages)
	}
	if ci.AutoCacheControlCanaryPct < 0 || ci.AutoCacheControlCanaryPct > 100 {
		p.addf("cache_identity.auto_cache_control_canary_pct: must be within [0, 100], got %d", ci.AutoCacheControlCanaryPct)
	}
}

func (p *problems) validateCircuitBreaker(cb *CircuitBreakerConfig) {
	if !cb.Enabled {
		return
	}
	if cb.FailureThreshold <= 0 {
		p.addf("routing.circuit_breaker.failure_threshold: must be > 0 when the circuit breaker is enabled, got %d", cb.FailureThreshold)
	}
	if cb.FailureRatioBPS < 0 || cb.FailureRatioBPS > 10000 {
		p.addf("routing.circuit_breaker.failure_ratio_bps: must be within [0, 10000], got %d", cb.FailureRatioBPS)
	}
	if cb.Window <= 0 {
		p.addf("routing.circuit_breaker.window: must be > 0 when the circuit breaker is enabled, got %s", cb.Window)
	}
	if cb.MinRequests <= 0 {
		p.addf("routing.circuit_breaker.min_requests: must be > 0 when the circuit breaker is enabled, got %d", cb.MinRequests)
	}
	if cb.Cooldown <= 0 {
		p.addf("routing.circuit_breaker.cooldown: must be > 0 when the circuit breaker is enabled, got %s", cb.Cooldown)
	}
	if cb.HalfOpenSuccesses <= 0 {
		p.addf("routing.circuit_breaker.half_open_successes: must be > 0 when the circuit breaker is enabled, got %d", cb.HalfOpenSuccesses)
	}
}

func (p *problems) validateLatencyWeights(c *Config) {
	lw := c.Routing.LatencyWeights
	if lw.LatencyBPS < 0 {
		p.addf("routing.latency_weights.latency_bps: must be >= 0, got %d", lw.LatencyBPS)
	}
	if lw.PriceBPS < 0 {
		p.addf("routing.latency_weights.price_bps: must be >= 0, got %d", lw.PriceBPS)
	}
	if lw.DefaultLatency < 0 {
		p.addf("routing.latency_weights.default_latency: must be >= 0, got %s", lw.DefaultLatency)
	}
	if !latencyAwareUsed(c) {
		// The weights are only consulted by the latency-aware strategy. A
		// configuration that never selects it may leave them empty.
		return
	}
	if lw.LatencyBPS <= 0 {
		p.addf("routing.latency_weights.latency_bps: must be > 0 when the latency-aware strategy is used")
	}
	if lw.PriceBPS <= 0 {
		p.addf("routing.latency_weights.price_bps: must be > 0 when the latency-aware strategy is used")
	}
	if lw.DefaultLatency <= 0 {
		p.addf("routing.latency_weights.default_latency: must be > 0 when the latency-aware strategy is used")
	}
}

func latencyAwareUsed(c *Config) bool {
	if c.Routing.DefaultStrategy == StrategyLatencyAware {
		return true
	}
	for i := range c.Models {
		if c.Models[i].Strategy == StrategyLatencyAware {
			return true
		}
	}
	return false
}

func (p *problems) validateStream(c *Config) {
	// enforce_include_usage is a boolean: both values are valid. The default is
	// true, but an operator may disable the injection for an upstream that
	// rejects stream_options.
	if c.Stream.IdleTimeout <= 0 {
		p.addf("stream.idle_timeout: must be > 0, got %s", c.Stream.IdleTimeout)
	}
}

func (p *problems) validateStorage(c *Config) {
	s := c.Storage
	switch s.Backend {
	case StorageBackendMemory:
		if s.PostgresDSNSecretRef != "" {
			validateSecretRef(p, "storage.postgres_dsn_secret_ref", s.PostgresDSNSecretRef)
		}
	case StorageBackendPostgres:
		validateSecretRef(p, "storage.postgres_dsn_secret_ref", s.PostgresDSNSecretRef)
	default:
		p.addf("storage.backend: must be one of %q, %q, got %q",
			StorageBackendMemory, StorageBackendPostgres, s.Backend)
	}
	if s.RedisURLSecretRef != "" {
		validateSecretRef(p, "storage.redis_url_secret_ref", s.RedisURLSecretRef)
	}
}

// validateContextCompression checks the optional compression section. Defaults
// have already been applied, so every field is validated even when disabled;
// only values the operator wrote can be invalid.
func (p *problems) validateContextCompression(c *Config) {
	cc := c.ContextCompression
	if cc.MinInputTokens < 0 {
		p.addf("context_compression.min_input_tokens: must be >= 0, got %d", cc.MinInputTokens)
	}
	if cc.MaxInputTokens < 0 {
		p.addf("context_compression.max_input_tokens: must be >= 0, got %d", cc.MaxInputTokens)
	}
	if cc.ContextWindow < 0 {
		p.addf("context_compression.context_window: must be >= 0, got %d", cc.ContextWindow)
	}
	if cc.MaxInputTokens > 0 && cc.ContextWindow > 0 && cc.MaxInputTokens > cc.ContextWindow {
		p.addf("context_compression.max_input_tokens: must not exceed context_window")
	}
	if cc.BillingMode != ContextCompressionBillingOriginal && cc.BillingMode != ContextCompressionBillingCompressed {
		p.addf("context_compression.billing_mode: must be %q or %q, got %q",
			ContextCompressionBillingOriginal, ContextCompressionBillingCompressed, cc.BillingMode)
	}
	if cc.SavingsShareBPS < 0 || cc.SavingsShareBPS > 10000 {
		p.addf("context_compression.savings_share_bps: must be within [0, 10000], got %d", cc.SavingsShareBPS)
	}
	if cc.MinNetGainMinor < 0 {
		p.addf("context_compression.min_net_gain_minor: must be >= 0, got %d", cc.MinNetGainMinor)
	}
	if cc.CanaryPct < 0 || cc.CanaryPct > 100 {
		p.addf("context_compression.canary_pct: must be within [0, 100], got %d", cc.CanaryPct)
	}
	if strings.TrimSpace(cc.SessionHeader) == "" {
		p.addf("context_compression.session_header: must not be empty")
	}
	if cc.StoreTTL <= 0 {
		p.addf("context_compression.store_ttl: must be > 0, got %s", cc.StoreTTL)
	}
	if cc.MaxRounds < 0 || cc.MaxRounds > 16 {
		p.addf("context_compression.max_rounds: must be within [0, 16], got %d", cc.MaxRounds)
	}
	if (cc.Enabled || c.Platform.RelayPreferences) && !cc.Shadow && cc.MaxRounds < 1 {
		p.addf("context_compression.max_rounds: must be >= 1 when compression is enabled outside shadow mode")
	}
	seenModels := make(map[string]bool, len(cc.Models))
	for _, model := range cc.Models {
		model = strings.TrimSpace(model)
		if model == "" {
			p.addf("context_compression.models: must not contain an empty entry")
			continue
		}
		if seenModels[model] {
			p.addf("context_compression.models: duplicate model %q", model)
		}
		seenModels[model] = true
	}
	for _, ref := range []struct{ field, value string }{
		{"context_compression.redis_secret_ref", cc.RedisSecretRef},
		{"context_compression.postgres_secret_ref", cc.PostgresSecretRef},
	} {
		if ref.value != "" && !strings.HasPrefix(ref.value, SecretRefPrefix) {
			p.addf("%s: %q must start with %s", ref.field, ref.value, SecretRefPrefix)
		}
	}
	if cc.FillFloorPct < 0 || cc.FillFloorPct > 1 {
		p.addf("context_compression.fill_floor_pct: must be within [0, 1], got %v", cc.FillFloorPct)
	}
	if cc.MinContextLimitPct < 0 || cc.MinContextLimitPct > 1 {
		p.addf("context_compression.min_context_limit_pct: must be within [0, 1], got %v", cc.MinContextLimitPct)
	}
	if cc.MaxContextLimitPct < 0 || cc.MaxContextLimitPct > 1 {
		p.addf("context_compression.max_context_limit_pct: must be within [0, 1], got %v", cc.MaxContextLimitPct)
	}
	if cc.EmergencyThresholdPct < 0 || cc.EmergencyThresholdPct > 1 {
		p.addf("context_compression.emergency_threshold_pct: must be within [0, 1], got %v", cc.EmergencyThresholdPct)
	}
	if cc.MinContextLimitPct > 0 && cc.MaxContextLimitPct > 0 && cc.MinContextLimitPct > cc.MaxContextLimitPct {
		p.addf("context_compression.min_context_limit_pct: must not exceed max_context_limit_pct")
	}
	if cc.MaxContextLimitPct > 0 && cc.EmergencyThresholdPct > 0 && cc.MaxContextLimitPct > cc.EmergencyThresholdPct {
		p.addf("context_compression.max_context_limit_pct: must not exceed emergency_threshold_pct")
	}
	if cc.MinPressureBenefitTokens < 0 {
		p.addf("context_compression.min_pressure_benefit_tokens: must be >= 0")
	}
	if cc.MinCompressRangeChars < 0 {
		p.addf("context_compression.min_compress_range_chars: must be >= 0")
	}
	if cc.GrowthEffectiveFloor < 0 || cc.GrowthEffectiveFloor > 1 {
		p.addf("context_compression.growth_effective_floor: must be within [0, 1], got %v", cc.GrowthEffectiveFloor)
	}
	if cc.GrowthRatio < 0 || cc.GrowthRatio > 1 {
		p.addf("context_compression.growth_ratio: must be within [0, 1], got %v", cc.GrowthRatio)
	}
	if cc.GrowthFloorTokens < 0 {
		p.addf("context_compression.growth_floor_tokens: must be >= 0")
	}
	if cc.GrowthCapTokens < 0 {
		p.addf("context_compression.growth_cap_tokens: must be >= 0")
	}
	if cc.MinGrowthFloorTokens < 0 {
		p.addf("context_compression.min_growth_floor_tokens: must be >= 0")
	}
	if cc.IdleSuppressRounds < 0 {
		p.addf("context_compression.idle_suppress_rounds: must be >= 0")
	}
	if cc.IdleSuppressCap < 0 {
		p.addf("context_compression.idle_suppress_cap: must be >= 0")
	}
	if cc.CooldownTurns < 0 {
		p.addf("context_compression.cooldown_turns: must be >= 0")
	}
	if cc.PreserveRecentMessages < 0 {
		p.addf("context_compression.preserve_recent_messages: must be >= 0")
	}
	if cc.PreserveRecentTokens < 0 {
		p.addf("context_compression.preserve_recent_tokens: must be >= 0")
	}
	if cc.MaxSummaryTokens < 0 {
		p.addf("context_compression.max_summary_tokens: must be >= 0")
	}
	if cc.MaxCompressionRatio < 0 {
		p.addf("context_compression.max_compression_ratio: must be >= 0")
	}
	if cc.MaxBlocks < 0 {
		p.addf("context_compression.max_blocks: must be >= 0")
	}
	sa := cc.SessionAffinity
	if sa.ChainTTL <= 0 {
		p.addf("context_compression.session_affinity.chain_ttl: must be > 0, got %s", sa.ChainTTL)
	}
	if sa.ChainTTL > 30*24*time.Hour {
		p.addf("context_compression.session_affinity.chain_ttl: must be <= 720h, got %s", sa.ChainTTL)
	}
	nd := cc.NudgeDecision
	if nd.MaxAttempts < 0 || nd.MaxAttempts > 10 {
		p.addf("context_compression.nudge_decision.max_attempts: must be within [0, 10], got %d", nd.MaxAttempts)
	}
	if nd.Timeout < 0 {
		p.addf("context_compression.nudge_decision.timeout: must be >= 0, got %s", nd.Timeout)
	}
	if nd.MaxTokens < 0 || nd.MaxTokens > 4096 {
		p.addf("context_compression.nudge_decision.max_tokens: must be within [0, 4096], got %d", nd.MaxTokens)
	}
	switch nd.Fallback {
	case "", "none", "advisory":
	default:
		p.addf("context_compression.nudge_decision.fallback: must be %q or %q, got %q", "none", "advisory", nd.Fallback)
	}
	ca := cc.CacheAware
	if ca.CacheReadPriceRatio < 0 || ca.CacheReadPriceRatio > 1 {
		p.addf("context_compression.cache_aware.cache_read_price_ratio: must be within [0, 1], got %v", ca.CacheReadPriceRatio)
	}
	if ca.CacheWritePriceRatio < 0 || ca.CacheWritePriceRatio > 16 {
		p.addf("context_compression.cache_aware.cache_write_price_ratio: must be within [0, 16], got %v", ca.CacheWritePriceRatio)
	}
	if ca.OutputPriceRatio < 0 || ca.OutputPriceRatio > 64 {
		p.addf("context_compression.cache_aware.output_price_ratio: must be within [0, 64], got %v", ca.OutputPriceRatio)
	}
	if ca.ExpectedTurns <= 0 || ca.ExpectedTurns > 1000 {
		p.addf("context_compression.cache_aware.expected_turns: must be within (0, 1000], got %v", ca.ExpectedTurns)
	}
	if ca.MinSavingTokens < 0 {
		p.addf("context_compression.cache_aware.min_saving_tokens: must be >= 0")
	}
	if ca.MinSavingRatio < 0 || ca.MinSavingRatio > 1 {
		p.addf("context_compression.cache_aware.min_saving_ratio: must be within [0, 1], got %v", ca.MinSavingRatio)
	}
	if ca.MaxCacheLossRatio <= 0 {
		p.addf("context_compression.cache_aware.max_cache_loss_ratio: must be > 0, got %v", ca.MaxCacheLossRatio)
	}
	pf := cc.Preflight
	if pf.TargetPct <= 0 || pf.TargetPct > 1 {
		p.addf("context_compression.preflight.target_pct: must be within (0, 1], got %v", pf.TargetPct)
	}
	if pf.WallPct <= 0 || pf.WallPct > 1 {
		p.addf("context_compression.preflight.wall_pct: must be within (0, 1], got %v", pf.WallPct)
	}
	if pf.WallPct < pf.TargetPct {
		p.addf("context_compression.preflight.wall_pct: must be >= target_pct, got %v < %v", pf.WallPct, pf.TargetPct)
	}
	if pf.BatchRanges < 1 || pf.BatchRanges > 32 {
		p.addf("context_compression.preflight.batch_ranges: must be within [1, 32], got %d", pf.BatchRanges)
	}
	if pf.MinGainTokens < 0 {
		p.addf("context_compression.preflight.min_gain_tokens: must be >= 0")
	}
	if pf.MaxRounds < 1 || pf.MaxRounds > 16 {
		p.addf("context_compression.preflight.max_rounds: must be within [1, 16], got %d", pf.MaxRounds)
	}
	if pf.Timeout <= 0 {
		p.addf("context_compression.preflight.timeout: must be > 0, got %s", pf.Timeout)
	}
	if pf.Timeout > 10*time.Minute {
		p.addf("context_compression.preflight.timeout: must be <= 10m, got %s", pf.Timeout)
	}
	if pf.LatencyBudget < 0 {
		p.addf("context_compression.preflight.latency_budget: must be >= 0, got %s", pf.LatencyBudget)
	}
	sp := pf.SummaryProvider
	switch sp.Protocol {
	case SummaryProviderProtocolOpenAI, SummaryProviderProtocolAnthropic:
	default:
		p.addf("context_compression.preflight.summary_provider.protocol: must be %q or %q, got %q",
			SummaryProviderProtocolOpenAI, SummaryProviderProtocolAnthropic, sp.Protocol)
	}
	validateSummaryProviderURL(p, "context_compression.preflight.summary_provider.base_url", sp.BaseURL)
	if strings.TrimSpace(sp.Model) == "" {
		p.addf("context_compression.preflight.summary_provider.model: must not be empty")
	}
	if !validEnvironmentName(sp.APIKeyEnv) {
		p.addf("context_compression.preflight.summary_provider.api_key_env: must be an environment variable name")
	}
	if sp.Timeout <= 0 {
		p.addf("context_compression.preflight.summary_provider.timeout: must be > 0, got %s", sp.Timeout)
	}
	if sp.Timeout > 10*time.Minute {
		p.addf("context_compression.preflight.summary_provider.timeout: must be <= 10m, got %s", sp.Timeout)
	}
	if strings.TrimSpace(sp.Price.Currency) == "" {
		p.addf("context_compression.preflight.summary_provider.price.currency: must not be empty")
	}
	validateSummaryPrice(p, "input_per_million", sp.Price.InputPerMillion)
	validateSummaryPrice(p, "output_per_million", sp.Price.OutputPerMillion)
	validateSummaryPrice(p, "cache_read_per_million", sp.Price.CacheReadPerMillion)
}

// validateACP checks the optional relay-side billion-context adapter section.
// Defaults are applied during parsing, so every field is validated even when
// the section is disabled: an operator may enable it later without a second
// parse.
func (p *problems) validateACP(c *Config) {
	a := c.ACP
	switch a.Store {
	case StorageBackendMemory:
		if a.PostgresDSNSecretRef != "" {
			validateSecretRef(p, "acp.postgres_dsn_secret_ref", a.PostgresDSNSecretRef)
		}
	case StorageBackendPostgres:
		if a.PostgresDSNSecretRef != "" {
			validateSecretRef(p, "acp.postgres_dsn_secret_ref", a.PostgresDSNSecretRef)
		}
		if c.ACPPostgresDSNSecretRef() == "" {
			p.addf("acp.store: postgres requires acp.postgres_dsn_secret_ref or storage.postgres_dsn_secret_ref")
		}
	default:
		p.addf("acp.store: must be one of %q, %q, got %q",
			StorageBackendMemory, StorageBackendPostgres, a.Store)
	}
	if !validHTTPHeaderName(a.SessionHeader) {
		p.addf("acp.session_header: must be a non-empty HTTP header token, got %q", a.SessionHeader)
	}
	if a.TTL <= 0 {
		p.addf("acp.ttl: must be > 0, got %s", a.TTL)
	}
	switch a.Reconcile {
	case "", "off", "warn", "repair":
	default:
		p.addf("acp.reconcile: must be one of \"off\", \"warn\", \"repair\", got %q", a.Reconcile)
	}
	switch a.Snapshot {
	case "", "off", "shadow", "on":
	default:
		p.addf("acp.snapshot: must be one of \"off\", \"shadow\", \"on\", got %q", a.Snapshot)
	}
	if a.MaxFolds < 0 || a.MaxFolds > 4 {
		p.addf("acp.max_folds: must be within [0,4], got %d", a.MaxFolds)
	}
	if a.PriceProfile != nil {
		for name, value := range map[string]*float64{"w": a.PriceProfile.W, "r": a.PriceProfile.R, "q": a.PriceProfile.Q} {
			if value != nil && (*value < 0 || *value > 100) {
				p.addf("acp.price_profile.%s: must be within [0,100], got %v", name, *value)
			}
		}
	}

	o := a.ConfigOverrides
	if o.ModelContextLimit != nil && *o.ModelContextLimit <= 0 {
		p.addf("acp.config_overrides.model_context_limit: must be > 0, got %d", *o.ModelContextLimit)
	}
	if o.PreserveRecentMessages != nil && *o.PreserveRecentMessages < 0 {
		p.addf("acp.config_overrides.preserve_recent_messages: must be >= 0, got %d", *o.PreserveRecentMessages)
	}
	if o.PreserveRecentTokens != nil && *o.PreserveRecentTokens < 0 {
		p.addf("acp.config_overrides.preserve_recent_tokens: must be >= 0, got %d", *o.PreserveRecentTokens)
	}
	if o.PromotionThreshold != nil && *o.PromotionThreshold < 1 {
		p.addf("acp.config_overrides.promotion_threshold: must be >= 1, got %d", *o.PromotionThreshold)
	}
	tier2 := 1000
	if o.Tier2Trigger != nil {
		tier2 = *o.Tier2Trigger
		if tier2 < 1 {
			p.addf("acp.config_overrides.tier2_trigger: must be >= 1, got %d", tier2)
		}
	}
	tier3 := 2000
	if o.Tier3Trigger != nil {
		tier3 = *o.Tier3Trigger
		if tier3 < 1 {
			p.addf("acp.config_overrides.tier3_trigger: must be >= 1, got %d", tier3)
		}
	}
	if tier3 <= tier2 {
		p.addf("acp.config_overrides.tier3_trigger: must be greater than tier2_trigger, got %d <= %d", tier3, tier2)
	}
}

// validHTTPHeaderName reports whether value is a non-empty RFC 7230 token. The
// gateway resolves the session id from this header, so a name containing
// whitespace or separators would silently never match.
func validHTTPHeaderName(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for i := 0; i < len(value); i++ {
		ch := value[i]
		switch {
		case ch >= 'a' && ch <= 'z':
		case ch >= 'A' && ch <= 'Z':
		case ch >= '0' && ch <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(ch)):
		default:
			return false
		}
	}
	return true
}

// validateTools checks the optional Roost tool section. Shapes are validated
// even when the section is disabled so a malformed value cannot sit unnoticed
// in a configuration that an operator plans to enable later.
func (p *problems) validateTools(c *Config) {
	t := c.Tools
	if strings.TrimSpace(t.Providers.DeepSeek.BaseURL) == "" {
		p.addf("tools.providers.deepseek.base_url: must not be empty")
	} else {
		validateHTTPSURL(p, "tools.providers.deepseek.base_url", t.Providers.DeepSeek.BaseURL)
	}
	if ref := strings.TrimSpace(t.Providers.DeepSeek.SecretRef); ref != "" {
		validateSecretRef(p, "tools.providers.deepseek.secret_ref", ref)
	} else if t.Enabled {
		p.addf("tools.providers.deepseek.secret_ref: secret reference must not be empty when tools are enabled")
	}
	if t.Limits.MaxCallsPerRequest < 1 || t.Limits.MaxCallsPerRequest > 64 {
		p.addf("tools.limits.max_calls_per_request: must be within [1, 64], got %d", t.Limits.MaxCallsPerRequest)
	}
	if t.Limits.MaxRounds < 1 || t.Limits.MaxRounds > 16 {
		p.addf("tools.limits.max_rounds: must be within [1, 16], got %d", t.Limits.MaxRounds)
	}
	seenModels := make(map[string]bool, len(t.Models))
	for _, model := range t.Models {
		model = strings.TrimSpace(model)
		if model == "" {
			p.addf("tools.models: must not contain an empty entry")
			continue
		}
		if seenModels[model] {
			p.addf("tools.models: duplicate model %q", model)
		}
		seenModels[model] = true
	}
	seenExcluded := make(map[string]bool, len(t.ExcludeModels))
	for _, model := range t.ExcludeModels {
		model = strings.TrimSpace(model)
		if model == "" {
			p.addf("tools.exclude_models: must not contain an empty entry")
			continue
		}
		if seenExcluded[model] {
			p.addf("tools.exclude_models: duplicate model %q", model)
		}
		if seenModels[model] {
			p.addf("tools.exclude_models: model %q also appears in tools.models", model)
		}
		seenExcluded[model] = true
	}
	for tool, price := range t.Pricing {
		field := fmt.Sprintf("tools.pricing.%s", tool)
		switch price.EffectiveUnit() {
		case "call", "page", "second", "character":
		default:
			p.addf("%s.unit: must be one of call, page, second, character, got %q", field, price.Unit)
		}
		if price.CostUSD < 0 {
			p.addf("%s.cost_usd: must be >= 0, got %v", field, price.CostUSD)
		}
		if price.PriceMinor < 0 {
			p.addf("%s.price_minor: must be >= 0, got %v", field, price.PriceMinor)
		}
		if price.UnitPriceMicro < 0 {
			p.addf("%s.unit_price_micro: must be >= 0, got %d", field, price.UnitPriceMicro)
		}
		if price.ProviderCostMicro < 0 {
			p.addf("%s.provider_cost_micro: must be >= 0, got %d", field, price.ProviderCostMicro)
		}
	}
}

// validateMemory checks the optional causal-memory section. Shapes are
// validated even when the section is disabled so a malformed value cannot sit
// unnoticed in a configuration that an operator plans to enable later. The
// section contains no secret material: only an environment variable name.
func (p *problems) validateMemory(c *Config) {
	m := c.Memory
	validateServiceURL(p, "memory.mcp_url", m.MCPURL)
	validateServiceURL(p, "memory.console_url", m.ConsoleURL)
	switch {
	case strings.TrimSpace(m.ServiceName) == "":
		p.addf("memory.service_name: must not be empty")
	case len(m.ServiceName) > 64 || strings.ContainsAny(m.ServiceName, " \t\r\n"):
		p.addf("memory.service_name: must be a single token of at most 64 characters")
	}
	if !validEnvironmentName(m.ServiceSecretEnv) {
		p.addf("memory.service_secret_env: must be an environment variable name, got %q", m.ServiceSecretEnv)
	}
	if m.OrgTokenTTL < time.Minute || m.OrgTokenTTL > 24*time.Hour {
		p.addf("memory.org_token_ttl: must be within [1m, 24h], got %s", m.OrgTokenTTL)
	}
	switch m.Mode {
	case MemoryModeAuto, MemoryModeModelDecided:
	case "":
		p.addf("memory.mode: must not be empty")
	default:
		p.addf("memory.mode: must be one of %q, %q, got %q",
			MemoryModeAuto, MemoryModeModelDecided, m.Mode)
	}
	switch m.Scope {
	case MemoryScopeUser, MemoryScopeOrg:
	case "":
		p.addf("memory.scope: must not be empty")
	default:
		p.addf("memory.scope: must be one of %q, %q, got %q",
			MemoryScopeUser, MemoryScopeOrg, m.Scope)
	}
	if m.Retrieve.Limit < 1 || m.Retrieve.Limit > 50 {
		p.addf("memory.retrieve.limit: must be within [1, 50], got %d", m.Retrieve.Limit)
	}
	if m.Retrieve.MaxTokens < 1 || m.Retrieve.MaxTokens > 8192 {
		p.addf("memory.retrieve.max_tokens: must be within [1, 8192], got %d", m.Retrieve.MaxTokens)
	}
	if m.Retrieve.Timeout <= 0 || m.Retrieve.Timeout > 30*time.Second {
		p.addf("memory.retrieve.timeout: must be within (0, 30s], got %s", m.Retrieve.Timeout)
	}
	if m.Write.Timeout <= 0 || m.Write.Timeout > 30*time.Second {
		p.addf("memory.write.timeout: must be within (0, 30s], got %s", m.Write.Timeout)
	}
	switch m.Write.Mode {
	case MemoryWriteModeRecordDecision, MemoryWriteModeRemember:
	default:
		p.addf("memory.write.mode: must be one of %q, %q, got %q",
			MemoryWriteModeRecordDecision, MemoryWriteModeRemember, m.Write.Mode)
	}
	if strings.TrimSpace(m.Inject.Header) == "" {
		p.addf("memory.inject.header: must not be empty")
	} else if len(m.Inject.Header) > 512 {
		p.addf("memory.inject.header: must be at most 512 characters, got %d", len(m.Inject.Header))
	}
	if err := validateMemoryInjectFormat(m.Inject.Format); err != nil {
		p.addf("memory.inject.format: %v", err)
	}
}

// validateMemoryInjectFormat requires a bounded, printf-style template with
// exactly one %s placeholder. Any other verb is rejected so an operator cannot
// accidentally corrupt the injected note.
func validateMemoryInjectFormat(format string) error {
	if format == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(format) > 2048 {
		return fmt.Errorf("must be at most 2048 characters, got %d", len(format))
	}
	placeholders := 0
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		if i+1 >= len(format) {
			return fmt.Errorf("must not end with a bare %%")
		}
		switch format[i+1] {
		case '%':
			i++
		case 's':
			placeholders++
			i++
		default:
			return fmt.Errorf("only %%s and %%%% are supported, got %%%c", format[i+1])
		}
	}
	if placeholders != 1 {
		return fmt.Errorf("must contain exactly one %%s placeholder, got %d", placeholders)
	}
	return nil
}

func (p *problems) validateUpstreams(c *Config) {
	if len(c.Upstreams) == 0 {
		p.addf("upstreams: at least one upstream is required")
		return
	}
	ids := make(map[string]int, len(c.Upstreams))
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		field := fmt.Sprintf("upstreams[%d]", i)
		switch {
		case u.ID == "":
			p.addf("%s.id: must not be empty", field)
		default:
			if previous, exists := ids[u.ID]; exists {
				p.addf("%s.id: duplicate upstream id %q (also used by upstreams[%d])", field, u.ID, previous)
			} else {
				ids[u.ID] = i
			}
		}
		validateHTTPSURL(p, field+".base_url", u.BaseURL)
		validateSecretRef(p, field+".secret_ref", u.SecretRef)
		p.validateUpstreamPaths(field+".paths", &u.Paths)
		if u.Timeout <= 0 {
			p.addf("%s.timeout: must be > 0, got %s", field, u.Timeout)
		}
		if len(u.Models) == 0 {
			p.addf("%s.models: at least one model is required", field)
		}
		seenModels := make(map[string]bool, len(u.Models))
		for j := range u.Models {
			m := &u.Models[j]
			mfield := fmt.Sprintf("%s.models[%d]", field, j)
			if m.PublicName == "" {
				p.addf("%s.public_name: must not be empty", mfield)
			} else if seenModels[m.PublicName] {
				p.addf("%s.public_name: model %q is listed twice by upstream %q", mfield, m.PublicName, u.ID)
			} else {
				seenModels[m.PublicName] = true
			}
			validateCapabilities(p, mfield+".capabilities", m.Capabilities)
			if strings.TrimSpace(m.Currency) == "" {
				p.addf("%s.currency: must not be empty", mfield)
			}
			validateNonNegative(p, mfield+".input_minor_per_million", m.InputMinorPerMillion)
			validateNonNegative(p, mfield+".output_minor_per_million", m.OutputMinorPerMillion)
			validateNonNegative(p, mfield+".cache_read_minor_per_million", m.CacheReadMinorPerMillion)
			validateNonNegative(p, mfield+".cache_write_minor_per_million", m.CacheWriteMinorPerMillion)
			validateNonNegativePtr(p, mfield+".cost_input_minor_per_million", m.CostInputMinorPerMillion)
			validateNonNegativePtr(p, mfield+".cost_output_minor_per_million", m.CostOutputMinorPerMillion)
			validateNonNegativePtr(p, mfield+".cost_cache_read_minor_per_million", m.CostCacheReadMinorPerMillion)
			validateNonNegativePtr(p, mfield+".cost_cache_write_minor_per_million", m.CostCacheWriteMinorPerMillion)
		}
		if u.HealthCheck.Enabled {
			p.validateHealthCheck(field+".health_check", &u.HealthCheck)
		}
	}
}

func (p *problems) validateUpstreamPaths(field string, paths *UpstreamPaths) {
	entries := []struct {
		name  string
		value string
	}{
		{"chat", paths.Chat},
		{"messages", paths.Messages},
		{"responses", paths.Responses},
		{"count_tokens", paths.CountTokens},
	}
	for _, entry := range entries {
		value := entry.value
		if value == "" {
			// Empty means "use the default"; existing configurations do not
			// need to list every path.
			continue
		}
		subfield := field + "." + entry.name
		switch {
		case !strings.HasPrefix(value, "/"):
			p.addf("%s: %q must start with /", subfield, value)
		case strings.HasPrefix(value, "//"):
			p.addf("%s: %q must be a path, not a protocol-relative URL", subfield, value)
		case strings.ContainsAny(value, " \t\r\n?#"):
			p.addf("%s: %q must not contain whitespace, a query or a fragment", subfield, value)
		}
	}
}

func (p *problems) validateHealthCheck(field string, hc *HealthCheckConfig) {
	switch {
	case hc.Path == "":
		p.addf("%s.path: must not be empty when health_check.enabled is true", field)
	case !strings.HasPrefix(hc.Path, "/"):
		p.addf("%s.path: %q must start with /", field, hc.Path)
	}
	if hc.Interval <= 0 {
		p.addf("%s.interval: must be > 0 when health_check.enabled is true, got %s", field, hc.Interval)
	}
	if hc.Timeout <= 0 {
		p.addf("%s.timeout: must be > 0 when health_check.enabled is true, got %s", field, hc.Timeout)
	}
	if hc.ExpectStatus < 100 || hc.ExpectStatus > 599 {
		p.addf("%s.expect_status: must be a valid HTTP status code when health_check.enabled is true, got %d", field, hc.ExpectStatus)
	}
}

func (p *problems) validateModels(c *Config) {
	if len(c.Models) == 0 {
		p.addf("models: at least one downstream model is required")
		return
	}
	seen := make(map[string]int, len(c.Models))
	for i := range c.Models {
		m := &c.Models[i]
		field := fmt.Sprintf("models[%d]", i)
		switch {
		case m.PublicName == "":
			p.addf("%s.public_name: must not be empty", field)
		default:
			if previous, exists := seen[m.PublicName]; exists {
				p.addf("%s.public_name: duplicate public model %q (also models[%d])", field, m.PublicName, previous)
			} else {
				seen[m.PublicName] = i
			}
		}
		validateCapabilities(p, field+".capabilities", m.Capabilities)
		p.validateModelPricing(field, m)
		// Tiers and peak windows are validated together because a tier is only
		// meaningful when it has a valid, ordered list of boundaries and the
		// peak windows have valid zones and no overlap.
		if _, err := m.RateCard(pricing.Price{}); err != nil {
			p.addf("%s: %v", field, err)
		}
		if m.Strategy != "" && !validStrategy(m.Strategy) {
			p.addf("%s.strategy: must be one of %q, %q, %q (empty means inherit default_strategy), got %q",
				field, StrategyCheapest, StrategyPriority, StrategyLatencyAware, m.Strategy)
		}
		p.validateModelOffered(c, field, m)
	}
}

func (p *problems) validateModelPricing(field string, m *ModelConfig) {
	if m.ContextWindow < 0 {
		p.addf("%s.context_window: must be >= 0, got %d", field, m.ContextWindow)
	}
	switch m.PricingMode {
	case PricingModeMultiplier:
		if m.DownstreamMultiplierBPS <= 0 {
			p.addf("%s.downstream_multiplier_bps: must be > 0 when pricing_mode is %q, got %d",
				field, PricingModeMultiplier, m.DownstreamMultiplierBPS)
		}
	case PricingModeSpread:
		spread := m.SpreadMinorPerMillion
		if spread.Input == 0 && spread.Output == 0 && spread.CacheRead == 0 && spread.CacheWrite == 0 {
			p.addf("%s.spread_minor_per_million: at least one component must be non-zero when pricing_mode is %q",
				field, PricingModeSpread)
		}
	case PricingModeCommission:
		if m.CommissionBPS < 0 {
			p.addf("%s.commission_bps: must be >= 0 when pricing_mode is %q, got %d",
				field, PricingModeCommission, m.CommissionBPS)
		}
	case PricingModeRetail:
		// The configured upstream price is the retail price; no policy fields
		// are required and downstream_multiplier_bps must stay unset.
		if m.DownstreamMultiplierBPS != 0 {
			p.addf("%s.downstream_multiplier_bps: must be omitted when pricing_mode is %q, got %d",
				field, PricingModeRetail, m.DownstreamMultiplierBPS)
		}
	default:
		p.addf("%s.pricing_mode: must be one of %q, %q, %q, %q, got %q",
			field, PricingModeMultiplier, PricingModeSpread, PricingModeCommission, PricingModeRetail, m.PricingMode)
	}
}

// validateModelOffered enforces that every downstream model is offered by at
// least one upstream and that every upstream offering it covers all of its
// declared capabilities. The router filters on currency and price, not on
// capabilities, so partial capability coverage is rejected here instead.
func (p *problems) validateModelOffered(c *Config, field string, m *ModelConfig) {
	if m.PublicName == "" {
		return
	}
	offered := 0
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		for j := range u.Models {
			um := &u.Models[j]
			if um.PublicName != m.PublicName {
				continue
			}
			offered++
			for _, capability := range m.Capabilities {
				if !hasCapability(um.Capabilities, capability) {
					p.addf("%s.public_name: upstream %q model %q does not offer capability %q required by downstream model %q",
						field, u.ID, um.PublicName, capability, m.PublicName)
				}
			}
		}
	}
	if offered == 0 {
		p.addf("%s.public_name: downstream model %q is not offered by any upstream", field, m.PublicName)
	}
}

// validateListenAddr checks that raw is a parseable host:port address. When
// requireLoopback is true the host must be loopback, because the metrics
// listener is documented as loopback-only.
func validateListenAddr(p *problems, field, raw string, requireLoopback bool) {
	if raw == "" {
		p.addf("%s: must not be empty", field)
		return
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		p.addf("%s: %q is not a valid host:port address: %v", field, raw, err)
		return
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 0 || number > 65535 {
		p.addf("%s: %q has an invalid port", field, raw)
	}
	if !requireLoopback {
		return
	}
	if host == "" {
		p.addf("%s: %q must bind a loopback address, not all interfaces", field, raw)
		return
	}
	if host == "localhost" {
		return
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		p.addf("%s: %q must bind a loopback address", field, raw)
	}
}

// validateHTTPSURL checks that raw is an absolute https URL with a host and no
// embedded credentials. DNS and address-class checks happen at dial time in
// internal/upstream; configuration only enforces the transport shape.
func validateHTTPSURL(p *problems, field, raw string) {
	if raw == "" {
		p.addf("%s: must not be empty", field)
		return
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		p.addf("%s: %q is not a valid URL: %v", field, raw, err)
		return
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		p.addf("%s: %q must be an absolute URL with a host", field, raw)
		return
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		p.addf("%s: %q must use https", field, raw)
	}
	if parsed.Hostname() == "" {
		p.addf("%s: %q must include a host name", field, raw)
	}
	if parsed.User != nil {
		p.addf("%s: %q must not embed credentials (userinfo)", field, raw)
	}
}

// validateSummaryProviderURL accepts an absolute https URL, or an http URL only
// for a loopback host (tests and local providers). It rejects userinfo, queries
// and fragments so no credential or ambiguous routing can hide in the URL.
func validateSummaryProviderURL(p *problems, field, raw string) {
	validateServiceURL(p, field, raw)
}

// validateServiceURL accepts an absolute https URL, or an http URL only for a
// loopback host (tests and local providers). It rejects userinfo, queries and
// fragments so no credential or ambiguous routing can hide in the URL.
func validateServiceURL(p *problems, field, raw string) {
	if strings.TrimSpace(raw) == "" {
		p.addf("%s: must not be empty", field)
		return
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		p.addf("%s: must be a valid URL", field)
		return
	}
	if parsed.Scheme == "" || parsed.Host == "" || parsed.Hostname() == "" {
		p.addf("%s: must be an absolute URL with a host", field)
		return
	}
	if parsed.User != nil {
		p.addf("%s: must not embed credentials (userinfo)", field)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		p.addf("%s: must not carry a query or fragment", field)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return
	case "http":
		if !isLoopbackHostname(parsed.Hostname()) {
			p.addf("%s: must use https unless the host is loopback", field)
		}
	default:
		p.addf("%s: must use https", field)
	}
}

// isLoopbackHostname reports whether host is localhost or a loopback IP.
func isLoopbackHostname(host string) bool {
	if strings.EqualFold(strings.TrimSpace(host), "localhost") {
		return true
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}

// validEnvironmentName reports whether name is a portable environment variable
// name: a letter or underscore followed by letters, digits or underscores.
func validEnvironmentName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		case c == '_':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// validateSummaryPrice checks one external summary price component.
func validateSummaryPrice(p *problems, field string, value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		p.addf("context_compression.preflight.summary_provider.price.%s: must be a finite number", field)
		return
	}
	if value < 0 {
		p.addf("context_compression.preflight.summary_provider.price.%s: must be >= 0, got %v", field, value)
	}
}

// validateSecretRef checks that ref has the secret://<namespace>/<name> shape.
// Raw secret material is never accepted.
func validateSecretRef(p *problems, field, ref string) {
	if ref == "" {
		p.addf("%s: secret reference must not be empty", field)
		return
	}
	if !strings.HasPrefix(ref, SecretRefPrefix) {
		p.addf("%s: %q must use the %s scheme; raw secret material is not accepted", field, ref, SecretRefPrefix)
		return
	}
	rest := strings.TrimPrefix(ref, SecretRefPrefix)
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		p.addf("%s: %q must have the form secret://<namespace>/<name>", field, ref)
		return
	}
	if strings.ContainsAny(ref, " \t\r\n\"'") {
		p.addf("%s: %q must not contain whitespace or quotes", field, ref)
	}
}

func validateNonNegative(p *problems, field string, value int64) {
	if value < 0 {
		p.addf("%s: must be >= 0, got %d", field, value)
	}
}

// validateNonNegativePtr validates an optional numeric override. A nil pointer
// means "not configured"; only an explicit negative value is rejected.
func validateNonNegativePtr(p *problems, field string, value *int64) {
	if value != nil && *value < 0 {
		p.addf("%s: must be >= 0, got %d", field, *value)
	}
}

func validateCapabilities(p *problems, field string, caps []string) {
	if len(caps) == 0 {
		p.addf("%s: at least one capability is required", field)
		return
	}
	seen := make(map[string]bool, len(caps))
	for i, capability := range caps {
		switch capability {
		case CapabilityChat, CapabilityEmbeddings:
		default:
			p.addf("%s[%d]: unsupported capability %q (allowed: %q, %q)", field, i, capability, CapabilityChat, CapabilityEmbeddings)
		}
		if seen[capability] {
			p.addf("%s: duplicate capability %q", field, capability)
		}
		seen[capability] = true
	}
}

func validPricingMode(mode string) bool {
	switch mode {
	case PricingModeMultiplier, PricingModeSpread, PricingModeCommission:
		return true
	default:
		return false
	}
}

func validStrategy(strategy string) bool {
	switch strategy {
	case StrategyCheapest, StrategyPriority, StrategyLatencyAware:
		return true
	default:
		return false
	}
}

func hasCapability(caps []string, want string) bool {
	for _, capability := range caps {
		if capability == want {
			return true
		}
	}
	return false
}
