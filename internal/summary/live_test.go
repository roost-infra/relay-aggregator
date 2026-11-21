//go:build live

package summary

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveSummaryProvider is the opt-in external-provider smoke test. It is
// excluded from the normal build (`go test ./...` never runs it) and requires
// the operator's own key:
//
//	DEEPSEEK_API_KEY=... go test -tags=live ./internal/summary -run TestLiveSummaryProvider -count=1 -v
//
// It performs exactly one completion against the official DeepSeek endpoint,
// which DeepSeek may charge. It is safe to run from a development machine; it
// never touches a production relay or production data.
func TestLiveSummaryProvider(t *testing.T) {
	if strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) == "" {
		t.Skip("DEEPSEEK_API_KEY is not set; skipping the live summary-provider test")
	}
	provider, err := New(Config{
		Protocol:       ProtocolOpenAI,
		BaseURL:        DefaultBaseURL,
		Model:          DefaultModel,
		APIKeyEnv:      DefaultAPIKeyEnv,
		Timeout:        60 * time.Second,
		MinorUnitScale: 1_000_000,
		Price: Price{
			Currency:            DefaultCurrency,
			InputPerMillion:     DefaultInputPrice,
			OutputPerMillion:    DefaultOutputPrice,
			CacheReadPerMillion: DefaultCacheReadPrice,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	body := []byte(`{
		"model":"` + DefaultModel + `",
		"stream":false,
		"thinking":{"type":"disabled"},
		"max_tokens":128,
		"messages":[{"role":"user","content":"Reply with exactly one JSON object {\"ok\":true}. No prose, no code fence."}]
	}`)
	result := provider.Complete(ctx, body)
	if result.Phase != PhaseCompleted {
		t.Fatalf("live summary failed: phase=%q status=%d class=%q code=%q err=%v",
			result.Phase, result.HTTPStatus, result.ErrorClass, result.ErrorCode, result.Err)
	}
	if len(result.Body) == 0 {
		t.Fatal("live summary returned an empty body")
	}
	if !result.UsagePresent || result.CostMinor == nil {
		t.Fatalf("live summary did not report readable usage: usage_present=%t cost=%v", result.UsagePresent, result.CostMinor)
	}
	t.Logf("live summary ok: input=%d output=%d cache_read=%d cost_minor=%d",
		result.Usage.Input, result.Usage.Output, result.Usage.CacheRead, *result.CostMinor)
}
