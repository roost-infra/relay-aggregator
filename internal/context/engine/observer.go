package engine

import (
	"context"

	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// EventKind classifies one compression observability event.
type EventKind string

const (
	// EventPrepared reports a request that was rewritten (or, in shadow mode,
	// would have been).
	EventPrepared EventKind = "prepared"
	// EventShadow reports the plan a shadow-mode request would have applied.
	EventShadow EventKind = "shadow"
	// EventTool reports one compression tool execution.
	EventTool EventKind = "tool"
	// EventFailOpen reports a compression path that fell back to the original
	// request or response.
	EventFailOpen EventKind = "fail_open"
	// EventSettled reports the final dual-accounting numbers.
	EventSettled EventKind = "settled"
	// EventDirective reports the model-decided directive injection: whether the
	// assembled directive marker actually landed in the rendered main body, at
	// the ephemeral tail, with the compression tools still advertised. It is
	// the observability surface for "the decision said yes but the main request
	// could not compress".
	EventDirective EventKind = "directive"
)

// Event is a structured, content-free observability record. It deliberately
// has no field for prompt text, summaries or API keys: only identifiers,
// counts and result codes.
type Event struct {
	Kind       EventKind
	Protocol   string
	Model      string
	RequestID  string
	SessionRef string // short, non-reversible session digest
	Shadow     bool
	Result     string
	// Tool is the compression tool name for EventTool.
	Tool string
	// Error is a short reason code, never upstream text.
	Error string

	BillableInputTokens int64
	UpstreamInputTokens int64
	OutputTokens        int64
	CacheReadTokens     int64
	TokensSaved         int64
	Rounds              int
	CacheReadRatio      float64
	// TokenizerSource, TokenizerConfidence and TokenizerFactor describe how the
	// billable input estimate was produced. BillingFallback is the reason code
	// recorded when settlement had to charge the compressed upstream usage
	// instead of the original estimate (empty when no fallback occurred).
	TokenizerSource     string
	TokenizerConfidence string
	TokenizerFactor     float64
	BillingFallback     string
	// CompressibleRanges and EstimatedSaved are advisory shadow numbers.
	CompressibleRanges int
	EstimatedSaved     int64
	// CacheMarkCount is the number of stable message breakpoints the
	// cache-preserving Anthropic renderer stamped for this request.
	CacheMarkCount int

	// Cache-aware gate metrics. CacheAwareEvaluated reports that the gate ran
	// for this request; CacheAwareSkip reports that it forwarded the original
	// body instead of injecting compression. CacheAwareReason carries the
	// stable skip reason (for example "cache_cost_exceeds_saving").
	// CompressibleTokens is S (the fold candidate mass), SummaryEstimateTokens
	// is sigma (the estimated replacement cost), ExpectedSavedTokens is S−sigma,
	// StablePrefixTokens is the byte-stable head before the first fold
	// candidate, InvalidatedPrefixTokens is the measured cached prefix the fold
	// would invalidate, CacheReadMeterTokens is the previous settled turn's
	// upstream cache_read component, CacheLossTokens values the invalidated
	// prefix at the configured cache-read price ratio, and CacheLossRatio is
	// cache loss / expected saving.
	CacheAwareEvaluated     bool
	CacheAwareSkip          bool
	CacheAwareReason        string
	CompressibleTokens      int64
	SummaryEstimateTokens   int64
	ExpectedSavedTokens     int64
	StablePrefixTokens      int64
	InvalidatedPrefixTokens int64
	CacheReadMeterTokens    int64
	CacheLossTokens         int64
	CacheLossRatio          float64
	// Cache-economics detail ported from computeFoldEconomics (#359):
	// SummaryCostTokens is q·sigma, OneTimeCostUnits is (w-r)·T+q·sigma-r·S,
	// PerTurnSavingUnits is (S-sigma)·r, ExpectedSavingUnits credits the
	// configured horizon and BreakevenTurns is the reference n*.
	SummaryCostTokens   int64
	OneTimeCostUnits    float64
	PerTurnSavingUnits  float64
	ExpectedSavingUnits float64
	BreakevenTurns      float64
	ExpectedTurns       float64

	// Trigger diagnostics: the content-free trigger gate decision (armed/skip
	// reason, growth, baseline, idle streak, cooldown) and the fold-reuse bit.
	// TriggerDecision is "armed" or "skip"; TriggerReason is the stable code.
	TriggerEvaluated  bool
	TriggerArmed      bool
	TriggerDecision   string
	TriggerReason     string
	TriggerGrowth     int64
	TriggerBaseline   int64
	TriggerFloor      int64
	TriggerPending    int64
	TriggerIdleRounds int
	TriggerSuppressed bool
	TriggerCooldown   int64
	DecisionLadder    string
	FoldReused        bool
	DecisionFallback  bool

	// ReconcileKind, ReconcileClaims, ReconcileUnmatched and ReapedBlocks
	// describe the fold-state reconciliation pass of this turn (billion-context
	// fold-reconcile). SnapshotRendered/Reason/PrefixRows/CoveredRows describe
	// the snapshot render (billion-context #3756).
	ReconcileKind       string
	ReconcileClaims     int
	ReconcileUnmatched  int
	ReconcileSuspects   int
	ReapedBlocks        int
	SnapshotRendered    bool
	SnapshotReason      string
	SnapshotPrefixRows  int
	SnapshotCoveredRows int

	// Directive diagnostics (EventDirective). All values are content-free:
	// booleans, byte counts, message positions and relay-owned tool names.
	// DirectivePresent reports that the rendered main body carried the
	// directive marker; DirectiveTailIndex/Total/After locate that message in
	// the rendered array (After counts the messages behind it, which may only
	// be a trailing system run); BodyBytes is the rendered main-body length;
	// InjectedToolNames is the sorted, comma-joined compression tool surface.
	DirectivePresent   bool
	DirectiveTailIndex int
	DirectiveTailTotal int
	DirectiveTailAfter int
	BodyBytes          int64
	InjectedToolNames  string

	// Prefix diagnostics (content-free). Every rendered main body gets one
	// EventPrepared with Result "prefix_<stage>": PrefixHash is the sha256 of
	// system + tools + the stable messages (everything before the first
	// wire-ephemeral note / fold anchor), StableMessages is that message count,
	// FullPrefixHash covers every rendered message, and CacheMarkPositions is
	// the comma-joined list of message indexes carrying a cache_control
	// breakpoint. They exist so a fold-round body and the next stateless reuse
	// body can be compared without reading prompt content.
	PrefixHash         string
	FullPrefixHash     string
	StableMessages     int
	TotalMessages      int
	CacheMarkPositions string
	SystemCached       bool
	ToolsCached        bool

	// Output-budget gate (Result "fold_skipped_output_budget"): the client's
	// max_tokens and the minimum a compress call needs. Both are plain integers;
	// no prompt content is involved.
	ClientMaxTokens      int64
	RequiredOutputTokens int64

	// Fold-seam comparison (Result "prefix_seam_match"/"prefix_seam_mismatch"):
	// the next prepared turn compared its body against the fold round that
	// preceded it. FoldSeamStable reports the system/tools/stable-prefix hashes
	// matched; FoldSeamFirstDiff/Role/FoldBytes/ReuseBytes locate the first
	// differing message (content-free); FoldSeamShared counts identical leading
	// messages; FoldSeamFoldMarks/FoldSeamReuseMarks are the two cache_control
	// position lists.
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

	// Preflight (proactive pre-forward compression) diagnostics. All values are
	// content-free: token counts, range counts and cache geometry. Preflight
	// events use Result "preflight_plan"/"preflight_applied"/"preflight_skip"
	// and PreflightResult carries the stable decision code. PreflightRound is
	// the 1-based round number, PreflightRanges the number of ranges folded by
	// that round, PayloadTokens/TargetTokens the band comparison, SavedTokens
	// the applied saving, CacheSafe/CacheBreaking the selected ranges by cache
	// posture, Invalidated the cached prefix the round rewrites, and
	// SummaryTokens the output budget the summary call asked for.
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
}

// Observer receives compression events. Implementations must be safe for
// concurrent use and must not block for long; the engine calls them inline.
type Observer interface {
	ObserveContextCompression(Event)
}

// NopObserver discards every event.
type NopObserver struct{}

// ObserveContextCompression implements Observer.
func (NopObserver) ObserveContextCompression(Event) {}

// FailOpen records a fail-open decision made by the relay and rolls back any
// state change made by compression rounds that were later abandoned. It is a
// no-op for a nil engine.
func (e *Engine) FailOpen(ctx context.Context, p *Prepared, protocol, model, requestID, reason string) {
	if e == nil {
		return
	}
	e.rollback(ctx, p)
	if p != nil {
		p.FailedOpen = true
	}
	sessionDigest := ""
	tokenizerSource := ""
	tokenizerConfidence := ""
	var tokenizerFactor float64
	if p != nil {
		sessionDigest = sessionRef(p.SessionKey)
		tokenizerSource = p.TokenSource.String()
		tokenizerConfidence = p.TokenConfidence.String()
		tokenizerFactor = p.TokenFactor
		if model == "" {
			model = p.Model
		}
		if protocol == "" {
			protocol = string(p.Protocol)
		}
	}
	e.observe(Event{
		Kind:                EventFailOpen,
		Protocol:            protocol,
		Model:               model,
		RequestID:           requestID,
		SessionRef:          sessionDigest,
		Result:              "fail_open",
		Error:               reason,
		TokenizerSource:     tokenizerSource,
		TokenizerConfidence: tokenizerConfidence,
		TokenizerFactor:     tokenizerFactor,
	})
}

// rollback restores the state snapshot taken before compression rounds. A
// fail-open response is computed from the client's original request, so leaving
// the compressed state behind would make the next turn inconsistent with what
// the client actually saw.
func (e *Engine) rollback(ctx context.Context, p *Prepared) {
	if e == nil || p == nil || p.Rounds == 0 || len(p.baselineStateJSON) == 0 {
		return
	}
	state, err := session.DecodeState(p.baselineStateJSON)
	if err != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := e.store.Lock(ctx, p.SessionKey, e.cfg.StoreTTL)
	if err != nil {
		return
	}
	defer unlock()
	if err := e.store.Save(ctx, p.SessionKey, state, e.cfg.StoreTTL); err != nil {
		return
	}
	p.State = state
	p.Applied = false
	p.Compressions = nil
	p.Rounds = 0
}
