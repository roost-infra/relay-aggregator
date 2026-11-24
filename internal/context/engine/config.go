// Package engine composes the context-compression kernel (core), the protocol
// adapters (wire), the session store (session/store) and the tokenizer
// (tokenize) into the single entry point used by the relay gateway.
//
// The engine owns no transport: Prepare rewrites a downstream request body and
// HandleUpstreamResponse/HandleStreamToolCalls execute the hidden compression
// tools a model may call. Gateway integration lives in internal/gateway.
//
// Every public entry point is fail-open by design: an error means "do not
// compress this request", never "reject the request". Prepare returns
// (nil, err) for that case and the relay forwards the original body.
package engine

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Snapshot-render lane modes.
const (
	// SnapshotRenderLive renders the outbound prefix from the persisted
	// transcript (billion-context #3756).
	SnapshotRenderLive = "live"
	// SnapshotRenderShadow computes the view for observability only.
	SnapshotRenderShadow = "shadow"
	// SnapshotRenderOff disables the lane (the legacy client-driven view).
	SnapshotRenderOff = "off"
)

// Billing modes for a compressed request.
const (
	// BillingModeOriginal charges the client's original (pre-compression)
	// token count. The upstream cost is the actual compressed usage.
	BillingModeOriginal = "original"
	// BillingModeCompressed charges the compressed (upstream) token count.
	BillingModeCompressed = "compressed"
)

// Defaults used when a field is omitted. The configuration layer applies the
// same values but the engine repeats them so a programmatic Engine is safe.
const (
	// DefaultMinInputTokens is the eligibility floor. It is 0: eligibility is
	// decided by the trigger ladder (bands/growth/pressure), not by a fixed
	// input size, so a 27k/32k or 100k/200k preflight case is still eligible.
	DefaultMinInputTokens int64 = 0
	DefaultContextWindow  int64 = 200000
	DefaultStoreTTL             = time.Hour
	DefaultMaxRounds            = 2
	DefaultSessionHeader        = "X-Roost-Session"
	// DefaultGrowthFloor and DefaultGrowthCap are the adaptive growth step's
	// floor/cap (billion-context nudge.growthFloor/growthCap, 50000 each).
	DefaultGrowthFloor int64 = 50000
	DefaultGrowthCap   int64 = 50000
	// DefaultGrowthRatio scales the window into the growth step
	// (nudge.growthRatio, 0.05). With floor=cap=50000 the step is 50000 for
	// windows up to 1M.
	DefaultGrowthRatio = 0.05
	// DefaultMinGrowthFloor is the lower clamp of the effective growth floor
	// (nudge.minGrowthFloor, 20000).
	DefaultMinGrowthFloor int64 = 20000
	// DefaultGrowthEffectiveFloor is nudge.minGrowthRatio (0.45): the effective
	// growth floor is max(20000, 0.45×step) = 22500 for the default step.
	DefaultGrowthEffectiveFloor = 0.45
	// DefaultMaxContextLimitPct is the pressure/preflight target band
	// (nudge.maxContextLimitPct, 0.75).
	DefaultMaxContextLimitPct = 0.75
	// DefaultEmergencyThresholdPct is the hard wall
	// (nudge.emergencyThresholdPct, 0.95).
	DefaultEmergencyThresholdPct = 0.95
	// DefaultMinContextLimitPct is the first-sight usage band
	// (nudge.minContextLimitPct, 0.45).
	DefaultMinContextLimitPct = 0.45
	// DefaultMinCompressRangeChars is compress.minCompressRange (5000
	// characters): ranges below it are not counted as compressible.
	DefaultMinCompressRangeChars int64 = 5000
	DefaultPreserveRecent              = 5
	DefaultPreserveTokens        int64 = 5000
	DefaultMaxSummary            int64 = 2000
	DefaultMaxRatio                    = 0.5
	// DefaultCacheReadPriceRatio is r: the provider's cache-read price relative
	// to a full input token (Anthropic publishes 0.1x for cache reads).
	DefaultCacheReadPriceRatio = 0.1
	// DefaultCacheWritePriceRatio is w: a cache write costs a full input token
	// (reference default 1.0).
	DefaultCacheWritePriceRatio = 1.0
	// DefaultOutputPriceRatio is q: output tokens cost 4x input tokens in the
	// reference Anthropic-class profile.
	DefaultOutputPriceRatio = 4.0
	// DefaultExpectedTurns is the pre-flight payback horizon. 1 means a fold
	// must pay back on the turn it is applied; the reference reports the same
	// breakeven against the measured post-fold request count.
	DefaultExpectedTurns = 1.0
	// DefaultMaxCacheLossRatio is the largest one_time_cost/expected_saving
	// ratio the gate tolerates before skipping compression. 1.0 means "skip
	// when the one-time cost is at least the expected saving" — the literal
	// safe default; operators can raise it to require an even wider margin.
	DefaultMaxCacheLossRatio = 1.0
	// DefaultDecisionTimeout bounds one side-channel decision call. A hung
	// decision degrades to the configured fallback, never to a blocked user
	// request.
	DefaultDecisionTimeout = 15 * time.Second

	// Preflight (proactive pre-forward compression) defaults. They are the
	// billion-context preflight/target bands: the soft target is 75% of the
	// window, the hard wall 95%, at most 8 disjoint ranges per summary round
	// and 4 rounds, each round's saving must clear 4096 tokens to continue.
	DefaultPreflightTargetPct     = 0.75
	DefaultPreflightWallPct       = 0.95
	DefaultPreflightBatchRanges   = 8
	DefaultPreflightMinGainTokens = 4096
	DefaultPreflightMaxRounds     = 4
	DefaultPreflightTimeout       = 60 * time.Second
	// DefaultPreflightLatencyBudget bounds the proactive preflight lane so it
	// cannot delay the user's request indefinitely (billing V2 plan §7.2).
	DefaultPreflightLatencyBudget = 3 * time.Second
	// MaxPreflightBatchRanges bounds preflight.batch_ranges.
	MaxPreflightBatchRanges = 32
	// MaxPreflightRounds bounds preflight.max_rounds.
	MaxPreflightRounds = 16
	// PreflightSummaryTokensFloor is the smallest output budget a summary round
	// asks for, so one range still yields a usable summary.
	PreflightSummaryTokensFloor int64 = 1024
	// PreflightSummaryTokensCeiling caps one round's summary output budget.
	PreflightSummaryTokensCeiling int64 = 32768

	// FoldOutputOverheadTokens is the output budget a compress call needs ON TOP
	// of the summary text: the tool_use block, the range refs/topic JSON and the
	// model's own thinking preamble. The reference solves a starved budget by
	// raising max_tokens to the model's output ceiling (src/server/
	// side-request.ts restoreOutputBudget; OUTPUT_RESTORE_ABSOLUTE_FLOOR = 32768,
	// OUTPUT_HIGH_WATER_TRUST_MIN = 4096). This relay does not know a per-model
	// ceiling, so it takes the conservative branch the reference allows: skip
	// the fold rather than send a directive whose arguments will truncate.
	FoldOutputOverheadTokens int64 = 1024
)

// Stable reason codes for the output-budget gate.
const (
	triggerReasonOutputBudget  = "output_budget_too_small"
	reasonOutputBudgetTooSmall = "output_budget_too_small"
)

// NudgeDecisionConfig configures the two-phase (side-channel) nudge decision.
// When enabled and a nudge is armed, the gateway asks the model whether to
// compress this turn before the main request is forwarded. Any failure is
// fail-open: it can only remove compression from this turn, never fail the
// request.
type NudgeDecisionConfig struct {
	// Enabled defaults to true. Disabling restores the legacy advisory nudge.
	Enabled bool
	// MaxAttempts bounds side-channel attempts on transport/parse failure
	// (default 1). A parsed "yes" or "no" is final.
	MaxAttempts int
	// Timeout bounds one decision attempt (default 15s).
	Timeout time.Duration
	// MaxTokens is the decision call's output budget (default 64).
	MaxTokens int
	// Fallback selects what happens after every attempt fails: "none" skips
	// compression for this turn (default) or "advisory" injects the legacy
	// advisory nudge.
	Fallback string
}

// DefaultNudgeDecisionConfig returns the documented defaults: enabled, one
// attempt, 15s, 64 output tokens and no fallback.
func DefaultNudgeDecisionConfig() NudgeDecisionConfig {
	return NudgeDecisionConfig{
		Enabled:     true,
		MaxAttempts: core.DefaultDecisionMaxAttempts,
		Timeout:     DefaultDecisionTimeout,
		MaxTokens:   core.DefaultDecisionMaxTokens,
		Fallback:    core.DecisionFallbackNone,
	}
}

// SessionAffinityConfig configures anonymous session identity
// (billion-context prefix-affinity + affinity-neutral). When enabled, a request
// without an explicit session header/metadata id is matched to an existing
// session by its wire-neutral message-prefix chain instead of the legacy
// (org, key, model, first system, first user) digest.
type SessionAffinityConfig struct {
	// Enabled defaults to true. False restores the legacy ResolveKey behavior
	// exactly (the "auto_" digest).
	Enabled bool
	// ChainTTL bounds how long a stored chain may be used for adoption and how
	// long its rows are retained.
	ChainTTL time.Duration
}

// DefaultSessionAffinityChainTTL is the default chain retention. Chains are
// cheap (one row per level, bounded per session) and content is the only
// anchor, so a day comfortably covers an active coding session.
const DefaultSessionAffinityChainTTL = 24 * time.Hour

// DefaultSessionAffinityConfig returns the documented defaults: enabled, 24h
// chain TTL.
func DefaultSessionAffinityConfig() SessionAffinityConfig {
	return SessionAffinityConfig{Enabled: true, ChainTTL: DefaultSessionAffinityChainTTL}
}

// CacheAwareConfig tunes the cache-economics gate that runs before the engine
// injects compression tools or a nudge. It is the ported billion-context
// computeFoldEconomics (#359) decision:
//
//	one_time_cost = (w - r)·T + q·sigma - r·S
//	per_turn_saving = (S - sigma)·r
//
// where S is the compressible mass, sigma the summary estimate, T the
// invalidated cached prefix, and (w, r, q) the price profile. The gate skips
// the request (reusing the persisted fold when one exists) when the one-time
// cost is not recovered over the configured expected-turns horizon.
type CacheAwareConfig struct {
	// Enabled defaults to true; false disables the gate entirely.
	Enabled bool
	// CacheReadPriceRatio is r: the cache-read price as a fraction of the input
	// price (default 0.1). Kept as the primary knob for compatibility.
	CacheReadPriceRatio float64
	// CacheWritePriceRatio is w: the cache-write price as a fraction of the
	// input price (default 1.0). The invalidation premium is (w-r)·T.
	CacheWritePriceRatio float64
	// OutputPriceRatio is q: the output price as a fraction of the input price
	// (default 4.0). It prices the summary generation cost q·sigma.
	OutputPriceRatio float64
	// ExpectedTurns is the pre-flight payback horizon (default 1: a fold must
	// pay back within one turn, matching "skip when loss >= saving"). Operators
	// with long sessions can raise it to credit multi-turn savings.
	ExpectedTurns float64
	// MinSavingTokens is the smallest absolute raw saving (S-sigma) worth a
	// rewrite (default 0: no floor).
	MinSavingTokens int64
	// MinSavingRatio is the smallest saved/compressible fraction worth a
	// rewrite (default 0: no floor).
	MinSavingRatio float64
	// MaxCacheLossRatio is the largest one_time_cost/expected_saving ratio
	// tolerated before skipping (default 1.0: skip at parity, i.e. only when
	// the decision is not clearly positive).
	MaxCacheLossRatio float64
}

// DefaultCacheAwareConfig returns the reference price profile (w=1, r=0.1,
// q=4), no minimum saving floors, a one-turn payback horizon and a skip
// threshold at parity.
func DefaultCacheAwareConfig() CacheAwareConfig {
	return CacheAwareConfig{
		Enabled:              true,
		CacheReadPriceRatio:  DefaultCacheReadPriceRatio,
		CacheWritePriceRatio: DefaultCacheWritePriceRatio,
		OutputPriceRatio:     DefaultOutputPriceRatio,
		ExpectedTurns:        DefaultExpectedTurns,
		MinSavingTokens:      0,
		MinSavingRatio:       0,
		MaxCacheLossRatio:    DefaultMaxCacheLossRatio,
	}
}

// PreflightConfig configures proactive pre-forward compression (the ported
// billion-context preflightCompress strategy). When the estimated payload
// exceeds target_pct of the window, the relay folds several viable ranges
// largest-first outside the recent zone, in ONE summary call per round, and
// repeats until the payload is under target or no round clears
// min_gain_tokens. It is disabled by default: enabling it is the only way to
// change production behavior.
//
// The fold is cache-aware: a range whose summary would rewrite a currently
// cached prefix is only folded when the saved tokens clear the cache-loss cost
// (the same computeFoldEconomics model the cache_aware gate uses), and
// cache-safe ranges are always preferred so the savings are not eaten by
// prefix-cache invalidation.
type PreflightConfig struct {
	// Enabled selects the preflight lane (default false).
	Enabled bool
	// TargetPct is the soft trigger/target as a fraction of the window
	// (default 0.75): preflight runs only while the payload exceeds it. Keep it
	// equal to MaxContextLimitPct (the nudge pressure band) so the proactive and
	// reactive lanes agree on what "over target" means.
	TargetPct float64
	// WallPct is the hard wall as a fraction of the window (default 0.95).
	// Beyond it the recent-zone protection is relaxed (hard-protected tool
	// groups stay excluded) so the relay can still fold its way under the
	// window instead of forwarding an over-window payload.
	WallPct float64
	// BatchRanges is how many disjoint ranges one summary round nominates
	// (default 8).
	BatchRanges int
	// MinGainTokens is the smallest per-round saving that keeps the round loop
	// going (default 4096).
	MinGainTokens int64
	// MaxRounds bounds summary rounds per request (default 4).
	MaxRounds int
	// Timeout bounds ONE summary attempt (default 60s). The gateway derives the
	// per-attempt deadline from it.
	Timeout time.Duration
	// LatencyBudget bounds the whole preflight lane's wall time (default 3s).
	// The gateway stops compressing when it is exhausted and records
	// compression_skipped_latency; 0 disables the budget.
	LatencyBudget time.Duration
	// SummaryProvider optionally routes preflight summary calls to an external
	// provider with its own base URL, wire protocol, model and API key. It is
	// disabled by default: the summary call then keeps using the main upstream.
	SummaryProvider SummaryProviderConfig
}

// External summary provider protocols.
const (
	SummaryProviderProtocolOpenAI    = "openai"
	SummaryProviderProtocolAnthropic = "anthropic"
)

// SummaryProviderPrice is the external provider's price in the major unit of
// Currency per one million tokens. It is accounting-only; it is never charged
// to the downstream user.
type SummaryProviderPrice struct {
	Currency            string
	InputPerMillion     float64
	OutputPerMillion    float64
	CacheReadPerMillion float64
}

// SummaryProviderConfig is the engine's view of the optional external summary
// provider. The engine needs it to select the summary body's wire protocol and
// model; the gateway owns the transport.
type SummaryProviderConfig struct {
	Enabled        bool
	Protocol       string
	BaseURL        string
	Model          string
	APIKeyEnv      string
	Timeout        time.Duration
	FallbackToMain bool
	Price          SummaryProviderPrice
}

// DefaultSummaryProviderBaseURL returns the documented base URL for a wire
// protocol. DeepSeek serves the Anthropic wire shape under /anthropic.
func DefaultSummaryProviderBaseURL(protocol string) string {
	if protocol == SummaryProviderProtocolAnthropic {
		return "https://api.deepseek.com/anthropic"
	}
	return "https://api.deepseek.com"
}

// DefaultSummaryProviderConfig returns the documented disabled defaults. The
// price defaults are DeepSeek's published off-peak USD prices per million
// tokens for deepseek-flash. Peak hours are 01:00-04:00 and 06:00-10:00 UTC on
// weekdays; operators must override the price for peak traffic.
func DefaultSummaryProviderConfig() SummaryProviderConfig {
	return SummaryProviderConfig{
		Enabled:        false,
		Protocol:       SummaryProviderProtocolOpenAI,
		BaseURL:        "https://api.deepseek.com",
		Model:          "deepseek-flash",
		APIKeyEnv:      "DEEPSEEK_API_KEY",
		Timeout:        60 * time.Second,
		FallbackToMain: false,
		Price: SummaryProviderPrice{
			Currency:            "USD",
			InputPerMillion:     0.15,
			OutputPerMillion:    0.6,
			CacheReadPerMillion: 0.003,
		},
	}
}

// CoreProtocol maps the configured external wire protocol onto the compression
// core's protocol identifier used to extract summary text.
func (c SummaryProviderConfig) CoreProtocol() core.Protocol {
	if c.Protocol == SummaryProviderProtocolAnthropic {
		return core.ProtocolAnthropic
	}
	return core.ProtocolOpenAIChat
}

// resolvedSummaryProvider fills the documented defaults for a partially
// specified external provider configuration. Explicit Enabled and
// FallbackToMain false values are preserved.
func (c SummaryProviderConfig) resolvedSummaryProvider() SummaryProviderConfig {
	defaults := DefaultSummaryProviderConfig()
	if strings.TrimSpace(c.Protocol) == "" {
		c.Protocol = defaults.Protocol
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		c.BaseURL = DefaultSummaryProviderBaseURL(c.Protocol)
	}
	if strings.TrimSpace(c.Model) == "" {
		c.Model = defaults.Model
	}
	if strings.TrimSpace(c.APIKeyEnv) == "" {
		c.APIKeyEnv = defaults.APIKeyEnv
	}
	if c.Timeout <= 0 {
		c.Timeout = defaults.Timeout
	}
	if strings.TrimSpace(c.Price.Currency) == "" {
		c.Price.Currency = defaults.Price.Currency
	}
	return c
}

// DefaultPreflightConfig returns the documented disabled defaults.
func DefaultPreflightConfig() PreflightConfig {
	return PreflightConfig{
		Enabled:         false,
		TargetPct:       DefaultPreflightTargetPct,
		WallPct:         DefaultPreflightWallPct,
		BatchRanges:     DefaultPreflightBatchRanges,
		MinGainTokens:   DefaultPreflightMinGainTokens,
		MaxRounds:       DefaultPreflightMaxRounds,
		Timeout:         DefaultPreflightTimeout,
		LatencyBudget:   DefaultPreflightLatencyBudget,
		SummaryProvider: DefaultSummaryProviderConfig(),
	}
}

// ContextCompressionConfig is the engine's resolved configuration. It is a
// plain value so callers can construct it in tests without YAML.
type ContextCompressionConfig struct {
	// Enabled is the master switch. Disabled means Prepare is a no-op.
	Enabled bool
	// Shadow records what would be compressed but always returns the original
	// body unchanged. It defaults to true whenever compression is enabled.
	Shadow bool
	// MinInputTokens is the lower bound below which a request is not eligible.
	MinInputTokens int64
	// MaxInputTokens is an emergency upper bound passed to the core. Zero means
	// no upper bound.
	MaxInputTokens int64
	// ContextWindow is the model's context window, used by nudge and emergency
	// truncation.
	ContextWindow int64
	// Models is an allowlist of public model names. Empty means every model.
	Models []string
	// BillingMode selects which token view is charged.
	BillingMode string
	// SavingsShareBPS is the user's share of the input-token savings under
	// billing_mode=original, in basis points (0..10000). A nil pointer means
	// DefaultSavingsShareBPS (3000); the pointer keeps an explicit
	// "0" (platform retains every saving) distinct from "not configured".
	SavingsShareBPS *int64
	// CanaryPct is the deterministic rollout percentage (0-100). Zero selects
	// no session; 100 selects every session.
	CanaryPct int
	// SessionHeader is the explicit session header name.
	SessionHeader string
	// RedisSecretRef and PostgresSecretRef are secret references, never DSNs.
	RedisSecretRef    string
	PostgresSecretRef string
	// StoreTTL is the session lifetime.
	StoreTTL time.Duration
	// MaxRounds bounds compression tool-loop rounds (default 2).
	MaxRounds int
	// CompressionModel optionally overrides the model used for compression.
	// The engine records it; routing it requires gateway support.
	CompressionModel string

	// Core knobs, mapped to core.Config.
	// GrowthFloorTokens/GrowthCapTokens/GrowthRatio define the adaptive growth
	// STEP: min(cap, max(floor, round(context_window×ratio))) = 50000 with the
	// bili defaults.
	GrowthFloorTokens    int64
	GrowthCapTokens      int64
	GrowthRatio          float64
	GrowthEffectiveFloor float64
	// MinGrowthFloorTokens is the lower clamp of the adaptive growth floor
	// (billion-context nudge.minGrowthFloor, default 20000).
	MinGrowthFloorTokens int64
	// FillFloorPct is the deprecated alias of MinContextLimitPct. It is only
	// consulted when MinContextLimitPct is zero.
	FillFloorPct float64
	// MaxContextLimitPct is the pressure/preflight target band (default 0.75).
	MaxContextLimitPct float64
	// EmergencyThresholdPct is the hard wall (default 0.95).
	EmergencyThresholdPct float64
	// MinContextLimitPct is the first-sight usage band (default 0.45).
	MinContextLimitPct float64
	// MinPressureBenefitTokens is the smallest effective pending mass worth a
	// pressure nudge. Zero derives max(5000, round(window×0.01)).
	MinPressureBenefitTokens int64
	// MinCompressRangeChars is the smallest range in CHARACTERS (not tokens)
	// that counts as compressible / foldable (default 5000; 0 disables).
	MinCompressRangeChars int64
	// IdleSuppressRounds is the nudge-without-fold window before suppression
	// (billion-context SELF_HEAL_WINDOW, default 5; 0 disables).
	IdleSuppressRounds int
	// IdleSuppressCap bounds the suppression latch (default 10m; 0 keeps it
	// unbounded).
	IdleSuppressCap time.Duration
	// CooldownTurns suppresses a new arm for N prepared turns after a fold
	// (default 0: the growth baseline is the only cooldown).
	CooldownTurns          int64
	PreserveRecentMessages int
	PreserveRecentTokens   int64
	MaxSummaryTokens       int64
	MaxCompressionRatio    float64
	MaxBlocks              int
	PromotionThreshold     int
	Tier2TriggerTokens     int64
	Tier3TriggerTokens     int64
	ProtectedTools         []string
	Timezone               string
	// MinFoldOutputTokens overrides the output-budget guard that skips a fold
	// when the client's max_tokens cannot carry the compress call. 0 derives the
	// floor from MaxSummaryTokens + FoldOutputOverheadTokens (the production
	// behavior); a positive value is an explicit floor; a negative value
	// disables the guard (test harnesses that script tiny max_tokens, and
	// operators whose upstream reports its own output ceiling).
	MinFoldOutputTokens int64

	// ReconcileMode selects the fold-reconciliation posture for resent history:
	// "repair" (default) rewrites churned block/transcript ids, "warn" observes
	// only, "off" restores the pre-reconciliation behavior (billion-context
	// compress.reconcile / BILI_FOLD_RECONCILE).
	ReconcileMode string
	// SnapshotRender selects the snapshot-render lane: "live" (default) renders
	// the outbound prefix from the persisted transcript, "shadow" computes and
	// observes the view but forwards the client's messages unchanged, "off"
	// disables the lane (billion-context #3756).
	SnapshotRender string
	// TranscriptMaxMessages and TranscriptMaxBytes bound the persisted
	// server-side transcript window. Zero selects the core defaults.
	TranscriptMaxMessages int
	TranscriptMaxBytes    int64

	// CacheAware is the cache-economics gate. A nil pointer means "use the
	// documented defaults" (enabled); a non-nil value is taken as written so a
	// caller can disable it or tighten the price ratio/floors. The YAML layer
	// maps cache_aware.* onto this field when it is wired through
	// cmd/relay-aggregator.
	CacheAware *CacheAwareConfig
	// NudgeDecision configures the model-decided nudge timing (two-phase
	// side-channel decision). A nil pointer means "use the documented
	// defaults" (enabled, one attempt, 15s, 64 output tokens, no fallback).
	NudgeDecision *NudgeDecisionConfig
	// SessionAffinity configures anonymous content-affinity session identity.
	// A nil pointer means "use the documented defaults" (enabled, 24h chain
	// TTL); an explicit Enabled=false restores the legacy ResolveKey path.
	SessionAffinity *SessionAffinityConfig
	// Preflight configures proactive pre-forward compression. A nil pointer
	// means "use the documented defaults", which are disabled: preflight never
	// changes production behavior unless it is explicitly enabled.
	Preflight *PreflightConfig
}

// DefaultConfig returns the documented defaults. Compression stays disabled
// unless Enabled is explicitly set.
func DefaultConfig() ContextCompressionConfig {
	cacheAware := DefaultCacheAwareConfig()
	nudgeDecision := DefaultNudgeDecisionConfig()
	sessionAffinity := DefaultSessionAffinityConfig()
	preflight := DefaultPreflightConfig()
	savingsShareBPS := DefaultSavingsShareBPS
	return ContextCompressionConfig{
		Enabled:                false,
		Shadow:                 true,
		MinInputTokens:         DefaultMinInputTokens,
		ContextWindow:          DefaultContextWindow,
		BillingMode:            BillingModeOriginal,
		SavingsShareBPS:        &savingsShareBPS,
		CanaryPct:              0,
		SessionHeader:          DefaultSessionHeader,
		StoreTTL:               DefaultStoreTTL,
		MaxRounds:              DefaultMaxRounds,
		GrowthFloorTokens:      DefaultGrowthFloor,
		GrowthCapTokens:        DefaultGrowthCap,
		GrowthRatio:            DefaultGrowthRatio,
		GrowthEffectiveFloor:   DefaultGrowthEffectiveFloor,
		MinGrowthFloorTokens:   DefaultMinGrowthFloor,
		FillFloorPct:           DefaultMinContextLimitPct,
		MaxContextLimitPct:     DefaultMaxContextLimitPct,
		EmergencyThresholdPct:  DefaultEmergencyThresholdPct,
		MinContextLimitPct:     DefaultMinContextLimitPct,
		MinCompressRangeChars:  DefaultMinCompressRangeChars,
		IdleSuppressRounds:     core.DefaultIdleSuppressRounds,
		IdleSuppressCap:        time.Duration(core.DefaultIdleSuppressCapSeconds) * time.Second,
		CooldownTurns:          0,
		PreserveRecentMessages: DefaultPreserveRecent,
		PreserveRecentTokens:   DefaultPreserveTokens,
		MaxSummaryTokens:       DefaultMaxSummary,
		MaxCompressionRatio:    DefaultMaxRatio,
		MaxBlocks:              200,
		PromotionThreshold:     3,
		Tier2TriggerTokens:     100000,
		Tier3TriggerTokens:     200000,
		CacheAware:             &cacheAware,
		NudgeDecision:          &nudgeDecision,
		SessionAffinity:        &sessionAffinity,
		Preflight:              &preflight,
	}
}

// Validate returns every configuration problem. It never mutates cfg.
func (c ContextCompressionConfig) Validate() error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if c.MinInputTokens < 0 {
		add("min_input_tokens must be >= 0")
	}
	if c.MaxInputTokens < 0 {
		add("max_input_tokens must be >= 0")
	}
	if c.ContextWindow < 0 {
		add("context_window must be >= 0")
	}
	switch c.BillingMode {
	case "", BillingModeOriginal, BillingModeCompressed:
	default:
		add("billing_mode must be %q or %q", BillingModeOriginal, BillingModeCompressed)
	}
	if c.SavingsShareBPS != nil && (*c.SavingsShareBPS < 0 || *c.SavingsShareBPS > 10000) {
		add("savings_share_bps must be within [0, 10000]")
	}
	if c.CanaryPct < 0 || c.CanaryPct > 100 {
		add("canary_pct must be within [0, 100]")
	}
	if strings.TrimSpace(c.SessionHeader) == "" {
		add("session_header must not be empty")
	}
	if c.StoreTTL <= 0 {
		add("store_ttl must be > 0")
	}
	if c.MaxRounds < 0 || c.MaxRounds > 16 {
		add("max_rounds must be within [0, 16]")
	}
	if c.MaxRounds == 0 && c.Enabled && !c.Shadow {
		add("max_rounds must be >= 1 when compression is enabled and not in shadow mode")
	}
	for _, model := range c.Models {
		if strings.TrimSpace(model) == "" {
			add("models must not contain an empty entry")
			break
		}
	}
	for _, ref := range []struct{ name, value string }{
		{"redis_secret_ref", c.RedisSecretRef},
		{"postgres_secret_ref", c.PostgresSecretRef},
	} {
		if ref.value != "" && !strings.HasPrefix(ref.value, "secret://") {
			add("%s: %q must start with secret://", ref.name, ref.value)
		}
	}
	if c.CacheAware != nil {
		ca := *c.CacheAware
		if ca.CacheReadPriceRatio < 0 || ca.CacheReadPriceRatio > 1 {
			add("cache_aware.cache_read_price_ratio must be within [0, 1]")
		}
		if ca.CacheWritePriceRatio < 0 || ca.CacheWritePriceRatio > 16 {
			add("cache_aware.cache_write_price_ratio must be within [0, 16]")
		}
		if ca.OutputPriceRatio < 0 || ca.OutputPriceRatio > 64 {
			add("cache_aware.output_price_ratio must be within [0, 64]")
		}
		if ca.ExpectedTurns <= 0 || ca.ExpectedTurns > 1000 {
			add("cache_aware.expected_turns must be within (0, 1000]")
		}
		if ca.MinSavingTokens < 0 {
			add("cache_aware.min_saving_tokens must be >= 0")
		}
		if ca.MinSavingRatio < 0 || ca.MinSavingRatio > 1 {
			add("cache_aware.min_saving_ratio must be within [0, 1]")
		}
		if ca.MaxCacheLossRatio <= 0 {
			add("cache_aware.max_cache_loss_ratio must be > 0")
		}
	}
	if c.MinGrowthFloorTokens < 0 {
		add("min_growth_floor_tokens must be >= 0")
	}
	if c.GrowthCapTokens < 0 {
		add("growth_cap_tokens must be >= 0")
	}
	if c.GrowthRatio < 0 || c.GrowthRatio > 1 {
		add("growth_ratio must be within [0, 1]")
	}
	if c.GrowthEffectiveFloor < 0 || c.GrowthEffectiveFloor > 1 {
		add("growth_effective_floor must be within [0, 1]")
	}
	if c.FillFloorPct < 0 || c.FillFloorPct > 1 {
		add("fill_floor_pct must be within [0, 1]")
	}
	if c.MaxContextLimitPct < 0 || c.MaxContextLimitPct > 1 {
		add("max_context_limit_pct must be within [0, 1]")
	}
	if c.EmergencyThresholdPct < 0 || c.EmergencyThresholdPct > 1 {
		add("emergency_threshold_pct must be within [0, 1]")
	}
	if c.MinContextLimitPct < 0 || c.MinContextLimitPct > 1 {
		add("min_context_limit_pct must be within [0, 1]")
	}
	if c.MinContextLimitPct > 0 && c.MaxContextLimitPct > 0 && c.MinContextLimitPct > c.MaxContextLimitPct {
		add("min_context_limit_pct must not exceed max_context_limit_pct")
	}
	if c.MaxContextLimitPct > 0 && c.EmergencyThresholdPct > 0 && c.MaxContextLimitPct > c.EmergencyThresholdPct {
		add("max_context_limit_pct must not exceed emergency_threshold_pct")
	}
	if c.MinPressureBenefitTokens < 0 {
		add("min_pressure_benefit_tokens must be >= 0")
	}
	if c.MinCompressRangeChars < 0 {
		add("min_compress_range_chars must be >= 0")
	}
	if c.IdleSuppressRounds < 0 {
		add("idle_suppress_rounds must be >= 0")
	}
	if c.IdleSuppressCap < 0 {
		add("idle_suppress_cap must be >= 0")
	}
	if c.CooldownTurns < 0 {
		add("cooldown_turns must be >= 0")
	}
	if c.SessionAffinity != nil {
		sa := *c.SessionAffinity
		if sa.ChainTTL <= 0 {
			add("session_affinity.chain_ttl must be > 0")
		}
		if sa.ChainTTL > 30*24*time.Hour {
			add("session_affinity.chain_ttl must be <= 720h")
		}
	}
	if c.NudgeDecision != nil {
		nd := *c.NudgeDecision
		if nd.MaxAttempts < 0 || nd.MaxAttempts > 10 {
			add("nudge_decision.max_attempts must be within [0, 10]")
		}
		if nd.Timeout < 0 {
			add("nudge_decision.timeout must be >= 0")
		}
		if nd.MaxTokens < 0 || nd.MaxTokens > 4096 {
			add("nudge_decision.max_tokens must be within [0, 4096]")
		}
		switch nd.Fallback {
		case "", core.DecisionFallbackNone, core.DecisionFallbackAdvisory:
		default:
			add("nudge_decision.fallback must be %q or %q", core.DecisionFallbackNone, core.DecisionFallbackAdvisory)
		}
	}
	if c.Preflight != nil {
		pf := *c.Preflight
		if pf.TargetPct <= 0 || pf.TargetPct > 1 {
			add("preflight.target_pct must be within (0, 1]")
		}
		if pf.WallPct <= 0 || pf.WallPct > 1 {
			add("preflight.wall_pct must be within (0, 1]")
		}
		if pf.WallPct < pf.TargetPct {
			add("preflight.wall_pct must be >= preflight.target_pct")
		}
		if pf.BatchRanges < 1 || pf.BatchRanges > MaxPreflightBatchRanges {
			add("preflight.batch_ranges must be within [1, %d]", MaxPreflightBatchRanges)
		}
		if pf.MinGainTokens < 0 {
			add("preflight.min_gain_tokens must be >= 0")
		}
		if pf.MaxRounds < 1 || pf.MaxRounds > MaxPreflightRounds {
			add("preflight.max_rounds must be within [1, %d]", MaxPreflightRounds)
		}
		if pf.Timeout <= 0 {
			add("preflight.timeout must be > 0")
		}
		if pf.Timeout > 10*time.Minute {
			add("preflight.timeout must be <= 10m")
		}
		sp := pf.SummaryProvider
		switch sp.Protocol {
		case SummaryProviderProtocolOpenAI, SummaryProviderProtocolAnthropic:
		default:
			add("preflight.summary_provider.protocol must be %q or %q", SummaryProviderProtocolOpenAI, SummaryProviderProtocolAnthropic)
		}
		if err := validateSummaryProviderURL(sp.BaseURL); err != nil {
			add("preflight.summary_provider.base_url: %v", err)
		}
		if strings.TrimSpace(sp.Model) == "" {
			add("preflight.summary_provider.model must not be empty")
		}
		if !validEnvironmentName(sp.APIKeyEnv) {
			add("preflight.summary_provider.api_key_env must be an environment variable name")
		}
		if sp.Timeout <= 0 {
			add("preflight.summary_provider.timeout must be > 0")
		}
		if sp.Timeout > 10*time.Minute {
			add("preflight.summary_provider.timeout must be <= 10m")
		}
		if strings.TrimSpace(sp.Price.Currency) == "" {
			add("preflight.summary_provider.price.currency must not be empty")
		}
		for _, component := range []struct {
			name  string
			value float64
		}{
			{"input_per_million", sp.Price.InputPerMillion},
			{"output_per_million", sp.Price.OutputPerMillion},
			{"cache_read_per_million", sp.Price.CacheReadPerMillion},
		} {
			if math.IsNaN(component.value) || math.IsInf(component.value, 0) {
				add("preflight.summary_provider.price.%s must be finite", component.name)
			} else if component.value < 0 {
				add("preflight.summary_provider.price.%s must be >= 0", component.name)
			}
		}
	}
	// Delegate the kernel-owned thresholds so both layers agree.
	coreProblems := core.ValidateConfig(c.CoreConfig())
	for _, problem := range coreProblems {
		add("core: %s", problem)
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("context_compression: invalid configuration: %s", strings.Join(problems, "; "))
}

// CoreConfig converts the engine configuration into the kernel configuration.
func (c ContextCompressionConfig) CoreConfig() core.Config {
	cfg := core.DefaultConfig()
	cfg.Enabled = true // eligibility is decided by the engine, not the kernel
	cfg.MinInputTokens = c.MinInputTokens
	cfg.MaxInputTokens = c.MaxInputTokens
	cfg.ContextWindow = c.ContextWindow
	cfg.GrowthFloorTokens = c.GrowthFloorTokens
	cfg.GrowthCapTokens = c.GrowthCapTokens
	cfg.GrowthRatio = c.GrowthRatio
	cfg.GrowthEffectiveFloor = c.GrowthEffectiveFloor
	cfg.MinGrowthFloorTokens = c.MinGrowthFloorTokens
	cfg.IdleSuppressRounds = c.IdleSuppressRounds
	cfg.IdleSuppressCapSeconds = int64(c.IdleSuppressCap / time.Second)
	cfg.CooldownTurns = c.CooldownTurns
	cfg.FillFloorPct = c.FillFloorPct
	cfg.MaxContextLimitPct = c.MaxContextLimitPct
	cfg.EmergencyThresholdPct = c.EmergencyThresholdPct
	cfg.MinContextLimitPct = c.MinContextLimitPct
	cfg.MinPressureBenefitTokens = c.MinPressureBenefitTokens
	cfg.MinCompressRangeChars = c.MinCompressRangeChars
	cfg.PreserveRecentMessages = c.PreserveRecentMessages
	cfg.PreserveRecentTokens = c.PreserveRecentTokens
	cfg.MaxSummaryTokens = c.MaxSummaryTokens
	cfg.MaxCompressionRatio = c.MaxCompressionRatio
	cfg.MaxBlocks = c.MaxBlocks
	cfg.PromotionThreshold = c.PromotionThreshold
	cfg.Tier2TriggerTokens = c.Tier2TriggerTokens
	cfg.Tier3TriggerTokens = c.Tier3TriggerTokens
	cfg.ProtectedTools = append([]string(nil), c.ProtectedTools...)
	cfg.Timezone = c.Timezone
	cfg.TranscriptMaxMessages = c.TranscriptMaxMessages
	cfg.TranscriptMaxBytes = c.TranscriptMaxBytes
	return cfg
}

// savingsShareBPS resolves the effective user share, falling back to the
// documented default when the pointer is nil.
func (c ContextCompressionConfig) savingsShareBPS() int64 {
	if c.SavingsShareBPS == nil {
		return DefaultSavingsShareBPS
	}
	return *c.SavingsShareBPS
}

// normalize fills omitted values with defaults. Explicit zero values that are
// meaningful (MaxInputTokens, CanaryPct, MaxRounds) are preserved.
func (c ContextCompressionConfig) normalize() ContextCompressionConfig {
	// Numeric thresholds are intentionally not defaulted here: DefaultConfig
	// carries the documented defaults and the YAML loader fills omitted keys,
	// while an explicit zero has real semantics for a programmatic caller
	// (min_input_tokens=0 means "no input floor",
	// preserve_recent_tokens=0 means "no recency protection", and so on).
	if c.SavingsShareBPS == nil {
		// A nil pointer means the caller did not configure the policy. An
		// explicit zero is a valid policy (the platform retains every saving)
		// and must not be replaced.
		savingsShareBPS := DefaultSavingsShareBPS
		c.SavingsShareBPS = &savingsShareBPS
	}
	if c.BillingMode == "" {
		c.BillingMode = BillingModeOriginal
	}
	if c.SessionHeader == "" {
		c.SessionHeader = DefaultSessionHeader
	}
	if c.StoreTTL == 0 {
		c.StoreTTL = DefaultStoreTTL
	}
	if c.MaxRounds == 0 {
		c.MaxRounds = DefaultMaxRounds
	}
	if c.PromotionThreshold == 0 {
		c.PromotionThreshold = 3
	}
	if c.Tier2TriggerTokens == 0 {
		c.Tier2TriggerTokens = 100000
	}
	if c.Tier3TriggerTokens == 0 {
		c.Tier3TriggerTokens = 200000
	}
	// Trigger-window defaults mirror core.DefaultConfig. MinGrowthFloorTokens
	// is meaningful at zero only as "no clamp", so it is defaulted here when
	// the caller left it unset (the core treats zero as no clamp).
	if c.MinGrowthFloorTokens == 0 {
		c.MinGrowthFloorTokens = core.DefaultMinGrowthFloorTokens
	}
	if c.IdleSuppressRounds == 0 {
		c.IdleSuppressRounds = core.DefaultIdleSuppressRounds
	}
	if c.IdleSuppressCap == 0 {
		c.IdleSuppressCap = time.Duration(core.DefaultIdleSuppressCapSeconds) * time.Second
	}
	if strings.TrimSpace(c.ReconcileMode) == "" {
		c.ReconcileMode = string(core.ReconcileRepair)
	}
	if strings.TrimSpace(c.SnapshotRender) == "" {
		c.SnapshotRender = SnapshotRenderLive
	}
	if c.CacheAware == nil {
		// Nil means "not configured"; the documented default is enabled.
		cacheAware := DefaultCacheAwareConfig()
		c.CacheAware = &cacheAware
	} else {
		// A partially specified struct (common for YAML/JSON decoding) keeps
		// the documented defaults for the zero-valued knobs. An explicit
		// Enabled=false still disables the gate.
		cacheAware := *c.CacheAware
		if cacheAware.CacheReadPriceRatio == 0 {
			cacheAware.CacheReadPriceRatio = DefaultCacheReadPriceRatio
		}
		if cacheAware.CacheWritePriceRatio == 0 {
			cacheAware.CacheWritePriceRatio = DefaultCacheWritePriceRatio
		}
		if cacheAware.OutputPriceRatio == 0 {
			cacheAware.OutputPriceRatio = DefaultOutputPriceRatio
		}
		if cacheAware.ExpectedTurns == 0 {
			cacheAware.ExpectedTurns = DefaultExpectedTurns
		}
		if cacheAware.MaxCacheLossRatio == 0 {
			cacheAware.MaxCacheLossRatio = DefaultMaxCacheLossRatio
		}
		c.CacheAware = &cacheAware
	}
	if c.NudgeDecision == nil {
		nudgeDecision := DefaultNudgeDecisionConfig()
		c.NudgeDecision = &nudgeDecision
	} else {
		// A partially specified struct keeps the documented defaults for the
		// zero-valued knobs. An explicit Enabled=false still disables the
		// decision flow and restores the advisory nudge.
		nudgeDecision := *c.NudgeDecision
		if nudgeDecision.MaxAttempts <= 0 {
			nudgeDecision.MaxAttempts = core.DefaultDecisionMaxAttempts
		}
		if nudgeDecision.Timeout <= 0 {
			nudgeDecision.Timeout = DefaultDecisionTimeout
		}
		if nudgeDecision.MaxTokens <= 0 {
			nudgeDecision.MaxTokens = core.DefaultDecisionMaxTokens
		}
		if nudgeDecision.Fallback == "" {
			nudgeDecision.Fallback = core.DecisionFallbackNone
		}
		c.NudgeDecision = &nudgeDecision
	}
	if c.SessionAffinity == nil {
		sessionAffinity := DefaultSessionAffinityConfig()
		c.SessionAffinity = &sessionAffinity
	} else {
		sessionAffinity := *c.SessionAffinity
		if sessionAffinity.ChainTTL <= 0 {
			sessionAffinity.ChainTTL = DefaultSessionAffinityChainTTL
		}
		c.SessionAffinity = &sessionAffinity
	}
	if c.Preflight == nil {
		preflight := DefaultPreflightConfig()
		c.Preflight = &preflight
	} else {
		// A partially specified struct keeps the documented defaults for the
		// zero-valued knobs. An explicit Enabled=false still keeps preflight
		// disabled (the zero value), so the default stays safe.
		preflight := *c.Preflight
		if preflight.TargetPct == 0 {
			preflight.TargetPct = DefaultPreflightTargetPct
		}
		if preflight.WallPct == 0 {
			preflight.WallPct = DefaultPreflightWallPct
		}
		if preflight.BatchRanges == 0 {
			preflight.BatchRanges = DefaultPreflightBatchRanges
		}
		if preflight.MaxRounds == 0 {
			preflight.MaxRounds = DefaultPreflightMaxRounds
		}
		if preflight.Timeout <= 0 {
			preflight.Timeout = DefaultPreflightTimeout
		}
		preflight.SummaryProvider = preflight.SummaryProvider.resolvedSummaryProvider()
		c.Preflight = &preflight
	}
	return c
}

// resolvedSessionAffinity returns the effective affinity configuration. The
// engine stores the value (not the caller's pointer) so a later config mutation
// cannot race the hot path. A nil pointer resolves to the safe defaults.
func (c ContextCompressionConfig) resolvedSessionAffinity() SessionAffinityConfig {
	if c.SessionAffinity == nil {
		return DefaultSessionAffinityConfig()
	}
	sa := *c.SessionAffinity
	if sa.ChainTTL <= 0 {
		sa.ChainTTL = DefaultSessionAffinityChainTTL
	}
	return sa
}

// resolvedPreflight returns the effective preflight configuration. The engine
// stores the value (not the caller's pointer) so a later config mutation cannot
// race the hot path. A nil pointer resolves to the documented defaults, which
// keep preflight disabled.
func (c ContextCompressionConfig) resolvedPreflight() PreflightConfig {
	if c.Preflight == nil {
		return DefaultPreflightConfig()
	}
	pf := *c.Preflight
	if pf.TargetPct <= 0 || pf.TargetPct > 1 {
		pf.TargetPct = DefaultPreflightTargetPct
	}
	if pf.WallPct <= 0 || pf.WallPct > 1 || pf.WallPct < pf.TargetPct {
		pf.WallPct = DefaultPreflightWallPct
	}
	if pf.BatchRanges <= 0 {
		pf.BatchRanges = DefaultPreflightBatchRanges
	}
	if pf.MaxRounds <= 0 {
		pf.MaxRounds = DefaultPreflightMaxRounds
	}
	if pf.Timeout <= 0 {
		pf.Timeout = DefaultPreflightTimeout
	}
	pf.SummaryProvider = pf.SummaryProvider.resolvedSummaryProvider()
	return pf
}

// PreflightConfig returns the engine's resolved preflight policy.
func (e *Engine) PreflightConfig() PreflightConfig {
	if e == nil {
		return DefaultPreflightConfig()
	}
	return e.preflight
}

// resolvedCacheAware returns the effective gate configuration. The engine
// stores the value (not the caller's pointer) so a later config mutation cannot
// race the hot path. A nil pointer resolves to the safe defaults.
func (c ContextCompressionConfig) resolvedCacheAware() CacheAwareConfig {
	if c.CacheAware == nil {
		return DefaultCacheAwareConfig()
	}
	ca := *c.CacheAware
	if ca.CacheReadPriceRatio == 0 {
		ca.CacheReadPriceRatio = DefaultCacheReadPriceRatio
	}
	if ca.CacheWritePriceRatio == 0 {
		ca.CacheWritePriceRatio = DefaultCacheWritePriceRatio
	}
	if ca.OutputPriceRatio == 0 {
		ca.OutputPriceRatio = DefaultOutputPriceRatio
	}
	if ca.ExpectedTurns == 0 {
		ca.ExpectedTurns = DefaultExpectedTurns
	}
	if ca.MaxCacheLossRatio == 0 {
		ca.MaxCacheLossRatio = DefaultMaxCacheLossRatio
	}
	return ca
}

// resolvedNudgeDecision returns the effective decision configuration. A nil
// pointer resolves to the documented defaults (enabled).
func (c ContextCompressionConfig) resolvedNudgeDecision() NudgeDecisionConfig {
	if c.NudgeDecision == nil {
		return DefaultNudgeDecisionConfig()
	}
	return *c.NudgeDecision
}

// validateSummaryProviderURL accepts an absolute https URL, or an http URL only
// for a loopback host. It rejects userinfo, queries and fragments so no
// credential or ambiguous routing can hide in the URL.
func validateSummaryProviderURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("must be a valid URL")
	}
	if parsed.Scheme == "" || parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("must be an absolute URL with a host")
	}
	if parsed.User != nil {
		return fmt.Errorf("must not embed credentials (userinfo)")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("must not carry a query or fragment")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHostname(parsed.Hostname()) {
			return nil
		}
		return fmt.Errorf("must use https unless the host is loopback")
	default:
		return fmt.Errorf("must use https")
	}
}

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
