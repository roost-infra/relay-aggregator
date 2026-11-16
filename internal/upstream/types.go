// Package upstream owns the upstream catalog, price snapshots, health and
// circuit breaker state, and the HTTP client that forwards one attempt.
//
// The catalog and health snapshots are immutable values read by the router on
// the request path; no network call, disk read or JSON parse happens during a
// routing decision. The client enforces the URL, TLS, redirect and header
// rules from docs/security.md.
package upstream

import (
	"context"
	"errors"
	"net"
	"time"
)

// Phase mirrors usage.AttemptPhase; the two are translated by the gateway so
// that upstream does not need to import usage.
type Phase string

const (
	PhasePreConnectFailed Phase = "pre_connect_failed"
	PhaseExecutionUnknown Phase = "execution_unknown"
	PhaseResponseStarted  Phase = "response_started"
	PhaseCompleted        Phase = "completed"
)

// TokenUsage is the usage reported by an upstream response.
type TokenUsage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// ModelPrice is one public model's configured price at one upstream.
type ModelPrice struct {
	PublicName string
	Currency   string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// Upstream is one immutable upstream entry.
type Upstream struct {
	ID          string
	BaseURL     string
	Priority    int
	Weight      int
	MaxInFlight int
	Timeout     time.Duration
	Models      map[string]ModelPrice
}

// Snapshot is an immutable catalog snapshot bound to one config version.
type Snapshot struct {
	Version   string
	AsOf      time.Time
	Upstreams []Upstream
}

// Catalog provides the current immutable catalog snapshot.
type Catalog interface {
	Snapshot() Snapshot
	Upstream(id string) (Upstream, bool)
}

// CircuitState is the circuit breaker state.
type CircuitState string

const (
	CircuitClosed   CircuitState = "closed"
	CircuitOpen     CircuitState = "open"
	CircuitHalfOpen CircuitState = "half_open"
)

// Health is the health view of one upstream.
type Health struct {
	UpstreamID     string
	State          CircuitState
	EWMALatency    time.Duration
	SuccessRateBPS int64
	OpenUntil      time.Time
}

// HealthSnapshot is an immutable health view.
type HealthSnapshot struct {
	AsOf time.Time
	ByID map[string]Health
}

// HealthTracker records outcomes and exposes the health snapshot.
type HealthTracker interface {
	Snapshot() HealthSnapshot
	// AllowUserRequest reports whether user traffic may enter the upstream.
	// Half-open upstreams do not accept user traffic.
	AllowUserRequest(upstreamID string) bool
	// AllowProbe reports whether a probe may be issued. At most one probe is
	// allowed while half-open.
	AllowProbe(upstreamID string) bool
	RecordSuccess(upstreamID string, latency time.Duration)
	RecordFailure(upstreamID string)
}

// AttemptRequest is one attempt to forward.
type AttemptRequest struct {
	UpstreamID string
	Model      string
	RequestID  string
	Body       []byte
	Deadline   time.Time
}

// AttemptResult is the classified outcome of one attempt.
type AttemptResult struct {
	Phase      Phase
	HTTPStatus int
	Body       []byte
	Usage      TokenUsage
	// UsagePresent reports whether the response body carried a parsable
	// OpenAI-compatible usage object. A false value with a completed attempt
	// means the usage is unknown, not zero; the gateway must reconcile instead
	// of settling a zero charge.
	UsagePresent bool
	Latency      time.Duration
	ErrorClass   string
	ErrorCode    string
	Err          error
}

// ProbeRequest is one active health probe.
type ProbeRequest struct {
	UpstreamID string
	Deadline   time.Time
}

// ProbeResult is the outcome of a health probe.
type ProbeResult struct {
	OK         bool
	HTTPStatus int
	Latency    time.Duration
	Err        error
}

// Client forwards attempts and probes.
type Client interface {
	Do(ctx context.Context, req AttemptRequest) AttemptResult
	Probe(ctx context.Context, req ProbeRequest) ProbeResult
}

// SecretResolver resolves a secret reference to secret material. Production
// implementations must use KMS or the existing platform secret management.
type SecretResolver interface {
	Resolve(ref string) (string, error)
}

// IPPolicy decides whether a resolved IP address may be dialed. The strict
// policy implements docs/security.md; tests may inject a narrower policy.
type IPPolicy interface {
	CheckIP(ip net.IP) error
}

// Sentinel errors returned by constructors and the strict IP policy.
var (
	ErrInvalidUpstreamURL = errors.New("upstream: invalid base URL")
	ErrForbiddenAddress   = errors.New("upstream: forbidden address")
	ErrSecretUnavailable  = errors.New("upstream: secret unavailable")
)
