package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

func TestACPModelCompressRebuildsNextTurnWithoutRawSentinel(t *testing.T) {
	sentinel := "SENTINEL_RAW_" + strings.Repeat("x", 30000)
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
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, acpNudgeOverrides()),
		acpStore:        store,
		upstreamHandler: handler,
	})
	// The compression surface is only advertised when the kernel arms the
	// nudge (upstream keeps no-growth turns fold-free). Seed a usage-grade
	// baseline just under the tiny window so this request is armed.
	seedACPNudgeStateWithUsage(t, store, "compact-1", 5500)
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

// contextStoreSpy counts entries into the legacy context-compression engine's
// session store. A live Prepare for an eligible request acquires the session
// lock before reading state, so a zero count proves the engine was never asked
// to prepare this request. The embedded store keeps every other method real.
type contextStoreSpy struct {
	session.Store

	mu    sync.Mutex
	locks int
}

func newContextStoreSpy() *contextStoreSpy {
	return &contextStoreSpy{Store: session.NewMemoryStore()}
}

func (spy *contextStoreSpy) Lock(ctx context.Context, key session.Key, ttl time.Duration) (func(), error) {
	spy.mu.Lock()
	spy.locks++
	spy.mu.Unlock()
	return spy.Store.Lock(ctx, key, ttl)
}

func (spy *contextStoreSpy) lockCount() int {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	return spy.locks
}

// TestACPNudgeInjectionDrivesModelCompression covers the end-to-end nudge
// loop: the rendered nudge is inserted into the latest user message, the
// compression tools are advertised, the model's compress call is executed by
// the relay, and the follow-up request carries the compressed body. The
// legacy context-compression engine is installed but must never see the
// request.
func TestACPNudgeInjectionDrivesModelCompression(t *testing.T) {
	sentinel := "SENTINEL_NUDGE_" + strings.Repeat("z", 600)
	big := sentinel + " " + strings.Repeat("context detail ", 1400)
	request := acpNudgeChatBody(big)

	var mu sync.Mutex
	var bodies []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		bodies = append(bodies, body)
		n := len(bodies)
		mu.Unlock()
		if n != 1 {
			writeChatText(w, "compressed-ok")
			return
		}
		lo, hi, ok := firstNudgeRange(body)
		if !ok {
			t.Errorf("first upstream request has no rendered nudge range: %.4000s", body)
			writeChatText(w, "no-range")
			return
		}
		args, _ := json.Marshal(map[string]string{
			"content": lo + "-" + hi + " consumed\nfolded summary for the nudge injection e2e test case.",
		})
		writeChatToolCall(w, "call_nudge", "compress", string(args))
	})

	store := newACPSpyStore()
	seedACPNudgeState(t, store)
	spy := newContextStoreSpy()
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, acpNudgeOverrides()),
		acpStore:        store,
		contextConfig:   compressionEngineConfig(),
		contextStore:    spy,
		upstreamHandler: handler,
		logger:          logger,
	})
	resp, body := h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}

	mu.Lock()
	seen := append([]string(nil), bodies...)
	mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("upstream rounds = %d, want a compress follow-up; last %.1200s", len(seen), last(seen))
	}
	first := seen[0]
	if !strings.Contains(first, "Context limit reached — compress now.") {
		t.Fatalf("first upstream body is missing the emergency nudge text: %.1200s", first)
	}
	if !bodyAdvertisesTool(t, first, "compress") {
		t.Fatalf("first upstream body does not advertise the compress tool: %.1200s", first)
	}
	if !strings.Contains(first, sentinel) {
		t.Fatal("the first upstream body lost the client's raw sentinel")
	}
	if seen[1] == first {
		t.Fatal("follow-up request reused the uncompressed body")
	}
	if strings.Contains(seen[1], sentinel) {
		t.Fatalf("follow-up still carries the compressed sentinel: %.1200s", seen[1])
	}
	if got := spy.lockCount(); got != 0 {
		t.Fatalf("legacy context engine was called %d times while acp was active", got)
	}

	records := logger.fieldsForMessage("acp_nudge_injected")
	if len(records) != 1 {
		t.Fatalf("acp_nudge_injected records = %d, want 1", len(records))
	}
	got := records[0]
	if got.ACPProtocol != string(acp.RelayProtocolOpenAI) {
		t.Fatalf("nudge log protocol = %q", got.ACPProtocol)
	}
	if got.ACPNudgeReason == "" {
		t.Fatal("nudge log is missing the decision reason")
	}
	if got.ACPNudgeChars <= 0 {
		t.Fatalf("nudge log chars = %d", got.ACPNudgeChars)
	}
	if logger.hasMessage("acp nudge injection failed") || logger.hasMessage("acp nudge not injectable") {
		t.Fatal("nudge injection logged a failure")
	}
}

// TestACPSkipsLegacyCompressorActiveAndShadow pins the lane split: any valid
// ACP session key keeps the legacy compression engine out of the request,
// while a blank session header still uses it. The control subtest keeps the
// spy honest.
func TestACPSkipsLegacyCompressorActiveAndShadow(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		shadow     bool
		withHeader bool
		wantLocks  bool
	}{
		{name: "active", shadow: false, withHeader: true, wantLocks: false},
		{name: "shadow", shadow: true, withHeader: true, wantLocks: false},
		{name: "control blank session", shadow: false, withHeader: false, wantLocks: true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spy := newContextStoreSpy()
			h := newHarness(t, harnessOptions{
				mutateConfig:    enableACP(tc.shadow, nil),
				acpStore:        newACPSpyStore(),
				contextConfig:   compressionEngineConfig(),
				contextStore:    spy,
				upstreamHandler: upstreamMock().Handler(),
			})
			headers := map[string]string(nil)
			if tc.withHeader {
				headers = map[string]string{"X-Roost-Session": acpTestSession}
			}
			resp, body := h.chat(chatCompressionBody(false), headers)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d body %s", resp.StatusCode, body)
			}
			if got := spy.lockCount() > 0; got != tc.wantLocks {
				t.Fatalf("legacy engine lock count = %d, wantLocks %v", spy.lockCount(), tc.wantLocks)
			}
		})
	}
}

func acpNudgeOverrides() *config.ACPConfigOverrides {
	// 6000 is low enough that the ~5.4K-token compressible message is pressure,
	// but its usage (~90%) stays under the 95% emergency-truncation wall:
	// truncating a message re-derives its content-addressed id, which would
	// dead-ref the compressed range.
	limit := 6000
	preserveMessages := 1
	preserveTokens := 0
	return &config.ACPConfigOverrides{
		ModelContextLimit:      &limit,
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
	}
}

func acpNudgeChatBody(big string) string {
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages": []map[string]string{
			// The first user message is pinned by the kernel's prune pass, so
			// the compressible sentinel lives in a later user turn.
			{"role": "user", "content": "opening task"},
			{"role": "assistant", "content": "ack zero"},
			{"role": "user", "content": big},
			{"role": "assistant", "content": "ack one"},
			{"role": "user", "content": "latest question"},
		},
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

// seedACPNudgeState places the session two estimate-only rounds deep, so the
// next pressure nudge is not deferred by the estimate-hold backstop. The low
// model_context_limit in acpNudgeOverrides then makes the oversized
// compressible message cross the pressure threshold.
func seedACPNudgeState(t *testing.T, store *acpSpyStore) {
	t.Helper()
	sum := sha256.Sum256([]byte(testAPIKey))
	key, err := acpstore.KeyFromHeader(testSubject, "key:"+hex.EncodeToString(sum[:16]), acpTestSession)
	if err != nil {
		t.Fatalf("session key: %v", err)
	}
	state := acp.CreateInitialState()
	streak := 2
	state.Nudge.EstimateHoldStreak = &streak
	if err := store.inner.Save(context.Background(), key, *state, time.Hour); err != nil {
		t.Fatalf("seed acp state: %v", err)
	}
}

// seedACPNudgeStateWithUsage seeds a session whose previous turn was measured
// by the provider at the given input size, so the tiny-window nudge is armed
// on the next request without relying on the estimate lane.
func seedACPNudgeStateWithUsage(t *testing.T, store *acpSpyStore, session string, usage int64) {
	t.Helper()
	sum := sha256.Sum256([]byte(testAPIKey))
	key, err := acpstore.KeyFromHeader(testSubject, "key:"+hex.EncodeToString(sum[:16]), session)
	if err != nil {
		t.Fatalf("session key: %v", err)
	}
	state := acp.CreateInitialState()
	streak := 2
	state.Nudge.EstimateHoldStreak = &streak
	state.LastInputTokens = usage
	if err := store.inner.Save(context.Background(), key, *state, time.Hour); err != nil {
		t.Fatalf("seed acp state: %v", err)
	}
}

// firstNudgeRange extracts the actual compressible range from the injected
// nudge block. The response's own tool description contains example refs, so a
// whole-body regex would match an example instead of a live range.
func firstNudgeRange(body string) (string, string, bool) {
	var decoded struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil || len(decoded.Messages) == 0 {
		return "", "", false
	}
	last := decoded.Messages[len(decoded.Messages)-1]
	text := ""
	if err := json.Unmarshal(last.Content, &text); err != nil {
		var parts []struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(last.Content, &parts); err != nil {
			return "", "", false
		}
		for _, part := range parts {
			text += part.Text
		}
	}
	pattern := regexp.MustCompile(`Compressible ranges \([^)]*\):\n\s*(m\d{5})–(m\d{5})`)
	match := pattern.FindStringSubmatch(text)
	if len(match) != 3 {
		return "", "", false
	}
	return match[1], match[2], true
}

// bodyAdvertisesTool reports whether a provider request body lists the named
// tool in its protocol-native tool container.
func bodyAdvertisesTool(t *testing.T, body, name string) bool {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	switch tools := decoded["tools"].(type) {
	case []any:
		for _, entry := range tools {
			object, _ := entry.(map[string]any)
			if function, ok := object["function"].(map[string]any); ok {
				if function["name"] == name {
					return true
				}
				continue
			}
			if object["name"] == name {
				return true
			}
		}
	}
	return false
}
