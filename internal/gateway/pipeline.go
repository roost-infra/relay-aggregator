package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// handleChat implements POST /v1/chat/completions.
func (h *Handler) handleChat(w http.ResponseWriter, r *http.Request) {
	requestID := id.NewRequestID()
	w.Header().Set("X-Request-Id", requestID)
	start := h.now()

	timeout := h.deps.Config.Server.RequestTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	select {
	case h.global <- struct{}{}:
		defer func() { <-h.global }()
	case <-ctx.Done():
		writeAPIError(w, apiError{status: http.StatusTooManyRequests, code: CodeRateLimited, message: "relay is at capacity"})
		return
	}

	raw, apiErr := readChatBody(w, r, h.deps.Config.Server.MaxBodyBytes)
	if apiErr != nil {
		h.fail(w, requestID, *apiErr, start, "")
		return
	}
	req, apiErr := parseChatRequest(raw)
	if apiErr != nil {
		h.fail(w, requestID, *apiErr, start, "")
		return
	}
	if req.Stream {
		// Streaming is rejected explicitly; the body is never buffered and
		// disguised as a non-stream response.
		h.fail(w, requestID, apiError{status: http.StatusBadRequest, code: CodeStreamNotSupported, message: "stream=true is not supported"}, start, req.Model)
		return
	}
	modelCfg, ok := h.deps.Config.Model(req.Model)
	if !ok {
		h.fail(w, requestID, apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "model is not configured"}, start, req.Model)
		return
	}
	outputCap, apiErr := h.outputCap(req)
	if apiErr != nil {
		h.fail(w, requestID, *apiErr, start, req.Model)
		return
	}
	inputEstimate := estimateInputTokens(req)

	apiKey, apiErr := bearerToken(r.Header.Get("Authorization"))
	if apiErr != nil {
		h.fail(w, requestID, *apiErr, start, req.Model)
		return
	}
	auth, err := h.deps.Billing.Authorize(ctx, apiKey)
	if err != nil {
		apiErr := authAPIError(err)
		h.recordRejectedAuth(context.WithoutCancel(ctx), requestID, req.Model, apiErr.code)
		h.fail(w, requestID, apiErr, start, req.Model)
		return
	}
	if !h.subjects.acquire(auth.SubjectRef) {
		h.fail(w, requestID, apiError{status: http.StatusTooManyRequests, code: CodeRateLimited, message: "too many in-flight requests for this subject"}, start, req.Model)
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
		Model:                req.Model,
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
		h.fail(w, requestID, apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "cannot persist request state"}, start, req.Model)
		return
	}

	mode, reserveMinor, apiErr := h.reservationQuote(modelCfg, auth.Currency, inputEstimate, outputCap)
	if apiErr != nil {
		h.markRequestError(ctx, requestID, apiErr.code)
		h.fail(w, requestID, *apiErr, start, req.Model)
		return
	}
	if auth.BalanceMinor < reserveMinor {
		// The balance snapshot is only an early reject; the platform reserve is
		// the authoritative concurrency guard.
		h.transition(ctx, requestID, usage.RequestBalanceRejected, CodeInsufficientBalance)
		h.fail(w, requestID, apiError{status: http.StatusPaymentRequired, code: CodeInsufficientBalance, message: "insufficient balance"}, start, req.Model)
		return
	}

	h.transition(ctx, requestID, usage.RequestReservePending, "")
	reservation, err := h.deps.Billing.Reserve(ctx, billing.ReservePlan{
		RequestID:   requestID,
		SubjectRef:  auth.SubjectRef,
		AmountMinor: reserveMinor,
		Currency:    auth.Currency,
		Reason:      "chat_completion",
	})
	if err != nil {
		apiErr, state := reserveAPIError(err)
		// reserve_unknown means the result is unknown; do not route.
		h.transition(context.WithoutCancel(ctx), requestID, state, apiErr.code)
		h.log(observability.LevelWarn, "reservation failed", observability.Fields{
			RequestID: requestID, SubjectRef: auth.SubjectRef, Model: req.Model,
			Status: string(state), ErrorCode: apiErr.code,
		})
		h.fail(w, requestID, apiErr, start, req.Model)
		return
	}
	h.ensureReserved(context.WithoutCancel(ctx), requestID, reservation)

	snap := h.routingSnapshot()
	strategy := h.strategyFor(modelCfg)
	decision, routeErr := h.deps.Router.Decide(ctx, snap, router.Request{
		Model:               req.Model,
		Currency:            auth.Currency,
		Strategy:            strategy,
		InputEstimateTokens: inputEstimate,
		MaxOutputTokens:     outputCap,
		Deadline:            deadlineOf(ctx),
	})
	if routeErr != nil {
		apiErr := routeAPIError(routeErr)
		h.observeRoute(strategy, apiErr.code)
		// The reservation is held but nothing was sent: release it.
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = h.deps.Billing.Release(releaseCtx, billing.ReleasePlan{
			RequestID:     requestID,
			SubjectRef:    auth.SubjectRef,
			ReservationID: reservation.ReservationID,
		})
		releaseCancel()
		h.transition(context.WithoutCancel(ctx), requestID, usage.RequestReleasePending, apiErr.code)
		h.fail(w, requestID, apiErr, start, req.Model)
		return
	}
	h.observeRouteDecision(strategy, decision)

	loop := h.runAttempts(ctx, requestID, req, raw, auth.Currency, strategy, snap, decision, mode, inputEstimate, outputCap)
	h.finalize(ctx, w, requestID, start, req, auth, reservation, loop)
}

// finalize commits the billing outcome and writes the downstream response.
func (h *Handler) finalize(
	ctx context.Context,
	w http.ResponseWriter,
	requestID string,
	start time.Time,
	req *chatCompletionRequest,
	auth billing.AuthResult,
	reservation billing.Reservation,
	loop loopResult,
) {
	bg, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = ctx

	switch {
	case loop.Success != nil:
		_, err := h.deps.Billing.Settle(bg, billing.SettlePlan{
			RequestID:         requestID,
			SubjectRef:        auth.SubjectRef,
			ReservationID:     reservation.ReservationID,
			Currency:          auth.Currency,
			UsageKnown:        loop.Success.UsagePresent,
			Usage:             usageOf(loop.Success.Usage),
			Price:             loop.Success.Price,
			Mode:              loop.Success.Mode,
			UpstreamCostMinor: loop.Success.UpstreamCostMinor,
		})
		if err != nil {
			h.log(observability.LevelError, "settle enqueue failed", observability.Fields{
				RequestID: requestID, SubjectRef: auth.SubjectRef, Model: req.Model,
				UpstreamID: loop.Success.UpstreamID, ErrorCode: "settlement_pending",
			})
			_ = h.deps.Billing.Reconcile(bg, usage.ReconciliationItem{
				RequestID: requestID,
				Kind:      usage.ReconcileUnknownCost,
				Detail:    "local settlement commit failed after upstream success",
			})
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(loop.Success.Body)
		h.logRequestEnd(requestID, req.Model, auth.SubjectRef, loop.Success.UpstreamID, "ok", "", start, &loop.Success.Usage, loop.Success.UpstreamCostMinor)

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
		h.logRequestEnd(requestID, req.Model, auth.SubjectRef, loop.LastUpstreamID, "unknown", apiErr.code, start, nil, nil)
		writeAPIError(w, apiErr)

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
		h.logRequestEnd(requestID, req.Model, auth.SubjectRef, loop.LastUpstreamID, "failed", apiErr.code, start, nil, nil)
		writeAPIError(w, apiErr)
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

func (h *Handler) fail(w http.ResponseWriter, requestID string, err apiError, start time.Time, model string) {
	h.log(observability.LevelWarn, "request rejected", observability.Fields{
		RequestID: requestID,
		Model:     model,
		Status:    "rejected",
		ErrorCode: err.code,
		LatencyMS: h.now().Sub(start).Milliseconds(),
	})
	writeAPIError(w, err)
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
