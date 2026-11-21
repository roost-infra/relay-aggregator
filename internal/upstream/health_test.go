package upstream

import (
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func testBreakerConfig() config.CircuitBreakerConfig {
	return config.CircuitBreakerConfig{
		Enabled:           true,
		FailureThreshold:  3,
		FailureRatioBPS:   0,
		Window:            time.Minute,
		MinRequests:       3,
		Cooldown:          30 * time.Second,
		HalfOpenSuccesses: 2,
	}
}

func TestHealthStartsClosed(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clk)
	if !tracker.AllowUserRequest("up-a") {
		t.Fatal("fresh upstream does not accept user requests")
	}
	health := tracker.Snapshot().ByID["up-a"]
	if health.State != CircuitClosed {
		t.Fatalf("state = %q, want closed", health.State)
	}
	if health.SuccessRateBPS != 10_000 {
		t.Fatalf("success rate = %d, want 10000 for no samples", health.SuccessRateBPS)
	}
}

func TestHealthOpensOnFailureThreshold(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.FailureThreshold = 2
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)

	tracker.RecordFailure("up-a")
	if !tracker.AllowUserRequest("up-a") {
		t.Fatal("circuit opened after one failure, want closed")
	}
	tracker.RecordFailure("up-a")

	health := tracker.Snapshot().ByID["up-a"]
	if health.State != CircuitOpen {
		t.Fatalf("state = %q, want open", health.State)
	}
	if !health.OpenUntil.Equal(testAsOf.Add(cfg.Cooldown)) {
		t.Fatalf("open until = %v, want %v", health.OpenUntil, testAsOf.Add(cfg.Cooldown))
	}
	if tracker.AllowUserRequest("up-a") {
		t.Fatal("open circuit accepts user requests")
	}
	if tracker.AllowProbe("up-a") {
		t.Fatal("open circuit allows probes before the cooldown")
	}
}

func TestHealthCooldownThenHalfOpenSingleProbe(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.FailureThreshold = 1
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)

	tracker.RecordFailure("up-a")
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitOpen {
		t.Fatalf("state = %q, want open", health.State)
	}

	clk.Advance(cfg.Cooldown)
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitHalfOpen {
		t.Fatalf("state after cooldown = %q, want half_open", health.State)
	}
	if tracker.AllowUserRequest("up-a") {
		t.Fatal("half-open circuit accepts user requests")
	}
	if !tracker.AllowProbe("up-a") {
		t.Fatal("half-open circuit rejected the first probe")
	}
	if tracker.AllowProbe("up-a") {
		t.Fatal("half-open circuit granted a second concurrent probe")
	}
	tracker.RecordSuccess("up-a", 10*time.Millisecond)
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitHalfOpen {
		t.Fatalf("state after one probe success = %q, want half_open", health.State)
	}
	if !tracker.AllowProbe("up-a") {
		t.Fatal("half-open circuit rejected the probe after a recorded success")
	}
	tracker.RecordSuccess("up-a", 10*time.Millisecond)
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitClosed {
		t.Fatalf("state after two probe successes = %q, want closed", health.State)
	}
	if !tracker.AllowUserRequest("up-a") {
		t.Fatal("closed circuit rejects user requests")
	}
}

func TestHealthHalfOpenFailureReopens(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.FailureThreshold = 1
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)

	tracker.RecordFailure("up-a")
	clk.Advance(cfg.Cooldown)
	if !tracker.AllowProbe("up-a") {
		t.Fatal("half-open circuit rejected the probe")
	}
	tracker.RecordFailure("up-a")

	health := tracker.Snapshot().ByID["up-a"]
	if health.State != CircuitOpen {
		t.Fatalf("state after half-open failure = %q, want open", health.State)
	}
	if !health.OpenUntil.Equal(clk.Now().Add(cfg.Cooldown)) {
		t.Fatalf("open until = %v, want %v", health.OpenUntil, clk.Now().Add(cfg.Cooldown))
	}
}

func TestHealthFailureRatioOpens(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.FailureThreshold = 100
	cfg.FailureRatioBPS = 5000
	cfg.MinRequests = 4
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)

	tracker.RecordSuccess("up-a", 5*time.Millisecond)
	tracker.RecordSuccess("up-a", 5*time.Millisecond)
	tracker.RecordFailure("up-a")
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitClosed {
		t.Fatalf("state = %q, want closed before ratio threshold", health.State)
	}
	tracker.RecordFailure("up-a")
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitOpen {
		t.Fatalf("state = %q, want open at 50%% failure ratio", health.State)
	}
}

func TestHealthWindowRollsOver(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.FailureThreshold = 2
	cfg.MinRequests = 1
	cfg.Window = 10 * time.Second
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)

	tracker.RecordFailure("up-a")
	clk.Advance(11 * time.Second)
	tracker.RecordFailure("up-a")
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitClosed {
		t.Fatalf("state = %q, want closed: the first failure left the window", health.State)
	}
}

func TestHealthEWMAAndSuccessRate(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.FailureThreshold = 100
	cfg.FailureRatioBPS = 0
	cfg.MinRequests = 1
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)

	tracker.RecordSuccess("up-a", 100*time.Millisecond)
	if got := tracker.Snapshot().ByID["up-a"].EWMALatency; got != 100*time.Millisecond {
		t.Fatalf("first EWMA = %v, want first sample", got)
	}
	tracker.RecordSuccess("up-a", 200*time.Millisecond)
	// alpha=0.2: 0.2*200ms + 0.8*100ms = 120ms.
	if got := tracker.Snapshot().ByID["up-a"].EWMALatency; got != 120*time.Millisecond {
		t.Fatalf("EWMA = %v, want 120ms", got)
	}
	tracker.RecordFailure("up-a")
	health := tracker.Snapshot().ByID["up-a"]
	if health.SuccessRateBPS != 6666 {
		t.Fatalf("success rate = %d, want 6666 bps (2/3)", health.SuccessRateBPS)
	}
}

func TestHealthDisabledNeverOpens(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	cfg := testBreakerConfig()
	cfg.Enabled = false
	cfg.FailureThreshold = 1
	tracker := NewHealthTracker(cfg, []string{"up-a"}, clk)
	for i := 0; i < 10; i++ {
		tracker.RecordFailure("up-a")
	}
	if health := tracker.Snapshot().ByID["up-a"]; health.State != CircuitClosed {
		t.Fatalf("state = %q, want closed with breaker disabled", health.State)
	}
	if !tracker.AllowUserRequest("up-a") {
		t.Fatal("disabled breaker rejected user traffic")
	}
}

func TestHealthUnknownUpstream(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clk)
	tracker.RecordSuccess("missing", time.Millisecond)
	tracker.RecordFailure("missing")
	if !tracker.AllowUserRequest("missing") {
		t.Fatal("unknown upstream does not accept user traffic")
	}
	if tracker.AllowProbe("missing") {
		t.Fatal("unknown upstream granted a probe")
	}
}

func TestHealthSnapshotIsIndependentCopy(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	tracker := NewHealthTracker(testBreakerConfig(), []string{"up-a"}, clk)
	snap := tracker.Snapshot()
	snap.ByID["up-a"] = Health{UpstreamID: "up-a", State: CircuitOpen}
	if got := tracker.Snapshot().ByID["up-a"].State; got != CircuitClosed {
		t.Fatalf("mutating the returned snapshot changed the tracker: state = %q", got)
	}
}

func TestNewIsAliasForNewHealthTracker(t *testing.T) {
	clk := clock.NewFake(testAsOf)
	var tracker HealthTracker = New(testBreakerConfig(), []string{"up-a"}, clk)
	if !tracker.AllowUserRequest("up-a") {
		t.Fatal("New returned a tracker that rejects traffic")
	}
}
