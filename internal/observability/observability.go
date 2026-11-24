// Package observability defines the structured log and metric contracts.
//
// Logs are field-allowlisted: callers cannot attach arbitrary attributes, so
// prompt text, completions, keys and raw Authorization headers have no path
// into the log stream. Metrics expose only fixed method names with small
// label sets; request_id, attempt_id and subject_ref are never metric labels.
package observability

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Level is the log severity.
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// Fields is the allowlist of request-scoped log fields. Empty fields are
// omitted. Unknown cost is represented by a nil AmountMinor; it must never be
// logged as the number zero.
type Fields struct {
	RequestID  string
	AttemptID  string
	SubjectRef string
	Model      string
	UpstreamID string
	Strategy   string
	Status     string
	Phase      string
	Result     string
	ErrorCode  string
	// Warning carries a content-free operator-facing configuration warning
	// (for example a tool excluded because it has no price).
	Warning          string
	Currency         string
	ConfigVersion    string
	CostStatus       string
	HTTPStatus       int
	LatencyMS        int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	AmountMinor      *int64

	// Context-compression accounting. These are additive fields; zero values
	// are omitted by the logger, so non-compression requests are unchanged.
	BillableInputTokens    int64
	UpstreamInputTokens    int64
	CompressionRounds      int
	CompressionSavedTokens int64
	// CompressionNetGainMinor and CompressionCacheLossMinor are the billing V2
	// counterfactual compression attribution (minor units). Additive fields;
	// zero values are omitted.
	CompressionNetGainMinor   int64
	CompressionCacheLossMinor int64
	BillingMode               string
	CompressionStatus         string
	// Tokenizer provenance and degradation. Additive fields: zero values are
	// omitted, so non-tokenizer requests are unchanged.
	TokenizerSource     string
	TokenizerConfidence string
	TokenizerFactor     float64
	BillingFallback     string

	// Context-compression directive diagnostics. Additive and content-free:
	// DirectivePresent reports whether the rendered main body carried the
	// assembled directive marker (nil = no directive event), DirectivePlacement
	// is the stable position code, ContextBodyBytes is the rendered main-body
	// size and InjectedTools is the sorted compression tool surface. No prompt
	// text has a path into these fields.
	DirectivePresent   *bool
	DirectivePlacement string
	ContextBodyBytes   int64
	InjectedTools      string

	// Context-compression trigger/economics diagnostics. Additive and
	// content-free (token counts, stable reason codes, booleans). TriggerDecision
	// is "armed"/"skip", TriggerReason the stable rule that decided it,
	// FoldReused reports a persisted-fold reuse turn without compression tools,
	// and CacheLossUnits/CacheSavingUnits are the computeFoldEconomics
	// one-time-cost / expected-saving pair in input-token-equivalent units.
	TriggerDecision   string
	TriggerReason     string
	TriggerGrowth     int64
	TriggerBaseline   int64
	TriggerPending    int64
	TriggerIdle       int
	TriggerSuppressed bool
	DecisionLadder    string
	DecisionFallback  bool
	FoldReused        bool
	CacheLossUnits    float64
	CacheSavingUnits  float64
	BreakevenTurns    float64

	// Cache-prefix stability diagnostics (content-free). Every rendered main
	// body emits one record with the stable-prefix hash (system + tools +
	// messages before the first ephemeral note/fold anchor), the full-body hash,
	// stable/total message counts, the message indexes carrying a cache_control
	// breakpoint, and whether the system/tools heads are marked. They let a
	// fold-round body and the next reuse body be compared without reading
	// prompt content. ClientMaxTokens/RequiredOutputTokens report the
	// output-budget gate (a skip, never a request rejection).
	PrefixHash           string
	FullPrefixHash       string
	StableMessages       int
	TotalMessages        int
	CacheMarkPositions   string
	SystemCached         bool
	ToolsCached          bool
	ClientMaxTokens      int64
	RequiredOutputTokens int64

	// Fold-seam comparison (content-free): the fold round's stable prefix and
	// cache-mark plan vs the next prepared turn's.
	FoldSeamCompared       bool
	FoldSeamStable         bool
	FoldSeamStableMessages int
	FoldSeamFirstDiff      int
	FoldSeamRole           string
	FoldSeamFoldBytes      int
	FoldSeamReuseBytes     int
	FoldSeamShared         int
	FoldSeamFoldMarks      string
	FoldSeamReuseMarks     string

	// Preflight (proactive pre-forward compression) diagnostics. Additive and
	// content-free: rounds, range counts, token bands, cache geometry and the
	// summary call's output budget. PreflightResult carries the stable decision
	// code ("plan"/"applied"/skip reason); no prompt or summary text has a path
	// into these fields.
	PreflightEvaluated       bool
	PreflightRound           int
	PreflightRanges          int
	PreflightPayloadTokens   int64
	PreflightTargetTokens    int64
	PreflightSavedTokens     int64
	PreflightCacheSafe       int
	PreflightCacheBreaking   int
	PreflightInvalidated     int64
	PreflightSummaryTokens   int64
	PreflightEstimatedSaving int64
	PreflightResult          string
	// PreflightCalls is the number of upstream summary calls preflight made for
	// this request. Each one is also a usage attempt row.
	PreflightCalls int64
	// PreflightProvider is the content-free summary lane label: "main",
	// "external" or "external+main". PreflightCostMinor is the known cost of
	// the external summary calls (accounting only, never a user charge). A nil
	// pointer means "unknown", never zero.
	PreflightProvider  string
	PreflightCostMinor *int64

	// Roost tool usage (content-free). Phase 1 does not bill tool calls; these
	// fields record per-request counters for the later settlement phase. Tool
	// names, stable status/error codes and metering units only: no argument,
	// result content or credential has a path into these fields.
	ToolName     string
	ToolCalls    int64
	ToolPages    int64
	ToolSeconds  int64
	ToolChars    int64
	ToolRounds   int
	ToolFailures int64
	// ToolChargeAmountMinor and ToolProviderCostMicro are the aggregate
	// Phase 2 settlement breakdown for the request. They are content-free
	// amounts, not tool arguments or results.
	ToolChargeAmountMinor int64
	ToolProviderCostMicro int64

	// Causal-memory adapter diagnostics (content-free). Counts, character/token
	// estimates, a stable write status and the call duration only: retrieved
	// memory text, prompts, tokens and credentials have no path into these
	// fields.
	MemoryRetrievedCount int64
	MemoryInjectedTokens int64
	MemoryInjectedChars  int64
	MemoryWriteStatus    string
	MemoryDurationMS     int64
	// Model-decided memory tool diagnostics. These are content-free: the tool
	// name, the model's stable kind enum (decision/remember/skip), a status and
	// metered call count only. Arguments, queries, decisions and memory text
	// never enter these fields.
	MemoryToolKind   string
	MemoryToolStatus string

	// Relay-side billion-context (acp) adapter diagnostics. Content-free:
	// protocol label, booleans, token estimates, a SHA-256 body hash and a byte
	// delta only. No request text, state payload or session id has a path into
	// these fields.
	ACPProtocol     string
	ACPShadow       bool
	ACPApplied      bool
	ACPTokensBefore int64
	ACPTokensAfter  int64
	ACPTokensSaved  int64
	ACPNudge        bool
	// ACPNudgeReason and ACPNudgeChars describe the active-mode nudge
	// injection. They are content-free: the kernel's decision reason (stable
	// labels and token counts) and the rendered note length, never its text.
	ACPNudgeReason string
	ACPNudgeChars  int64
	// ACPReconcileKind/Claims/Missing describe one fold-reconciliation pass
	// over a resent history. Content-free: a stable label and counters.
	ACPReconcileKind    string
	ACPReconcileClaims  int64
	ACPReconcileMissing int64
	// ACPSnapshotRendered/Reason describe the server-authoritative snapshot
	// render lane. Content-free.
	ACPSnapshotRendered bool
	ACPSnapshotReason   string
	// ACPTokenSource is "usage" when the turn's token count came from the last
	// upstream sample and "estimate" otherwise. Content-free.
	ACPTokenSource string
	// ACPCacheRound / ACPInputTokens / ACPCachedTokens / ACPCacheHitPercent are
	// the per-request usage ledger line (upstream [acp-usage]). Content-free.
	ACPCacheRound      int64
	ACPInputTokens     int64
	ACPCachedTokens    int64
	ACPCacheHitPercent float64
	// ACPNewContent / ACPCompressRepay / ACPTTLRepay are the cache-miss
	// decomposition of the same sample. Content-free.
	ACPNewContent    int64
	ACPCompressRepay int64
	ACPTTLRepay      int64
	// ACPFoldsCredited counts the fold events credited to this sample.
	ACPFoldsCredited int64
	// ACP fold economics (cache report): per-fold P&L counters and verdicts.
	ACPFoldCount   int64
	ACPGrossSaved  int64
	ACPRepayCost   int64
	ACPSummaryCost int64
	ACPNetTokens   int64
	ACPPaidBack    int64
	ACPNotPaidBack int64
	ACPUnobserved  int64
	ACPBodyHash    string
	ACPDiffBytes   int64
	ACPVersion     int64
	ACPDecision    string
}

// Logger writes structured request-scoped logs.
type Logger interface {
	Log(ctx context.Context, level Level, msg string, fields Fields)
}

// Metrics records the signals named in docs/observability.md.
type Metrics interface {
	RouteDecision(strategy, result string)
	UpstreamRequest(upstreamID, statusClass string)
	UpstreamLatency(upstreamID string, seconds float64)
	OutboxPending(n int64)
	ReconciliationPending(n int64)
	PlatformCall(op, result string)
}

// Options configures the JSON logger.
type Options struct {
	Writer   io.Writer
	MinLevel Level
	Now      func() time.Time
}

// Registry is an in-memory metrics registry with a Prometheus text exposition
// handler.
type Registry interface {
	Metrics
	Handler() http.Handler
}
