package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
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
	p.validateStorage(c)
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
	if !r.RejectStream {
		p.addf("routing.reject_stream: must be true; streaming responses are not supported")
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
		}
		if u.HealthCheck.Enabled {
			p.validateHealthCheck(field+".health_check", &u.HealthCheck)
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
		if m.Strategy != "" && !validStrategy(m.Strategy) {
			p.addf("%s.strategy: must be one of %q, %q, %q (empty means inherit default_strategy), got %q",
				field, StrategyCheapest, StrategyPriority, StrategyLatencyAware, m.Strategy)
		}
		p.validateModelOffered(c, field, m)
	}
}

func (p *problems) validateModelPricing(field string, m *ModelConfig) {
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
	default:
		p.addf("%s.pricing_mode: must be one of %q, %q, %q, got %q",
			field, PricingModeMultiplier, PricingModeSpread, PricingModeCommission, m.PricingMode)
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
