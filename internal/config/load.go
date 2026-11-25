package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults for fields that are allowed to be omitted. They are applied by
// Parse/LoadFile before validation; Validate itself never fills in values, so
// an explicitly written zero is still rejected.
const (
	defaultFailureThreshold  = 5
	defaultFailureRatioBPS   = 5000
	defaultCircuitWindow     = 30 * time.Second
	defaultMinRequests       = 10
	defaultCooldown          = 30 * time.Second
	defaultHalfOpenSuccesses = 2
	// defaultStreamIdleTimeout applies when stream.idle_timeout is omitted.
	defaultStreamIdleTimeout = 60 * time.Second
)

// LoadFile reads path, decodes it strictly and validates the result.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config: load %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates a YAML document. Unknown fields are rejected.
func Parse(data []byte) (*Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("config: document is empty")
	}

	// First pass: keep the document tree so defaults can be applied only for
	// keys the operator actually omitted. A YAML zero and an absent key must
	// stay distinguishable (an explicit failure_threshold: 0 is an error).
	var document yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config: document is empty")
		}
		return nil, fmt.Errorf("config: decode: %w", err)
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		return nil, errors.New("config: multiple YAML documents are not supported")
	case errors.Is(err, io.EOF):
		// Expected: exactly one document.
	default:
		return nil, fmt.Errorf("config: decode: %w", err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		return nil, errors.New("config: document is empty")
	}

	// Second pass: strict decode. KnownFields rejects any key that is not
	// declared on the corresponding struct, including a misspelled security
	// or billing option.
	cfg := &Config{}
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	if err := strict.Decode(cfg); err != nil {
		return nil, fmt.Errorf("config: decode: %w", err)
	}

	applyDefaults(cfg, document.Content[0])
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Checksum returns a stable hex digest of the validated configuration. It is
// used as the config_version recorded on requests and price snapshots.
func (c *Config) Checksum() (string, error) {
	if c == nil {
		return "", errors.New("config: checksum of nil configuration")
	}
	if err := c.Validate(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("config: checksum: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// applyDefaults fills in documented defaults for keys that are absent from the
// decoded document. root is the mapping node of the YAML document.
func applyDefaults(c *Config, root *yaml.Node) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}

	if !hasPath(root, "platform", "fail_closed") {
		c.Platform.FailClosed = true
	}
	if !hasPath(root, "billing", "rounding") {
		c.Billing.Rounding = RoundingHalfAwayFromZero
	}
	if !hasPath(root, "billing", "require_max_tokens") {
		c.Billing.RequireMaxTokens = true
	}
	if !hasPath(root, "routing", "price_source") {
		c.Routing.PriceSource = PriceSourceConfigured
	}
	if !hasPath(root, "routing", "default_strategy") {
		c.Routing.DefaultStrategy = StrategyCheapest
	}
	if !hasPath(root, "routing", "no_price_policy") {
		c.Routing.NoPricePolicy = NoPricePolicyReject
	}
	if !hasPath(root, "stream", "enforce_include_usage") {
		c.Stream.EnforceIncludeUsage = true
	}
	if !hasPath(root, "stream", "idle_timeout") {
		c.Stream.IdleTimeout = defaultStreamIdleTimeout
	}
	if !hasPath(root, "storage", "backend") {
		c.Storage.Backend = StorageBackendMemory
	}
	applyCacheIdentityDefaults(c, root)
	applyContextCompressionDefaults(c, root)
	applyACPDDefaults(c, root)
	applyTokenizerDefaults(c, root)
	applyToolsDefaults(c, root)
	applyMemoryDefaults(c, root)
	applyUpstreamPathDefaults(c, root)

	cb := c.Routing.CircuitBreaker
	if !hasPath(root, "routing", "circuit_breaker", "enabled") {
		cb.Enabled = true
	}
	if !hasPath(root, "routing", "circuit_breaker", "failure_threshold") {
		cb.FailureThreshold = defaultFailureThreshold
	}
	if !hasPath(root, "routing", "circuit_breaker", "failure_ratio_bps") {
		cb.FailureRatioBPS = defaultFailureRatioBPS
	}
	if !hasPath(root, "routing", "circuit_breaker", "window") {
		cb.Window = defaultCircuitWindow
	}
	if !hasPath(root, "routing", "circuit_breaker", "min_requests") {
		cb.MinRequests = defaultMinRequests
	}
	if !hasPath(root, "routing", "circuit_breaker", "cooldown") {
		cb.Cooldown = defaultCooldown
	}
	if !hasPath(root, "routing", "circuit_breaker", "half_open_successes") {
		cb.HalfOpenSuccesses = defaultHalfOpenSuccesses
	}
	c.Routing.CircuitBreaker = cb
}

// applyCacheIdentityDefaults fills every omitted cache_identity field. The
// section is optional; absent keys keep the documented defaults. The two
// behavior-changing switches stay false unless an operator writes them.
func applyCacheIdentityDefaults(c *Config, root *yaml.Node) {
	defaults := DefaultCacheIdentityConfig()
	if !hasPath(root, "cache_identity") {
		c.CacheIdentity = defaults
		return
	}
	ci := c.CacheIdentity
	if !hasPath(root, "cache_identity", "anonymous_session") {
		ci.AnonymousSession = defaults.AnonymousSession
	}
	if !hasPath(root, "cache_identity", "cache_prefix_key") {
		ci.CachePrefixKey = defaults.CachePrefixKey
	}
	if !hasPath(root, "cache_identity", "prefix_messages") {
		ci.PrefixMessages = defaults.PrefixMessages
	}
	if !hasPath(root, "cache_identity", "upstream_affinity") {
		ci.UpstreamAffinity = defaults.UpstreamAffinity
	}
	if !hasPath(root, "cache_identity", "auto_cache_control") {
		ci.AutoCacheControl = defaults.AutoCacheControl
	}
	if !hasPath(root, "cache_identity", "auto_cache_control_canary_pct") {
		ci.AutoCacheControlCanaryPct = defaults.AutoCacheControlCanaryPct
	}
	c.CacheIdentity = ci
}

// applyContextCompressionDefaults fills every omitted context_compression field.
// The section is optional: an absent section yields the fully disabled default
// configuration, so existing configurations keep their exact behavior.
func applyContextCompressionDefaults(c *Config, root *yaml.Node) {
	defaults := DefaultContextCompressionConfig()
	if !hasPath(root, "context_compression") {
		c.ContextCompression = defaults
		return
	}
	cc := c.ContextCompression
	setBool := func(field *bool, key string, value bool) {
		if !hasPath(root, "context_compression", key) {
			*field = value
		}
	}
	setInt64 := func(field *int64, key string, value int64) {
		if !hasPath(root, "context_compression", key) {
			*field = value
		}
	}
	setInt := func(field *int, key string, value int) {
		if !hasPath(root, "context_compression", key) {
			*field = value
		}
	}
	setFloat := func(field *float64, key string, value float64) {
		if !hasPath(root, "context_compression", key) {
			*field = value
		}
	}
	setString := func(field *string, key string, value string) {
		if !hasPath(root, "context_compression", key) {
			*field = value
		}
	}
	setBool(&cc.Enabled, "enabled", defaults.Enabled)
	setBool(&cc.Shadow, "shadow", defaults.Shadow)
	setInt64(&cc.MinInputTokens, "min_input_tokens", defaults.MinInputTokens)
	setInt64(&cc.MaxInputTokens, "max_input_tokens", defaults.MaxInputTokens)
	setInt64(&cc.ContextWindow, "context_window", defaults.ContextWindow)
	setString(&cc.BillingMode, "billing_mode", defaults.BillingMode)
	setInt64(&cc.SavingsShareBPS, "savings_share_bps", defaults.SavingsShareBPS)
	setInt64(&cc.MinNetGainMinor, "min_net_gain_minor", defaults.MinNetGainMinor)
	setInt(&cc.CanaryPct, "canary_pct", defaults.CanaryPct)
	setString(&cc.SessionHeader, "session_header", defaults.SessionHeader)
	setString(&cc.RedisSecretRef, "redis_secret_ref", defaults.RedisSecretRef)
	setString(&cc.PostgresSecretRef, "postgres_secret_ref", defaults.PostgresSecretRef)
	setInt(&cc.MaxRounds, "max_rounds", defaults.MaxRounds)
	setString(&cc.CompressionModel, "compression_model", defaults.CompressionModel)
	setInt64(&cc.GrowthFloorTokens, "growth_floor_tokens", defaults.GrowthFloorTokens)
	setInt64(&cc.GrowthCapTokens, "growth_cap_tokens", defaults.GrowthCapTokens)
	setFloat(&cc.GrowthRatio, "growth_ratio", defaults.GrowthRatio)
	setFloat(&cc.GrowthEffectiveFloor, "growth_effective_floor", defaults.GrowthEffectiveFloor)
	setInt64(&cc.MinGrowthFloorTokens, "min_growth_floor_tokens", defaults.MinGrowthFloorTokens)
	setFloat(&cc.FillFloorPct, "fill_floor_pct", defaults.FillFloorPct)
	setFloat(&cc.MaxContextLimitPct, "max_context_limit_pct", defaults.MaxContextLimitPct)
	setFloat(&cc.EmergencyThresholdPct, "emergency_threshold_pct", defaults.EmergencyThresholdPct)
	setFloat(&cc.MinContextLimitPct, "min_context_limit_pct", defaults.MinContextLimitPct)
	// Backwards compatibility: fill_floor_pct was the old name of the first
	// usage band. When the new key is absent but the old one is written, the
	// old value remains authoritative instead of being shadowed by the new
	// default.
	if !hasPath(root, "context_compression", "min_context_limit_pct") &&
		hasPath(root, "context_compression", "fill_floor_pct") {
		cc.MinContextLimitPct = cc.FillFloorPct
	}
	setInt64(&cc.MinPressureBenefitTokens, "min_pressure_benefit_tokens", defaults.MinPressureBenefitTokens)
	setInt64(&cc.MinCompressRangeChars, "min_compress_range_chars", defaults.MinCompressRangeChars)
	setInt(&cc.IdleSuppressRounds, "idle_suppress_rounds", defaults.IdleSuppressRounds)
	setInt64(&cc.CooldownTurns, "cooldown_turns", defaults.CooldownTurns)
	if !hasPath(root, "context_compression", "idle_suppress_cap") {
		cc.IdleSuppressCap = defaults.IdleSuppressCap
	}
	setInt(&cc.PreserveRecentMessages, "preserve_recent_messages", defaults.PreserveRecentMessages)
	setInt64(&cc.PreserveRecentTokens, "preserve_recent_tokens", defaults.PreserveRecentTokens)
	setInt64(&cc.MaxSummaryTokens, "max_summary_tokens", defaults.MaxSummaryTokens)
	setFloat(&cc.MaxCompressionRatio, "max_compression_ratio", defaults.MaxCompressionRatio)
	setInt(&cc.MaxBlocks, "max_blocks", defaults.MaxBlocks)
	if !hasPath(root, "context_compression", "store_ttl") {
		cc.StoreTTL = defaults.StoreTTL
	}
	// nudge_decision is a nested section: default each knob independently so a
	// partial section keeps the documented values.
	nd := cc.NudgeDecision
	if !hasPath(root, "context_compression", "nudge_decision", "enabled") {
		nd.Enabled = defaults.NudgeDecision.Enabled
	}
	if !hasPath(root, "context_compression", "nudge_decision", "max_attempts") {
		nd.MaxAttempts = defaults.NudgeDecision.MaxAttempts
	}
	if !hasPath(root, "context_compression", "nudge_decision", "timeout") {
		nd.Timeout = defaults.NudgeDecision.Timeout
	}
	if !hasPath(root, "context_compression", "nudge_decision", "max_tokens") {
		nd.MaxTokens = defaults.NudgeDecision.MaxTokens
	}
	if !hasPath(root, "context_compression", "nudge_decision", "fallback") {
		nd.Fallback = defaults.NudgeDecision.Fallback
	}
	cc.NudgeDecision = nd
	// cache_aware is a nested section: default each knob independently so a
	// partial section keeps the documented computeFoldEconomics profile.
	ca := cc.CacheAware
	if !hasPath(root, "context_compression", "cache_aware", "enabled") {
		ca.Enabled = defaults.CacheAware.Enabled
	}
	if !hasPath(root, "context_compression", "cache_aware", "cache_read_price_ratio") {
		ca.CacheReadPriceRatio = defaults.CacheAware.CacheReadPriceRatio
	}
	if !hasPath(root, "context_compression", "cache_aware", "cache_write_price_ratio") {
		ca.CacheWritePriceRatio = defaults.CacheAware.CacheWritePriceRatio
	}
	if !hasPath(root, "context_compression", "cache_aware", "output_price_ratio") {
		ca.OutputPriceRatio = defaults.CacheAware.OutputPriceRatio
	}
	if !hasPath(root, "context_compression", "cache_aware", "expected_turns") {
		ca.ExpectedTurns = defaults.CacheAware.ExpectedTurns
	}
	if !hasPath(root, "context_compression", "cache_aware", "min_saving_tokens") {
		ca.MinSavingTokens = defaults.CacheAware.MinSavingTokens
	}
	if !hasPath(root, "context_compression", "cache_aware", "min_saving_ratio") {
		ca.MinSavingRatio = defaults.CacheAware.MinSavingRatio
	}
	if !hasPath(root, "context_compression", "cache_aware", "max_cache_loss_ratio") {
		ca.MaxCacheLossRatio = defaults.CacheAware.MaxCacheLossRatio
	}
	cc.CacheAware = ca
	// session_affinity is a nested section: default each knob independently so
	// a partial section keeps the documented enabled/24h defaults and an
	// explicit "enabled: false" is preserved.
	sa := cc.SessionAffinity
	if !hasPath(root, "context_compression", "session_affinity", "enabled") {
		sa.Enabled = defaults.SessionAffinity.Enabled
	}
	if !hasPath(root, "context_compression", "session_affinity", "chain_ttl") {
		sa.ChainTTL = defaults.SessionAffinity.ChainTTL
	}
	cc.SessionAffinity = sa
	// preflight is a nested section: default each knob independently so a
	// partial section keeps the documented target/wall/batch/round defaults and
	// an explicit "enabled: false" is preserved.
	pf := cc.Preflight
	if !hasPath(root, "context_compression", "preflight", "enabled") {
		pf.Enabled = defaults.Preflight.Enabled
	}
	if !hasPath(root, "context_compression", "preflight", "target_pct") {
		pf.TargetPct = defaults.Preflight.TargetPct
	}
	if !hasPath(root, "context_compression", "preflight", "wall_pct") {
		pf.WallPct = defaults.Preflight.WallPct
	}
	if !hasPath(root, "context_compression", "preflight", "batch_ranges") {
		pf.BatchRanges = defaults.Preflight.BatchRanges
	}
	if !hasPath(root, "context_compression", "preflight", "latency_budget") {
		pf.LatencyBudget = defaults.Preflight.LatencyBudget
	}
	if !hasPath(root, "context_compression", "preflight", "min_gain_tokens") {
		pf.MinGainTokens = defaults.Preflight.MinGainTokens
	}
	if !hasPath(root, "context_compression", "preflight", "max_rounds") {
		pf.MaxRounds = defaults.Preflight.MaxRounds
	}
	if !hasPath(root, "context_compression", "preflight", "timeout") {
		pf.Timeout = defaults.Preflight.Timeout
	}
	// summary_provider is nested twice: default each knob independently so a
	// partial section keeps the documented disabled DeepSeek defaults and an
	// explicit "enabled: false" is preserved.
	sp := pf.SummaryProvider
	spDefaults := defaults.Preflight.SummaryProvider
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "enabled") {
		sp.Enabled = spDefaults.Enabled
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "protocol") {
		sp.Protocol = spDefaults.Protocol
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "base_url") {
		sp.BaseURL = DefaultSummaryProviderBaseURL(sp.Protocol)
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "model") {
		sp.Model = spDefaults.Model
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "api_key_env") {
		sp.APIKeyEnv = spDefaults.APIKeyEnv
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "timeout") {
		sp.Timeout = spDefaults.Timeout
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "fallback_to_main") {
		sp.FallbackToMain = spDefaults.FallbackToMain
	}
	price := sp.Price
	priceDefaults := spDefaults.Price
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "price", "currency") {
		price.Currency = priceDefaults.Currency
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "price", "input_per_million") {
		price.InputPerMillion = priceDefaults.InputPerMillion
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "price", "output_per_million") {
		price.OutputPerMillion = priceDefaults.OutputPerMillion
	}
	if !hasPath(root, "context_compression", "preflight", "summary_provider", "price", "cache_read_per_million") {
		price.CacheReadPerMillion = priceDefaults.CacheReadPerMillion
	}
	sp.Price = price
	pf.SummaryProvider = sp
	cc.Preflight = pf
	c.ContextCompression = cc
}

// applyACPDDefaults fills every omitted acp field. The section is optional: an
// absent section yields the fully disabled default configuration, so existing
// configurations keep their exact behavior. Within a present section each
// omitted key keeps its documented default; explicit zero values are preserved
// and validated.
func applyACPDDefaults(c *Config, root *yaml.Node) {
	defaults := DefaultACPConfig()
	if !hasPath(root, "acp") {
		c.ACP = defaults
		return
	}
	acpCfg := c.ACP
	if !hasPath(root, "acp", "enabled") {
		acpCfg.Enabled = defaults.Enabled
	}
	if !hasPath(root, "acp", "shadow") {
		acpCfg.Shadow = defaults.Shadow
	}
	if !hasPath(root, "acp", "store") {
		acpCfg.Store = defaults.Store
	}
	if !hasPath(root, "acp", "postgres_dsn_secret_ref") {
		acpCfg.PostgresDSNSecretRef = defaults.PostgresDSNSecretRef
	}
	if !hasPath(root, "acp", "session_header") {
		acpCfg.SessionHeader = defaults.SessionHeader
	}
	if !hasPath(root, "acp", "ttl") {
		acpCfg.TTL = defaults.TTL
	}
	// config_overrides has no non-pointer fields, so an omitted key already
	// means "keep the acp.DefaultConfig value". No per-key default is needed.
	if !hasPath(root, "acp", "config_overrides") {
		acpCfg.ConfigOverrides = ACPConfigOverrides{}
	}
	c.ACP = acpCfg
}

// applyToolsDefaults fills every omitted tools field. The section is optional:
// an absent section yields the fully disabled default configuration, so
// existing configurations keep their exact behavior.
func applyToolsDefaults(c *Config, root *yaml.Node) {
	defaults := DefaultToolsConfig()
	if !hasPath(root, "tools") {
		c.Tools = defaults
		return
	}
	tools := c.Tools
	if !hasPath(root, "tools", "enabled") {
		tools.Enabled = defaults.Enabled
	}
	if !hasPath(root, "tools", "providers", "deepseek", "base_url") {
		tools.Providers.DeepSeek.BaseURL = defaults.Providers.DeepSeek.BaseURL
	}
	if !hasPath(root, "tools", "limits", "max_calls_per_request") {
		tools.Limits.MaxCallsPerRequest = defaults.Limits.MaxCallsPerRequest
	}
	if !hasPath(root, "tools", "limits", "max_rounds") {
		tools.Limits.MaxRounds = defaults.Limits.MaxRounds
	}
	if !hasPath(root, "tools", "pricing") {
		// An omitted pricing section is the documented default price book. An
		// explicit "pricing: {}" is intentionally empty and keeps the Phase 1
		// free (unbilled) behavior.
		tools.Pricing = defaults.Pricing
	} else {
		for name, price := range tools.Pricing {
			if strings.TrimSpace(price.Unit) == "" {
				price.Unit = DefaultToolUnit
			}
			if price.Enabled == nil {
				enabled := true
				price.Enabled = &enabled
			}
			tools.Pricing[name] = price
		}
	}
	c.Tools = tools
}

// applyMemoryDefaults fills every omitted memory field. The section is optional:
// an absent section yields the fully disabled default configuration, so
// existing configurations keep their exact behavior.
func applyMemoryDefaults(c *Config, root *yaml.Node) {
	defaults := DefaultMemoryConfig()
	if !hasPath(root, "memory") {
		c.Memory = defaults
		return
	}
	memory := c.Memory
	if !hasPath(root, "memory", "enabled") {
		memory.Enabled = defaults.Enabled
	}
	if !hasPath(root, "memory", "mode") {
		memory.Mode = defaults.Mode
	}
	if !hasPath(root, "memory", "scope") {
		memory.Scope = defaults.Scope
	}
	if !hasPath(root, "memory", "require_session") {
		// The session requirement follows the mode: model_decided defaults to
		// requiring an explicit session; auto mode ignores the flag.
		memory.RequireSession = memory.Mode == MemoryModeModelDecided
	}
	if !hasPath(root, "memory", "mcp_url") {
		memory.MCPURL = defaults.MCPURL
	}
	if !hasPath(root, "memory", "console_url") {
		memory.ConsoleURL = defaults.ConsoleURL
	}
	if !hasPath(root, "memory", "service_name") {
		memory.ServiceName = defaults.ServiceName
	}
	if !hasPath(root, "memory", "service_secret_env") {
		memory.ServiceSecretEnv = defaults.ServiceSecretEnv
	}
	if !hasPath(root, "memory", "org_token_ttl") {
		memory.OrgTokenTTL = defaults.OrgTokenTTL
	}
	if !hasPath(root, "memory", "retrieve") {
		memory.Retrieve = defaults.Retrieve
	} else {
		if !hasPath(root, "memory", "retrieve", "enabled") {
			memory.Retrieve.Enabled = defaults.Retrieve.Enabled
		}
		if !hasPath(root, "memory", "retrieve", "limit") {
			memory.Retrieve.Limit = defaults.Retrieve.Limit
		}
		if !hasPath(root, "memory", "retrieve", "max_tokens") {
			memory.Retrieve.MaxTokens = defaults.Retrieve.MaxTokens
		}
		if !hasPath(root, "memory", "retrieve", "timeout") {
			memory.Retrieve.Timeout = defaults.Retrieve.Timeout
		}
	}
	if !hasPath(root, "memory", "write") {
		memory.Write = defaults.Write
	} else {
		if !hasPath(root, "memory", "write", "enabled") {
			memory.Write.Enabled = defaults.Write.Enabled
		}
		if !hasPath(root, "memory", "write", "timeout") {
			memory.Write.Timeout = defaults.Write.Timeout
		}
		if !hasPath(root, "memory", "write", "mode") {
			memory.Write.Mode = defaults.Write.Mode
		}
	}
	if !hasPath(root, "memory", "inject") {
		memory.Inject = defaults.Inject
	} else {
		if !hasPath(root, "memory", "inject", "header") {
			memory.Inject.Header = defaults.Inject.Header
		}
		if !hasPath(root, "memory", "inject", "format") {
			memory.Inject.Format = defaults.Inject.Format
		}
	}
	c.Memory = memory
}

// applyUpstreamPathDefaults fills the native endpoint paths for upstreams that
// did not configure them. An explicit value (including an empty string) is
// preserved; UpstreamConfig.EndpointPath still treats an empty value as the
// default so programmatic configurations stay valid.
func applyUpstreamPathDefaults(c *Config, root *yaml.Node) {
	upstreams := mappingValue(root, "upstreams")
	if upstreams == nil || upstreams.Kind != yaml.SequenceNode {
		return
	}
	for i := range c.Upstreams {
		if i >= len(upstreams.Content) {
			return
		}
		entry := upstreams.Content[i]
		paths := &c.Upstreams[i].Paths
		if !hasPath(entry, "paths", "chat") {
			paths.Chat = DefaultUpstreamChatPath
		}
		if !hasPath(entry, "paths", "messages") {
			paths.Messages = DefaultUpstreamMessagesPath
		}
		if !hasPath(entry, "paths", "responses") {
			paths.Responses = DefaultUpstreamResponsesPath
		}
		if !hasPath(entry, "paths", "count_tokens") {
			paths.CountTokens = DefaultUpstreamCountTokensPath
		}
	}
}

// mappingValue returns the value node for key in a mapping node, or nil.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		name := node.Content[i]
		if name.Kind == yaml.ScalarNode && name.Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// hasPath reports whether every key in path exists in the mapping tree rooted
// at node. It walks only explicit mapping keys; there is no merge-key support.
func hasPath(node *yaml.Node, path ...string) bool {
	current := node
	if current == nil {
		return false
	}
	if current.Kind == yaml.DocumentNode && len(current.Content) > 0 {
		current = current.Content[0]
	}
	for _, key := range path {
		if current.Kind != yaml.MappingNode {
			return false
		}
		next := (*yaml.Node)(nil)
		for i := 0; i+1 < len(current.Content); i += 2 {
			name := current.Content[i]
			if name.Kind == yaml.ScalarNode && name.Value == key {
				next = current.Content[i+1]
				break
			}
		}
		if next == nil {
			return false
		}
		current = next
	}
	return true
}
