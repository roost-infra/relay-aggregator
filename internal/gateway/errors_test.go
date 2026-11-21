package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

func TestAnthropicErrorTypeMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusBadRequest, "invalid_request_error"},
		{http.StatusUnauthorized, "authentication_error"},
		{http.StatusPaymentRequired, "billing_error"},
		{http.StatusForbidden, "permission_error"},
		{http.StatusNotFound, "not_found_error"},
		{http.StatusRequestEntityTooLarge, "request_too_large"},
		{http.StatusTooManyRequests, "rate_limit_error"},
		{http.StatusServiceUnavailable, "api_error"},
		{http.StatusBadGateway, "api_error"},
		{http.StatusGatewayTimeout, "api_error"},
		{http.StatusInternalServerError, "api_error"},
		{http.StatusTeapot, "invalid_request_error"},
	}
	for _, tc := range cases {
		if got := anthropicErrorType(tc.status); got != tc.want {
			t.Errorf("anthropicErrorType(%d) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestWriteProtocolErrorEnvelopes(t *testing.T) {
	t.Parallel()
	err := apiError{status: http.StatusUnauthorized, code: CodeUnauthorized, message: "api key is invalid"}

	t.Run("messages", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeProtocolError(rec, upstream.ProtocolMessages, err)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		var payload struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if decodeErr := json.Unmarshal(rec.Body.Bytes(), &payload); decodeErr != nil {
			t.Fatalf("decode: %v", decodeErr)
		}
		if payload.Type != "error" || payload.Error.Type != "authentication_error" {
			t.Fatalf("envelope = %+v, want error/authentication_error", payload)
		}
		if payload.Error.Message != "api key is invalid" {
			t.Fatalf("message = %q", payload.Error.Message)
		}
	})

	t.Run("responses", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeProtocolError(rec, upstream.ProtocolResponses, err)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		var payload struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		if decodeErr := json.Unmarshal(rec.Body.Bytes(), &payload); decodeErr != nil {
			t.Fatalf("decode: %v", decodeErr)
		}
		if payload.Error.Code != CodeUnauthorized || payload.Error.Type != "relay_aggregator" {
			t.Fatalf("envelope = %+v", payload.Error)
		}
	})

	t.Run("chat", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeProtocolError(rec, upstream.ProtocolChat, err)
		var payload struct {
			Error struct {
				Code string `json:"code"`
				Type string `json:"type"`
			} `json:"error"`
		}
		if decodeErr := json.Unmarshal(rec.Body.Bytes(), &payload); decodeErr != nil {
			t.Fatalf("decode: %v", decodeErr)
		}
		if payload.Error.Code != CodeUnauthorized || payload.Error.Type != "relay_aggregator" {
			t.Fatalf("chat envelope = %+v", payload.Error)
		}
	})
}
