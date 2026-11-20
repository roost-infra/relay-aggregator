package gateway

import (
	"encoding/json"
	"net/http"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// Relay error codes returned to downstream clients. The first block is from
// docs/integration-contract.md; the second block is added by the implementation
// and is documented in docs/implementation.md.
const (
	CodeUnauthorized        = "unauthorized"
	CodeInsufficientBalance = "insufficient_balance"
	CodePlatformUnavailable = "platform_unavailable"
	CodePriceUnavailable    = "price_unavailable"
	CodeNoEligibleUpstream  = "no_eligible_upstream"
	CodeUpstreamUnknown     = "upstream_unknown"
	CodeSettlementPending   = "settlement_pending"

	CodeInvalidRequest      = "invalid_request"
	CodeRequestTooLarge     = "request_too_large"
	CodeRateLimited         = "rate_limited"
	CodeRequestInProgress   = "request_in_progress"
	CodeUpstreamUnavailable = "upstream_unavailable"
	CodeUpstreamError       = "upstream_error"
	CodeInternalError       = "internal_error"
	CodeNotFound            = "not_found"
)

// apiError is one downstream error response.
type apiError struct {
	status  int
	code    string
	message string
}

// Error implements error.
func (e apiError) Error() string { return e.code + ": " + e.message }

func writeAPIError(w http.ResponseWriter, err apiError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": err.message,
			"type":    "relay_aggregator",
			"code":    err.code,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeProtocolError writes the error envelope native to protocol. Chat keeps
// the OpenAI-compatible shape; Anthropic Messages and OpenAI Responses keep
// their own client-visible shapes.
func writeProtocolError(w http.ResponseWriter, protocol upstream.Protocol, err apiError) {
	switch protocol {
	case upstream.ProtocolMessages:
		writeAnthropicError(w, err)
	case upstream.ProtocolResponses:
		writeResponsesError(w, err)
	default:
		writeAPIError(w, err)
	}
}

// writeAnthropicError writes the Anthropic error envelope:
// {"type":"error","error":{"type":"...","message":"..."}}.
func writeAnthropicError(w http.ResponseWriter, err apiError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    anthropicErrorType(err.status),
			"message": err.message,
		},
	})
}

// anthropicErrorType maps a relay HTTP status onto an Anthropic error type.
func anthropicErrorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return "api_error"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

// writeResponsesError writes the OpenAI Responses error envelope:
// {"error":{"code":"...","message":"...","type":"..."}}.
func writeResponsesError(w http.ResponseWriter, err apiError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    err.code,
			"message": err.message,
			"type":    "relay_aggregator",
		},
	})
}
