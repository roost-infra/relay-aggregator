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
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// Protocol selects the native API shape of one attempt. The configured endpoint
// path is keyed by it; the zero value is chat for backwards compatibility.
type Protocol = config.Protocol

const (
	ProtocolChat      = config.ProtocolChat
	ProtocolMessages  = config.ProtocolMessages
	ProtocolResponses = config.ProtocolResponses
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

// PricingPolicy is the optional long-context/peak policy declared by a
// downstream model (models[]). The same immutable policy is shared by every
// upstream that offers the public model; each upstream keeps its own flat base
// price. A nil *PricingPolicy means "flat price only".
type PricingPolicy struct {
	Tiers       []pricing.Tier
	PeakWindows []pricing.PeakWindow
}

// ModelPrice is one public model's configured price at one upstream.
//
// Input, Output, CacheRead and CacheWrite are the flat configured retail price
// (what the client is charged). CostInput ... CostCacheWrite are the optional
// CNY cost prices used only for upstream_cost_minor and the compression net
// gain; when CostConfigured is false they default to the retail price, which
// preserves the pre-V2 single-price behavior. Policy carries the downstream
// model's optional tiers and peak windows; a nil policy preserves the
// flat-price behavior.
type ModelPrice struct {
	PublicName string
	// UpstreamModel is the provider's own model id when it differs from
	// PublicName; empty means the public name is sent upstream.
	UpstreamModel string
	Currency      string
	Input         int64
	Output        int64
	CacheRead     int64
	CacheWrite    int64

	// Cost* are the cost prices; they are only authoritative when
	// CostConfigured is true.
	CostInput      int64
	CostOutput     int64
	CostCacheRead  int64
	CostCacheWrite int64
	// CostConfigured reports whether the operator supplied explicit cost
	// prices. False means "cost = retail".
	CostConfigured bool

	Policy *PricingPolicy
}

// RateCard returns the effective rate card for this price: the flat configured
// price as Base plus the downstream model's tiers and peak windows.
func (p ModelPrice) RateCard() pricing.RateCard {
	card := pricing.RateCard{
		Base: pricing.Price{
			Currency:   p.Currency,
			Input:      p.Input,
			Output:     p.Output,
			CacheRead:  p.CacheRead,
			CacheWrite: p.CacheWrite,
		},
	}
	if p.Policy != nil {
		card.Tiers = p.Policy.Tiers
		card.Peak = p.Policy.PeakWindows
	}
	return card
}

// PriceFor selects the tier and peak-adjusted retail price for promptTokens at
// at. It is the routing/billing entry point; ModelPrice keeps the flat fields
// for callers that only need the configured comparison price.
func (p ModelPrice) PriceFor(promptTokens int64, at time.Time) (pricing.Price, error) {
	return p.RateCard().PriceFor(promptTokens, at)
}

// CostPrice returns the flat CNY cost price of this model: the explicit cost
// fields when configured, otherwise the retail price (cost defaults to retail).
func (p ModelPrice) CostPrice() pricing.Price {
	price := pricing.Price{
		Currency:   p.Currency,
		Input:      p.Input,
		Output:     p.Output,
		CacheRead:  p.CacheRead,
		CacheWrite: p.CacheWrite,
	}
	if p.CostConfigured {
		price.Input = p.CostInput
		price.Output = p.CostOutput
		price.CacheRead = p.CostCacheRead
		price.CacheWrite = p.CostCacheWrite
	}
	return price
}

// CostRateCard returns the rate card used to price the upstream's own cost.
//
// Without explicit cost columns the cost defaults to retail, so the cost card is
// the retail card and keeps its long-context tiers. When the operator did supply
// cost prices, only the flat cost price applies: the price book's cost column is
// per component, not per tier, so a retail tier must not be applied to the cost.
func (p ModelPrice) CostRateCard() pricing.RateCard {
	if !p.CostConfigured {
		return p.RateCard()
	}
	card := pricing.RateCard{Base: p.CostPrice()}
	if p.Policy != nil {
		card.Peak = p.Policy.PeakWindows
	}
	return card
}

// CostFor selects the peak-adjusted cost price for promptTokens at at.
func (p ModelPrice) CostFor(promptTokens int64, at time.Time) (pricing.Price, error) {
	return p.CostRateCard().PriceFor(promptTokens, at)
}

// Upstream is one immutable upstream entry.
type Upstream struct {
	ID             string
	ProviderID     string
	ProviderPlanID string
	BaseURL        string
	Priority       int
	Weight         int
	MaxInFlight    int
	Timeout        time.Duration
	// InputIncludesCache mirrors the upstream configuration: when true, the
	// reported input token count includes cache reads and must be normalized.
	InputIncludesCache bool
	Models             map[string]ModelPrice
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
	// Protocol selects the native upstream API shape and therefore the
	// configured endpoint path. The zero value means chat.
	Protocol  Protocol
	Model     string
	RequestID string
	Body      []byte
	Deadline  time.Time
	// ForwardHeaders carries downstream protocol headers that must be
	// forwarded verbatim (currently anthropic-version and anthropic-beta).
	// Only those documented names are copied; everything else is ignored.
	ForwardHeaders http.Header
	// IdleTimeout bounds the gap between two SSE lines. It is used by Stream
	// only; Do ignores it.
	IdleTimeout time.Duration
}

// AttemptResult is the classified outcome of one attempt.
type AttemptResult struct {
	Phase      Phase
	HTTPStatus int
	Body       []byte
	Usage      TokenUsage
	// UsagePresent reports whether the response body carried a parsable usage
	// object for the attempt protocol. A false value with a completed attempt
	// means the usage is unknown, not zero; the gateway must reconcile instead
	// of settling a zero charge.
	UsagePresent bool
	// SawData reports whether Stream forwarded at least one SSE data line.
	SawData bool
	// SawDone reports whether Stream forwarded the terminal event of the
	// protocol: data: [DONE] for chat, message_stop for Anthropic Messages, or
	// response.completed / response.done for OpenAI Responses.
	SawDone bool
	// CompletionChars is the number of bytes of generated text that Stream
	// accumulated (chat delta content, Anthropic text deltas or Responses
	// output_text deltas). It is used only for the fallback token estimate when
	// the upstream never reports usage.
	CompletionChars int64
	Latency         time.Duration
	ErrorClass      string
	ErrorCode       string
	Err             error
}

// StreamSink receives one forwardable SSE line (without the trailing
// newline). Returning an error aborts the stream; the caller usually returns
// the downstream write error so the gateway can stop reading upstream.
type StreamSink func(line []byte) error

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

// Streamer is the optional SSE extension of Client. The gateway uses it for
// stream=true requests; keeping it separate means existing non-streaming
// implementations of Client stay valid.
type Streamer interface {
	// Stream forwards one attempt and calls sink for every line that starts
	// with "data: ". It parses completion deltas and usage while forwarding.
	Stream(ctx context.Context, req AttemptRequest, sink StreamSink) AttemptResult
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
