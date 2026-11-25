package gateway

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// settleContext detaches settlement work from the downstream request's
// cancellation while preserving request-scoped values. The internal zero-bill
// marker rides on ctx; switching to context.Background() silently dropped it,
// so internal calls were reserved as synthetic reservations and then enqueued
// for settlement against the platform, which has no such lease.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return detachedContext(ctx, 20*time.Second)
}

func releaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return detachedContext(ctx, 10*time.Second)
}

// detachedContext detaches background billing work from the downstream
// request's cancellation while preserving request-scoped values (the internal
// zero-bill marker rides on ctx).
func detachedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// handleChat implements POST /v1/chat/completions.
func (h *Handler) handleChat(w http.ResponseWriter, r *http.Request) {
	h.handle(w, r, upstream.ProtocolChat)
}

// handleMessages implements POST /v1/messages as a native Anthropic Messages
// passthrough.
func (h *Handler) handleMessages(w http.ResponseWriter, r *http.Request) {
	h.handle(w, r, upstream.ProtocolMessages)
}

// handleResponses implements POST /v1/responses as a native OpenAI Responses
// passthrough.
func (h *Handler) handleResponses(w http.ResponseWriter, r *http.Request) {
	h.handle(w, r, upstream.ProtocolResponses)
}

// handle runs the shared auth -> reserve -> route -> forward -> settle pipeline
// for one native protocol. The client body is forwarded unchanged except for
// the chat stream_options default; only usage is parsed for billing.
func (h *Handler) handle(w http.ResponseWriter, r *http.Request, protocol upstream.Protocol) {
	requestID := id.NewRequestID()
	w.Header().Set("X-Request-Id", requestID)
	start := h.now()

	timeout := h.deps.Config.Server.RequestTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if token := h.deps.Config.Server.InternalServiceToken; token != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Roost-Internal-Token")), []byte(token)) == 1 {
		ctx = billing.WithInternal(ctx)
	}

	select {
	case h.global <- struct{}{}:
		defer func() { <-h.global }()
	case <-ctx.Done():
		writeProtocolError(w, protocol, apiError{status: http.StatusTooManyRequests, code: CodeRateLimited, message: "relay is at capacity"})
		return
	}

	raw, apiErr := readRequestBody(w, r, h.deps.Config.Server.MaxBodyBytes)
	if apiErr != nil {
		h.fail(w, protocol, requestID, *apiErr, start, "")
		return
	}
	req, upstreamBody, apiErr := parseDownstreamRequest(protocol, raw, h.deps.Config)
	if apiErr != nil {
		h.fail(w, protocol, requestID, *apiErr, start, "")
		return
	}
	if req.stream {
		if _, ok := h.deps.Upstreams.(upstream.Streamer); !ok {
			h.fail(w, protocol, requestID, apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "upstream client does not support streaming"}, start, req.model)
			return
		}
	}
	modelCfg, ok := h.deps.Config.Model(req.model)
	if !ok {
		h.fail(w, protocol, requestID, apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "model is not configured"}, start, req.model)
		return
	}
	outputCap, apiErr := h.outputCapFor(req.requestedOutputCap())
	if apiErr != nil {
		h.fail(w, protocol, requestID, *apiErr, start, req.model)
		return
	}
	inputEstimate := req.inputEstimate

	apiKey, apiErr := downstreamAPIKey(r.Header)
	if apiErr != nil {
		h.fail(w, protocol, requestID, *apiErr, start, req.model)
		return
	}
	auth, err := h.deps.Billing.Authorize(ctx, apiKey)
	if err == nil {
		req.memoryPrincipal = memoryPrincipal(auth.UserID, apiKey)
	}
	if err != nil {
		apiErr := authAPIError(err)
		h.recordRejectedAuth(context.WithoutCancel(ctx), requestID, req.model, apiErr.code)
		h.fail(w, protocol, requestID, apiErr, start, req.model)
		return
	}
	if !h.subjects.acquire(auth.SubjectRef) {
		h.fail(w, protocol, requestID, apiError{status: http.StatusTooManyRequests, code: CodeRateLimited, message: "too many in-flight requests for this subject"}, start, req.model)
		return
	}
	defer h.subjects.release(auth.SubjectRef)

	clientKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if clientKey != "" {
		if existing, found, err := h.deps.Store.FindRequestByClientKey(ctx, auth.SubjectRef, clientKey); err == nil && found {
			h.writeIdempotentReplay(w, requestID, existing)
			return
		}
	}

	now := h.now()
	record := usage.Request{
		RequestID:            requestID,
		ClientIdempotencyKey: clientKey,
		SubjectRef:           auth.SubjectRef,
		Model:                req.model,
		ConfigVersion:        h.configVersion,
		State:                usage.RequestReceived,
		Currency:             auth.Currency,
		ChargeStatus:         usage.ChargePending,
		MarginStatus:         usage.MarginIncomplete,
		CreatedAt:            now,
		UpdatedAt:            now,
		Deadline:             deadlineOf(ctx),
	}
	if err := h.deps.Store.CreateRequest(ctx, record); err != nil {
		if errors.Is(err, usage.ErrAlreadyExists) && clientKey != "" {
			if existing, found, _ := h.deps.Store.FindRequestByClientKey(ctx, auth.SubjectRef, clientKey); found {
				h.writeIdempotentReplay(w, requestID, existing)
				return
			}
		}
		h.log(observability.LevelError, "create request failed", observability.Fields{RequestID: requestID, ErrorCode: "store_error"})
		h.fail(w, protocol, requestID, apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "cannot persist request state"}, start, req.model)
		return
	}

	// clientRequestBody is the client's conversation before any relay-added
	// memory note or tool definition. It feeds the post-response memory write so
	// retrieved memory is never written back into memory (no echo).
	clientRequestBody := upstreamBody
	// Causal-memory retrieval runs after authorization/org resolution and
	// before compression and reservation. A failure is fail-open: the original
	// body is forwarded unchanged. The note is prepended to the latest user
	// message, so the system/tools cache anchor stays byte-identical.
	prefs := h.requestPreferences(ctx, auth, requestID)
	req.skipLegacyMemory = !prefs.legacyMemory
	req.personalMemory = prefs.personalMemory
	if req.personalMemory != nil {
		body, addedTokens := h.searchPersonalMemory(ctx, req, upstreamBody)
		upstreamBody = body
		inputEstimate += addedTokens
	} else if prefs.legacyMemory && h.memoryRetrieveEnabled() {
		injectedBody, memStats := h.retrieveMemory(ctx, requestID, protocol, req.model, auth.SubjectRef, memoryPrincipal(auth.UserID, apiKey), upstreamBody)
		if memStats.InjectedChars > 0 {
			upstreamBody = injectedBody
			inputEstimate += memStats.InjectedTokens
		}
	}

	// Context compression runs after authorization and before reservation. A
	// failure is fail-open: the original body is forwarded unchanged.
	originalUpstreamBody := upstreamBody
	// Roost tool definitions are injected before compression so a compression
	// follow-up round preserves them (the engine keeps the client tool list).
	// Model-decided memory tools are filtered out when the request carries no
	// explicit session header (memory.require_session=true, the default).
	sessionPresent := memorySessionPresent(r, h.memorySessionHeader())
	sessionID := strings.TrimSpace(r.Header.Get(h.memorySessionHeader()))
	if len(sessionID) > 200 {
		sessionID = sessionID[:200]
	}
	// Analytics/cache-affinity session: accepts the standard carriers coding
	// agents already send (session-id, thread-id, prompt_cache_key, Anthropic
	// metadata.user_id, ...) instead of requiring the Roost header. ACP and
	// memory keep using the explicit header above.
	analyticsSessionID, _ := deriveSessionIdentity(r, raw, h.memorySessionHeader())
	// Anonymous prefix fallback: only when no explicit/standard carrier
	// exists. It is analytics attribution only; ACP/memory precedence and the
	// compression session key are untouched. The resolver is process-local and
	// LRU-bounded.
	if analyticsSessionID == "" && h.cacheResolver != nil && h.deps.Config.CacheIdentity.AnonymousSession {
		analyticsSessionID = h.anonymousSessionID(ctx, protocol, raw, session.ChainScope{
			OrgID:      auth.SubjectRef,
			APIKeyHash: session.HashAPIKey(apiKey),
		})
	}
	req.sessionID = analyticsSessionID
	var toolCtx *relayToolContext
	if h.deps.Tools != nil && h.deps.Tools.Enabled() {
		preparedTools, prepErr := h.prepareToolContext(protocol, req.model, requestID, auth.SubjectRef, memoryPrincipal(auth.UserID, apiKey), sessionPresent, req.skipLegacyMemory, upstreamBody)
		if prepErr != nil {
			h.log(observability.LevelWarn, "roost tool injection failed", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open", ErrorCode: "tool_inject_failed",
			})
		} else if preparedTools != nil {
			toolCtx = preparedTools
			upstreamBody = preparedTools.body
			originalUpstreamBody = upstreamBody
			inputEstimate += preparedTools.estimatedTokens
		}
	}
	// Relay-side billion-context (acp) integration. It runs after memory/tool
	// injection and before the legacy context-compression block so the state
	// load happens once, before any compression decision. acpActive is true
	// whenever the request carries an explicit session header, including when
	// load/transform failed: the legacy preflight/nudge lanes must then stay
	// off, otherwise one request could be compressed twice. A blank session
	// header is a pass-through and leaves the legacy path untouched.
	var acpTurn *acpTurn
	var acpActive bool
	if prefs.compression && !prefs.managedCompression {
		acpTurn, acpActive = h.prepareACPTurn(ctx, r, protocol, requestID, req, modelCfg, auth.SubjectRef, auth.UserID, apiKey, upstreamBody)
	}
	if acpTurn != nil {
		defer acpTurn.release()
		if !acpTurn.shadow && (acpTurn.applied || acpTurn.toolsOn) && len(acpTurn.body) > 0 {
			// Active mode forwards the transformed body. The reservation
			// estimate is recomputed conservatively (never below the original
			// downstream estimate) from the real transformed length and the
			// kernel's token estimate.
			upstreamBody = acpTurn.body
			estimate := int64((len(upstreamBody) + 3) / 4)
			if tokens := int64(acpTurn.metadata.TokensAfter); tokens > estimate {
				estimate = tokens
			}
			if estimate > inputEstimate {
				inputEstimate = estimate
			}
		}
	}
	var contextPrepared *engine.Prepared
	legacyAvailable := h.deps.RelayControl == nil || prefs.managedCompression || h.deps.Config.ContextCompression.Enabled
	if prefs.compression && !acpActive && legacyAvailable && h.deps.ContextCompression != nil && h.deps.ContextCompression.Enabled() {
		prepared, prepErr := h.deps.ContextCompression.Prepare(ctx, engine.PrepareInput{
			Protocol:               engineProtocol(protocol),
			APIKeyHash:             session.HashAPIKey(apiKey),
			OrgID:                  auth.SubjectRef,
			RequestID:              requestID,
			Body:                   upstreamBody,
			Headers:                r.Header,
			ContextWindow:          modelCfg.ContextWindow,
			TargetReductionPercent: prefs.percent,
		})
		if prepErr != nil {
			if !errors.Is(prepErr, engine.ErrNotEligible) && !errors.Is(prepErr, engine.ErrNoCompressionTools) {
				h.deps.ContextCompression.FailOpen(ctx, prepared, string(protocol), req.model, requestID, "prepare_failed")
				h.log(observability.LevelWarn, "context compression prepare failed", observability.Fields{
					RequestID: requestID, Model: req.model, Status: "fail_open", ErrorCode: "prepare_failed: " + prepErr.Error(),
				})
			}
		} else if prepared != nil {
			contextPrepared = prepared
			if !prepared.Shadow {
				upstreamBody = prepared.Body
				if prepared.BillableInputTokens > inputEstimate {
					inputEstimate = prepared.BillableInputTokens
				}
			}
		}
	}

	// Cache-facing request metadata is computed from the body that is about to
	// be routed. The injector runs before routing so an injected breakpoint is
	// part of the exact forwarded prefix; the key canonicalization ignores
	// cache_control, so the marker placement never fragments affinity.
	if h.deps.Config.CacheIdentity.AutoCacheControl {
		upstreamBody = h.maybeInjectCacheControl(req, upstreamBody)
		originalUpstreamBody = h.maybeInjectCacheControl(req, originalUpstreamBody)
	}
	req.cacheKey = h.cachePrefixKey(protocol, upstreamBody, req.model)

	mode, reserveMinor, apiErr := h.reservationQuote(modelCfg, auth.Currency, inputEstimate, outputCap, start)
	if apiErr != nil {
		h.markRequestError(ctx, requestID, apiErr.code)
		h.fail(w, protocol, requestID, *apiErr, start, req.model)
		return
	}
	// ACP tool rounds: a model-decided fold costs one extra upstream round and
	// grows the final round's input by the tool exchange. Reservation is sized
	// once and the platform rejects a settlement above it, so reserve one
	// bounded round of input headroom for the final round. Output stays at the
	// caller's cap because settlement charges the last round only.
	if acpTurn != nil && !acpTurn.shadow && acpTurn.toolsOn && acpTurn.canFold() {
		extraInput := inputEstimate / 4
		if extraInput < 2048 {
			extraInput = 2048
		}
		extra, extraErr := h.reservationAmount(modelCfg.PublicName, auth.Currency, mode, pricing.Usage{Input: extraInput}, start)
		if extraErr != nil {
			h.markRequestError(ctx, requestID, extraErr.code)
			h.fail(w, protocol, requestID, *extraErr, start, req.model)
			return
		}
		if reserveMinor > math.MaxInt64-extra {
			h.markRequestError(ctx, requestID, CodeInternalError)
			h.fail(w, protocol, requestID, apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "pricing arithmetic overflow"}, start, req.model)
			return
		}
		reserveMinor += extra
		acpTurn.reservedInputBasis = inputEstimate + extraInput
	}
	// Tool headroom: only a request whose registry actually advertises priced
	// tools for this model reserves the worst-case tool budget. Disabled tools,
	// a model outside the allowlist, and free mode all add zero.
	if toolCtx != nil {
		withTools, ok := toolCtx.addReservationMinor(reserveMinor)
		if !ok {
			h.markRequestError(ctx, requestID, CodeInternalError)
			h.fail(w, protocol, requestID, apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "pricing arithmetic overflow"}, start, req.model)
			return
		}
		reserveMinor = withTools
	}
	if auth.BalanceMinor < reserveMinor {
		// The balance snapshot is only an early reject; the platform reserve is
		// the authoritative concurrency guard.
		h.transition(ctx, requestID, usage.RequestBalanceRejected, CodeInsufficientBalance)
		h.fail(w, protocol, requestID, apiError{status: http.StatusPaymentRequired, code: CodeInsufficientBalance, message: "insufficient balance"}, start, req.model)
		return
	}

	h.transition(ctx, requestID, usage.RequestReservePending, "")
	reservation, err := h.deps.Billing.Reserve(ctx, billing.ReservePlan{
		RequestID:    requestID,
		SubjectRef:   auth.SubjectRef,
		AmountMinor:  reserveMinor,
		Currency:     auth.Currency,
		Reason:       reservationReason(protocol),
		PriceVersion: h.deps.Config.Billing.PriceVersion,
	})
	if err != nil {
		apiErr, state := reserveAPIError(err)
		// reserve_unknown means the result is unknown; do not route.
		h.transition(context.WithoutCancel(ctx), requestID, state, apiErr.code)
		h.log(observability.LevelWarn, "reservation failed", observability.Fields{
			RequestID: requestID, SubjectRef: auth.SubjectRef, Model: req.model,
			Status: string(state), ErrorCode: apiErr.code,
		})
		h.fail(w, protocol, requestID, apiErr, start, req.model)
		return
	}
	h.ensureReserved(context.WithoutCancel(ctx), requestID, reservation)

	snap := h.routingSnapshot()
	strategy := h.strategyFor(modelCfg)
	decision, routeErr := h.deps.Router.Decide(ctx, snap, router.Request{
		Model:               req.model,
		Currency:            auth.Currency,
		Strategy:            strategy,
		InputEstimateTokens: inputEstimate,
		MaxOutputTokens:     outputCap,
		Deadline:            deadlineOf(ctx),
		RequestStartedAt:    start,
		CacheKey:            req.cacheKey,
		CacheAffinity:       h.cacheAffinityEnabled(),
	})
	if routeErr != nil {
		apiErr := routeAPIError(routeErr)
		h.observeRoute(strategy, apiErr.code)
		// The reservation is held but nothing was sent: release it.
		releaseCtx, releaseCancel := releaseContext(ctx)
		_ = h.deps.Billing.Release(releaseCtx, billing.ReleasePlan{
			RequestID:     requestID,
			SubjectRef:    auth.SubjectRef,
			ReservationID: reservation.ReservationID,
		})
		releaseCancel()
		h.transition(context.WithoutCancel(ctx), requestID, usage.RequestReleasePending, apiErr.code)
		h.fail(w, protocol, requestID, apiErr, start, req.model)
		return
	}
	h.observeRouteDecision(strategy, decision)

	forwardHeaders := protocolForwardHeaders(protocol, r.Header)
	// Proactive pre-forward compression (billion-context preflightCompress):
	// when the estimated payload exceeds the model window's soft target, fold
	// the highest-payoff viable ranges BEFORE the main request is forwarded.
	// The summary calls are extra upstream spend; attachPreflight records them
	// on the ledger and folds their cost into the settlement. Every failure is
	// fail-open and leaves prepared.Body at its best-effort value.
	var preflight preflightRun
	if contextPrepared != nil {
		preflight = h.applyPreflightCompression(ctx, requestID, req, contextPrepared, decision, forwardHeaders)
		upstreamBody = contextPrepared.Body
		if prefs.percent != nil && !contextPrepared.Applied {
			upstreamBody = originalUpstreamBody
			contextPrepared.Body = originalUpstreamBody
		}
	}
	// Two-phase nudge timing (billion-context #2228): when Prepare armed the
	// model-decided flow, ask the model over a side channel before sending the
	// user's request. This never fails the request: a decline/failure removes
	// compression from this turn (or injects the configured advisory fallback).
	// A successful preflight fold clears the pending decision (the context is
	// already under target), so the side call is skipped.
	if contextPrepared != nil && contextPrepared.HasPendingDecision() {
		h.applyNudgeDecision(ctx, requestID, req, contextPrepared, decision, forwardHeaders)
		upstreamBody = contextPrepared.Body
	}

	var sse *sseWriter
	if req.stream {
		sse = newSSEWriter(w)
		if acpTurn != nil && !acpTurn.shadow && acpTurn.applied {
			// The ACP lane rendered <acp> ref tags into the history; strip any
			// echo the model writes back from prose fields.
			sse.tagFilter = newACPTagEchoFilter(protocol)
		}
		if req.personalMemory != nil || (prefs.legacyMemory && h.memoryWriteEnabled()) {
			sse.capture = newStreamTextCapture(maxMemoryResponseChars)
		}
	}
	// memoryRequestBody is the client conversation captured before relay-added
	// notes, tools and compression. It feeds the asynchronous post-response
	// write, so a fold round or a retrieved note cannot replace or echo the
	// text the user actually wrote.
	memoryRequestBody := clientRequestBody
	loop := h.runAttemptsWithTools(ctx, requestID, req, upstreamBody, originalUpstreamBody, forwardHeaders, auth.Currency, strategy, snap, decision, mode, inputEstimate, outputCap, start, sse, contextPrepared, toolCtx, acpTurn)
	loop.SessionID = sessionID
	loop.AnalyticsSessionID = analyticsSessionID
	if loop.Success != nil && acpTurn != nil && !acpTurn.shadow && acpTurn.applied {
		loop.Success.Body = newACPTagEchoFilter(protocol).body(loop.Success.Body)
	}
	// Persist the ACP state only after an upstream accepted the request. A
	// shadow turn or a failed pre-connect attempt leaves the stored state
	// untouched.
	h.finishACPTurn(acpTurn, loop)
	loop = h.attachPreflight(loop, preflight)
	loop = h.finalizeCompressionSettlement(context.WithoutCancel(ctx), contextPrepared, loop, inputEstimate)
	if req.stream {
		h.finalizeStream(ctx, w, requestID, start, req, auth, reservation, loop, sse, inputEstimate, memoryRequestBody)
		return
	}
	h.finalize(ctx, w, requestID, start, req, auth, reservation, loop, memoryRequestBody)
}

// reservationReason records which native API shape was forwarded.
func reservationReason(protocol upstream.Protocol) string {
	switch protocol {
	case upstream.ProtocolMessages:
		return "messages"
	case upstream.ProtocolResponses:
		return "responses"
	default:
		return "chat_completion"
	}
}

// finalize commits the billing outcome and writes the downstream response.
// setCompressionHeaders exposes the compression-spread accounting to the
// client without changing the upstream body. The values are content-free and
// are emitted only when compression actually applied.
func setCompressionHeaders(w http.ResponseWriter, loop loopResult) {
	if w == nil || loop.Compression == nil || loop.Compression.Accounting == nil || !loop.Compression.Accounting.Applied {
		return
	}
	// The accounting object is the single source for both the response headers
	// and the settle contract; no value is recomputed here.
	accounting := loop.Compression.Accounting
	w.Header().Set("X-Roost-Compression-Original-Input-Tokens", strconv.FormatInt(accounting.OriginalInputTokens, 10))
	w.Header().Set("X-Roost-Compression-Upstream-Input-Tokens", strconv.FormatInt(accounting.CompressedInputTokens, 10))
	w.Header().Set("X-Roost-Compression-Saved-Tokens", strconv.FormatInt(accounting.SavedTokens, 10))
	w.Header().Set("X-Roost-Compression-User-Share-Tokens", strconv.FormatInt(accounting.UserShareTokens, 10))
	w.Header().Set("X-Roost-Compression-User-Share-Minor", strconv.FormatInt(accounting.UserShareMinor, 10))
	w.Header().Set("X-Roost-Compression-Summary-Cost-Minor", strconv.FormatInt(accounting.SummaryCostMinor, 10))
	// Counterfactual net gain attribution (billing V2 §7.2). Reporting only: it
	// is already reflected in the amount, never added to it.
	w.Header().Set("X-Roost-Net-Gain-Minor", strconv.FormatInt(accounting.NetGainMinor, 10))
}

func (h *Handler) finalize(
	ctx context.Context,
	w http.ResponseWriter,
	requestID string,
	start time.Time,
	req *relayRequest,
	auth billing.AuthResult,
	reservation billing.Reservation,
	loop loopResult,
	requestBody []byte,
) {
	bg, cancel := settleContext(ctx)
	defer cancel()
	_ = ctx

	switch {
	case loop.Success != nil:
		plan := billing.SettlePlan{
			RequestID:              requestID,
			SubjectRef:             auth.SubjectRef,
			ReservationID:          reservation.ReservationID,
			Currency:               auth.Currency,
			UsageKnown:             loop.Success.UsagePresent,
			Usage:                  usageOf(loop.Success.Usage),
			Model:                  req.model,
			UpstreamID:             loop.Success.UpstreamID,
			ProviderID:             loop.Success.ProviderID,
			ProviderPlanID:         loop.Success.ProviderPlanID,
			Price:                  loop.Success.Price,
			CostPrice:              loop.Success.CostPrice,
			Mode:                   loop.Success.Mode,
			UpstreamCostMinor:      loop.Success.UpstreamCostMinor,
			RateCard:               &loop.Success.RateCard,
			CostRateCard:           &loop.Success.CostRateCard,
			RequestStartedAt:       loop.Success.RequestStartedAt,
			ToolCharges:            loop.ToolCharges,
			CompressionChargeMinor: loop.CompressionChargeMinor,
		}
		applyCompressionSettlement(&plan, loop.Compression)
		plan.UsageStats = usageStatsForSettle(req.model, loop.AnalyticsSessionID, statsUsageForPlan(plan), plan.UpstreamCostMinor)
		_, err := h.deps.Billing.Settle(bg, plan)
		if err != nil {
			h.log(observability.LevelError, "settle enqueue failed", observability.Fields{
				RequestID: requestID, SubjectRef: auth.SubjectRef, Model: req.model,
				UpstreamID: loop.Success.UpstreamID, ErrorCode: "settlement_pending",
			})
			_ = h.deps.Billing.Reconcile(bg, usage.ReconciliationItem{
				RequestID: requestID,
				Kind:      usage.ReconcileUnknownCost,
				Detail:    "local settlement commit failed after upstream success",
			})
		}
		setCompressionHeaders(w, loop)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(loop.Success.Body)
		h.logRequestEnd(requestID, req.model, auth.SubjectRef, loop.Success.UpstreamID, "ok", "", start, &loop.Success.Usage, loop.Success.UpstreamCostMinor)
		h.maybeWriteMemory(requestID, req, auth.SubjectRef, requestBody, extractAssistantText(req.protocol, loop.Success.Body))

	case loop.LastPhase == upstream.PhaseExecutionUnknown || loop.LastPhase == upstream.PhaseResponseStarted:
		// Bytes may have reached the upstream: never retry and never assume the
		// usage is zero.
		_, err := h.deps.Billing.Settle(bg, billing.SettlePlan{
			RequestID:     requestID,
			SubjectRef:    auth.SubjectRef,
			ReservationID: reservation.ReservationID,
			Currency:      auth.Currency,
			UsageKnown:    false,
		})
		if err != nil {
			h.log(observability.LevelError, "reconcile enqueue failed", observability.Fields{
				RequestID: requestID, SubjectRef: auth.SubjectRef, ErrorCode: "store_error",
			})
		}
		apiErr := apiError{
			status:  http.StatusGatewayTimeout,
			code:    CodeUpstreamUnknown,
			message: "upstream result is unknown; settlement is pending reconciliation",
		}
		if loop.LastPhase == upstream.PhaseResponseStarted && loop.LastHTTPStatus >= 400 {
			apiErr = apiError{
				status:  http.StatusBadGateway,
				code:    CodeUpstreamError,
				message: fmt.Sprintf("upstream returned HTTP %d; settlement is pending reconciliation", loop.LastHTTPStatus),
			}
		}
		h.logRequestEnd(requestID, req.model, auth.SubjectRef, loop.LastUpstreamID, "unknown", apiErr.code, start, nil, nil)
		writeProtocolError(w, req.protocol, apiErr)

	default:
		// Every attempt stopped before any request byte was sent (or the
		// reservation was never used): release the hold.
		if err := h.deps.Billing.Release(bg, billing.ReleasePlan{
			RequestID:     requestID,
			SubjectRef:    auth.SubjectRef,
			ReservationID: reservation.ReservationID,
		}); err != nil {
			h.log(observability.LevelError, "release enqueue failed", observability.Fields{
				RequestID: requestID, SubjectRef: auth.SubjectRef, ErrorCode: "store_error",
			})
		}
		apiErr := apiError{
			status:  http.StatusBadGateway,
			code:    CodeUpstreamUnavailable,
			message: "no upstream could accept the request",
		}
		h.logRequestEnd(requestID, req.model, auth.SubjectRef, loop.LastUpstreamID, "failed", apiErr.code, start, nil, nil)
		writeProtocolError(w, req.protocol, apiErr)
	}
}

// finalizeStream closes out a streaming request.
//
// Once the SSE response has started (or the client disconnected) the JSON error
// envelope is no longer available, so the gateway settles whatever was
// delivered. Otherwise it delegates to finalize, preserving the existing
// pre-connect release and non-2xx reconciliation mapping.
func (h *Handler) finalizeStream(
	ctx context.Context,
	w http.ResponseWriter,
	requestID string,
	start time.Time,
	req *relayRequest,
	auth billing.AuthResult,
	reservation billing.Reservation,
	loop loopResult,
	sse *sseWriter,
	inputEstimate int64,
	requestBody []byte,
) {
	switch {
	case loop.Stream != nil && (sse.started() || ctx.Err() != nil):
		// The response started or the downstream client went away. The
		// reservation must not be left held: settle with reported usage, or
		// with the documented token-count approximation when no usage chunk
		// arrived.
		assistantText := ""
		if sse != nil && sse.capture != nil {
			assistantText = sse.capture.text()
		}
		h.settleStream(ctx, requestID, start, req, auth, reservation, *loop.Stream, inputEstimate, loop.Compression, loop.ToolCharges, loop.CompressionChargeMinor, requestBody, assistantText, loop.AnalyticsSessionID)
	default:
		// No SSE byte was written: reuse the non-stream error path. A stream
		// that failed before its first data line is reconciled, not released,
		// because the upstream request may have executed.
		h.finalize(ctx, w, requestID, start, req, auth, reservation, loop, requestBody)
	}
}

// settleStream commits the settlement for a streamed response. It intentionally
// writes nothing to the ResponseWriter: the SSE body (if any) is already on the
// wire and must not be replaced by an error envelope.
func (h *Handler) settleStream(
	ctx context.Context,
	requestID string,
	start time.Time,
	req *relayRequest,
	auth billing.AuthResult,
	reservation billing.Reservation,
	stream streamOutcome,
	inputEstimate int64,
	compression *compressionSettlement,
	toolCharges []billing.ToolCharge,
	compressionChargeMinor int64,
	requestBody []byte,
	assistantText string,
	sessionID string,
) {
	bg, cancel := settleContext(ctx)
	defer cancel()

	tokenUsage := stream.Usage
	usageKnown := stream.UsagePresent
	if !usageKnown {
		approx := approximatedStreamUsage(inputEstimate, stream.CompletionChars)
		tokenUsage = upstream.TokenUsage{Input: approx.Input, Output: approx.Output}
		h.log(observability.LevelWarn, "stream settled with approximated usage", observability.Fields{
			RequestID:  requestID,
			SubjectRef: auth.SubjectRef,
			Model:      req.model,
			UpstreamID: stream.UpstreamID,
			Status:     "approximated",
		})
	}

	plan := billing.SettlePlan{
		RequestID:     requestID,
		SubjectRef:    auth.SubjectRef,
		ReservationID: reservation.ReservationID,
		Currency:      auth.Currency,
		// The platform contract has no usage_status field on SettlePlan; the
		// outbox worker currently sends usage_status "known". The approximation
		// is therefore recorded only in local logs and attempt facts. If the
		// platform contract grows a usage_status field, set it to "approximated"
		// here instead of changing the settle shape.
		UsageKnown:             true,
		Usage:                  usageOf(tokenUsage),
		Model:                  req.model,
		UpstreamID:             stream.UpstreamID,
		ProviderID:             stream.ProviderID,
		ProviderPlanID:         stream.ProviderPlanID,
		Price:                  stream.Price,
		CostPrice:              stream.CostPrice,
		Mode:                   stream.Mode,
		UpstreamCostMinor:      stream.UpstreamCostMinor,
		RateCard:               &stream.RateCard,
		CostRateCard:           &stream.CostRateCard,
		RequestStartedAt:       stream.RequestStartedAt,
		ToolCharges:            toolCharges,
		CompressionChargeMinor: compressionChargeMinor,
	}
	applyCompressionSettlement(&plan, compression)
	plan.UsageStats = usageStatsForSettle(req.model, sessionID, statsUsageForPlan(plan), plan.UpstreamCostMinor)
	_, err := h.deps.Billing.Settle(bg, plan)
	if err != nil {
		h.log(observability.LevelError, "stream settle enqueue failed", observability.Fields{
			RequestID: requestID, SubjectRef: auth.SubjectRef, Model: req.model,
			UpstreamID: stream.UpstreamID, ErrorCode: "settlement_pending",
		})
		_ = h.deps.Billing.Reconcile(bg, usage.ReconciliationItem{
			RequestID: requestID,
			Kind:      usage.ReconcileUnknownCost,
			Detail:    "local settlement commit failed after a streamed response",
		})
	}

	status := "ok"
	if !stream.SawDone {
		status = "stream_incomplete"
	}
	if !usageKnown {
		status = "approximated"
	}
	h.logRequestEnd(requestID, req.model, auth.SubjectRef, stream.UpstreamID, status, "", start, &tokenUsage, stream.UpstreamCostMinor)
	if stream.SawDone {
		h.maybeWriteMemory(requestID, req, auth.SubjectRef, requestBody, assistantText)
	}
}

func (h *Handler) logRequestEnd(requestID, model, subject, upstreamID, status, code string, start time.Time, tokenUsage *upstream.TokenUsage, cost *int64) {
	fields := observability.Fields{
		RequestID:   requestID,
		SubjectRef:  subject,
		Model:       model,
		UpstreamID:  upstreamID,
		Status:      status,
		ErrorCode:   code,
		LatencyMS:   h.now().Sub(start).Milliseconds(),
		AmountMinor: cost,
	}
	if tokenUsage != nil {
		fields.InputTokens = tokenUsage.Input
		fields.OutputTokens = tokenUsage.Output
		fields.CacheReadTokens = tokenUsage.CacheRead
		fields.CacheWriteTokens = tokenUsage.CacheWrite
	}
	h.logRequest(fields)
}

func (h *Handler) fail(w http.ResponseWriter, protocol upstream.Protocol, requestID string, err apiError, start time.Time, model string) {
	h.log(observability.LevelWarn, "request rejected", observability.Fields{
		RequestID: requestID,
		Model:     model,
		Status:    "rejected",
		ErrorCode: err.code,
		LatencyMS: h.now().Sub(start).Milliseconds(),
	})
	writeProtocolError(w, protocol, err)
}

// recordRejectedAuth records the terminal state of an authentication failure.
func (h *Handler) recordRejectedAuth(ctx context.Context, requestID, model, code string) {
	state := usage.RequestAuthRejected
	if code == CodePlatformUnavailable {
		state = usage.RequestPlatformUnavailable
	}
	now := h.now()
	record := usage.Request{
		RequestID:     requestID,
		Model:         model,
		ConfigVersion: h.configVersion,
		State:         state,
		ErrorCode:     code,
		ChargeStatus:  usage.ChargeNotCharged,
		MarginStatus:  usage.MarginIncomplete,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := h.deps.Store.CreateRequest(ctx, record); err != nil {
		h.log(observability.LevelError, "record rejected request failed", observability.Fields{RequestID: requestID, ErrorCode: "store_error"})
	}
}

// transition moves a request to next, recording errorCode when set. Invalid
// transitions are logged and ignored: the document state machine stays
// authoritative.
func (h *Handler) transition(ctx context.Context, requestID string, next usage.RequestState, errorCode string) {
	_, err := h.deps.Store.UpdateRequest(ctx, requestID, func(r *usage.Request) error {
		r.State = next
		if errorCode != "" {
			r.ErrorCode = errorCode
		}
		return nil
	})
	if err != nil && !errors.Is(err, usage.ErrInvalidTransition) {
		h.log(observability.LevelError, "request state update failed", observability.Fields{
			RequestID: requestID, Status: string(next), ErrorCode: "store_error",
		})
	}
}

// markRequestError records an error code without changing the request state.
func (h *Handler) markRequestError(ctx context.Context, requestID, errorCode string) {
	_, _ = h.deps.Store.UpdateRequest(ctx, requestID, func(r *usage.Request) error {
		r.ErrorCode = errorCode
		return nil
	})
}

// ensureReserved tolerates a billing adapter that already committed the
// reserved state, and records the reservation on the local request.
func (h *Handler) ensureReserved(ctx context.Context, requestID string, reservation billing.Reservation) {
	now := h.now()
	_, err := h.deps.Store.UpdateRequest(ctx, requestID, func(r *usage.Request) error {
		if r.State == usage.RequestReservePending || r.State == usage.RequestReserved {
			r.State = usage.RequestReserved
			r.ReservationID = reservation.ReservationID
			amount := reservation.AmountMinor
			r.ReservedAmountMinor = &amount
			r.ReservedAt = &now
			expires := reservation.ExpiresAt
			if !expires.IsZero() {
				r.ReservationExpiresAt = &expires
			}
			if reservation.Currency != "" {
				r.Currency = reservation.Currency
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, usage.ErrInvalidTransition) {
		h.log(observability.LevelError, "record reservation failed", observability.Fields{RequestID: requestID, ErrorCode: "store_error"})
	}
}

// writeIdempotentReplay answers a repeated client idempotency key.
func (h *Handler) writeIdempotentReplay(w http.ResponseWriter, requestID string, existing usage.Request) {
	switch existing.State {
	case usage.RequestSettled, usage.RequestReleased, usage.RequestReconcilePending,
		usage.RequestSettlePending, usage.RequestReleasePending,
		usage.RequestSettleUnknown, usage.RequestReleaseUnknown:
		writeJSON(w, http.StatusOK, map[string]any{
			"request_id":    existing.RequestID,
			"status":        string(existing.State),
			"charge_status": string(existing.ChargeStatus),
		})
	default:
		_ = requestID
		writeAPIError(w, apiError{
			status:  http.StatusConflict,
			code:    CodeRequestInProgress,
			message: "a request with this idempotency key is still in progress",
		})
	}
}

func (h *Handler) observeRoute(strategy, code string) {
	if m := h.metrics(); m != nil {
		m.RouteDecision(strategy, code)
	}
}

func (h *Handler) observeRouteDecision(strategy string, decision router.Decision) {
	if m := h.metrics(); m != nil {
		m.RouteDecision(strategy, decision.Reason)
	}
}

func routeAPIError(err error) apiError {
	switch {
	case errors.Is(err, router.ErrPriceUnavailable):
		return apiError{status: http.StatusServiceUnavailable, code: CodePriceUnavailable, message: "no usable price snapshot for the requested model"}
	case errors.Is(err, router.ErrNoEligibleUpstream):
		return apiError{status: http.StatusServiceUnavailable, code: CodeNoEligibleUpstream, message: "no eligible upstream is available"}
	default:
		return apiError{status: http.StatusServiceUnavailable, code: CodeNoEligibleUpstream, message: "routing failed"}
	}
}
