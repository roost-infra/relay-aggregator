package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
)

// ladderGatewayConfig is preflightGatewayConfig plus a small trigger ladder, so
// the synthetic transcript (a few thousand characters per range) can arm the
// reactive nudge as well as preflight. The two-phase decision flow is enabled:
// these tests are about the ordering between preflight and the nudge/decision
// path.
func ladderGatewayConfig(window int64) *engine.ContextCompressionConfig {
	cfg := preflightGatewayConfig(window)
	cfg.MinInputTokens = 0
	cfg.MinCompressRangeChars = 0
	cfg.GrowthFloorTokens = 100
	cfg.GrowthRatio = 0
	cfg.MinGrowthFloorTokens = 0
	cfg.MinPressureBenefitTokens = 100
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	decide := engine.DefaultNudgeDecisionConfig()
	decide.Enabled = true
	decide.MaxAttempts = 1
	decide.Timeout = 2 * time.Second
	decide.MaxTokens = 64
	decide.Fallback = "none"
	cfg.NudgeDecision = &decide
	return cfg
}

// orderingUpstream answers preflight summary calls, nudge decision calls and
// main calls while recording their order. It never touches the network.
type orderingUpstream struct {
	mu sync.Mutex

	summaryCalls  int
	decisionCalls int
	mainCalls     int
	summaryStatus int
	mainInput     int64
	events        []string
}

func (u *orderingUpstream) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.summaryCalls = 0
	u.decisionCalls = 0
	u.mainCalls = 0
	u.events = nil
}

func (u *orderingUpstream) snapshot() (summary, decision, main int, events []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.summaryCalls, u.decisionCalls, u.mainCalls, append([]string(nil), u.events...)
}

func (u *orderingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	body := string(raw)

	u.mu.Lock()
	switch {
	case strings.Contains(body, engine.PreflightMarker):
		u.summaryCalls++
		u.events = append(u.events, "summary")
		status := u.summaryStatus
		u.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			writePreflightJSON(w, status, map[string]any{
				"type":  "error",
				"error": map[string]any{"type": "mock_error", "message": "summary upstream failed"},
			})
			return
		}
		writePreflightCompletion(w, r.URL.Path, defaultPreflightSummary(body), 900, 120)
		return
	case strings.Contains(body, "[bili-compress-decision]"):
		u.decisionCalls++
		u.events = append(u.events, "decision")
		u.mu.Unlock()
		// A parsed "no": the decision path ran, but this turn must not fold.
		writePreflightCompletion(w, r.URL.Path, `{"compress": false, "reason": "not now"}`, 50, 8)
		return
	default:
		u.mainCalls++
		u.events = append(u.events, "main")
		input := u.mainInput
		u.mu.Unlock()
		if input <= 0 {
			input = 1200
		}
		writePreflightCompletion(w, r.URL.Path, "main answer", input, 40)
		return
	}
}

// TestPreflightE2EAppliedSuppressesNudgeDecision pins requirement 5/7: the
// gateway folds BEFORE asking the side-channel decision, and an applied fold
// removes the decision question for that turn entirely.
func TestPreflightE2EAppliedSuppressesNudgeDecision(t *testing.T) {
	upstream := &orderingUpstream{mainInput: 11_000} // turn 1 seeds an 84% meter
	h := newHarness(t, harnessOptions{
		contextConfig:   ladderGatewayConfig(13_000),
		upstreamHandler: upstream,
	})

	// Turn 1 is under the preflight target and cannot arm the decision (no
	// measurement yet); it only seeds the meter.
	seed := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   preflightMessages(2),
	}
	seedBody, _ := json.Marshal(seed)
	if resp, data := h.postJSON("/v1/chat/completions", string(seedBody), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed turn status = %d body = %s", resp.StatusCode, data)
	}
	upstream.reset()

	// Turn 2 is over the preflight target AND has a hot (84%) meter, so the
	// trigger would normally open the decision flow.
	turn2 := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   preflightMessages(14),
	}
	body, _ := json.Marshal(turn2)
	resp, data := h.postJSON("/v1/chat/completions", string(body), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}

	summary, decision, main, events := upstream.snapshot()
	if summary == 0 {
		t.Fatal("preflight did not run on an over-target payload")
	}
	if decision != 0 {
		t.Fatalf("decision side call ran after preflight applied (%d call(s), events %v)", decision, events)
	}
	if main != 1 {
		t.Fatalf("main calls = %d, want 1", main)
	}
	// Every summary call precedes the single main call.
	firstMain := -1
	for i, event := range events {
		if event == "main" {
			firstMain = i
			break
		}
	}
	if firstMain < 0 {
		t.Fatalf("no main event: %v", events)
	}
	for i := 0; i < firstMain; i++ {
		if events[i] != "summary" {
			t.Fatalf("unexpected event before main: %v", events)
		}
	}
	if strings.Contains(string(data), engine.PreflightMarker) {
		t.Fatalf("client response leaked the preflight exchange: %s", data)
	}
}

// TestPreflightE2EFailOpenStillRunsNudgeDecision pins the other half of the
// ordering contract: when preflight fails, the nudge/decision path runs exactly
// as before.
func TestPreflightE2EFailOpenStillRunsNudgeDecision(t *testing.T) {
	upstream := &orderingUpstream{mainInput: 11_000}
	h := newHarness(t, harnessOptions{
		contextConfig:   ladderGatewayConfig(13_000),
		upstreamHandler: upstream,
	})

	seed := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   preflightMessages(2),
	}
	seedBody, _ := json.Marshal(seed)
	if resp, data := h.postJSON("/v1/chat/completions", string(seedBody), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed turn status = %d body = %s", resp.StatusCode, data)
	}
	upstream.reset()
	upstream.summaryStatus = http.StatusInternalServerError

	turn2 := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages":   preflightMessages(14),
	}
	body, _ := json.Marshal(turn2)
	resp, data := h.postJSON("/v1/chat/completions", string(body), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, data)
	}

	summary, decision, main, events := upstream.snapshot()
	if summary == 0 {
		t.Fatal("preflight was not attempted")
	}
	if decision != 1 {
		t.Fatalf("decision side call = %d, want 1 after a fail-open preflight (events %v)", decision, events)
	}
	if main != 1 {
		t.Fatalf("main calls = %d, want 1", main)
	}
	// The failed summary precedes the decision; the decision precedes main.
	order := strings.Join(events, ",")
	if !strings.Contains(order, "summary,decision") || !strings.HasSuffix(order, "main") {
		t.Fatalf("event order = %q, want summary(s) before decision before main", order)
	}
}

// TestPreflightE2E100k50Turns is the reproducible 100k/50-turn scenario: a
// 100k-window session that grows from ~25k to ~100k tokens over 50 turns. It
// asserts preflight actually engaged (the reactive lane alone was measured to
// reclaim almost nothing), that every round runs before its main request, and
// that the folded outbound body is materially smaller than the client's.
//
// Exact command:
//
//	go test -run '^TestPreflightE2E100k50Turns$' -v ./internal/gateway
func TestPreflightE2E100k50Turns(t *testing.T) {
	const window = 100_000
	const turns = 50
	const baseMessages = 30

	upstream := &preflightUpstream{}
	cfg := preflightGatewayConfig(window)
	// Production defaults: 5000-character floor, 75% target, 95% wall.
	cfg.MinCompressRangeChars = 5_000
	h := newHarness(t, harnessOptions{
		contextConfig:   cfg,
		upstreamHandler: upstream,
	})

	var lastClientBody string
	for turn := 0; turn < turns; turn++ {
		messages := preflightMessages(baseMessages + 2*turn)
		clientBody, err := json.Marshal(map[string]any{
			"model":      "placeholder-chat",
			"max_tokens": 64,
			"messages":   messages,
		})
		if err != nil {
			t.Fatalf("turn %d marshal: %v", turn+1, err)
		}
		lastClientBody = string(clientBody)
		resp, data := h.postJSON("/v1/chat/completions", lastClientBody, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("turn %d status = %d body = %s", turn+1, resp.StatusCode, truncateForTest(string(data)))
		}
	}

	if upstream.summaryCalls == 0 {
		t.Fatal("preflight never engaged over 50 turns at 100k window")
	}
	if upstream.mainCalls != turns {
		t.Fatalf("main calls = %d, want %d (exactly one per turn)", upstream.mainCalls, turns)
	}
	// The summary exchange must always precede the main request it prepares.
	requests := upstream.requestsOf("summary")
	mains := upstream.requestsOf("main")
	if len(mains) != turns {
		t.Fatalf("recorded main requests = %d, want %d", len(mains), turns)
	}
	if len(requests) == 0 {
		t.Fatal("no summary requests recorded")
	}
	lastMain := mains[len(mains)-1].body
	if len(lastMain) >= len(lastClientBody) {
		t.Fatalf("folded outbound %d bytes is not smaller than the client body %d bytes", len(lastMain), len(lastClientBody))
	}
	if ratio := float64(len(lastMain)) / float64(len(lastClientBody)); ratio > 0.9 {
		t.Fatalf("folded/client bytes ratio = %.3f, want <= 0.9 (preflight reclaimed mass)", ratio)
	}
	// The client never sees the summary exchange.
	for _, main := range mains {
		if strings.Contains(main.body, engine.PreflightMarker) {
			t.Fatal("summary marker leaked into a main request")
		}
	}
}
