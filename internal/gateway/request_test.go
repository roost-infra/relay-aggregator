package gateway

import (
	"encoding/json"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func int64Ptr(v int64) *int64 { return &v }

func TestEstimateInputTokens(t *testing.T) {
	t.Parallel()
	req := &chatCompletionRequest{
		Model: "placeholder-chat",
		Messages: []chatMessage{
			{Role: "user", Content: json.RawMessage(`"hello world"`)},
			{Role: "assistant", Content: json.RawMessage(`"general kenobi"`)},
		},
	}
	got := estimateInputTokens(req)
	// 3 overhead + 2*(4 overhead) + ceil(13/4) + ceil(16/4) = 3+8+4+4 = 19
	if got != 19 {
		t.Fatalf("estimateInputTokens = %d, want 19", got)
	}
}

func TestOutputCap(t *testing.T) {
	t.Parallel()
	newHandler := func(requireMax bool) *Handler {
		return &Handler{deps: Deps{Config: &config.Config{Billing: config.BillingConfig{
			RequireMaxTokens:       requireMax,
			DefaultMaxOutputTokens: 100,
		}}}}
	}

	h := newHandler(true)
	if _, err := h.outputCap(&chatCompletionRequest{}); err == nil {
		t.Fatal("outputCap without max_tokens = nil error, want required error")
	}
	cap, err := h.outputCap(&chatCompletionRequest{MaxTokens: int64Ptr(50)})
	if err != nil || cap != 50 {
		t.Fatalf("outputCap(50) = %d err=%v, want 50", cap, err)
	}
	cap, err = h.outputCap(&chatCompletionRequest{MaxTokens: int64Ptr(1000)})
	if err != nil || cap != 100 {
		t.Fatalf("outputCap(1000) = %d err=%v, want capped to 100", cap, err)
	}
	if _, err := h.outputCap(&chatCompletionRequest{MaxTokens: int64Ptr(-1)}); err == nil {
		t.Fatal("negative max_tokens accepted")
	}

	optional := newHandler(false)
	if cap, err := optional.outputCap(&chatCompletionRequest{}); err != nil || cap != 100 {
		t.Fatalf("optional outputCap default = %d err=%v, want 100", cap, err)
	}
	if cap, err := optional.outputCap(&chatCompletionRequest{MaxCompletionTokens: int64Ptr(20)}); err != nil || cap != 20 {
		t.Fatalf("max_completion_tokens cap = %d err=%v, want 20", cap, err)
	}
}

func TestBearerToken(t *testing.T) {
	t.Parallel()
	if token, err := bearerToken("Bearer sk-test"); err != nil || token != "sk-test" {
		t.Fatalf("bearerToken = %q err=%v", token, err)
	}
	if token, err := bearerToken("bearer   sk-test  "); err != nil || token != "sk-test" {
		t.Fatalf("lowercase bearer = %q err=%v", token, err)
	}
	for _, header := range []string{"", "Basic abc", "Bearer", "Bearer   "} {
		if _, err := bearerToken(header); err == nil {
			t.Fatalf("bearerToken(%q) = nil error, want error", header)
		}
	}
}

func TestParseChatRequestValidation(t *testing.T) {
	t.Parallel()
	if _, err := parseChatRequest([]byte(`{`)); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	if _, err := parseChatRequest([]byte(`{"model":""}`)); err == nil {
		t.Fatal("empty model accepted")
	}
	if _, err := parseChatRequest([]byte(`{"model":"m"}`)); err == nil {
		t.Fatal("missing messages accepted")
	}
	if _, err := parseChatRequest([]byte(`{"model":"m","messages":[{}]}`)); err == nil {
		t.Fatal("missing role accepted")
	}
	req, err := parseChatRequest([]byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("parseChatRequest: %v", err)
	}
	if !req.Stream {
		t.Fatal("stream flag not parsed")
	}
}
