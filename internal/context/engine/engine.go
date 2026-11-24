package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/affinity"
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// Sentinel errors. Callers treat all of them as fail-open conditions.
var (
	// ErrDisabled reports that compression is not enabled.
	ErrDisabled = errors.New("engine: context compression is disabled")
	// ErrNotEligible reports a request outside the canary/model/threshold.
	ErrNotEligible = errors.New("engine: request is not eligible for compression")
	// ErrRoundLimit reports that the compression tool loop exhausted its budget.
	ErrRoundLimit = errors.New("engine: compression round limit reached")
	// ErrMixedToolCalls reports a response that mixed client tools and
	// compression tools in one turn; the relay fails open for that reason.
	ErrMixedToolCalls = errors.New("engine: response mixed client tools and compression tools")
	// ErrNoCompressionTools reports that every compression tool name collided
	// with a client-declared tool, so nothing could be injected.
	ErrNoCompressionTools = errors.New("engine: compression tool names collide with client tools")
)

// Deps are the engine dependencies. Store and tokenizer have safe defaults only
// for disabled engines; an enabled engine requires a Store.
type Deps struct {
	Config ContextCompressionConfig
	Store  session.Store
	// Chains is the anonymous-affinity chain store. It defaults to Store when
	// Store also implements session.ChainStore (the memory and Postgres
	// adapters both do); otherwise the engine keeps an in-process chain table.
	Chains session.ChainStore
	// Tokenizer is the optional token-counting registry. A nil tokenizer keeps
	// the historical heuristic counter (no calibration, no billing fallback);
	// production wiring passes a *registry.Registry.
	Tokenizer Tokenizer
	Core      core.Core
	Observer  Observer
}

// Engine is the composition root. It is safe for concurrent use.
type Engine struct {
	cfg         ContextCompressionConfig
	coreCfg     core.Config
	store       session.Store
	affinity    *affinity.Resolver
	affinityCfg SessionAffinityConfig
	tokenizer   Tokenizer
	kernel      core.Core
	observer    Observer
	cacheAware  CacheAwareConfig
	decision    NudgeDecisionConfig
	preflight   PreflightConfig
}

// New validates deps and returns an engine. A disabled configuration is
// allowed to omit the store; the engine then refuses to Prepare.
func New(deps Deps) (*Engine, error) {
	cfg := deps.Config.normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if deps.Store == nil && cfg.Enabled {
		return nil, errors.New("engine: session store is required when compression is enabled")
	}
	counter := deps.Tokenizer
	if counter == nil {
		counter = newFallbackTokenizer()
	}
	kernel := deps.Core
	if kernel == nil {
		kernel = core.New()
	}
	observer := deps.Observer
	if observer == nil {
		observer = NopObserver{}
	}
	affinityCfg := cfg.resolvedSessionAffinity()
	var affinityResolver *affinity.Resolver
	if affinityCfg.Enabled {
		chains := deps.Chains
		if chains == nil {
			if candidate, ok := deps.Store.(session.ChainStore); ok {
				chains = candidate
			}
		}
		if chains == nil {
			// No durable chain store supplied: keep affinity in-process rather
			// than disabling it. State still goes to the configured store.
			chains = session.NewMemoryStore(session.WithMemoryTTL(affinityCfg.ChainTTL))
		}
		affinityResolver = affinity.NewResolver(chains, affinityCfg.ChainTTL)
	}
	return &Engine{
		cfg:         cfg,
		coreCfg:     cfg.CoreConfig(),
		store:       deps.Store,
		affinity:    affinityResolver,
		affinityCfg: affinityCfg,
		tokenizer:   counter,
		kernel:      kernel,
		observer:    observer,
		cacheAware:  cfg.resolvedCacheAware(),
		decision:    cfg.resolvedNudgeDecision(),
		preflight:   cfg.resolvedPreflight(),
	}, nil
}

// Enabled reports whether Prepare can rewrite a request.
func (e *Engine) Enabled() bool { return e != nil && e.cfg.Enabled }

// Config returns the resolved configuration.
func (e *Engine) Config() ContextCompressionConfig { return e.cfg }

// PrepareInput is one downstream request presented to the engine.
type PrepareInput struct {
	Protocol   core.Protocol
	APIKey     string
	APIKeyHash string
	OrgID      string
	RequestID  string
	Body       []byte
	Headers    http.Header
	// ContextWindow is the current model's context limit (billion-context
	// defaultConfig(modelContextLimit)). Zero keeps the engine-wide default.
	ContextWindow          int64
	TargetReductionPercent *int
}

// Prepared is the engine's per-request state. It is owned by one gateway
// request goroutine.
type Prepared struct {
	Protocol     core.Protocol
	Model        string
	RequestID    string
	Request      *wire.Request
	Body         []byte
	OriginalBody []byte
	SessionKey   session.Key
	// Affinity is the anonymous content-affinity resolution for this request.
	// It is nil for an explicit client session id, when affinity is disabled,
	// or when the resolver fell back to the legacy key. The chain is recorded
	// only after this Prepare successfully saved session state.
	Affinity *affinity.Resolution

	BillableInputTokens int64
	// RawInputTokens is the uncalibrated tokenizer count used for calibration
	// observations. BillableInputTokens includes the calibration factor.
	RawInputTokens int64
	ContextTokens  int64
	// RawContextTokens is ContextTokens before the billing calibration factor.
	// Preflight sizes its window bands on this raw scale; the calibrated count
	// prices the request.
	RawContextTokens int64
	// ContextWindow is the effective window this request resolved (the
	// per-model override when the gateway supplied one). Preflight sizes its
	// target/wall bands from it.
	ContextWindow int64
	// TokenSource, TokenConfidence and TokenFactor describe how
	// BillableInputTokens was produced. They are recorded on every observer
	// event and on the settlement so a ledger row can be traced back to the
	// tokenizer that priced it.
	TokenSource     tokenize.Source
	TokenConfidence tokenize.Confidence
	TokenFactor     float64
	State           core.State
	SourceMessages  []core.Message
	// ViewMessages is the reconciled/snapshot view ProcessTurn ran over: the
	// server-rendered prefix plus the client's live tail. Compression rounds
	// re-run the pipeline over THIS view (not the raw client history), so a
	// follow-up never re-expands a compressed prefix (billion-context
	// renderMsgs).
	ViewMessages    []core.Message
	WorkingMessages []core.Message
	Nudge           *core.Nudge

	// DecisionPrompt is non-empty when this request must resolve the
	// model-decided nudge timing before the main upstream call. The gateway
	// sends it as an ephemeral side-channel turn (DecisionRequestBody) and then
	// calls ApplyDirective or DisableCompression. DecisionRanges is the live
	// view the program validates the model's span against; DecisionMaxAttempts,
	// DecisionTimeout and DecisionMaxTokens mirror the resolved policy.
	DecisionPrompt      string
	DecisionRanges      []core.RangeStat
	DecisionMaxAttempts int
	DecisionTimeout     time.Duration
	DecisionMaxTokens   int
	DecisionFallback    string
	// NudgeDirective is the directive text applied to Body after a "yes"
	// decision (empty otherwise).
	NudgeDirective string

	// render holds everything the engine needs to re-render Body at the same
	// injection point after a side-channel decision.
	render *preparedRender
	// noCompressionBody is Body as it would be rendered with no compression
	// tools, no doctrine and no nudge. It is used when the model declines or
	// the decision fails with fallback=none.
	noCompressionBody []byte

	// CacheLossTokens is the cache-economics gate's invalidation premium for
	// this turn in input-token-equivalent units. It is 0 when the gate did not
	// run or measured no cache at risk.
	CacheLossTokens int64

	Shadow        bool
	InjectedTools map[string]bool
	BillingMode   string
	MaxRounds     int
	Rounds        int
	Applied       bool
	// ToolLoopStopped is set when the fold is already applied and the tool
	// loop hit its budget; the next upstream round is rendered without the
	// compression tools and its response is forwarded as-is.
	ToolLoopStopped bool
	// DecisionTokens is the context size the kernel used for this turn's
	// nudge/compression decision (and for the emergency bound). It is the
	// upstream's own input_tokens from the previous settled turn when one
	// exists, never a local tokenizer estimate (billion-context
	// effectiveTokenCount). DecisionTokenSource is UsageSourceUpstream or
	// UsageSourceEstimate.
	DecisionTokens      int64
	DecisionTokenSource string
	// Trigger is the kernel's content-free trigger decision for this turn
	// (armed/skip reason, growth, baseline, idle, cooldown). ReusedFold reports
	// that the request renders the persisted fold without compression tools
	// because the trigger did not arm (billion-context: reuse the persisted
	// fold, no nudge/no tool surface).
	Trigger        core.TriggerDecision
	ReusedFold     bool
	DecisionLadder string
	// DecisionFallbackUsed reports that the consecutive-failure ladder skipped
	// the side-channel decision and injected the advisory nudge once.
	DecisionFallbackUsed bool
	// AnchoredSystem is the exact client system value forwarded for this
	// request (Anthropic only). TailNotes are the ephemeral trailing user notes
	// (system-drift diffs and doctrine) re-injected on every round, and
	// CacheMarks are the stable message keys carrying a cache_control
	// breakpoint. They are retained so the compression tool loop re-renders the
	// same stable head instead of drifting.
	AnchoredSystem          *wire.SystemOverride
	TailNotes               []string
	CacheMarks              map[string]bool
	StampSystemCacheControl bool
	// FailedOpen marks a request whose compression rounds were rolled back and
	// reissued from the client's original body. Settlement must use the real
	// upstream usage, never the pre-compression estimate.
	FailedOpen   bool
	BeforeTokens int64
	AfterTokens  int64
	// UpstreamUsage is the last observed upstream usage (final round).
	UpstreamUsage Usage
	// Compressions are audit records awaiting SaveCompression at settle time.
	Compressions []session.CompressionRecord
	// Preflight* are the proactive pre-forward compression audit counters: the
	// number of applied rounds, the number of ranges folded and the payload
	// tokens saved before the main request was forwarded. Zero for requests
	// that never ran preflight.
	PreflightRounds      int
	PreflightRanges      int
	PreflightSavedTokens int64

	compressionSeq    int
	baselineStateJSON []byte
	settled           bool
	mu                sync.Mutex

	// Preflight bookkeeping. preflightOverhead memoizes the wire overhead
	// (system + tools definitions) that never changes across rounds.
	targetReductionPercent int
	preflightRound         int
	preflightOverhead      int64
	preflightOverheadReady bool
}

// Prepare rewrites one downstream request. It returns (nil, nil) when the
// request is disabled/ineligible and (nil, err) when the rewrite failed; both
// mean "forward the original body". Shadow mode returns a Prepared with
// Shadow=true whose Body is byte-identical to the input.
func (e *Engine) Prepare(ctx context.Context, in PrepareInput) (prepared *Prepared, err error) {
	if e == nil || !e.cfg.Enabled {
		return nil, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if os.Getenv("CONTEXT_DEBUG_STATE") != "" {
				fmt.Fprintf(os.Stderr, "ctxpanic prepare: %v\n%s\n", recovered, debug.Stack())
			}
			prepared = nil
			err = fmt.Errorf("engine: prepare panic: %v", recovered)
			e.observe(Event{Kind: EventFailOpen, Protocol: string(in.Protocol), RequestID: in.RequestID, Result: "panic", Error: "panic"})
		}
	}()

	adapter, err := wire.NewAdapter(in.Protocol)
	if err != nil {
		return nil, err
	}
	req, err := adapter.ParseRequest(in.Body)
	if err != nil {
		return nil, fmt.Errorf("engine: parse request: %w", err)
	}
	req.Original = append([]byte(nil), in.Body...)
	if req.Model == "" {
		return nil, errors.New("engine: request has no model")
	}
	// #2648: when the host pins a system block to cache_control.scope:"global",
	// Anthropic renders tools BEFORE system, so the compression tools this
	// engine injects (narrower scope) would land ahead of a global block and the
	// upstream rejects the request. Global-scope caching is the host's own
	// cross-prompt posture; stand down and forward the body untouched instead.
	if req.Protocol == core.ProtocolAnthropic && wire.AnthropicSystemGlobalScope(req.Original) {
		e.observe(Event{
			Kind:      EventFailOpen,
			Protocol:  string(in.Protocol),
			Model:     req.Model,
			RequestID: in.RequestID,
			Result:    "global_scope_passthrough",
			Error:     "global_scope_system",
		})
		return nil, fmt.Errorf("%w: global-scope system passthrough (#2648)", ErrNotEligible)
	}
	if !e.modelAllowed(req.Model) {
		return nil, fmt.Errorf("%w: model %q is not in the allowlist", ErrNotEligible, req.Model)
	}

	billable, err := e.countRequestTokens(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("engine: count input tokens: %w", err)
	}
	if billable.Tokens < e.cfg.MinInputTokens {
		return nil, fmt.Errorf("%w: input tokens %d below min %d", ErrNotEligible, billable.Tokens, e.cfg.MinInputTokens)
	}

	if in.TargetReductionPercent != nil && (*in.TargetReductionPercent <= 0 || *in.TargetReductionPercent > 100 || !e.preflight.Enabled) {
		return nil, ErrNotEligible
	}
	sessionKey, affinityResolution := e.resolveSessionKey(ctx, in, req)
	// Shadow mode never rewrites traffic, so the canary gates only live
	// rewrites. This lets a shadow experiment observe all eligible sessions
	// before any rollout percentage is chosen.
	if !e.cfg.Shadow && !canarySelected(sessionKey, e.cfg.CanaryPct) {
		return nil, fmt.Errorf("%w: canary %.0f%% excluded session", ErrNotEligible, float64(e.cfg.CanaryPct))
	}

	// Live rewrites serialise on the session lock for the whole Prepare, so two
	// requests cannot both read the same state and overwrite each other. Shadow
	// mode is read-only and skips the lock.
	if !e.cfg.Shadow {
		unlock, lockErr := e.store.Lock(ctx, sessionKey, e.cfg.StoreTTL)
		if lockErr != nil {
			return nil, fmt.Errorf("engine: lock session: %w", lockErr)
		}
		defer unlock()
	}

	state, _, err := e.store.Load(ctx, sessionKey)
	if err != nil {
		return nil, fmt.Errorf("engine: load state: %w", err)
	}
	debugState("prepare.load", sessionKey, state)

	// Per-model context window (reference: defaultConfig(modelContextLimit)).
	coreCfg := e.coreCfg
	if in.ContextWindow > 0 {
		coreCfg.ContextWindow = in.ContextWindow
	}

	// The decision meter reads the PREVIOUS turn's upstream input_tokens. On the
	// first turn there is no measurement yet, so the kernel sees 0 and cannot
	// trigger a nudge (billion-context: "first turn has no history → 0").
	decisionTokens, decisionSource := effectiveTokenCount(state, billable.Tokens)

	// #1085: sticky head-system anchor. The first-seen client system text is
	// forwarded byte-stably and every detected change rides as a trailing note;
	// the client value itself is never mutated in place. Shadow mode stays
	// read-only and skips the anchor.
	var anchoredSystem *wire.SystemOverride
	var anchorNotes []string
	if req.Protocol == core.ProtocolAnthropic && !e.cfg.Shadow {
		outcome := reconcileSystemAnchor(&state, anchorSurfaceAnthropic, req.System)
		anchorNotes = outcome.Notes
		if outcome.Action != "" {
			e.observe(Event{
				Kind:       EventPrepared,
				Protocol:   string(in.Protocol),
				Model:      req.Model,
				RequestID:  in.RequestID,
				SessionRef: sessionRef(sessionKey),
				Result:     outcome.Action,
			})
		}
		switch {
		case outcome.Outbound != req.System:
			anchoredSystem = &wire.SystemOverride{Value: wire.BuildAnthropicSystem(outcome.Outbound, req.SystemValue)}
		case req.SystemValue != nil:
			anchoredSystem = &wire.SystemOverride{Value: req.SystemValue}
		}
	}

	// Fold-state reconciliation (billion-context #1921/#1195/#1001/#2432) runs
	// before the kernel pipeline: it re-anchors covered ids onto churned bytes,
	// rebases across a client-native compaction, and marks a silent rewrite so
	// the post-turn archive step can prune the dead lineage.
	activeBefore := core.ActiveBlockIDs(state)
	view := req.Messages
	var reconcileOutcome core.ReconcileResult
	snapshot := core.SnapshotView{Messages: req.Messages, Reason: "disabled"}
	snapshotApplied := false
	lostTail := false
	if !e.cfg.Shadow {
		state, reconcileOutcome = core.ReconcileTurn(req.Messages, state, e.reconcileMode(), coreCfg)
		// Snapshot render (#3756): the outbound prefix comes from the persisted
		// transcript (fold-time ids, immune to identity re-mints); the live tail
		// keeps the client's own bytes. Degrades to the client view unchanged.
		snapshot = core.BuildSnapshotView(req.Messages, state)
		if snapshot.Rendered && snapshot.LostTail > 0 {
			// Never guess: a view that would swallow live client content degrades
			// to the client's own messages. The transcript then accepts the
			// client's newest bytes so the snapshot lane heals next turn instead
			// of degrading forever on a genuine edit.
			snapshot.Rendered = false
			snapshot.Messages = req.Messages
			snapshot.Reason = "lost-tail"
			lostTail = true
		}
		if snapshot.Rendered && e.snapshotMode() == SnapshotRenderLive {
			view = snapshot.Messages
			snapshotApplied = true
		}
	}

	result := e.kernel.ProcessTurn(view, state, coreCfg, decisionTokens)
	debugNudge(sessionKey, decisionTokens, state, result, coreCfg)

	p := &Prepared{
		Protocol:            in.Protocol,
		Model:               req.Model,
		RequestID:           in.RequestID,
		Request:             req,
		Body:                append([]byte(nil), in.Body...),
		OriginalBody:        append([]byte(nil), in.Body...),
		SessionKey:          sessionKey,
		Affinity:            affinityResolution,
		BillableInputTokens: billable.Tokens,
		RawInputTokens:      rawTokens(billable),
		ContextTokens:       billable.Tokens,
		ContextWindow:       coreCfg.ContextWindow,
		TokenSource:         billable.Source,
		TokenConfidence:     billable.Confidence,
		TokenFactor:         billable.Factor,
		State:               result.State,
		SourceMessages:      cloneCoreMessages(req.Messages),
		ViewMessages:        cloneCoreMessages(view),
		WorkingMessages:     cloneCoreMessages(result.Messages),
		Nudge:               result.Nudge,
		BillingMode:         e.cfg.BillingMode,
		MaxRounds:           e.cfg.MaxRounds,
		InjectedTools:       map[string]bool{},
		DecisionTokens:      decisionTokens,
		DecisionTokenSource: decisionSource,
		AnchoredSystem:      anchoredSystem,
		TailNotes:           anchorNotes,
	}

	if !e.cfg.Shadow {
		e.observeReconcile(p, reconcileOutcome)
		e.observeSnapshot(p, snapshot, snapshotApplied)
		// Post-turn bookkeeping, in the reference's order: archive the blocks a
		// compaction boundary deactivated (syncBlocks has decided by now), reap
		// fully-orphaned blocks, then record this turn's client bytes as
		// transcript rows.
		liveKeys := core.MessageKeys(req.Messages)
		p.State = core.ApplyCompactionArchive(p.State, activeBefore, liveKeys)
		var reaped []string
		p.State, reaped = core.ReapOrphans(p.State, req.Messages, nil)
		e.observeOrphanReap(p, reaped)
		if lostTail {
			p.State = core.AppendTranscriptRefresh(p.State, req.Messages, coreCfg)
		} else {
			p.State = core.AppendTranscript(p.State, req.Messages, coreCfg)
		}
	}

	measured, measuredRaw := e.countMessagesRaw(ctx, result.Messages, req.Model)
	if measured > 0 {
		p.ContextTokens = measured
		p.RawContextTokens = measuredRaw
	} else {
		measured = p.ContextTokens
		p.RawContextTokens = measured
	}
	if in.TargetReductionPercent != nil {
		p.targetReductionPercent = *in.TargetReductionPercent
	}
	if e.cfg.Shadow {
		p.Shadow = true
		p.Body = append([]byte(nil), in.Body...)
		e.observeShadow(p)
		return p, nil
	}

	// Trigger gate (billion-context decideNudge + lane-decisions nudgeOn): the
	// kernel arms the nudge only when the growth/fill/idle/cooldown rules allow
	// it. When it does not arm, this request must render the persisted fold (if
	// any) WITHOUT compression tools, doctrine or a decision call — the prefix
	// cache is only preserved if a no-growth turn does not advertise folding.
	trigger := core.TriggerDecision{}
	if result.Nudge != nil {
		trigger = result.Nudge.Trigger
	}
	p.Trigger = trigger
	p.DecisionLadder = core.DecisionLadder(p.State.Nudge.ConsecutiveDecisionFailures)
	compressAllowed := p.targetReductionPercent == 0 && result.Nudge != nil && result.Nudge.ShouldInject

	// Cache-economics gate (billion-context computeFoldEconomics #359): a fold
	// that invalidates a cached prefix pays a one-time re-read cost, so only
	// enable compression when the measured saving clears that cost. A skipped
	// request reuses the persisted fold and injects nothing new.
	if compressAllowed && e.cacheAware.Enabled {
		cacheEval := e.evaluateCacheAware(req, result)
		e.observeCacheAware(p, cacheEval)
		p.CacheLossTokens = cacheEval.CacheLossTokens
		if cacheEval.Skip {
			compressAllowed = false
			// A cache-economics skip overrides the trigger reason: this is the
			// decision that actually removed compression from the turn.
			p.Trigger.Armed = false
			p.Trigger.Reason = cacheEval.Reason
			// A session with no active fold has nothing to reuse; the gateway
			// forwards the client body byte-identically (the pre-gate contract).
			// With preflight enabled the request still prepares (no compression
			// surface): the proactive lane has its own per-range cache economics
			// and must not be disabled by the reactive gate.
			if activeBlocks(p.State) == 0 && !e.preflight.Enabled {
				return nil, fmt.Errorf("%w: %s", ErrNotEligible, cacheEval.Reason)
			}
		}
	}
	p.ReusedFold = !compressAllowed && activeBlocks(p.State) > 0

	// Output-budget guard (billion-context #888 / side-request.ts
	// restoreOutputBudget / OUTPUT_RESTORE_ABSOLUTE_FLOOR). The compress call is
	// emitted as model output, so a client max_tokens smaller than the summary
	// budget plus the tool-call framing can only ever produce a TRUNCATED
	// argument object — the parse then recovers zero ranges and the model is
	// asked again, burning rounds until the loop limit (the live 512-token
	// signature: "compress_parse missing-content keys=[]"). Never send a
	// directive the budget cannot carry: skip compression for this turn
	// instead. A session with an active fold keeps rendering it (pure reuse)
	// with no compression surface, so the prefix cache survives.
	foldBudgetBlocked := false
	if e.outputBudgetBlocksFold(req, compressAllowed || !p.ReusedFold) {
		foldBudgetBlocked = true
		if compressAllowed || activeBlocks(p.State) == 0 {
			compressAllowed = false
			p.Trigger.Armed = false
			p.Trigger.Reason = triggerReasonOutputBudget
			e.observe(Event{
				Kind:                 EventPrepared,
				Protocol:             string(in.Protocol),
				Model:                req.Model,
				RequestID:            in.RequestID,
				SessionRef:           sessionRef(sessionKey),
				Result:               "fold_skipped_output_budget",
				Error:                reasonOutputBudgetTooSmall,
				ClientMaxTokens:      req.MaxTokens,
				RequiredOutputTokens: e.requiredFoldOutputTokens(),
			})
			// The output-budget gate exists to protect a model-emitted compress
			// tool call. Preflight summarises out-of-band with its own output
			// budget, so an enabled preflight lane keeps the request prepared
			// (without the compression surface) instead of being turned away.
			if activeBlocks(p.State) == 0 && !e.preflight.Enabled {
				return nil, fmt.Errorf("%w: %s (client max_tokens %d < fold minimum %d)", ErrNotEligible, reasonOutputBudgetTooSmall, req.MaxTokens, e.requiredFoldOutputTokens())
			}
		}
	}
	p.ReusedFold = !compressAllowed && activeBlocks(p.State) > 0

	var tools []wire.ToolDef
	injected := map[string]bool{}
	// The standing compression surface (tools + doctrine) is offered when the
	// trigger armed the turn, and also on a session that has never folded: a
	// fresh session may still fold voluntarily, and this keeps the first-turn
	// surface compatible with the pre-gate behavior. Once a fold exists and the
	// trigger does not arm, the request is a pure REUSE turn: the persisted
	// summary is rendered without tools, so the model cannot re-fold the same
	// history and break the prefix cache.
	if p.targetReductionPercent == 0 && (compressAllowed || !p.ReusedFold) && !foldBudgetBlocked {
		tools, injected = injectCompressionTools(req.Tools)
		debugInjected(sessionKey, tools, injected)
		if compressAllowed && len(injected) == 0 {
			return nil, ErrNoCompressionTools
		}
	}
	p.InjectedTools = injected

	// #1637: cumulative cache_control marks. Client-managed caching wins: any
	// message-level or tools-level client breakpoint suppresses our stamps
	// entirely (the four-breakpoint budget is shared). Marks ride the last
	// STABLE message, so the ephemeral nudge/note tails never carry one.
	var cacheMarks map[string]bool
	stampSystemCache := false
	if req.Protocol == core.ProtocolAnthropic {
		if !wire.MessagesCarryCacheControl(req.Messages) && !wire.AnthropicToolsCarryCacheControl(req.Original) {
			cacheMarks = computeAnthropicMessageMarks(result.Messages, 0, &p.State)
			stampSystemCache = true
			e.observe(Event{
				Kind:           EventPrepared,
				Protocol:       string(in.Protocol),
				Model:          req.Model,
				RequestID:      in.RequestID,
				SessionRef:     sessionRef(sessionKey),
				Result:         "cache_marks",
				CacheMarkCount: len(cacheMarks),
			})
		} else {
			// Retire our marks: the client owns caching now.
			p.State.CacheMarks = nil
		}
	}
	p.CacheMarks = cacheMarks
	p.StampSystemCacheControl = stampSystemCache

	systemAppend := ""
	nudgeText := ""
	decisionFlow := false
	if injected[wire.ToolCompress] {
		if result.Nudge != nil && result.Nudge.ShouldInject {
			switch {
			case e.decision.Enabled && p.DecisionLadder == core.DecisionLadderFallback:
				// Fallback ladder (nudge-decide.ts): after
				// DECIDE_FALLBACK_THRESHOLD consecutive hard failures the next
				// arm skips the decision entirely, injects the legacy advisory
				// nudge once, then resets the counter (self-healing when the
				// provider/model recovers). This is also the ONE path that
				// punctures the self-heal suppression latch.
				core.ConsumeDecisionFallback(&p.State.Nudge)
				p.DecisionFallbackUsed = true
				nudgeText = core.WrapNudgeText(core.NudgeText(*result.Nudge), result.Nudge.Reason)
			case e.decision.Enabled:
				// Two-phase flow: the main body deliberately carries no nudge
				// yet. The gateway asks the side-channel question and then
				// either injects the finalized directive or strips compression
				// entirely, so the decision prompt itself never enters the main
				// request (cache/prefix stability).
				decisionFlow = true
				viable := core.ViableRanges(result.Nudge.CompressibleRanges)
				p.DecisionPrompt = core.DecisionPrompt(viable)
				p.DecisionRanges = append([]core.RangeStat(nil), viable...)
				p.DecisionMaxAttempts = e.decision.MaxAttempts
				p.DecisionTimeout = e.decision.Timeout
				p.DecisionMaxTokens = e.decision.MaxTokens
				p.DecisionFallback = e.decision.Fallback
			default:
				// Legacy advisory path (decision flow disabled). The advisory
				// carries the same wrapper chain the directive gets, exactly
				// like the reference (marker integrity + summary budget +
				// first-sight drain).
				nudgeText = core.WrapNudgeText(core.NudgeText(*result.Nudge), result.Nudge.Reason)
			}
		}
		// The doctrine is the stable compression prompt. Anthropic keeps the
		// client's system head byte-identical and carries the doctrine as a
		// trailing user note instead; the other wires append it to the system
		// prompt. Both cases record it in systemAppend as well, because the
		// re-render performed after a side-channel decision (ApplyDirective /
		// ApplyAdvisory) rebuilds the same body from preparedRender — without
		// it that main request would carry the compression tools and the
		// directive but silently lose the rules that govern them.
		systemAppend = core.SystemDoctrine
		if req.Protocol == core.ProtocolAnthropic {
			p.TailNotes = append(p.TailNotes, core.SystemDoctrine)
		}
	}
	renderOpts := wire.RenderOptions{
		SystemAppend: systemAppend,
		Tools:        tools,
		NudgeText:    nudgeText,
	}
	if req.Protocol == core.ProtocolAnthropic {
		renderOpts.StableSystem = p.AnchoredSystem
		renderOpts.SystemNotes = append([]string(nil), p.TailNotes...)
		renderOpts.CacheMarks = cacheMarks
		renderOpts.CacheSystem = stampSystemCache
		renderOpts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	}
	body, err := adapter.RenderRequest(req, result.Messages, renderOpts)
	if err != nil {
		return nil, fmt.Errorf("engine: render request: %w", err)
	}
	p.Body = body
	if p.targetReductionPercent > 0 && p.ReusedFold {
		_, target, _, _ := e.preflightWindowBands(p)
		payload := e.PreflightPayloadTokens(p)
		p.Applied = payload >= target && payload < p.RawInputTokens
		if !p.Applied {
			return nil, ErrNotEligible
		}
	}
	e.observePrefix(p, prefixStagePrepare, body)
	e.observeFoldSeam(p, body)
	p.render = &preparedRender{
		messages:     cloneCoreMessages(result.Messages),
		tools:        append([]wire.ToolDef(nil), tools...),
		systemAppend: systemAppend,
		notes:        append([]string(nil), anchorNotes...),
	}
	if decisionFlow {
		noCompressionBody, renderErr := e.renderPreparedBody(p, false, "")
		if renderErr != nil {
			return nil, fmt.Errorf("engine: render no-compression body: %w", renderErr)
		}
		p.noCompressionBody = noCompressionBody
	}

	// Record this turn's local outbound estimate. It is the no-usage fallback
	// for upstreams that never report input_tokens (#728/#553); the measured
	// upstream value always wins once it exists.
	p.State.EnsureUsage().LocalEstimate = e.estimateOutboundTokens(ctx, req, measured, p.AnchoredSystem, systemAppend, tools)

	if encoded, encodeErr := session.EncodeState(p.State); encodeErr == nil {
		p.baselineStateJSON = encoded
	}
	if saveErr := e.store.Save(ctx, sessionKey, p.State, e.cfg.StoreTTL); saveErr != nil {
		return nil, fmt.Errorf("engine: save state: %w", saveErr)
	}

	// Anonymous affinity chain: recorded only after state was saved, and only
	// by a live (non-shadow) Prepare. Recording is idempotent (the store
	// replaces the session's chain), so a retried request is harmless.
	if p.Affinity != nil && !e.cfg.Shadow {
		if recordErr := e.affinity.Record(ctx,
			session.ChainScope{OrgID: sessionKey.OrgID, APIKeyHash: sessionKey.APIKeyHash},
			*p.Affinity,
		); recordErr != nil {
			e.observe(Event{
				Kind:       EventFailOpen,
				Protocol:   string(in.Protocol),
				Model:      req.Model,
				RequestID:  in.RequestID,
				SessionRef: sessionRef(sessionKey),
				Result:     "affinity_record",
				Error:      "store_error",
			})
		}
	}

	if err := e.appendNewMessages(ctx, sessionKey, req.Messages); err != nil {
		// The transcript is advisory; a failure must not disable compression.
		e.observe(Event{Kind: EventFailOpen, Protocol: string(in.Protocol), Model: req.Model, RequestID: in.RequestID, Result: "append_messages", Error: "store_error"})
	}

	e.observe(Event{
		Kind:                EventPrepared,
		Protocol:            string(in.Protocol),
		Model:               req.Model,
		RequestID:           in.RequestID,
		SessionRef:          sessionRef(sessionKey),
		Result:              "prepared",
		BillableInputTokens: p.BillableInputTokens,
		Rounds:              p.Rounds,
		TokenizerSource:     p.TokenSource.String(),
		TokenizerConfidence: p.TokenConfidence.String(),
		TokenizerFactor:     p.TokenFactor,
		TriggerEvaluated:    true,
		TriggerArmed:        p.Trigger.Armed,
		TriggerDecision:     triggerDecisionLabel(p.Trigger.Armed),
		TriggerReason:       triggerReason(p),
		TriggerGrowth:       trigger.GrowthTokens,
		TriggerBaseline:     trigger.BaselineTokens,
		TriggerFloor:        trigger.GrowthFloorTokens,
		TriggerPending:      trigger.PendingTokens,
		TriggerIdleRounds:   trigger.IdleRounds,
		TriggerSuppressed:   trigger.SelfHealSuppressed,
		TriggerCooldown:     trigger.CooldownTurns,
		DecisionLadder:      p.DecisionLadder,
		FoldReused:          p.ReusedFold,
		DecisionFallback:    p.DecisionFallbackUsed,
	})
	if p.ReusedFold {
		e.observe(Event{
			Kind:              EventPrepared,
			Protocol:          string(in.Protocol),
			Model:             req.Model,
			RequestID:         in.RequestID,
			SessionRef:        sessionRef(sessionKey),
			Result:            "fold_reuse",
			TriggerEvaluated:  true,
			TriggerArmed:      false,
			TriggerDecision:   "skip",
			TriggerReason:     triggerReason(p),
			TriggerGrowth:     trigger.GrowthTokens,
			TriggerBaseline:   trigger.BaselineTokens,
			TriggerFloor:      trigger.GrowthFloorTokens,
			TriggerPending:    trigger.PendingTokens,
			TriggerIdleRounds: trigger.IdleRounds,
			FoldReused:        true,
			DecisionLadder:    p.DecisionLadder,
		})
	}
	if result.Nudge != nil && result.Nudge.ShouldInject {
		e.observe(Event{
			Kind:               EventPrepared,
			Protocol:           string(in.Protocol),
			Model:              req.Model,
			RequestID:          in.RequestID,
			SessionRef:         sessionRef(sessionKey),
			Result:             "nudge",
			CompressibleRanges: len(result.Nudge.CompressibleRanges),
		})
	}
	return p, nil
}

// triggerDecisionLabel maps the armed bit to the stable observer label.
func triggerDecisionLabel(armed bool) string {
	if armed {
		return "armed"
	}
	return "skip"
}

// triggerReason reports the stable trigger reason. A cache-economics skip
// overrides the kernel reason because it is the decision that actually removed
// compression from this turn.
func triggerReason(p *Prepared) string {
	if p == nil {
		return ""
	}
	if p.Trigger.Reason != "" {
		return p.Trigger.Reason
	}
	return "not_armed"
}

// requiredFoldOutputTokens is the smallest client max_tokens that can carry one
// compress call: a full summary (MaxSummaryTokens, the same cap ApplyCompression
// rejects above) plus the tool-argument framing and thinking overhead. Zero
// means "no guard": the operator disabled it or set no summary cap.
func (e *Engine) requiredFoldOutputTokens() int64 {
	if e == nil {
		return 0
	}
	if e.cfg.MinFoldOutputTokens < 0 {
		return 0
	}
	if e.cfg.MinFoldOutputTokens > 0 {
		return e.cfg.MinFoldOutputTokens
	}
	summary := e.cfg.MaxSummaryTokens
	if summary <= 0 {
		return 0
	}
	return summary + FoldOutputOverheadTokens
}

// outputBudgetBlocksFold reports whether the client's output budget is too small
// to carry the compression tool call. surface reports whether this turn would
// otherwise advertise the compression surface; MaxTokens<=0 means the client
// omitted the field, so the upstream default governs and no gate applies.
func (e *Engine) outputBudgetBlocksFold(req *wire.Request, surface bool) bool {
	if e == nil || req == nil || !surface || req.MaxTokens <= 0 {
		return false
	}
	required := e.requiredFoldOutputTokens()
	return required > 0 && req.MaxTokens < required
}

// observeShadow records the plan shadow mode would have applied. Only counts
// and refs are emitted; no summary or prompt content leaves the process.
func (e *Engine) observeShadow(p *Prepared) {
	event := Event{
		Kind:                EventShadow,
		Protocol:            string(p.Protocol),
		Model:               p.Model,
		SessionRef:          sessionRef(p.SessionKey),
		Shadow:              true,
		Result:              "shadow",
		BillableInputTokens: p.BillableInputTokens,
		TokenizerSource:     p.TokenSource.String(),
		TokenizerConfidence: p.TokenConfidence.String(),
		TokenizerFactor:     p.TokenFactor,
	}
	if p.Nudge != nil {
		event.CompressibleRanges = len(p.Nudge.CompressibleRanges)
		var pending int64
		for _, r := range p.Nudge.CompressibleRanges {
			pending += r.Tokens
		}
		event.EstimatedSaved = pending
	}
	e.observe(event)
}

func (e *Engine) observe(event Event) {
	if e == nil || e.observer == nil {
		return
	}
	e.observer.ObserveContextCompression(event)
}

func (e *Engine) modelAllowed(model string) bool {
	if len(e.cfg.Models) == 0 {
		return true
	}
	for _, allowed := range e.cfg.Models {
		if allowed == model {
			return true
		}
	}
	return false
}

// resolveSessionKey derives the stable conversation key.
//
// Precedence:
//  1. an explicit X-Roost-Session / metadata.session_id wins verbatim
//     (existing behavior, including its model-scoped storage key);
//  2. otherwise, when session affinity is enabled, the wire-neutral message
//     prefix chain resolves the session. An adopted or freshly minted
//     affinity session uses a MODEL-INDEPENDENT storage key (Model is left
//     empty) so a model rotation cannot split the conversation;
//  3. otherwise (disabled, no user turn, malformed body, store error) the
//     legacy ResolveKey digest is used, exactly as before.
//
// The second result is the chain to record after a successful Prepare; it is
// nil on every fallback path.
func (e *Engine) resolveSessionKey(ctx context.Context, in PrepareInput, req *wire.Request) (session.Key, *affinity.Resolution) {
	header := strings.TrimSpace(in.Headers.Get(e.cfg.SessionHeader))
	if header == "" {
		header = metadataSessionID(in.Body)
	}
	hash := in.APIKeyHash
	if hash == "" && in.APIKey != "" {
		hash = session.HashAPIKey(in.APIKey)
	}
	if in.TargetReductionPercent != nil {
		hash = session.HashAPIKey(fmt.Sprintf("%s:target:%d", hash, *in.TargetReductionPercent))
	}
	legacy := func() session.Key {
		firstSystem := req.System
		firstUser := ""
		for _, m := range req.Messages {
			if strings.EqualFold(m.Role, "user") {
				firstUser = m.Text
				break
			}
		}
		return session.ResolveKey(header, in.OrgID, hash, req.Model, firstSystem, firstUser)
	}
	// An explicit id is authoritative: never override it with affinity.
	if header != "" || e.affinity == nil {
		return legacy(), nil
	}

	messages, err := affinity.ExtractMessages(in.Protocol, in.Body)
	if err != nil {
		return legacy(), nil
	}
	turns := affinity.ProjectMessages(messages)
	resolution, ok, err := e.affinity.Resolve(ctx,
		session.ChainScope{OrgID: in.OrgID, APIKeyHash: hash}, turns)
	if err != nil || !ok {
		return legacy(), nil
	}
	return session.Key{
		OrgID:      in.OrgID,
		APIKeyHash: hash,
		// Model deliberately empty: the affinity identity is content-only, and
		// a model change must not move the session to a different state row.
		SessionID: resolution.SessionID,
	}, &resolution
}

// canarySelected implements the deterministic percentage rollout. The bucket is
// derived from the tenant-scoped storage key, so different tenants are
// independent and a session never flips between modes.
func canarySelected(key session.Key, pct int) bool {
	// 0% selects nobody, 100% selects every session. The bucket is derived from
	// the tenant-scoped storage key, so a session never flips between modes.
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	sum := sha256.Sum256([]byte(key.StorageKey()))
	bucket := binary.BigEndian.Uint64(sum[:8]) % 100
	return int(bucket) < pct
}

// metadataSessionID extracts metadata.session_id / metadata.sessionId from a
// JSON request body. It accepts all three protocols; malformed bodies yield "".
func metadataSessionID(body []byte) string {
	var envelope struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	for _, key := range []string{"session_id", "sessionId", "session"} {
		if value, ok := envelope.Metadata[key]; ok {
			if text, ok := value.(string); ok {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

// countRequestTokens counts the client's original request: messages, system
// prompt and tool definitions. This is the billable view in mode "original".
//
// Structural overhead and the calibration factor come from the tokenizer's
// CountMessages result and are applied once, to the transcript only; the system
// prompt and tool definitions are extra text and are counted with CountText, so
// the request/message overhead is never double-counted. The reported confidence
// is the minimum across the counted components and the reported factor is the
// one applied to the transcript (the dominant term).
func (e *Engine) countRequestTokens(ctx context.Context, req *wire.Request) (tokenize.CountResult, error) {
	result, err := e.tokenizer.CountMessages(ctx, req.Model, req.Messages)
	if err != nil {
		return tokenize.CountResult{}, err
	}
	result = normalizedCount(result)
	if req.System != "" {
		system, err := e.tokenizer.CountText(ctx, req.Model, req.System)
		if err != nil {
			return tokenize.CountResult{}, err
		}
		result = mergeTokenCounts(result, normalizedCount(system))
	}
	if len(req.Tools) > 0 {
		raw, err := json.Marshal(req.Tools)
		if err != nil {
			return tokenize.CountResult{}, err
		}
		tools, err := e.tokenizer.CountText(ctx, req.Model, string(raw))
		if err != nil {
			return tokenize.CountResult{}, err
		}
		result = mergeTokenCounts(result, normalizedCount(tools))
	}
	return result, nil
}

// normalizedCount sanitises a tokenizer result so internal accounting never
// carries negative tokens or an invalid provenance.
func rawTokens(result tokenize.CountResult) int64 {
	if result.RawTokens > 0 {
		return result.RawTokens
	}
	return result.Tokens
}

func normalizedCount(result tokenize.CountResult) tokenize.CountResult {
	if result.Tokens < 0 {
		result.Tokens = 0
	}
	if !result.Confidence.Valid() {
		result.Confidence = tokenize.ConfidenceUnknown
	}
	if !result.Source.Valid() {
		result.Source = tokenize.SourceFallback
	}
	if result.Factor <= 0 || math.IsNaN(result.Factor) || math.IsInf(result.Factor, 0) {
		result.Factor = 1
	}
	return result
}

// mergeTokenCounts adds the token count of an additional component and keeps the
// weakest confidence. The factor is left untouched: both components were already
// scaled by the tokenizer, so re-applying it would double-count the correction.
func mergeTokenCounts(base, next tokenize.CountResult) tokenize.CountResult {
	if next.Tokens > 0 {
		if base.Tokens > math.MaxInt64-next.Tokens {
			base.Tokens = math.MaxInt64
		} else {
			base.Tokens += next.Tokens
		}
	}
	if next.Confidence < base.Confidence {
		base.Confidence = next.Confidence
	}
	if next.Source != "" && next.Source != tokenize.SourceFallback && base.Source == tokenize.SourceFallback {
		base.Source = next.Source
	}
	return base
}

// injectCompressionTools returns the compression tools that do not collide with
// a client-declared tool, plus the interception set. A collision keeps the
// client's tool semantics; the colliding compression capability is simply not
// offered.
func injectCompressionTools(clientTools []wire.ToolDef) ([]wire.ToolDef, map[string]bool) {
	existing := make(map[string]bool, len(clientTools))
	for _, tool := range clientTools {
		existing[tool.Name] = true
	}
	injected := make(map[string]bool, 4)
	defs := make([]wire.ToolDef, 0, 4)
	for _, def := range wire.CompressionToolDefs() {
		if existing[def.Name] {
			continue
		}
		injected[def.Name] = true
		defs = append(defs, def)
	}
	return defs, injected
}

// appendNewMessages appends transcript messages not already stored. MessageKey
// is content-derived and stable, so a client resending its full history does
// not grow the store every turn.
func (e *Engine) appendNewMessages(ctx context.Context, key session.Key, messages []core.Message) error {
	existing, err := e.store.LoadMessages(ctx, key)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(existing)+len(messages))
	for _, m := range existing {
		seen[core.MessageKey(m)] = true
	}
	fresh := make([]core.Message, 0, len(messages))
	for _, m := range messages {
		k := core.MessageKey(m)
		if seen[k] {
			continue
		}
		seen[k] = true
		fresh = append(fresh, m)
	}
	if len(fresh) == 0 {
		return nil
	}
	return e.store.AppendMessages(ctx, key, fresh)
}

// saveState persists a state snapshot under the per-session lock.
func (e *Engine) saveState(ctx context.Context, p *Prepared) error {
	unlock, err := e.store.Lock(ctx, p.SessionKey, e.cfg.StoreTTL)
	if err != nil {
		return err
	}
	defer unlock()
	err = e.store.Save(ctx, p.SessionKey, p.State, e.cfg.StoreTTL)
	debugState("tool.save", p.SessionKey, p.State)
	return err
}

// sessionRef is a short non-reversible identifier for logs.
// debugState prints content-free session/lineage state when
// CONTEXT_DEBUG_STATE is set. It exists to diagnose the live stateless-resend
// path without logging prompts, summaries, or key material.
func debugState(stage string, key session.Key, state core.State) {
	if os.Getenv("CONTEXT_DEBUG_STATE") == "" {
		return
	}
	defer func() { _ = recover() }()
	usageIn := int64(0)
	if state.Usage != nil {
		usageIn = state.Usage.InputTokens
	}
	active := 0
	for i := range state.Blocks {
		if state.Blocks[i].Active {
			active++
		}
	}
	ref := ""
	func() {
		defer func() { _ = recover() }()
		ref = sessionRef(key)
	}()
	fmt.Fprintf(os.Stderr, "ctxdbg %s key=%s blocks=%d active=%d transcript=%d rows=%d usage_in=%d\n",
		stage, ref, len(state.Blocks), active, len(state.Transcript.Messages), state.Transcript.Rows, usageIn)
}

func debugInjected(key session.Key, tools []wire.ToolDef, injected map[string]bool) {
	if os.Getenv("CONTEXT_DEBUG_STATE") == "" {
		return
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	fmt.Fprintf(os.Stderr, "ctxdbg injected key=%s tools=%v injected=%d\n", sessionRef(key), names, len(injected))
}

func debugNudge(key session.Key, decisionTokens int64, before core.State, result core.ProcessResult, cfg core.Config) {
	if os.Getenv("CONTEXT_DEBUG_STATE") == "" {
		return
	}
	defer func() { _ = recover() }()
	ranges := 0
	rangeTokens := int64(0)
	should := false
	if result.Nudge != nil {
		should = result.Nudge.ShouldInject
		ranges = len(result.Nudge.CompressibleRanges)
		for _, r := range result.Nudge.CompressibleRanges {
			rangeTokens += r.Tokens
		}
	}
	fmt.Fprintf(os.Stderr, "ctxdbg nudge key=%s decision=%d baseline=%d last_comp=%d window=%d fill=%.2f growth=%d should=%v ranges=%d range_tokens=%d\n",
		sessionRef(key), decisionTokens, before.Nudge.BaselineTokens, before.Nudge.LastCompressionTokens, cfg.ContextWindow, cfg.FillFloorPct, cfg.GrowthFloorTokens, should, ranges, rangeTokens)
}

func sessionRef(key session.Key) string {
	sum := sha256.Sum256([]byte(key.StorageKey()))
	return hex.EncodeToString(sum[:8])
}

func cloneCoreMessages(in []core.Message) []core.Message {
	out := make([]core.Message, len(in))
	for i, m := range in {
		out[i] = m
		if m.Meta != nil {
			out[i].Meta = make(map[string]string, len(m.Meta))
			for k, v := range m.Meta {
				out[i].Meta[k] = v
			}
		}
	}
	return out
}
