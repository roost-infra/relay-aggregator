package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// TestE2EInvalidKeyRejectedBeforeUpstream is a Phase 1 acceptance case: an
// invalid key is rejected before any upstream request is made.
func TestE2EInvalidKeyRejectedBeforeUpstream(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	resp, body := h.chat(chatRequestBody(2000), map[string]string{"Authorization": "Bearer invalid-key"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "unauthorized" {
		t.Fatalf("code = %q, want unauthorized", code)
	}
	if got := h.platform.CallCount(platformmock.OpReserve); got != 0 {
		t.Fatalf("reserve calls = %d, want 0", got)
	}
	for i, up := range h.upstreams {
		if got := up.RequestCount(); got != 0 {
			t.Fatalf("upstream[%d] requests = %d, want 0", i, got)
		}
	}
}

// TestE2EInsufficientBalanceRejectedEarly is a Phase 1 acceptance case: an
// obviously insufficient balance is rejected by the precheck, before reserve and
// before any upstream request.
func TestE2EInsufficientBalanceRejectedEarly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.platform.SetBalance(testSubject, 100)
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "insufficient_balance" {
		t.Fatalf("code = %q, want insufficient_balance", code)
	}
	if got := h.platform.CallCount(platformmock.OpReserve); got != 0 {
		t.Fatalf("reserve calls = %d, want 0", got)
	}
	for i, up := range h.upstreams {
		if got := up.RequestCount(); got != 0 {
			t.Fatalf("upstream[%d] requests = %d, want 0", i, got)
		}
	}
}

// TestE2EPlatformTimeoutFailsClosed is a Phase 1 acceptance case: a platform
// timeout rejects the request and no upstream sees it.
func TestE2EPlatformTimeoutFailsClosed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.platform.Fail(platformmock.OpIntrospect, platformmock.FaultTimeout, 1)
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "platform_unavailable" {
		t.Fatalf("code = %q, want platform_unavailable", code)
	}
	for i, up := range h.upstreams {
		if got := up.RequestCount(); got != 0 {
			t.Fatalf("upstream[%d] requests = %d, want 0", i, got)
		}
	}
}

// TestE2ESuccessSettlesExactlyOnce walks the full Phase 1 happy path: auth,
// reserve, route, forward, usage, settle and outbox ack.
func TestE2ESuccessSettlesExactlyOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	if requestID == "" {
		t.Fatal("missing X-Request-Id")
	}
	h.waitFor("request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	record := h.requestRecord(t, requestID)
	if record.ChargeStatus != usage.ChargeSettled {
		t.Fatalf("charge_status = %s, want settled", record.ChargeStatus)
	}
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != 2400 {
		t.Fatalf("downstream revenue = %v, want 2400", record.DownstreamRevenueMinor)
	}
	if got := h.platform.Balance(testSubject); got != 10_000_000-2400 {
		t.Fatalf("platform balance = %d, want %d", got, 10_000_000-2400)
	}
	if effect := h.platform.LedgerEffect("settle:" + requestID); effect != 2400 {
		t.Fatalf("settlement ledger effect = %d, want 2400", effect)
	}
	attempts := h.attempts(t, requestID)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(attempts))
	}
	if attempts[0].Phase != usage.PhaseCompleted || attempts[0].CostStatus != usage.CostKnown {
		t.Fatalf("attempt = %+v, want completed/known", attempts[0])
	}
	if attempts[0].UpstreamCostMinor == nil || *attempts[0].UpstreamCostMinor != 2000 {
		t.Fatalf("attempt upstream cost = %v, want 2000", attempts[0].UpstreamCostMinor)
	}
	// Cheapest must choose the configured cheaper upstream.
	if h.upstreams[0].RequestCount() != 1 || h.upstreams[1].RequestCount() != 0 {
		t.Fatalf("upstream request counts = %d/%d, want 1/0", h.upstreams[0].RequestCount(), h.upstreams[1].RequestCount())
	}
}

// TestE2ETieredSettlementUsesActualPromptTokens covers the full gateway path:
// the tier is estimated for the reservation from the prompt estimate, then
// re-selected at settlement from the usage the upstream actually reported. The
// settle plan also carries the request start instant for peak evaluation.
func TestE2ETieredSettlementUsesActualPromptTokens(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{mutateConfig: func(cfg *config.Config) {
		cfg.Models[0].Tiers = []config.PriceTierConfig{
			{MaxInputTokens: 1000, InputMinorPerMillion: 1000000, OutputMinorPerMillion: 2000000},
			{MaxInputTokens: 0, InputMinorPerMillion: 2000000, OutputMinorPerMillion: 4000000},
		}
	}})
	h.upstreams[0].PushScenario(upstreammock.Scenario{
		Mode:         upstreammock.ModeSuccess,
		HTTPStatus:   http.StatusOK,
		Content:      "tiered response",
		InputTokens:  1001,
		OutputTokens: 500,
	})

	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("tiered request settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	plans := h.recorder.settlePlans()
	if len(plans) != 1 {
		t.Fatalf("settle plans = %d, want 1", len(plans))
	}
	if plans[0].RateCard == nil {
		t.Fatal("settle plan has no rate card")
	}
	if plans[0].RequestStartedAt.IsZero() {
		t.Fatal("settle plan has no request start instant")
	}
	// 1001 * 2.0 + 500 * 4.0 = 4002 upstream; 1.2x => 4802.4 -> 4802.
	record := h.requestRecord(t, requestID)
	if record.UpstreamCostMinor == nil || *record.UpstreamCostMinor != 4002 {
		t.Fatalf("upstream cost = %v, want 4002 from the long-context tier", record.UpstreamCostMinor)
	}
	if record.DownstreamRevenueMinor == nil || *record.DownstreamRevenueMinor != 4802 {
		t.Fatalf("downstream revenue = %v, want 4802", record.DownstreamRevenueMinor)
	}
	attempts := h.attempts(t, requestID)
	if len(attempts) != 1 || attempts[0].UpstreamCostMinor == nil || *attempts[0].UpstreamCostMinor != 4002 {
		t.Fatalf("attempts = %+v, want one attempt with upstream cost 4002", attempts)
	}
}

// TestE2EClientIdempotencyReplay ensures a repeated client key returns settlement
// metadata and does not forward a second time.
func TestE2EClientIdempotencyReplay(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	headers := map[string]string{"Idempotency-Key": "client-key-1"}
	resp, body := h.chat(chatRequestBody(2000), headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("settled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	resp2, body2 := h.chat(chatRequestBody(2000), headers)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %d, want 200; body=%s", resp2.StatusCode, body2)
	}
	var replay struct {
		RequestID string `json:"request_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(body2, &replay); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if replay.RequestID != requestID {
		t.Fatalf("replay request_id = %q, want %q", replay.RequestID, requestID)
	}
	total := 0
	for _, up := range h.upstreams {
		total += up.RequestCount()
	}
	if total != 1 {
		t.Fatalf("total upstream requests = %d, want 1", total)
	}
}

// TestE2EPreConnectFailureSwitchesUpstream is a Phase 1/2 acceptance case: a
// connection-before-send failure may switch to the second upstream.
func TestE2EPreConnectFailureSwitchesUpstream(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{breakUpstreams: map[int]bool{0: true}})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	attempts := h.attempts(t, requestID)
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(attempts))
	}
	if attempts[0].Phase != usage.PhasePreConnectFailed {
		t.Fatalf("first attempt phase = %s, want pre_connect_failed", attempts[0].Phase)
	}
	if attempts[0].CostStatus != usage.CostNotApplicable || attempts[0].UpstreamCostMinor != nil {
		t.Fatalf("first attempt cost = %+v, want not_applicable without amount", attempts[0])
	}
	if attempts[1].Phase != usage.PhaseCompleted || attempts[1].UpstreamID == attempts[0].UpstreamID {
		t.Fatalf("second attempt = %+v, want a different completed upstream", attempts[1])
	}
	if h.upstreams[1].RequestCount() != 1 {
		t.Fatalf("second upstream requests = %d, want 1", h.upstreams[1].RequestCount())
	}
}

// TestE2EAllPreConnectFailuresRelease is a Phase 1 acceptance case: when every
// attempt stops before any byte is sent the reservation is released.
func TestE2EAllPreConnectFailuresRelease(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{breakUpstreams: map[int]bool{0: true, 1: true}})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "upstream_unavailable" {
		t.Fatalf("code = %q, want upstream_unavailable", code)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("request released", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestReleased
	})
	h.waitFor("held funds released", 2*time.Second, func() bool {
		return h.platform.Held(testSubject) == 0
	})
	attempts := h.attempts(t, requestID)
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(attempts))
	}
}

// TestE2ESentFailureDoesNotRetry is a Phase 1 acceptance case: once request
// bytes may have reached an upstream, no second upstream is tried and the
// attempt enters reconciliation.
func TestE2ESentFailureDoesNotRetry(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{Mode: upstreammock.ModeResetAfterBody})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "upstream_unknown" {
		t.Fatalf("code = %q, want upstream_unknown", code)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("request reconciled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestReconcilePending
	})
	if h.upstreams[1].RequestCount() != 0 {
		t.Fatalf("second upstream requests = %d, want 0", h.upstreams[1].RequestCount())
	}
	if got := h.platform.CallCount(platformmock.OpSettle); got != 0 {
		t.Fatalf("settle calls = %d, want 0", got)
	}
	attempts := h.attempts(t, requestID)
	if len(attempts) != 1 || attempts[0].Phase != usage.PhaseExecutionUnknown {
		t.Fatalf("attempts = %+v, want one execution_unknown attempt", attempts)
	}
	if attempts[0].CostStatus != usage.CostUnknown || attempts[0].UpstreamCostMinor != nil {
		t.Fatalf("attempt cost = %+v, want unknown without amount", attempts[0])
	}
}

// TestE2EUsageMissingGoesToReconciliation is a Phase 1 acceptance case: a 2xx
// response without usage is not charged as zero.
func TestE2EUsageMissingGoesToReconciliation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.upstreams[0].PushScenario(upstreammock.Scenario{Mode: upstreammock.ModeSuccessNoUsage})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("request reconciled", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestReconcilePending
	})
	if got := h.platform.CallCount(platformmock.OpSettle); got != 0 {
		t.Fatalf("settle calls = %d, want 0", got)
	}
	if settlements := h.store.Settlements(); len(settlements) != 0 {
		t.Fatalf("settlements = %d, want 0", len(settlements))
	}
}

// TestE2EPriceSnapshotExpiredRejects is a Phase 2 acceptance case: an expired
// price snapshot is rejected instead of being used.
func TestE2EPriceSnapshotExpiredRejects(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{mutateConfig: func(cfg *config.Config) {
		cfg.Routing.PriceSnapshotTTL = time.Nanosecond
	}})
	time.Sleep(2 * time.Millisecond)
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "price_unavailable" {
		t.Fatalf("code = %q, want price_unavailable", code)
	}
	for i, up := range h.upstreams {
		if up.RequestCount() != 0 {
			t.Fatalf("upstream[%d] requests = %d, want 0", i, up.RequestCount())
		}
	}
	requestID := resp.Header.Get("X-Request-Id")
	h.waitFor("request released", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestReleased
	})
}

// TestE2EOpenCircuitNotSelected is a Phase 2 acceptance case: an open circuit
// removes the upstream from routing.
func TestE2EOpenCircuitNotSelected(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{mutateConfig: func(cfg *config.Config) {
		cfg.Routing.CircuitBreaker = config.CircuitBreakerConfig{
			Enabled:           true,
			FailureThreshold:  1,
			FailureRatioBPS:   10_000,
			Window:            time.Second,
			MinRequests:       1,
			Cooldown:          time.Hour,
			HalfOpenSuccesses: 1,
		}
	}})
	h.tracker.RecordFailure("placeholder-a")
	snapshot := h.tracker.Snapshot()
	if got := snapshot.ByID["placeholder-a"].State; got != upstream.CircuitOpen {
		t.Fatalf("circuit state = %s, want open", got)
	}
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if h.upstreams[0].RequestCount() != 0 {
		t.Fatalf("open upstream requests = %d, want 0", h.upstreams[0].RequestCount())
	}
	if h.upstreams[1].RequestCount() != 1 {
		t.Fatalf("second upstream requests = %d, want 1", h.upstreams[1].RequestCount())
	}
}

// TestE2EHalfOpenNotUserTraffic is a Phase 2 acceptance case: a half-open
// circuit does not accept user traffic.
func TestE2EHalfOpenNotUserTraffic(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{mutateConfig: func(cfg *config.Config) {
		cfg.Routing.CircuitBreaker = config.CircuitBreakerConfig{
			Enabled:           true,
			FailureThreshold:  1,
			FailureRatioBPS:   10_000,
			Window:            time.Second,
			MinRequests:       1,
			Cooldown:          10 * time.Millisecond,
			HalfOpenSuccesses: 1,
		}
	}})
	h.tracker.RecordFailure("placeholder-a")
	time.Sleep(20 * time.Millisecond)
	snapshot := h.tracker.Snapshot()
	if got := snapshot.ByID["placeholder-a"].State; got != upstream.CircuitHalfOpen {
		t.Fatalf("circuit state = %s, want half_open", got)
	}
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if h.upstreams[0].RequestCount() != 0 {
		t.Fatalf("half-open upstream requests = %d, want 0", h.upstreams[0].RequestCount())
	}
	if h.upstreams[1].RequestCount() != 1 {
		t.Fatalf("second upstream requests = %d, want 1", h.upstreams[1].RequestCount())
	}
}

// TestE2EOutboxCrashRecoverySettlesOnce simulates a crash after the settle
// commit but before the platform ack: a fresh Service over the same Store
// replays the outbox and settles exactly once.
func TestE2EOutboxCrashRecoverySettlesOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{noWorker: true})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	record := h.requestRecord(t, requestID)
	if record.State != usage.RequestSettlePending {
		t.Fatalf("state before crash = %s, want settle_pending", record.State)
	}
	if got := h.platform.Balance(testSubject); got != 10_000_000 {
		t.Fatalf("platform balance before replay = %d, want untouched", got)
	}
	if effect := h.platform.LedgerEffect("settle:" + requestID); effect != -1 {
		t.Fatalf("settle effect before replay = %d, want -1", effect)
	}

	// Simulated restart: new Service over the same Store and platform.
	service, err := billing.NewService(billing.ServiceDeps{
		Store:           h.store,
		Platform:        h.platformClient,
		ReservationTTL:  h.cfg.Billing.ReservationTTL,
		OutboxRetryBase: h.cfg.Routing.BackoffInitial,
		OutboxRetryMax:  h.cfg.Routing.BackoffMax,
	})
	if err != nil {
		t.Fatalf("restart service: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		count, err := service.ProcessOutbox(ctx, 50)
		if errors.Is(err, billing.ErrOutboxDrained) {
			break
		}
		if err != nil {
			t.Fatalf("process outbox: %v", err)
		}
		if count == 0 {
			break
		}
	}
	h.waitFor("settled after restart", 2*time.Second, func() bool {
		return h.requestRecord(t, requestID).State == usage.RequestSettled
	})
	if effect := h.platform.LedgerEffect("settle:" + requestID); effect != 2400 {
		t.Fatalf("settle effect = %d, want 2400", effect)
	}
	if got := h.platform.Balance(testSubject); got != 10_000_000-2400 {
		t.Fatalf("platform balance = %d, want one settlement only", got)
	}
	if settlements := h.store.Settlements(); len(settlements) != 1 {
		t.Fatalf("settlements = %d, want 1", len(settlements))
	}
}

// TestE2ERetryBudgetExhausted is a Phase 1 acceptance case: max_attempts bounds
// the number of upstream attempts.
func TestE2ERetryBudgetExhausted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{
		mutateConfig:   func(cfg *config.Config) { cfg.Routing.MaxAttempts = 1 },
		breakUpstreams: map[int]bool{0: true, 1: true},
	})
	resp, body := h.chat(chatRequestBody(2000), nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, body)
	}
	if code := parseErrorCode(t, body); code != "upstream_unavailable" {
		t.Fatalf("code = %q, want upstream_unavailable", code)
	}
	requestID := resp.Header.Get("X-Request-Id")
	attempts := h.attempts(t, requestID)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(attempts))
	}
	for i, up := range h.upstreams {
		if up.RequestCount() != 0 {
			t.Fatalf("upstream[%d] requests = %d, want 0", i, up.RequestCount())
		}
	}
}
