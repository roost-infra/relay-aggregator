package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestACPModelCompressRebuildsNextTurnWithoutRawSentinel(t *testing.T) {
	sentinel := "SENTINEL_RAW_" + strings.Repeat("x", 6000)
	summary := "folded summary of the consumed range for the relay compaction test case."
	var mu sync.Mutex
	var bodies []string
	refPattern := regexp.MustCompile(`m\d{5}`)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		n := len(bodies)
		mu.Unlock()
		if n == 1 && strings.Contains(string(raw), "SENTINEL_RAW_") {
			ref := "m00002"
			if idx := strings.Index(string(raw), "SENTINEL_RAW_"); idx > 0 {
				window := string(raw)
				start := idx - 80
				if start < 0 {
					start = 0
				}
				if matches := refPattern.FindAllString(window[start:idx], -1); len(matches) > 0 {
					ref = matches[len(matches)-1]
				}
			}
			args, _ := json.Marshal(map[string]string{
				"content": ref + "-" + ref + " consumed\n" + summary,
			})
			writeChatToolCall(w, "call_cmp", "compress", string(args))
			return
		}
		writeChatText(w, "folded-ok")
	})

	store := newACPSpyStore()
	preserveMessages := 1
	preserveTokens := 0
	h := newHarness(t, harnessOptions{
		mutateConfig: enableACP(false, &config.ACPConfigOverrides{
			PreserveRecentMessages: &preserveMessages,
			PreserveRecentTokens:   &preserveTokens,
		}),
		acpStore:        store,
		upstreamHandler: handler,
	})
	first := chatHistory(sentinel)
	resp, body := h.chat(first, map[string]string{"X-Roost-Session": "compact-1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	mu.Lock()
	seen := append([]string(nil), bodies...)
	mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("upstream rounds = %d, want a compress follow-up; last %s", len(seen), last(seen))
	}
	if strings.Contains(seen[1], "SENTINEL_RAW_") {
		tail := seen[1]
		if len(tail) > 1500 {
			tail = tail[len(tail)-1500:]
		}
		t.Fatalf("follow-up still contains the raw sentinel, tail: %s", tail)
	}
	if !strings.Contains(seen[1], "folded summary") {
		t.Fatalf("follow-up is missing the validated summary: %.400s", seen[1])
	}

	second := chatHistory(sentinel) + ""
	second = chatHistoryWithExtra(sentinel, "next question")
	resp, body = h.chat(second, map[string]string{"X-Roost-Session": "compact-1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d body %s", resp.StatusCode, body)
	}
	mu.Lock()
	seen = append([]string(nil), bodies...)
	mu.Unlock()
	lastBody := seen[len(seen)-1]
	if strings.Contains(lastBody, "SENTINEL_RAW_") {
		t.Fatalf("next turn reconstructed the raw sentinel: %.400s", lastBody)
	}
	if !strings.Contains(lastBody, "folded summary") {
		t.Fatalf("next turn lost the summary: %.400s", lastBody)
	}
}

func TestACPPartialStreamDoesNotCommitState(t *testing.T) {
	store := newACPSpyStore()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, nil),
		acpStore:        store,
		upstreamHandler: handler,
	})
	payload := map[string]any{
		"model": "placeholder-chat", "max_tokens": 32, "stream": true,
		"messages": []map[string]string{{"role": "user", "content": "hello partial"}},
	}
	raw, _ := json.Marshal(payload)
	resp, _ := h.chat(string(raw), map[string]string{"X-Roost-Session": "partial-1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if _, saves := store.counts(); saves != 0 {
		t.Fatalf("partial stream saves = %d, want 0", saves)
	}
}

func chatHistory(sentinel string) string {
	return chatHistoryWithExtra(sentinel, "")
}

func chatHistoryWithExtra(sentinel, extra string) string {
	messages := []map[string]string{
		{"role": "user", "content": "opening"},
		{"role": "user", "content": sentinel},
		{"role": "assistant", "content": "ack-1"},
		{"role": "user", "content": "follow-up two"},
		{"role": "assistant", "content": "ack-2"},
		{"role": "user", "content": "follow-up three"},
	}
	if extra != "" {
		messages = append(messages, map[string]string{"role": "user", "content": extra})
	}
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   messages,
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func writeChatToolCall(w http.ResponseWriter, id, name, arguments string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": "chatcmpl-compress", "object": "chat.completion",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{"name": name, "arguments": arguments},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30},
	})
}

func writeChatText(w http.ResponseWriter, text string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": "chatcmpl-final", "object": "chat.completion",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 4, "total_tokens": 16},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func last(bodies []string) string {
	if len(bodies) == 0 {
		return ""
	}
	return bodies[len(bodies)-1]
}
