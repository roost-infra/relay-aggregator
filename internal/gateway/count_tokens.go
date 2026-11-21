package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// handleCountTokens implements POST /v1/messages/count_tokens locally. The
// estimate reuses the reservation heuristic instead of calling the upstream, so
// the endpoint never incurs upstream cost and never reserves or settles.
func (h *Handler) handleCountTokens(w http.ResponseWriter, r *http.Request) {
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
		writeAnthropicError(w, apiError{status: http.StatusTooManyRequests, code: CodeRateLimited, message: "relay is at capacity"})
		return
	}

	raw, apiErr := readRequestBody(w, r, h.deps.Config.Server.MaxBodyBytes)
	if apiErr != nil {
		h.fail(w, upstream.ProtocolMessages, requestID, *apiErr, start, "")
		return
	}
	req, apiErr := parseAnthropicMessagesRequest(raw)
	if apiErr != nil {
		h.fail(w, upstream.ProtocolMessages, requestID, *apiErr, start, "")
		return
	}

	apiKey, apiErr := downstreamAPIKey(r.Header)
	if apiErr != nil {
		h.fail(w, upstream.ProtocolMessages, requestID, *apiErr, start, req.Model)
		return
	}
	if _, err := h.deps.Billing.Authorize(ctx, apiKey); err != nil {
		h.fail(w, upstream.ProtocolMessages, requestID, authAPIError(err), start, req.Model)
		return
	}

	tokens := estimateAnthropicInputTokens(req)
	h.logRequest(observability.Fields{
		RequestID:   requestID,
		Model:       req.Model,
		Status:      "ok",
		InputTokens: tokens,
		LatencyMS:   h.now().Sub(start).Milliseconds(),
	})
	writeJSON(w, http.StatusOK, map[string]int64{"input_tokens": tokens})
}
