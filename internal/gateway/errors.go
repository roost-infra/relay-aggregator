package gateway

import (
	"encoding/json"
	"net/http"
)

// Relay error codes returned to downstream clients. The first block is from
// docs/integration-contract.md; the second block is added by the implementation
// and is documented in docs/implementation.md.
const (
	CodeUnauthorized        = "unauthorized"
	CodeInsufficientBalance = "insufficient_balance"
	CodePlatformUnavailable = "platform_unavailable"
	CodeStreamNotSupported  = "stream_not_supported"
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
