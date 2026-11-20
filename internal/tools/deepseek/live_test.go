//go:build live

package deepseek

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

// TestLiveSearch is the opt-in provider smoke test. It is excluded from the
// normal build (`go test ./...` never runs it) and requires the operator's own
// key:
//
//	DEEPSEEK_API_KEY=... go test -tags=live ./internal/tools/deepseek -run TestLiveSearch -count=1 -v
//
// It performs exactly one search call, which DeepSeek may charge.
func TestLiveSearch(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
	if apiKey == "" {
		t.Skip("DEEPSEEK_API_KEY is not set; skipping the live DeepSeek tool test")
	}
	provider, err := New(Options{
		BaseURL:      DefaultBaseURL,
		APIKey:       apiKey,
		Timeout:      30 * time.Second,
		RetryBackoff: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	result, err := provider.Execute(ctx, tools.Call{
		ID:    "live-search-1",
		Name:  "search",
		Input: json.RawMessage(`{"query":"DeepSeek API tools documentation","count":1,"need_content":false}`),
		Model: "live-test",
	})
	if err != nil {
		t.Fatalf("live search: %v", err)
	}
	if !result.Billable || result.ErrorCode != "" {
		t.Fatalf("live search failed: code=%q status=%d content_is_valid_json=%t", result.ErrorCode, result.HTTPStatus, json.Valid(result.Content))
	}
	if !json.Valid(result.Content) {
		t.Fatalf("live search returned invalid JSON")
	}
	var payload struct {
		OK      bool  `json:"ok"`
		Results []any `json:"results"`
	}
	if err := json.Unmarshal(result.Content, &payload); err != nil {
		t.Fatalf("decode live search result: %v", err)
	}
	if !payload.OK {
		t.Fatalf("live search payload is not ok")
	}
	t.Logf("live search succeeded with %d result(s)", len(payload.Results))
}
