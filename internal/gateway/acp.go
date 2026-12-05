package gateway

// This file wires the relay-side billion-context (acp) adapter into the shared
// request pipeline. It is deliberately fail-open: any load, acquire or
// transform failure forwards the client's original body and skips the legacy
// context-compression lanes for that turn, so enabling acp can never reject a
// request that the original path would have served.
//
// State is keyed by (authenticated org, explicit session header). A blank
// header is a pass-through: the gateway never derives a session from request
// content, because two unrelated conversations must not share compression
// state. Turns for one key are serialized with an in-process per-key lease so
// two concurrent requests cannot last-write-wins each other's state.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

const (
	// acpDefaultContextLimit mirrors acp.DefaultRelayModelContextLimit. The
	// gateway uses it only when neither config_overrides.model_context_limit nor
	// models[].context_window is set.
	acpDefaultContextLimit = acp.DefaultRelayModelContextLimit
	// acpSaveTimeout bounds one state save. The save is detached from the
	// request context: the upstream already succeeded, and a client disconnect
	// must not leave the state unwritten.
	acpSaveTimeout = 5 * time.Second
)

// acpRuntime is the process-wide ACP wiring built once by NewHandler.
type acpRuntime struct {
	cfg   config.ACPConfig
	store acpstore.Store
	locks *acpSessionLocks
}

func newACPRuntime(cfg config.ACPConfig, store acpstore.Store) (*acpRuntime, error) {
	if store == nil {
		if cfg.Store == config.StorageBackendPostgres {
			return nil, errors.New("gateway: acp.store=postgres requires an injected acpstore.Store")
		}
		store = acpstore.NewMemoryStore()
	}
	return &acpRuntime{cfg: cfg, store: store, locks: newACPSessionLocks()}, nil
}

// acpTurn is one in-flight session turn. The per-key lease is held from Load
// through the post-upstream Save; release is idempotent so every early return
// path can defer it.
type acpTurn struct {
	key       acpstore.SessionKey
	protocol  acp.RelayProtocol
	requestID string
	model     string
	shadow    bool
	applied   bool
	original  []byte
	// toolBody is the undecorated request body the kernel tool calls execute
	// against: the host's original messages, before nudge/tool decoration and
	// before the kernel rendered tags, summaries or clipped text into the wire
	// body. This mirrors the upstream proxy (compressMessages =
	// originalMessages); decoding the rendered body instead would re-derive
	// content-addressed ids and strand the refs the model was told to use.
	toolBody []byte
	body     []byte
	// injectedTools is the set of ACP tool names the relay actually added to
	// the wire. A name the client already declared is skipped (client tool
	// wins the collision) and must never be treated as gateway-owned.
	injectedTools map[string]bool
	// inbound is this turn's decoded client messages, captured for the
	// transcript append after the upstream accepts the turn.
	inbound []acp.CoreMessage
	// folds counts successful model-decided compressions in this request;
	// maxFolds caps them. failedFolds memoizes rejected compress arguments so
	// an identical retry is answered without re-executing (and without
	// mutating state) instead of burning another upstream round.
	folds       int
	maxFolds    int
	failedFolds map[string][]byte
	// reservedInputBasis is the largest input-token count the reservation was
	// sized for (base estimate + one round of tool headroom). A follow-up body
	// beyond it degrades to a final round.
	reservedInputBasis int64
	// pendingFolds are fold events produced by this request, credited to the
	// cache report's next sample. refreshBefore/After are the refresh pass's
	// token counts (view before/after the fold), used to size the event.
	pendingFolds  []acp.FoldEvent
	refreshBefore int
	refreshAfter  int
	state         *acp.CompressionState
	metadata      acp.RelayMetadata
	version       int64
	toolsOn       bool
	config        acp.Config
	compacted     []byte
	lock          func()
	released      bool
	releaseMux    sync.Mutex
}

// recordStore is the fenced session store. A plain Store is not used for
// active writes: an unversioned overwrite would drop another replica's turn.
type recordStore interface {
	acpstore.Store
	LoadRecord(ctx context.Context, key acpstore.SessionKey) (acpstore.StateRecord, bool, error)
	SaveRecord(ctx context.Context, key acpstore.SessionKey, record acpstore.StateRecord, ttl time.Duration) (acpstore.StateRecord, error)
}

// canFold reports whether the model may still call compress in this request.
// The first fold is always allowed (the tool surface is advertised from the
// first round); maxFolds caps the total, and 0 is read as 1.
func (turn *acpTurn) canFold() bool {
	if turn == nil {
		return false
	}
	limit := turn.maxFolds
	if limit < 1 {
		limit = 1
	}
	return turn.folds < limit
}

// ownsTool reports whether the relay injected this tool name into the wire.
func (turn *acpTurn) ownsTool(name string) bool {
	if turn == nil || !turn.injectedTools[name] {
		return false
	}
	return true
}

// rememberTools records the names the relay actually injected.
func (turn *acpTurn) rememberTools(names []string) {
	if turn == nil || len(names) == 0 {
		return
	}
	if turn.injectedTools == nil {
		turn.injectedTools = map[string]bool{}
	}
	for _, name := range names {
		turn.injectedTools[name] = true
	}
}

// dropTools removes names from the owned surface (the follow-up withdrawn
// compression tools). A later call for a dropped name is client-owned.
func (turn *acpTurn) dropTools(names map[string]bool) {
	if turn == nil {
		return
	}
	for name := range names {
		delete(turn.injectedTools, name)
	}
}

func (turn *acpTurn) release() {
	if turn == nil {
		return
	}
	turn.releaseMux.Lock()
	defer turn.releaseMux.Unlock()
	if turn.released {
		return
	}
	turn.released = true
	if turn.lock != nil {
		turn.lock()
		turn.lock = nil
	}
}

// prepareACPTurn loads the session state and runs TransformRelayBody before the
// gateway's own context-compression block. A blank session header returns
// active=false and leaves the legacy path untouched (pass-through without a
// content fingerprint). Any other failure returns active=true with a nil turn:
// the caller must not run the legacy preflight/nudge lanes, otherwise one
// request could be compressed twice.
func (h *Handler) prepareACPTurn(
	ctx context.Context,
	r *http.Request,
	protocol upstream.Protocol,
	requestID string,
	req *relayRequest,
	modelCfg config.ModelConfig,
	orgID string,
	userID string,
	apiKey string,
	body []byte,
) (*acpTurn, bool) {
	runtime := h.acp
	if runtime == nil || !runtime.cfg.Enabled {
		return nil, false
	}
	relayProtocol, ok := acpRelayProtocol(protocol)
	if !ok {
		return nil, false
	}
	headerValue := strings.TrimSpace(r.Header.Get(runtime.cfg.SessionHeader))
	if headerValue == "" {
		// No explicit session: pass through untouched. There is no content
		// fingerprint fallback.
		return nil, false
	}

	key, err := acpSessionKey(orgID, userID, apiKey, headerValue)
	if err != nil {
		// Missing identity must not fall into the org-wide bucket, and it must
		// not disable the legacy compressor. The request passes through.
		h.log(observability.LevelWarn, "acp session identity rejected", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "pass_through",
			ErrorCode: "acp_identity_required", ACPProtocol: string(relayProtocol),
		})
		return nil, false
	}
	release, err := runtime.locks.acquire(ctx, key)
	if err != nil {
		h.log(observability.LevelWarn, "acp session lease unavailable", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_session_busy", ACPProtocol: string(relayProtocol),
		})
		return nil, true
	}
	turn := &acpTurn{
		key:           key,
		protocol:      relayProtocol,
		requestID:     requestID,
		model:         req.model,
		shadow:        runtime.cfg.Shadow,
		original:      body,
		lock:          release,
		maxFolds:      runtime.cfg.MaxFolds,
		failedFolds:   map[string][]byte{},
		injectedTools: map[string]bool{},
	}

	records, ok := runtime.store.(recordStore)
	if !ok {
		h.log(observability.LevelWarn, "acp store has no version fence", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_store_unversioned", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}
	loaded, found, err := records.LoadRecord(ctx, key)
	if err != nil {
		h.log(observability.LevelWarn, "acp state load failed", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_store_load_failed", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}
	state := loaded.State
	version := loaded.Version
	if !found {
		state = *acp.CreateInitialState()
		version = 0
	}
	turn.version = version

	parsed, ok := acp.ParseWireJSON(string(body))
	if !ok {
		h.log(observability.LevelWarn, "acp body rejected", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_invalid_body", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}
	kernelConfig := acp.DefaultConfig(acpContextLimit(modelCfg, runtime.cfg), acpConfigOverrides(runtime.cfg))
	turn.config = kernelConfig
	var snapshotHook func(*acp.CompressionState, []acp.CoreMessage) (acp.RelaySnapshotResult, bool)
	if inner := h.acpSnapshotHook(runtime.cfg, requestID, req.model); inner != nil {
		snapshotHook = func(current *acp.CompressionState, messages []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
			// Capture the client's own messages before the view replaces them:
			// the transcript records what the client said, not the render.
			turn.inbound = append(turn.inbound[:0], messages...)
			return inner(current, messages)
		}
	}
	result, err := acp.TransformRelayBody(ctx, relayProtocol, parsed, &state, acp.RelayAdapterOptions{
		Enabled:     true,
		Config:      kernelConfig,
		SessionID:   key.SessionID,
		UsageTokens: state.LastInputTokens,
		Reconcile:   h.acpReconcileHook(runtime.cfg, requestID, req.model),
		Snapshot:    snapshotHook,
	})
	if err != nil {
		h.log(observability.LevelWarn, "acp transform failed", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_transform_failed", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}

	turn.state = result.State
	turn.metadata = result.Metadata
	turn.applied = result.Metadata.Applied
	turn.body = body
	if result.Metadata.Applied {
		if transformed := []byte(result.BodyJSON()); len(transformed) > 0 {
			turn.body = transformed
		}
	}
	// Freeze the UNDECORATED request body for kernel tool execution, mirroring
	// the upstream proxy (compressMessages = originalMessages). Executing on
	// the transformed body would re-derive content-addressed ids from rendered
	// tags, clipped text or summaries, so a range endpoint that the kernel
	// rewrote no longer anchors. The nudge and tool definitions below only ever
	// change the wire body.
	turn.toolBody = body
	// Ordering is deliberate: transform, then nudge injection, then compression
	// tool definitions. The nudge names the kernel's refs and asks for a
	// `compress` call, so the tool surface must be computed from the final
	// body, and the injected note must be present when the model reads it.
	// Shadow turns never inject: they only report the would-be nudge.
	if !turn.shadow && turn.metadata.NudgeText != "" {
		injected, ok, injectErr := injectACPNudge(turn.protocol, turn.body, turn.metadata.NudgeText)
		switch {
		case injectErr != nil:
			// Fail open: keep the transformed body and still advertise the
			// tools below, so the model can call compress if it chooses.
			h.log(observability.LevelWarn, "acp nudge injection failed", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open",
				ErrorCode: "acp_nudge_inject_failed", ACPProtocol: string(relayProtocol),
				ACPNudgeReason: turn.metadata.NudgeReason,
				ACPNudgeChars:  int64(len(turn.metadata.NudgeText)),
			})
		case ok && len(injected) > 0:
			turn.body = injected
			h.log(observability.LevelInfo, "acp_nudge_injected", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "injected",
				ACPProtocol:    string(relayProtocol),
				ACPNudgeReason: turn.metadata.NudgeReason,
				ACPNudgeChars:  int64(len(turn.metadata.NudgeText)),
			})
		default:
			// No supported latest user message: the note has nowhere safe to
			// land. Keep the body and let the tools go out unchanged.
			h.log(observability.LevelWarn, "acp nudge not injectable", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open",
				ErrorCode: "acp_nudge_no_user_message", ACPProtocol: string(relayProtocol),
				ACPNudgeReason: turn.metadata.NudgeReason,
				ACPNudgeChars:  int64(len(turn.metadata.NudgeText)),
			})
		}
	}
	// Advertise the compression surface only when the kernel armed the nudge.
	// Upstream keeps a no-growth turn fold-free so the cached prefix survives
	// (a tool that is always present invites proactive folds every turn and
	// re-pays the whole prefix each time). A session with an active fold still
	// renders it; the model just gets no new folding surface this turn.
	if !turn.shadow && turn.metadata.Nudge {
		acpDefs := append(wire.CompressionToolDefs(), acpCacheToolDef())
		injected, names, injectErr := tools.InjectTools(turn.body, engineProtocol(protocol), acpDefs)
		if injectErr != nil {
			h.log(observability.LevelWarn, "acp tool injection failed", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open",
				ErrorCode: "acp_tool_inject_failed", ACPProtocol: string(relayProtocol),
			})
		} else if len(names) > 0 {
			turn.body = injected
			turn.toolsOn = true
			turn.rememberTools(names)
		}
	}
	h.logACPTurn(turn)
	return turn, true
}

// injectACPNudge prepends the rendered nudge to the latest user message using
// the same prefix-preserving helpers as causal-memory injection. Only the last
// user message is rewritten: system/tools and every earlier message stay
// byte-identical, so the provider cache prefix is preserved. ok=false means the
// body has no supported latest user message and the caller must forward it
// unchanged.
func injectACPNudge(protocol acp.RelayProtocol, body []byte, note string) ([]byte, bool, error) {
	if note == "" || len(body) == 0 {
		return body, false, nil
	}
	var (
		injected []byte
		ok       bool
		err      error
	)
	switch protocol {
	case acp.RelayProtocolResponses:
		injected, ok, err = appendTrailingResponsesNote(body, note)
	case acp.RelayProtocolAnthropic, acp.RelayProtocolOpenAI:
		injected, ok, err = appendTrailingUserNote(body, note, "text")
	case acp.RelayProtocolGoogle:
		// Google's conversation container is "contents", not "messages"; the
		// gateway never routes a google body today, but the adapter supports
		// it, so an unsupported shape degrades to a fail-open no-op instead of
		// a panic.
		return body, false, nil
	}
	if err != nil || !ok || len(injected) == 0 {
		return body, ok, err
	}
	return injected, true, nil
}

// logACPTurn emits the content-free per-turn record. Shadow turns log the
// would-be body hash and byte delta while forwarding the original body; active
// turns log the same fields for the body that is actually forwarded.
func (h *Handler) logACPTurn(turn *acpTurn) {
	if turn == nil {
		return
	}
	fields := observability.Fields{
		RequestID:           turn.requestID,
		Model:               turn.model,
		Status:              "shadow",
		ACPProtocol:         string(turn.protocol),
		ACPShadow:           turn.shadow,
		ACPApplied:          turn.applied,
		ACPTokensBefore:     int64(turn.metadata.TokensBefore),
		ACPTokensAfter:      int64(turn.metadata.TokensAfter),
		ACPTokensSaved:      int64(turn.metadata.TokensSaved),
		ACPNudge:            turn.metadata.Nudge,
		ACPReconcileKind:    turn.metadata.ReconcileKind,
		ACPSnapshotRendered: turn.metadata.SnapshotRendered,
		ACPSnapshotReason:   turn.metadata.SnapshotReason,
		ACPTokenSource:      turn.metadata.TokenCountSource,
		ACPBodyHash:         acpBodyHash(turn.body),
		ACPDiffBytes:        int64(len(turn.body) - len(turn.original)),
	}
	if turn.shadow {
		h.log(observability.LevelInfo, "acp_shadow", fields)
		return
	}
	fields.Status = "active"
	h.log(observability.LevelInfo, "acp_active", fields)
}

// finishACPTurn persists the kernel state after the upstream accepted the
// request. Shadow turns never persist: their body was not forwarded, so the
// next real turn must not resume from state the client never saw. A save
// failure is logged and otherwise ignored (fail-open).
func (h *Handler) finishACPTurn(turn *acpTurn, loop loopResult) {
	if turn == nil {
		return
	}
	defer turn.release()
	if turn.shadow || turn.state == nil {
		return
	}
	if !acpPersistAllowed(loop) {
		h.log(observability.LevelInfo, "acp state not saved", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, Status: "skipped",
			ErrorCode: "acp_persist_skipped", ACPProtocol: string(turn.protocol),
			ACPVersion: turn.version,
		})
		return
	}
	records, ok := h.acp.store.(recordStore)
	if !ok {
		h.log(observability.LevelWarn, "acp state save skipped", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, Status: "fail_open",
			ErrorCode: "acp_store_unversioned", ACPProtocol: string(turn.protocol),
		})
		return
	}
	if tokens := acceptedInputTokens(loop); tokens > 0 {
		turn.state.LastInputTokens = tokens
	}
	h.recordACPCacheSample(turn, loop)
	h.logACPCacheEconomics(turn, loop)
	if len(turn.inbound) > 0 && acpSnapshotMode(h.acp.cfg) != "off" {
		turn.state = acpAppendTranscript(turn.state, turn.inbound)
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpSaveTimeout)
	defer cancel()
	saved, err := records.SaveRecord(ctx, turn.key, acpstore.StateRecord{State: *turn.state, Version: turn.version}, h.acp.cfg.TTL)
	if err != nil {
		code := "acp_store_save_failed"
		if errors.Is(err, acpstore.ErrVersionConflict) {
			code = "acp_version_conflict"
		}
		if errors.Is(err, acpstore.ErrStateTooLarge) {
			code = "acp_state_too_large"
		}
		h.log(observability.LevelWarn, "acp state save failed", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, Status: "fail_open",
			ErrorCode: code, ACPProtocol: string(turn.protocol), ACPVersion: turn.version,
		})
		return
	}
	turn.version = saved.Version
	h.log(observability.LevelDebug, "acp state saved", observability.Fields{
		RequestID: turn.requestID, Model: turn.model, Status: "saved",
		ACPProtocol: string(turn.protocol),
	})
}

// acpPersistAllowed is true only after a completed upstream attempt. A stream
// that opened and then failed does not commit compression state.
func acpPersistAllowed(loop loopResult) bool {
	if loop.Success == nil {
		return false
	}
	if loop.Stream != nil && !loop.Stream.SawDone {
		return false
	}
	return true
}

// acpSessionKey binds state to the authenticated console user. When the
// platform has no user id, the key is a one-way fingerprint of the presented
// API key so two keys in the same org do not share a session. The fingerprint
// is not the key and must not be logged. An empty key is rejected.
func acpSessionKey(orgID, userID, apiKey, headerValue string) (acpstore.SessionKey, error) {
	user := strings.TrimSpace(userID)
	if user == "" {
		fingerprint, err := acpKeyFingerprint(apiKey)
		if err != nil {
			return acpstore.SessionKey{}, err
		}
		user = "key:" + fingerprint
	}
	return acpstore.KeyFromHeader(orgID, user, headerValue)
}

func (h *Handler) executeACPTool(ctx context.Context, turn *acpTurn, call wire.ToolCall) []byte {
	if turn == nil || turn.state == nil {
		return tools.ErrorContent(call.Name, tools.ErrorCodeProviderError, "acp session is not active")
	}
	if call.Name == acpCacheToolName {
		return h.executeACPCacheTool(ctx, turn)
	}
	// A rejected compress is memoized by (name, arguments): an identical retry
	// cannot succeed, so answering it from the cache avoids another upstream
	// round, another state clone and another chance to burn the fold budget.
	if call.Name == acp.CompressToolName {
		if cached, ok := turn.failedFolds[call.Name+"|"+call.Arguments]; ok {
			return cached
		}
	}
	execBody := turn.toolBody
	if len(execBody) == 0 {
		execBody = turn.body
	}
	parsed, ok := acp.ParseWireJSON(string(execBody))
	if !ok {
		return tools.ErrorContent(call.Name, tools.ErrorCodeInvalidArguments, "request body is not JSON")
	}
	started := time.Now()
	outcome, err := acp.ExecuteRelayTool(turn.protocol, parsed, turn.state, turn.config, call.Name, call.ID, []byte(call.Arguments))
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		h.log(observability.LevelWarn, "acp tool failed", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, ToolName: call.Name,
			Status: "fail_open", ErrorCode: "acp_tool_failed", LatencyMS: elapsed,
			ACPProtocol: string(turn.protocol),
		})
		return tools.ErrorContent(call.Name, "acp_tool_failed", "acp tool failed")
	}
	if !outcome.OK {
		h.log(observability.LevelInfo, "acp tool rejected", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, ToolName: call.Name,
			Status: "rejected", ErrorCode: outcome.ErrorCode, LatencyMS: elapsed,
			ACPProtocol: string(turn.protocol), ACPDecision: outcome.ErrorCode,
		})
		message := "acp tool rejected"
		if outcome.Detail != "" {
			message = outcome.Detail
		}
		rejected := tools.ErrorContent(call.Name, outcome.ErrorCode, message)
		if call.Name == acp.CompressToolName {
			if turn.failedFolds == nil {
				turn.failedFolds = map[string][]byte{}
			}
			turn.failedFolds[call.Name+"|"+call.Arguments] = rejected
		}
		return rejected
	}
	if outcome.State != nil {
		turn.state = outcome.State
	}
	if outcome.Body != nil {
		turn.folds++
		// Round-2+ must be built from the REFRESHED view, not from the raw
		// apply output: re-run transform → reconcile → snapshot → process on the
		// still-undecorated client body with the post-fold state, then append
		// the tool exchange. That keeps round-1/round-2 message shapes and the
		// cached byte prefix consistent (upstream refreshFolded).
		if refreshed, ok := h.refreshACPFolded(ctx, turn); ok {
			turn.compacted = refreshed
		} else if encoded := acp.StringifyWireJSON(outcome.Body); encoded != "" {
			turn.compacted = []byte(encoded)
		}
		if len(turn.compacted) > 0 {
			// Cache ledger: sigma is the summary the model wrote (char/4 is the
			// same estimate the kernel uses), and S is the view the fold removed
			// plus that summary. The refresh pass measured both sides.
			sigma := outcome.SummaryChars / 4
			if sigma < 0 {
				sigma = 0
			}
			net := turn.refreshBefore - turn.refreshAfter
			if net < 0 {
				net = 0
			}
			// The cache report locates the combined rewrite's divergence point
			// from FirstFoldStartTokens, falling back to ViewAfter. Leaving both
			// nil made bestX collapse to 0, so every subsequent prefix miss was
			// attributed to compression repayment and TTLRepay stayed 0 forever.
			// The refresh pass measures the view on both sides, which is the
			// documented fallback, so record them.
			viewBefore := turn.refreshBefore
			viewAfter := turn.refreshAfter
			event := acp.FoldEvent{
				At:               time.Now().UnixMilli(),
				TokensCompressed: net + sigma,
				SummaryTokens:    &sigma,
				ViewBefore:       &viewBefore,
				ViewAfter:        &viewAfter,
			}
			turn.pendingFolds = append(turn.pendingFolds, event)
			turn.body = turn.compacted
			// toolBody intentionally stays the original request body: kernel
			// tools must keep resolving refs against the host's messages.
		}
	}
	h.log(observability.LevelInfo, "acp tool applied", observability.Fields{
		RequestID: turn.requestID, Model: turn.model, ToolName: call.Name,
		Status: "ok", LatencyMS: elapsed, ToolCalls: int64(outcome.Blocks),
		ACPProtocol: string(turn.protocol), ACPVersion: turn.version,
		ACPDecision: "applied", ACPTokensSaved: int64(outcome.SummaryChars),
	})
	if outcome.ModelText == "" {
		return tools.ErrorContent(call.Name, tools.ErrorCodeProviderError, "acp tool produced no result")
	}
	return []byte(outcome.ModelText)
}

// acpEngineProtocol maps the relay dialect onto the wire codec protocol.
func acpEngineProtocol(protocol acp.RelayProtocol) (wire.Protocol, bool) {
	switch protocol {
	case acp.RelayProtocolOpenAI:
		return wire.ProtocolOpenAIChat, true
	case acp.RelayProtocolAnthropic:
		return wire.ProtocolAnthropic, true
	case acp.RelayProtocolResponses:
		return wire.ProtocolOpenAIResponses, true
	}
	return "", false
}

// refreshACPFolded rebuilds the follow-up body from the server view after a
// successful fold. It re-runs the same pipeline the next client turn would run
// (transform → reconcile → snapshot → process) against the undecorated request
// body and the post-fold state, so round-2+ renders the folded view with stable
// ids and byte-prefix, instead of forwarding the raw apply output.
func (h *Handler) refreshACPFolded(ctx context.Context, turn *acpTurn) ([]byte, bool) {
	if turn == nil || turn.state == nil || len(turn.original) == 0 || h.acp == nil {
		return nil, false
	}
	parsed, ok := acp.ParseWireJSON(string(turn.original))
	if !ok {
		return nil, false
	}
	snapshotHook := h.acpSnapshotHookQuiet(h.acp.cfg)
	res, err := acp.TransformRelayBody(ctx, turn.protocol, parsed, turn.state, acp.RelayAdapterOptions{
		Enabled:     true,
		Config:      turn.config,
		SessionID:   turn.key.SessionID,
		UsageTokens: turn.state.LastInputTokens,
		Reconcile:   h.acpReconcileHook(h.acp.cfg, turn.requestID, turn.model),
		Snapshot:    snapshotHook,
	})
	if err != nil {
		h.log(observability.LevelWarn, "acp fold refresh failed", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, Status: "fail_open",
			ErrorCode: "acp_fold_refresh_failed", ACPProtocol: string(turn.protocol),
		})
		return nil, false
	}
	body := res.BodyJSON()
	if len(body) == 0 {
		return nil, false
	}
	// The refreshed body is built from the undecorated client request, so the
	// compression tools the round-2 model needs are re-injected here; the tool
	// loop strips them again when the fold budget is spent.
	if engineProtocol, ok := acpEngineProtocol(turn.protocol); ok {
		refreshDefs := append(wire.CompressionToolDefs(), acpCacheToolDef())
		if injected, names, injectErr := tools.InjectTools([]byte(body), engineProtocol, refreshDefs); injectErr == nil && len(names) > 0 {
			body = string(injected)
			turn.rememberTools(names)
		}
	}
	turn.refreshBefore = res.Metadata.TokensBefore
	turn.refreshAfter = res.Metadata.TokensAfter
	h.log(observability.LevelInfo, "acp fold refreshed", observability.Fields{
		RequestID: turn.requestID, Model: turn.model, Status: "refreshed",
		ACPProtocol:     string(turn.protocol),
		ACPTokensBefore: int64(res.Metadata.TokensBefore),
		ACPTokensAfter:  int64(res.Metadata.TokensAfter),
	})
	return []byte(body), true
}

// acceptedUsage returns the provider-reported input and cached token counts of
// the accepted response.
func acceptedUsage(loop loopResult) (input, cached int64, ok bool) {
	if loop.Success != nil && loop.Success.UsagePresent {
		return int64(loop.Success.Usage.Input), int64(loop.Success.Usage.CacheRead), true
	}
	if loop.Stream != nil && loop.Stream.UsagePresent {
		return int64(loop.Stream.Usage.Input), int64(loop.Stream.Usage.CacheRead), true
	}
	return 0, 0, false
}

// recordACPCacheSample appends one usage sample and the fold events produced by
// this request to the session ledger, and logs the upstream-format line the
// cache report is built from:
//
//	[acp-usage] round N input=X cached=Y (cache hit Z%)
//
// with the miss decomposed into new content / compress re-pay / TTL-or-rewrite,
// exactly like the upstream cache ledger (#800). Both ledgers are bounded so
// the ACP state stays under the store cap.
func (h *Handler) recordACPCacheSample(turn *acpTurn, loop loopResult) {
	if turn == nil || turn.state == nil {
		return
	}
	input, cached, ok := acceptedUsage(loop)
	if !ok || input <= 0 {
		return
	}
	if cached > input {
		cached = input
	}
	state := turn.state

	// Record this request's fold events first, then claim every fold that is
	// still inside its claim window. Upstream keeps a fold pending until a warm
	// sample (>= FoldClaimWarmHitPct) proves the prefix re-cached, so the fold
	// round and the following cold warm-up round both attribute their re-read
	// to the fold instead of the TTL/unknown bucket (#2929).
	beforeTrim := len(state.FoldEvents)
	state.FoldEvents = appendBoundedFolds(state.FoldEvents, turn.pendingFolds, acpCacheLedgerLimit)
	if dropped := beforeTrim + len(turn.pendingFolds) - len(state.FoldEvents); dropped > 0 {
		if state.CacheFoldPending >= dropped {
			state.CacheFoldPending -= dropped
		} else {
			state.CacheFoldPending = 0
		}
	}
	if state.CacheFoldPending > len(state.FoldEvents) {
		state.CacheFoldPending = len(state.FoldEvents)
	}
	pending := append([]acp.FoldEvent(nil), state.FoldEvents[state.CacheFoldPending:]...)

	sample := acp.CacheSample{At: time.Now().UnixMilli(), Input: int(input), Cached: int(cached)}
	var prev *acp.CacheSample
	if n := len(state.CacheSamples); n > 0 {
		prev = &state.CacheSamples[n-1]
	}
	decomposition := acp.DecomposeSample(prev, sample, pending)
	hit := float64(cached) / float64(input) * 100
	if hit >= acp.FoldClaimWarmHitPct {
		// Warm again: the re-cache is proven, so no later sample may claim
		// these folds.
		state.CacheFoldPending = len(state.FoldEvents)
	}

	round := len(state.CacheSamples) + 1
	h.log(observability.LevelInfo, "acp usage", observability.Fields{
		RequestID:          turn.requestID,
		Model:              turn.model,
		Status:             "usage",
		ACPCacheRound:      int64(round),
		ACPInputTokens:     input,
		ACPCachedTokens:    cached,
		ACPCacheHitPercent: hit,
		ACPNewContent:      int64(decomposition.NewContent),
		ACPCompressRepay:   int64(decomposition.CompRepay),
		ACPTTLRepay:        int64(decomposition.TTLRepay),
		ACPFoldsCredited:   int64(len(pending)),
	})
	state.CacheSamples = appendBoundedSamples(state.CacheSamples, sample, acpCacheLedgerLimit)
	turn.pendingFolds = nil
}

const acpCacheLedgerLimit = 64

func appendBoundedSamples(list []acp.CacheSample, sample acp.CacheSample, limit int) []acp.CacheSample {
	list = append(list, sample)
	if len(list) > limit {
		list = append([]acp.CacheSample(nil), list[len(list)-limit:]...)
	}
	return list
}

func appendBoundedFolds(list []acp.FoldEvent, events []acp.FoldEvent, limit int) []acp.FoldEvent {
	if len(events) == 0 {
		return list
	}
	list = append(list, events...)
	if len(list) > limit {
		list = append([]acp.FoldEvent(nil), list[len(list)-limit:]...)
	}
	return list
}

// acceptedInputTokens returns the usage-grade input token count of the accepted
// upstream response, or 0 when the provider did not report usage.
func acceptedInputTokens(loop loopResult) int64 {
	if loop.Success != nil && loop.Success.UsagePresent && loop.Success.Usage.Input > 0 {
		return int64(loop.Success.Usage.Input)
	}
	if loop.Stream != nil && loop.Stream.UsagePresent && loop.Stream.Usage.Input > 0 {
		return int64(loop.Stream.Usage.Input)
	}
	return 0
}

func acpKeyFingerprint(apiKey string) (string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return "", fmt.Errorf("%w: empty api key", acpstore.ErrInvalidKey)
	}
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:16]), nil
}

func acpRelayProtocol(protocol upstream.Protocol) (acp.RelayProtocol, bool) {
	switch protocol {
	case upstream.ProtocolChat:
		return acp.RelayProtocolOpenAI, true
	case upstream.ProtocolMessages:
		return acp.RelayProtocolAnthropic, true
	case upstream.ProtocolResponses:
		return acp.RelayProtocolResponses, true
	}
	return "", false
}

func acpContextLimit(modelCfg config.ModelConfig, cfg config.ACPConfig) int {
	if cfg.ConfigOverrides.ModelContextLimit != nil {
		return *cfg.ConfigOverrides.ModelContextLimit
	}
	if modelCfg.ContextWindow > 0 {
		return int(modelCfg.ContextWindow)
	}
	return acpDefaultContextLimit
}

// acpConfigOverrides maps the validated YAML subset onto acp.ConfigOverrides.
// Nil fields mean "keep acp.DefaultConfig".
func acpConfigOverrides(cfg config.ACPConfig) acp.ConfigOverrides {
	overrides := acp.ConfigOverrides{}
	in := cfg.ConfigOverrides
	if in.TiersEnabled != nil || in.Tier2Trigger != nil || in.Tier3Trigger != nil {
		tiers := acp.TierConfigOverrides{
			Enabled:      in.TiersEnabled,
			Tier2Trigger: in.Tier2Trigger,
			Tier3Trigger: in.Tier3Trigger,
		}
		overrides.Tiers = &tiers
	}
	overrides.PromotionThreshold = in.PromotionThreshold
	overrides.PreserveRecentMessages = in.PreserveRecentMessages
	overrides.PreserveRecentTokens = in.PreserveRecentTokens
	overrides.ModelContextLimit = in.ModelContextLimit
	return overrides
}

func acpBodyHash(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// acpSessionLocks serializes turns per SessionKey. Entries are reference
// counted and removed when the last waiter/turn leaves, so the map is bounded
// by in-flight sessions rather than by every session ever seen.
type acpSessionLocks struct {
	mu      sync.Mutex
	entries map[acpstore.SessionKey]*acpSessionLock
}

type acpSessionLock struct {
	token chan struct{}
	refs  int
}

func newACPSessionLocks() *acpSessionLocks {
	return &acpSessionLocks{entries: make(map[acpstore.SessionKey]*acpSessionLock)}
}

// acquire blocks until the key's lease is available or ctx ends. The returned
// function is idempotent-safe only when called once; acpTurn.release guards
// that.
func (locks *acpSessionLocks) acquire(ctx context.Context, key acpstore.SessionKey) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	locks.mu.Lock()
	entry := locks.entries[key]
	if entry == nil {
		entry = &acpSessionLock{token: make(chan struct{}, 1)}
		locks.entries[key] = entry
	}
	entry.refs++
	locks.mu.Unlock()

	unref := func() {
		locks.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(locks.entries, key)
		}
		locks.mu.Unlock()
	}

	select {
	case entry.token <- struct{}{}:
		return func() {
			<-entry.token
			unref()
		}, nil
	case <-ctx.Done():
		unref()
		return nil, ctx.Err()
	}
}

// Len reports the number of live lease entries. Tests only.
func (locks *acpSessionLocks) Len() int {
	locks.mu.Lock()
	defer locks.mu.Unlock()
	return len(locks.entries)
}
