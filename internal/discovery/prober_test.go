package discovery

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type allowAllPolicy struct{}

func (allowAllPolicy) CheckIP(net.IP) error { return nil }

func newTestProber(t *testing.T, server *httptest.Server) *Prober {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	prober, err := NewProber(ProberOptions{
		Timeout:   time.Second,
		Policy:    allowAllPolicy{},
		TLSConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	})
	if err != nil {
		t.Fatalf("NewProber: %v", err)
	}
	return prober
}

func newStationServer(t *testing.T, models []string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			writeJSONTest(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		data := make([]map[string]any, 0, len(models))
		for _, model := range models {
			data = append(data, map[string]any{"id": model, "object": "model"})
		}
		writeJSONTest(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	})
	mux.HandleFunc("GET /api/pricing", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONTest(w, http.StatusOK, map[string]any{
			"success": true,
			"data": []map[string]any{
				{"model_name": "gpt-4o-mini", "quota_type": 0, "model_ratio": 0.5, "completion_ratio": 2.0},
				{"model_name": "claude-3-5-sonnet", "quota_type": 0, "model_ratio": 1.5, "completion_ratio": 5.0},
			},
		})
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		writeJSONTest(w, http.StatusOK, map[string]any{
			"id":     "chatcmpl-test",
			"object": "chat.completion",
			"model":  payload.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "pong"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 1},
		})
	})
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	return server
}

func writeJSONTest(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func TestDiscoverModelsPricingAndChat(t *testing.T) {
	server := newStationServer(t, []string{"gpt-4o-mini", "claude-3-5-sonnet", "gpt-4o-mini"})
	prober := newTestProber(t, server)
	seed := Seed{ID: "station-a", BaseURL: server.URL + "/v1", KeyEnv: "STATION_A_KEY"}
	t.Setenv(seed.KeyEnv, "test-key")

	report := prober.Discover(context.Background(), seed, DiscoverOptions{FetchPricing: true, ChatModel: "gpt-4o-mini"})
	if report.Err != "" {
		t.Fatalf("Discover error: %s", report.Err)
	}
	if !report.Reachable {
		t.Fatal("station not reachable")
	}
	wantModels := []string{"claude-3-5-sonnet", "gpt-4o-mini"}
	if len(report.Models) != len(wantModels) || report.Models[0] != wantModels[0] || report.Models[1] != wantModels[1] {
		t.Fatalf("models = %v, want %v", report.Models, wantModels)
	}
	if report.Pricing == nil || !report.Pricing.Available {
		t.Fatalf("pricing = %+v, want available", report.Pricing)
	}
	if _, ok := report.Pricing.Ratios["gpt-4o-mini"]; !ok {
		t.Fatalf("pricing ratios = %v", report.Pricing.Ratios)
	}
	if report.Chat == nil || report.Chat.Err != "" || report.Chat.HTTPStatus != http.StatusOK {
		t.Fatalf("chat = %+v", report.Chat)
	}
	if report.Chat.InputTokens != 5 || report.Chat.OutputTokens != 1 {
		t.Fatalf("chat usage = %+v", report.Chat)
	}
}

func TestDiscoverBaseURLWithoutV1Suffix(t *testing.T) {
	server := newStationServer(t, []string{"gpt-4o-mini"})
	prober := newTestProber(t, server)
	seed := Seed{ID: "station-a", BaseURL: server.URL, KeyEnv: "STATION_A_KEY"}
	t.Setenv(seed.KeyEnv, "test-key")
	report := prober.Discover(context.Background(), seed, DiscoverOptions{})
	if report.Err != "" || len(report.Models) != 1 {
		t.Fatalf("Discover = %+v", report)
	}
}

func TestDiscoverRejectsUnauthorized(t *testing.T) {
	server := newStationServer(t, []string{"gpt-4o-mini"})
	prober := newTestProber(t, server)
	seed := Seed{ID: "station-a", BaseURL: server.URL + "/v1", KeyEnv: "STATION_A_KEY"}
	t.Setenv(seed.KeyEnv, "wrong-key")
	report := prober.Discover(context.Background(), seed, DiscoverOptions{})
	if report.Err == "" || !strings.Contains(report.Err, "401") {
		t.Fatalf("report = %+v, want 401 error", report)
	}
}

func TestDiscoverDoesNotFollowRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	prober := newTestProber(t, server)
	seed := Seed{ID: "station-a", BaseURL: server.URL + "/v1", KeyEnv: "STATION_A_KEY"}
	t.Setenv(seed.KeyEnv, "test-key")
	report := prober.Discover(context.Background(), seed, DiscoverOptions{})
	if report.Err == "" || !strings.Contains(report.Err, "redirect") {
		t.Fatalf("report = %+v, want redirect error", report)
	}
}

func TestStrictPolicyRejectsLoopbackStation(t *testing.T) {
	server := newStationServer(t, []string{"gpt-4o-mini"})
	prober, err := NewProber(ProberOptions{Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewProber: %v", err)
	}
	seed := Seed{ID: "station-a", BaseURL: server.URL + "/v1", KeyEnv: "STATION_A_KEY"}
	t.Setenv(seed.KeyEnv, "test-key")
	report := prober.Discover(context.Background(), seed, DiscoverOptions{})
	if report.Err == "" || !strings.Contains(report.Err, "forbidden") {
		t.Fatalf("report = %+v, want forbidden address error", report)
	}
}

func TestPricingUnavailableIsNotFatal(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONTest(w, http.StatusOK, map[string]any{"data": []map[string]any{{"id": "m1"}}})
	})
	mux.HandleFunc("GET /api/pricing", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONTest(w, http.StatusNotFound, map[string]any{"error": "not found"})
	})
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	prober := newTestProber(t, server)
	seed := Seed{ID: "station-a", BaseURL: server.URL + "/v1", KeyEnv: "STATION_A_KEY"}
	t.Setenv(seed.KeyEnv, "test-key")
	report := prober.Discover(context.Background(), seed, DiscoverOptions{FetchPricing: true})
	if report.Err != "" {
		t.Fatalf("Discover error: %s", report.Err)
	}
	if report.Pricing == nil || report.Pricing.Available {
		t.Fatalf("pricing = %+v, want unavailable", report.Pricing)
	}
	if !strings.Contains(report.Pricing.Note, "404") {
		t.Fatalf("note = %q, want status detail", report.Pricing.Note)
	}
}

func TestSanitizeBodyRedactsSecrets(t *testing.T) {
	got := sanitizeBody([]byte(`{"error":"bad key sk-1234567890abcdef"}`))
	if strings.Contains(got, "1234567890") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("sanitizeBody = %q", got)
	}
}
