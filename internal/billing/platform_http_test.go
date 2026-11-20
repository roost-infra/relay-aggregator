package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func validPlatformPaths() config.PlatformPaths {
	return config.PlatformPaths{
		Introspect: "/v1/relay/api-keys/introspect",
		Reserve:    "/v1/relay/reservations",
		Settle:     "/v1/relay/reservations/{reservation_id}/settle",
		Release:    "/v1/relay/reservations/{reservation_id}/release",
		Operation:  "/v1/relay/operations/{idempotency_key}",
	}
}

func newPlatformTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, config.PlatformConfig) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := config.PlatformConfig{
		BaseURL:        server.URL,
		AuthTimeout:    2 * time.Second,
		BillingTimeout: 2 * time.Second,
		FailClosed:     true,
		Paths:          validPlatformPaths(),
	}
	return server, cfg
}

func mustPlatformClient(t *testing.T, cfg config.PlatformConfig, opts ...PlatformClientOption) *HTTPPlatformClient {
	t.Helper()
	client, err := NewPlatformClient(cfg, opts...)
	if err != nil {
		t.Fatalf("NewPlatformClient: %v", err)
	}
	return client
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func TestPlatformClientIntrospect(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1/relay/api-keys/introspect" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"subject_ref":"subject-1","user_id":"user-1","balance_minor":1000000,"currency":"CREDIT","as_of":"2026-01-01T00:00:00Z"}`)
	})
	client := mustPlatformClient(t, cfg)

	result, err := client.Introspect(context.Background(), "sk-test")
	requireNoError(t, err, "Introspect")
	if result.SubjectRef != "subject-1" || result.UserID != "user-1" || result.BalanceMinor != 1_000_000 || result.Currency != "CREDIT" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !result.AsOf.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("as_of = %v", result.AsOf)
	}
	if body["api_key"] != "sk-test" {
		t.Fatalf("introspect body api_key = %v", body["api_key"])
	}
}

// A platform that predates user binding (or a token issued before it) simply
// omits user_id; introspect must keep working with an org-scoped result.
func TestPlatformClientIntrospectLegacyWithoutUserID(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, `{"subject_ref":"subject-1","balance_minor":1000000,"currency":"CREDIT"}`)
	})
	client := mustPlatformClient(t, cfg)

	result, err := client.Introspect(context.Background(), "rk-legacy")
	requireNoError(t, err, "Introspect")
	if result.SubjectRef != "subject-1" || result.UserID != "" || result.BalanceMinor != 1_000_000 {
		t.Fatalf("unexpected legacy result: %+v", result)
	}
}

func TestPlatformClientUnauthorized(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Introspect(context.Background(), "sk-bad")
	if !IsKind(err, PlatformKindUnauthorized) {
		t.Fatalf("expected unauthorized, got %v", err)
	}
}

func TestPlatformClientReserveWireShape(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay/reservations" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"reservation_id":"res-1","expires_at":"2026-01-01T00:15:00Z","amount_minor":5000}`)
	})
	client := mustPlatformClient(t, cfg)

	reservation, err := client.Reserve(context.Background(), ReserveRequest{
		RequestID:      "req-1",
		IdempotencyKey: "reserve:req-1",
		SubjectRef:     "subject-1",
		AmountMinor:    5000,
		Currency:       "CREDIT",
		TTL:            15 * time.Minute,
		Reason:         "upper bound",
	})
	requireNoError(t, err, "Reserve")
	if reservation.ReservationID != "res-1" || reservation.AmountMinor != 5000 {
		t.Fatalf("unexpected reservation: %+v", reservation)
	}
	if !reservation.ExpiresAt.Equal(time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)) {
		t.Fatalf("expires_at = %v", reservation.ExpiresAt)
	}
	for field, want := range map[string]any{
		"request_id":      "req-1",
		"idempotency_key": "reserve:req-1",
		"subject_ref":     "subject-1",
		"amount_minor":    float64(5000),
		"currency":        "CREDIT",
		"ttl_seconds":     float64(900),
		"reason":          "upper bound",
	} {
		if got := body[field]; got != want {
			t.Errorf("reserve body %s = %v, want %v", field, got, want)
		}
	}
}

func TestPlatformClientMapsReserveRejections(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		kind   PlatformErrorKind
	}{
		{"insufficient balance", http.StatusPaymentRequired, `{"error":{"code":"insufficient_balance"}}`, PlatformKindRejected},
		{"idempotency conflict", http.StatusConflict, `{"error":{"code":"idempotency_conflict"}}`, PlatformKindConflict},
		{"server error", http.StatusServiceUnavailable, `{"error":{"code":"maintenance"}}`, PlatformKindUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, tc.status, tc.body)
			})
			client := mustPlatformClient(t, cfg)
			_, err := client.Reserve(context.Background(), ReserveRequest{
				RequestID:      "req-1",
				IdempotencyKey: "reserve:req-1",
				SubjectRef:     "subject-1",
				AmountMinor:    5000,
				Currency:       "CREDIT",
				TTL:            time.Minute,
			})
			if !IsKind(err, tc.kind) {
				t.Fatalf("expected %s, got %v", tc.kind, err)
			}
		})
	}
}

func TestPlatformClientSettleWireShape(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay/reservations/res-1/settle" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled","amount_minor":2400}`)
	})
	client := mustPlatformClient(t, cfg)

	result, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		SettlementID:   "stl-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		UsageStatus:    "known",
	})
	requireNoError(t, err, "Settle")
	if result.Status != "settled" || result.AmountMinor != 2400 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if body["settlement_id"] != "stl-1" || body["idempotency_key"] != "settle:req-1" || body["amount_minor"] != float64(2400) {
		t.Fatalf("unexpected settle body: %+v", body)
	}
	if _, ok := body["compression"]; ok {
		t.Fatalf("uncompressed settle body must omit compression: %+v", body)
	}
}

func TestPlatformClientSettleCompressionWireShape(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay/reservations/res-1/settle" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled","amount_minor":2407}`)
	})
	client := mustPlatformClient(t, cfg)

	result, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		SettlementID:   "stl-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2407,
		Currency:       "CREDIT",
		UsageStatus:    "known",
		Compression: &CompressionAccounting{
			Applied:               true,
			OriginalInputTokens:   1000,
			CompressedInputTokens: 400,
			SavedTokens:           600,
			UserShareTokens:       180,
			UserShareMinor:        180,
			SummaryCostMinor:      7,
		},
	})
	requireNoError(t, err, "Settle")
	if result.AmountMinor != 2407 {
		t.Fatalf("unexpected result: %+v", result)
	}
	raw, ok := body["compression"]
	if !ok {
		t.Fatalf("settle body lacks compression: %+v", body)
	}
	compression, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("compression = %T, want a JSON object", raw)
	}
	want := map[string]float64{
		"original_input_tokens":   1000,
		"compressed_input_tokens": 400,
		"saved_tokens":            600,
		"user_share_tokens":       180,
		"user_share_minor":        180,
		"summary_cost_minor":      7,
	}
	if compression["applied"] != true {
		t.Fatalf("compression.applied = %v, want true", compression["applied"])
	}
	for key, value := range want {
		if compression[key] != value {
			t.Fatalf("compression.%s = %v, want %v", key, compression[key], value)
		}
	}
}

func TestPlatformClientSettleExpired(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusGone, `{"error":{"code":"reservation_expired"}}`)
	})
	client := mustPlatformClient(t, cfg)
	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
	})
	if !IsKind(err, PlatformKindExpired) {
		t.Fatalf("expected expired, got %v", err)
	}
}

func TestPlatformClientReleaseWireShape(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay/reservations/res-1/release" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"released"}`)
	})
	client := mustPlatformClient(t, cfg)

	result, err := client.Release(context.Background(), ReleaseRequest{
		RequestID:      "req-1",
		IdempotencyKey: "release:req-1",
		ReservationID:  "res-1",
	})
	requireNoError(t, err, "Release")
	if result.Status != "released" {
		t.Fatalf("status = %q, want released", result.Status)
	}
	if body["request_id"] != "req-1" || body["idempotency_key"] != "release:req-1" {
		t.Fatalf("unexpected release body: %+v", body)
	}
}

func TestPlatformClientGetOperation(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/v1/relay/operations/reserve:req-1":
			writeJSON(t, w, http.StatusOK, `{"found":true,"operation":"reserve","status":"succeeded","reservation_id":"res-1","amount_minor":5000}`)
		case "/v1/relay/operations/missing:req-1":
			writeJSON(t, w, http.StatusNotFound, `{"error":{"code":"not_found"}}`)
		case "/v1/relay/operations/absent:req-1":
			writeJSON(t, w, http.StatusOK, `{"found":false}`)
		default:
			t.Errorf("unexpected operation path %q", r.URL.EscapedPath())
			writeJSON(t, w, http.StatusNotFound, `{}`)
		}
	})
	client := mustPlatformClient(t, cfg)

	found, err := client.GetOperation(context.Background(), "reserve:req-1")
	requireNoError(t, err, "GetOperation found")
	if !found.Found || found.ReservationID != "res-1" || found.AmountMinor != 5000 {
		t.Fatalf("unexpected operation result: %+v", found)
	}

	missing, err := client.GetOperation(context.Background(), "missing:req-1")
	requireNoError(t, err, "GetOperation 404")
	if missing.Found {
		t.Fatal("404 must map to Found=false, not an error")
	}

	absent, err := client.GetOperation(context.Background(), "absent:req-1")
	requireNoError(t, err, "GetOperation found=false")
	if absent.Found {
		t.Fatal("found=false must map to Found=false")
	}
}

func TestPlatformClientTimeoutIsUnknownResult(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		writeJSON(t, w, http.StatusOK, `{"subject_ref":"subject-1","balance_minor":1,"currency":"CREDIT"}`)
	})
	cfg.AuthTimeout = 20 * time.Millisecond
	client := mustPlatformClient(t, cfg)

	_, err := client.Introspect(context.Background(), "sk-test")
	if !IsKind(err, PlatformKindUnknown) {
		t.Fatalf("expected unknown result for timeout, got %v", err)
	}
	perr, ok := asPlatformError(err)
	if !ok || !perr.Retryable {
		t.Fatalf("timeout must be retryable: %+v", perr)
	}
}

func TestPlatformClientConnectionFailureIsUnknownResult(t *testing.T) {
	server, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, `{}`)
	})
	server.Close()
	client := mustPlatformClient(t, cfg)

	_, err := client.Reserve(context.Background(), ReserveRequest{
		RequestID:      "req-1",
		IdempotencyKey: "reserve:req-1",
		SubjectRef:     "subject-1",
		AmountMinor:    5000,
		Currency:       "CREDIT",
		TTL:            time.Minute,
	})
	if !IsKind(err, PlatformKindUnknown) {
		t.Fatalf("expected unknown result for connection failure, got %v", err)
	}
}

func TestPlatformClientMalformedSuccessIsUnknownResult(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, `not-json`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Reserve(context.Background(), ReserveRequest{
		RequestID:      "req-1",
		IdempotencyKey: "reserve:req-1",
		SubjectRef:     "subject-1",
		AmountMinor:    5000,
		Currency:       "CREDIT",
		TTL:            time.Minute,
	})
	if !IsKind(err, PlatformKindUnknown) {
		t.Fatalf("expected unknown result for malformed body, got %v", err)
	}
}

func TestPlatformClientMissingReservationIDIsUnknownResult(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, `{"amount_minor":5000}`)
	})
	client := mustPlatformClient(t, cfg)
	_, err := client.Reserve(context.Background(), ReserveRequest{
		RequestID:      "req-1",
		IdempotencyKey: "reserve:req-1",
		SubjectRef:     "subject-1",
		AmountMinor:    5000,
		Currency:       "CREDIT",
		TTL:            time.Minute,
	})
	if !IsKind(err, PlatformKindUnknown) {
		t.Fatalf("expected unknown result for missing reservation_id, got %v", err)
	}
}

func TestPlatformClientReportsMetrics(t *testing.T) {
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, `{"subject_ref":"subject-1","balance_minor":1,"currency":"CREDIT"}`)
	})
	metrics := &fakeMetrics{}
	client := mustPlatformClient(t, cfg, WithPlatformMetrics(metrics))
	_, err := client.Introspect(context.Background(), "sk-test")
	requireNoError(t, err, "Introspect")
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if len(metrics.calls) != 1 || metrics.calls[0].Op != opIntrospect || metrics.calls[0].Result != platformResultOK {
		t.Fatalf("unexpected platform metric calls: %+v", metrics.calls)
	}
}

func TestNewPlatformClientValidation(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.PlatformConfig
		wantErr bool
	}{
		{
			name: "https accepted",
			cfg:  config.PlatformConfig{BaseURL: "https://platform.example.invalid", Paths: validPlatformPaths()},
		},
		{
			name:    "empty base url rejected",
			cfg:     config.PlatformConfig{Paths: validPlatformPaths()},
			wantErr: true,
		},
		{
			name:    "http non-loopback rejected",
			cfg:     config.PlatformConfig{BaseURL: "http://platform.example.invalid", Paths: validPlatformPaths()},
			wantErr: true,
		},
		{
			name: "http loopback accepted for simulate",
			cfg:  config.PlatformConfig{BaseURL: "http://127.0.0.1:1234", Paths: validPlatformPaths()},
		},
		{
			name:    "userinfo rejected",
			cfg:     config.PlatformConfig{BaseURL: "https://user:pass@platform.example.invalid", Paths: validPlatformPaths()},
			wantErr: true,
		},
		{
			name:    "ftp scheme rejected",
			cfg:     config.PlatformConfig{BaseURL: "ftp://platform.example.invalid", Paths: validPlatformPaths()},
			wantErr: true,
		},
		{
			name: "settle path without placeholder rejected",
			cfg: config.PlatformConfig{
				BaseURL: "https://platform.example.invalid",
				Paths: config.PlatformPaths{
					Introspect: "/i",
					Reserve:    "/r",
					Settle:     "/v1/relay/reservations/settle",
					Release:    "/v1/relay/reservations/{reservation_id}/release",
					Operation:  "/v1/relay/operations/{idempotency_key}",
				},
			},
			wantErr: true,
		},
		{
			name: "operation path without placeholder rejected",
			cfg: config.PlatformConfig{
				BaseURL: "https://platform.example.invalid",
				Paths: config.PlatformPaths{
					Introspect: "/i",
					Reserve:    "/r",
					Settle:     "/v1/relay/reservations/{reservation_id}/settle",
					Release:    "/v1/relay/reservations/{reservation_id}/release",
					Operation:  "/v1/relay/operations",
				},
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewPlatformClient(tc.cfg)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestPlatformClientPathEscapesPathParameters(t *testing.T) {
	var escapedPath string
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		escapedPath = r.URL.EscapedPath()
		writeJSON(t, w, http.StatusOK, `{"status":"settled"}`)
	})
	client := mustPlatformClient(t, cfg)
	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res/../1",
		AmountMinor:    0,
		Currency:       "CREDIT",
	})
	requireNoError(t, err, "Settle with special reservation id")
	if !strings.Contains(escapedPath, "res%2F..%2F1") {
		t.Fatalf("reservation id was not escaped in path: %q", escapedPath)
	}
}

// fakeMetrics records the PlatformCall observations. Only that method is
// meaningful here; the rest satisfy observability.Metrics.
type fakeMetrics struct {
	mu    sync.Mutex
	calls []recordedPlatformCall
}

type recordedPlatformCall struct {
	Op     string
	Result string
}

func (f *fakeMetrics) RouteDecision(string, string)    {}
func (f *fakeMetrics) UpstreamRequest(string, string)  {}
func (f *fakeMetrics) UpstreamLatency(string, float64) {}
func (f *fakeMetrics) OutboxPending(int64)             {}
func (f *fakeMetrics) ReconciliationPending(int64)     {}
func (f *fakeMetrics) PlatformCall(op, result string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recordedPlatformCall{Op: op, Result: result})
}

func TestIsKindHandlesWrappedErrors(t *testing.T) {
	wrapped := fmt.Errorf("wrapped: %w", &PlatformError{Kind: PlatformKindConflict, Code: "idempotency_conflict"})
	if !IsKind(wrapped, PlatformKindConflict) {
		t.Fatal("IsKind must unwrap errors")
	}
	if IsKind(errors.New("plain"), PlatformKindConflict) {
		t.Fatal("IsKind must be false for non-platform errors")
	}
}

func TestPlatformClientSettleWireShapeIncludesToolCharges(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled","amount_minor":2407}`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		SettlementID:   "stl-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2407,
		Currency:       "CREDIT",
		UsageStatus:    "known",
		ToolCharges: []ToolCharge{{
			Tool:              "search",
			Unit:              "call",
			Quantity:          1,
			UnitPriceMicro:    7000,
			AmountMinor:       7,
			ProviderCostMicro: 750,
			Status:            "succeeded",
		}},
	})
	requireNoError(t, err, "Settle with tool charges")

	if body["amount_minor"] != float64(2407) {
		t.Fatalf("amount_minor = %v, want 2407 (token + tool)", body["amount_minor"])
	}
	raw, ok := body["tool_charges"].([]any)
	if !ok || len(raw) != 1 {
		t.Fatalf("tool_charges = %#v, want one element", body["tool_charges"])
	}
	charge, ok := raw[0].(map[string]any)
	if !ok {
		t.Fatalf("tool_charges[0] = %#v", raw[0])
	}
	want := map[string]float64{
		"quantity":            1,
		"unit_price_micro":    7000,
		"amount_minor":        7,
		"provider_cost_micro": 750,
	}
	for field, value := range want {
		if charge[field] != value {
			t.Fatalf("tool_charges[0].%s = %v, want %v (charge %#v)", field, charge[field], value, charge)
		}
	}
	if charge["tool"] != "search" || charge["unit"] != "call" || charge["status"] != "succeeded" {
		t.Fatalf("tool_charges[0] identity = %#v", charge)
	}
}

func TestPlatformClientSettleOmitsEmptyToolCharges(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled","amount_minor":2400}`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		SettlementID:   "stl-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		UsageStatus:    "known",
	})
	requireNoError(t, err, "Settle")
	if _, exists := body["tool_charges"]; exists {
		t.Fatalf("token-only settle unexpectedly carries tool_charges: %#v", body)
	}
}

func TestPlatformClientSettleUsageWireShape(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/relay/reservations/res-1/settle" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled","amount_minor":2400}`)
	})
	client := mustPlatformClient(t, cfg)

	upstreamCost := int64(1616)
	result, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		SettlementID:   "stl-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		UsageStatus:    "known",
		Usage: &UsageStats{
			Model:             "deepseek-v4-pro",
			Requests:          1,
			InputTokens:       33404,
			OutputTokens:      256,
			CacheReadTokens:   8192,
			CacheWriteTokens:  0,
			UpstreamCostMinor: &upstreamCost,
		},
	})
	requireNoError(t, err, "Settle")
	if result.Status != "settled" || result.AmountMinor != 2400 {
		t.Fatalf("unexpected result: %+v", result)
	}
	raw, ok := body["usage"]
	if !ok {
		t.Fatalf("settle body lacks usage: %+v", body)
	}
	usageBody, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("usage = %T, want a JSON object", raw)
	}
	for key, want := range map[string]any{
		"model":               "deepseek-v4-pro",
		"requests":            float64(1),
		"input_tokens":        float64(33404),
		"output_tokens":       float64(256),
		"cache_read_tokens":   float64(8192),
		"cache_write_tokens":  float64(0),
		"upstream_cost_minor": float64(1616),
	} {
		if got := usageBody[key]; got != want {
			t.Errorf("usage.%s = %v, want %v", key, got, want)
		}
	}
}

func TestPlatformClientSettleOmitsAbsentUsage(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled"}`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		UsageStatus:    "known",
	})
	requireNoError(t, err, "Settle")
	if raw, ok := body["usage"]; ok {
		t.Fatalf("usage must be omitted when absent, got %v", raw)
	}
	// The existing fields are unchanged by the new optional object.
	if body["amount_minor"] != float64(2400) || body["usage_status"] != "known" {
		t.Fatalf("unexpected settle body: %+v", body)
	}
}

func TestPlatformClientSettleOmitsUnknownUsageCost(t *testing.T) {
	var body map[string]any
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, http.StatusOK, `{"status":"settled"}`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		UsageStatus:    "known",
		Usage: &UsageStats{
			Model:        "deepseek-v4-pro",
			Requests:     1,
			InputTokens:  10,
			OutputTokens: 2,
		},
	})
	requireNoError(t, err, "Settle")
	raw, ok := body["usage"]
	if !ok {
		t.Fatalf("settle body lacks usage: %+v", body)
	}
	usageBody, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("usage = %T, want a JSON object", raw)
	}
	if cost, ok := usageBody["upstream_cost_minor"]; ok {
		t.Fatalf("unknown upstream cost must be omitted, got %v", cost)
	}
	if usageBody["model"] != "deepseek-v4-pro" || usageBody["input_tokens"] != float64(10) {
		t.Fatalf("unexpected usage body: %+v", usageBody)
	}
}

func TestPlatformClientSettleRejectsInvalidUsage(t *testing.T) {
	calls := 0
	_, cfg := newPlatformTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(t, w, http.StatusOK, `{"status":"settled"}`)
	})
	client := mustPlatformClient(t, cfg)

	_, err := client.Settle(context.Background(), SettleRequest{
		RequestID:      "req-1",
		IdempotencyKey: "settle:req-1",
		ReservationID:  "res-1",
		AmountMinor:    2400,
		Currency:       "CREDIT",
		UsageStatus:    "known",
		Usage: &UsageStats{
			Model:    "deepseek-v4-pro",
			Requests: 0,
		},
	})
	if !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("Settle error = %v, want ErrInvalidPlan", err)
	}
	if calls != 0 {
		t.Fatalf("platform calls = %d, want 0: an invalid usage object must not be sent", calls)
	}
}
