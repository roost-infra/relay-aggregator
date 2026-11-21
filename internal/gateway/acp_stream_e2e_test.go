package gateway_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
)

// TestACPStreamingFoldExecutesCompressAndReplaysAnswer is the streaming twin of
// the non-streaming fold test: the model returns the compress tool call inside
// the SSE stream, the relay executes it (folding the sentinel), re-requests,
// and the client only sees the final answer — never the hidden tool call.
func TestACPStreamingFoldExecutesCompressAndReplaysAnswer(t *testing.T) {
	t.Parallel()
	const session = "stream-fold-1"
	sentinel := "STREAM_SENTINEL_" + strings.Repeat("x", 30000)
	summary := "folded streaming summary of the consumed sentinel range for the relay test."

	args, err := json.Marshal(map[string]string{
		"content": "m00002–m00005 stream fold\n" + summary,
	})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	store := newACPSpyStore()
	h := newHarness(t, harnessOptions{
		mutateConfig: enableACP(false, acpNudgeOverrides()),
		acpStore:     store,
	})
	seedACPNudgeStateWithUsage(t, store, session, 5500)

	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeStream,
		InputTokens:  6000,
		OutputTokens: 40,
		ToolCalls:    []upstreammock.ToolCall{{ID: "call_stream_cmp", Name: "compress", Arguments: string(args)}},
	})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode: upstreammock.ModeStream,
		// The model echoes the render tag back in prose; the relay must strip
		// it from the stream while leaving the rest of the chunks intact.
		StreamChunks: []string{"folded", " \x3cacp tokens=\"3\" type=\"text\"\x3em00001\x3c/acp\x3e", "-ok"},
		InputTokens:  3000,
		OutputTokens: 20,
	})

	body := chatHistoryWithExtra(sentinel, "")
	body = strings.Replace(body, `"max_tokens":64`, `"max_tokens":64,"stream":true`, 1)
	response, responseBody := h.chat(body, map[string]string{"X-Roost-Session": session})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, responseBody)
	}
	if !strings.Contains(string(responseBody), `"content":"folded"`) ||
		!strings.Contains(string(responseBody), `"content":"-ok"`) {
		t.Fatalf("client did not receive the final streamed answer: %s", responseBody)
	}
	if strings.Contains(string(responseBody), "call_stream_cmp") || strings.Contains(string(responseBody), `"tool_calls"`) {
		t.Fatalf("hidden compress tool call leaked to the client: %s", responseBody)
	}
	if strings.Contains(string(responseBody), "acp tokens") || strings.Contains(string(responseBody), `\u003cacp`) {
		t.Fatalf("echoed render tag leaked to the client: %s", responseBody)
	}

	requests := h.upstreams[0].Requests()
	if len(requests) < 2 {
		t.Fatalf("upstream rounds = %d, want a compress follow-up", len(requests))
	}
	followup := requests[1].Body
	if strings.Contains(followup, "STREAM_SENTINEL_") {
		t.Fatal("follow-up still carries the folded sentinel")
	}
	if !strings.Contains(followup, summary) {
		t.Fatalf("follow-up is missing the model summary: %.400s", followup)
	}

	if _, saves := store.counts(); saves == 0 {
		t.Fatal("streaming fold was not persisted")
	}
	state := store.lastState
	if len(state.Blocks) == 0 {
		t.Fatal("streaming fold did not create a block")
	}
	if len(state.CacheSamples) == 0 || state.CacheSamples[len(state.CacheSamples)-1].Input != 3000 {
		t.Fatalf("stream usage ledger was not recorded: %+v", state.CacheSamples)
	}
}

// TestACPNonStreamingStripsEchoedRenderTag verifies the same filter on the
// non-streaming response path (loop.Success.Body) when the ACP lane rendered
// tags into the history.
func TestACPNonStreamingStripsEchoedRenderTag(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{mutateConfig: enableACP(false, nil)})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		Content:      "before \x3cacp tokens=\"3\" type=\"text\"\x3em00001\x3c/acp\x3e after",
		InputTokens:  20,
		OutputTokens: 10,
	})
	response, body := h.chat(chatRequestBody(64), map[string]string{"X-Roost-Session": "echo-1"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
	text := string(body)
	if strings.Contains(text, "acp tokens") || strings.Contains(text, `\u003cacp`) {
		t.Fatalf("echoed render tag leaked: %s", text)
	}
	if !strings.Contains(text, "before ") || !strings.Contains(text, " after") {
		t.Fatalf("prose was damaged: %s", text)
	}
}
