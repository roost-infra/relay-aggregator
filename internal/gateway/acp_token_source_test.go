package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
)

// TestACPUsageTokensSuppressDeterministicTruncation is the "compression is
// model-decided" regression for the safety valve: with no upstream sample the
// adapter falls back to the raw-body estimate, and a history whose estimate
// crosses truncate.threshold is clipped deterministically. Once the host passes
// the last upstream-measured input, the same history stays intact because the
// provider never saw it over the limit.
func TestACPUsageTokensSuppressDeterministicTruncation(t *testing.T) {
	t.Parallel()
	// Truncation keeps a short prefix and suffix and elides the middle, so the
	// probe marker sits in the elided region, not at the tail.
	middle := "MIDDLE-OF-USER-TURN"
	messages := []any{map[string]any{"role": "system", "content": "system prompt"}}
	for round := 1; round <= 8; round++ {
		text := fmt.Sprintf("user turn %d ", round) +
			strings.Repeat("relay gateway context compression evaluation. ", 160) + middle +
			strings.Repeat("relay gateway context compression evaluation. ", 160)
		messages = append(messages,
			map[string]any{"role": "user", "content": text},
			map[string]any{"role": "assistant", "content": "reply"},
		)
	}
	raw, err := json.Marshal(map[string]any{"model": "deepseek-chat", "messages": messages})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	cfg := acp.DefaultConfig(22000, acp.ConfigOverrides{})
	parsed, _ := acp.ParseWireJSON(string(raw))

	estimated, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "token-source",
	})
	if err != nil {
		t.Fatalf("estimate transform: %v", err)
	}
	if estimated.Metadata.TokenCountSource != "estimate" {
		t.Fatalf("source = %q, want estimate", estimated.Metadata.TokenCountSource)
	}
	// Only the protected tail (last three messages) keeps the marker.
	if got := strings.Count(estimated.BodyJSON(), middle); got >= 8 {
		t.Fatalf("test setup: the estimate lane did not truncate (markers=%d before=%d after=%d)",
			got, estimated.Metadata.TokensBefore, estimated.Metadata.TokensAfter)
	}

	measured, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolOpenAI, parsed, acp.CreateInitialState(), acp.RelayAdapterOptions{
		Enabled: true, Config: cfg, SessionID: "token-source", UsageTokens: 4000,
	})
	if err != nil {
		t.Fatalf("usage transform: %v", err)
	}
	if measured.Metadata.TokenCountSource != "usage" {
		t.Fatalf("source = %q, want usage", measured.Metadata.TokenCountSource)
	}
	if got := strings.Count(measured.BodyJSON(), middle); got != 8 {
		t.Fatalf("history was clipped even though the provider never saw it over the limit (markers=%d, want 8)", got)
	}
}
