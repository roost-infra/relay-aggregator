package upstream

import (
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
)

// Circuit breaker defaults. They are only fallbacks for a config that skipped
// validation (for example a programmatically built test config); the loaded
// configuration is expected to set every field explicitly.
const (
	defaultEWMAAlpha        = 0.2
	defaultFailureThreshold = 5
	defaultWindow           = 30 * time.Second
	defaultCooldown         = 30 * time.Second
	defaultHalfOpenSuccess  = 2
)

// healthTracker is the concurrency-safe implementation of HealthTracker.
//
// Each upstream has an independent circuit: closed, open and half-open. A
// record failure is appended to a rolling window; the failure count or the
// failure ratio (once the window holds at least min_requests outcomes) opens
// the circuit for the configured cooldown. After the cooldown the circuit is
// half-open: it rejects user traffic and admits at most one probe at a time.
// Consecutive probe successes close it; a probe failure reopens it.
type healthTracker struct {
	mu   sync.Mutex
	cfg  config.CircuitBreakerConfig
	clk  clock.Clock
	byID map[string]*healthState
}

type outcome struct {
	at time.Time
	ok bool
}

type healthState struct {
	state CircuitState

	// Rolling window of outcomes inside cfg.Window.
	outcomes []outcome

	ewma     time.Duration
	haveEWMA bool

	// halfOpenSuccesses counts consecutive successes since entering
	// half-open. probeGranted is true while an admitted probe has not
	// reported its result yet.
	halfOpenSuccesses int
	probeGranted      bool

	openUntil time.Time
}

// NewHealthTracker builds a HealthTracker for the given upstream ids. Every id
// starts closed with no samples. The clock drives the window and cooldown so
// tests can advance time deterministically.
func NewHealthTracker(cfg config.CircuitBreakerConfig, ids []string, clk clock.Clock) HealthTracker {
	if clk == nil {
		clk = clock.Real{}
	}
	cfg = normalizeCircuitConfig(cfg)
	t := &healthTracker{
		cfg:  cfg,
		clk:  clk,
		byID: make(map[string]*healthState, len(ids)),
	}
	for _, id := range ids {
		if _, ok := t.byID[id]; ok {
			continue
		}
		t.byID[id] = &healthState{state: CircuitClosed}
	}
	return t
}

// New is an alias for NewHealthTracker.
func New(cfg config.CircuitBreakerConfig, ids []string, clk clock.Clock) HealthTracker {
	return NewHealthTracker(cfg, ids, clk)
}

func normalizeCircuitConfig(cfg config.CircuitBreakerConfig) config.CircuitBreakerConfig {
	if cfg.Window <= 0 {
		cfg.Window = defaultWindow
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = defaultCooldown
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = defaultFailureThreshold
	}
	if cfg.MinRequests <= 0 {
		cfg.MinRequests = 1
	}
	if cfg.HalfOpenSuccesses <= 0 {
		cfg.HalfOpenSuccesses = defaultHalfOpenSuccess
	}
	if cfg.FailureRatioBPS < 0 {
		cfg.FailureRatioBPS = 0
	}
	return cfg
}

// Snapshot returns a point-in-time copy of the health view. Open circuits whose
// cooldown elapsed are reported as half-open.
func (t *healthTracker) Snapshot() HealthSnapshot {
	now := t.clk.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	byID := make(map[string]Health, len(t.byID))
	for id, st := range t.byID {
		t.refresh(st, now)
		t.prune(st, now)
		byID[id] = Health{
			UpstreamID:     id,
			State:          st.state,
			EWMALatency:    st.ewma,
			SuccessRateBPS: st.successRateBPS(),
			OpenUntil:      st.openUntil,
		}
	}
	return HealthSnapshot{AsOf: now, ByID: byID}
}

// AllowUserRequest reports whether user traffic may enter the upstream. Only a
// closed circuit admits user traffic; half-open is reserved for probes.
func (t *healthTracker) AllowUserRequest(upstreamID string) bool {
	now := t.clk.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.byID[upstreamID]
	if !ok {
		return true
	}
	t.refresh(st, now)
	t.prune(st, now)
	if !t.cfg.Enabled {
		return true
	}
	return st.state == CircuitClosed
}

// AllowProbe reports whether a probe may be issued. Half-open admits exactly
// one probe until the result is recorded. A closed upstream may be probed
// freely; an open one may not.
func (t *healthTracker) AllowProbe(upstreamID string) bool {
	now := t.clk.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.byID[upstreamID]
	if !ok {
		return false
	}
	t.refresh(st, now)
	if !t.cfg.Enabled {
		return true
	}
	switch st.state {
	case CircuitClosed:
		return true
	case CircuitHalfOpen:
		if st.probeGranted {
			return false
		}
		st.probeGranted = true
		return true
	default:
		return false
	}
}

// RecordSuccess records one successful attempt and its latency.
func (t *healthTracker) RecordSuccess(upstreamID string, latency time.Duration) {
	now := t.clk.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.byID[upstreamID]
	if !ok {
		return
	}
	t.refresh(st, now)
	t.prune(st, now)
	if latency > 0 {
		t.updateEWMA(st, latency)
	}
	switch st.state {
	case CircuitOpen:
		// A stale result from before the circuit opened: keep it out of the
		// window so it cannot influence recovery.
		return
	case CircuitHalfOpen:
		st.probeGranted = false
		st.halfOpenSuccesses++
		if st.halfOpenSuccesses >= t.cfg.HalfOpenSuccesses {
			t.close(st)
			t.appendOutcome(st, now, true)
		}
	case CircuitClosed:
		t.appendOutcome(st, now, true)
	}
}

// RecordFailure records one failed attempt. The caller decides what counts as
// a failure: the client records pre-connect, execution-unknown and
// response-started outcomes here.
func (t *healthTracker) RecordFailure(upstreamID string) {
	now := t.clk.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.byID[upstreamID]
	if !ok {
		return
	}
	t.refresh(st, now)
	t.prune(st, now)
	switch st.state {
	case CircuitOpen:
		return
	case CircuitHalfOpen:
		t.open(st, now)
	case CircuitClosed:
		t.appendOutcome(st, now, false)
		if t.shouldOpen(st) {
			t.open(st, now)
		}
	}
}

// refresh advances an open circuit to half-open once the cooldown elapsed. The
// caller holds t.mu.
func (t *healthTracker) refresh(st *healthState, now time.Time) {
	if !t.cfg.Enabled {
		st.state = CircuitClosed
		st.openUntil = time.Time{}
		return
	}
	if st.state == CircuitOpen && !now.Before(st.openUntil) {
		st.state = CircuitHalfOpen
		st.probeGranted = false
		st.halfOpenSuccesses = 0
		st.openUntil = time.Time{}
	}
}

// prune drops outcomes outside the rolling window. The caller holds t.mu.
func (t *healthTracker) prune(st *healthState, now time.Time) {
	if len(st.outcomes) == 0 {
		return
	}
	cutoff := now.Add(-t.cfg.Window)
	drop := 0
	for drop < len(st.outcomes) && st.outcomes[drop].at.Before(cutoff) {
		drop++
	}
	if drop == 0 {
		return
	}
	st.outcomes = append(st.outcomes[:0], st.outcomes[drop:]...)
}

// appendOutcome adds one outcome to the rolling window. The caller holds t.mu
// and has already pruned the window.
func (t *healthTracker) appendOutcome(st *healthState, now time.Time, ok bool) {
	st.outcomes = append(st.outcomes, outcome{at: now, ok: ok})
}

func (t *healthTracker) shouldOpen(st *healthState) bool {
	if !t.cfg.Enabled {
		return false
	}
	total, failures := countOutcomes(st.outcomes)
	if failures >= t.cfg.FailureThreshold {
		return true
	}
	if t.cfg.FailureRatioBPS > 0 && total >= t.cfg.MinRequests {
		// failures/total >= ratio/10000, evaluated in integer arithmetic.
		if int64(failures)*bpsDenominator >= t.cfg.FailureRatioBPS*int64(total) {
			return true
		}
	}
	return false
}

// bpsDenominator is the basis-point denominator (100% == 10000 bps).
const bpsDenominator int64 = 10_000

func (t *healthTracker) open(st *healthState, now time.Time) {
	st.state = CircuitOpen
	st.openUntil = now.Add(t.cfg.Cooldown)
	st.outcomes = st.outcomes[:0]
	st.halfOpenSuccesses = 0
	st.probeGranted = false
}

func (t *healthTracker) close(st *healthState) {
	st.state = CircuitClosed
	st.openUntil = time.Time{}
	st.halfOpenSuccesses = 0
	st.probeGranted = false
	st.outcomes = st.outcomes[:0]
}

func (t *healthTracker) updateEWMA(st *healthState, latency time.Duration) {
	if !st.haveEWMA || st.ewma <= 0 {
		st.ewma = latency
		st.haveEWMA = true
		return
	}
	// ewma = alpha*latency + (1-alpha)*ewma, rounded to the nearest ns.
	st.ewma = time.Duration(defaultEWMAAlpha*float64(latency) + (1-defaultEWMAAlpha)*float64(st.ewma))
}

func (st *healthState) successRateBPS() int64 {
	total, failures := countOutcomes(st.outcomes)
	if total == 0 {
		// No traffic: a closed circuit is optimistically treated as fully
		// healthy. The router uses this only as a tie-break.
		return 10_000
	}
	successes := total - failures
	return int64(successes) * 10_000 / int64(total)
}

func countOutcomes(outcomes []outcome) (total, failures int) {
	for _, o := range outcomes {
		total++
		if !o.ok {
			failures++
		}
	}
	return total, failures
}
