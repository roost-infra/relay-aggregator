package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

const (
	// userAgent identifies this service to upstreams.
	userAgent = "relay-aggregator/0.1"
	// defaultUpstreamTimeout applies when neither the upstream config nor the
	// request deadline bound the attempt.
	defaultUpstreamTimeout = 30 * time.Second
	// defaultResponseBodyLimit bounds the bytes read from an upstream response
	// when the server config does not set max_body_bytes.
	defaultResponseBodyLimit int64 = 16 << 20
	// maxResponseHeaderBytes bounds the response headers.
	maxResponseHeaderBytes = 64 << 10
	// maxRequestIDLen bounds the propagated request id.
	maxRequestIDLen = 128
	// maxStreamLineBytes bounds one SSE line. The default bufio.Scanner token
	// limit (64 KiB) is too small for models that emit long tool-call deltas.
	maxStreamLineBytes = 4 << 20
)

// SSE framing used by the OpenAI-compatible streaming contract.
var (
	streamDataPrefix = []byte("data: ")
	streamDoneMarker = []byte("[DONE]")
)

// forwardHeaderAllowlist is the fixed set of downstream protocol headers copied
// to the upstream request. The relay never forwards arbitrary client headers.
var forwardHeaderAllowlist = []string{
	"Anthropic-Version",
	"Anthropic-Beta",
	// Session-affinity carriers coding agents already send. They are forwarded
	// so upstream cache routing/affinity can use them; nothing else is copied.
	"Session-Id",
	"Thread-Id",
	"Session_id",
	"X-Session-Id",
	"X-Conversation-Id",
	"X-Opencode-Session",
}

// Additional sentinel errors returned by the HTTP client and its constructor.
// The contract sentinels (ErrInvalidUpstreamURL, ErrForbiddenAddress,
// ErrSecretUnavailable) live in types.go.
var (
	// ErrInsecureTLS is returned by NewHTTPClient when an option asks for a
	// TLS configuration that skips certificate or hostname verification.
	ErrInsecureTLS = errors.New("upstream: insecure TLS configuration rejected")
	// ErrRedirectNotAllowed is returned when an upstream answers with a
	// redirect. Redirects are never followed.
	ErrRedirectNotAllowed = errors.New("upstream: redirects are not followed")
	// ErrResponseTooLarge is returned when a response body exceeds the
	// configured limit. The body is not forwarded.
	ErrResponseTooLarge = errors.New("upstream: response body exceeds limit")
	// ErrMaxInFlight is returned when the per-upstream in-flight limit is
	// reached and the request deadline expires while waiting.
	ErrMaxInFlight = errors.New("upstream: max in-flight reached")
	// ErrStreamIdleTimeout is returned when no SSE line arrives within the
	// configured stream idle timeout.
	ErrStreamIdleTimeout = errors.New("upstream: stream idle timeout")
)

// ErrorClass values recorded on AttemptResult.ErrorClass. They are a small
// fixed vocabulary suitable as a bounded metric or log field.
const (
	ErrorClassTimeout            = "timeout"
	ErrorClassCanceled           = "canceled"
	ErrorClassDNS                = "dns"
	ErrorClassConnectionRefused  = "connection_refused"
	ErrorClassConnect            = "connect"
	ErrorClassTLS                = "tls"
	ErrorClassConnectionReset    = "connection_reset"
	ErrorClassForbiddenAddress   = "forbidden_address"
	ErrorClassRedirect           = "redirect"
	ErrorClassUpstreamStatus     = "upstream_status"
	ErrorClassResponseTooLarge   = "response_too_large"
	ErrorClassRead               = "read"
	ErrorClassSecretUnavailable  = "secret_unavailable"
	ErrorClassInvalidUpstreamURL = "invalid_upstream_url"
	ErrorClassUnknownUpstream    = "unknown_upstream"
	ErrorClassMaxInFlight        = "max_in_flight"
	ErrorClassInvalidRequest     = "invalid_request"
	// ErrorClassStreamIncomplete marks a 2xx SSE body that ended without
	// data: [DONE]. Bytes may already have been forwarded to the client.
	ErrorClassStreamIncomplete = "stream_incomplete"
	// ErrorClassClientWrite marks a downstream write failure while streaming.
	// It is not an upstream fault and does not affect upstream health.
	ErrorClassClientWrite = "client_write"
)

// StatusError reports a non-2xx HTTP response. It lets callers distinguish an
// upstream status failure (the request definitely reached the upstream) from a
// transport failure without parsing strings.
type StatusError struct {
	StatusCode int
}

// Error implements error.
func (e *StatusError) Error() string {
	return fmt.Sprintf("upstream: unexpected HTTP status %d", e.StatusCode)
}

// IPResolver resolves a host to IP addresses. *net.Resolver implements it; the
// option WithResolver exists so tests can exercise the dial-time address checks
// without real DNS.
type IPResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Option configures the HTTP client. Options are expected to be used from the
// composition root and from tests; production defaults implement
// docs/security.md.
type Option func(*clientOptions) error

type clientOptions struct {
	policy       IPPolicy
	transport    http.RoundTripper
	clk          clock.Clock
	ipResolver   IPResolver
	tlsConfig    *tls.Config
	maxBodyBytes int64
}

// WithIPPolicy overrides the address policy. Tests and the loopback simulation
// mode inject a policy that permits 127.0.0.1; production must not.
func WithIPPolicy(policy IPPolicy) Option {
	return func(o *clientOptions) error {
		if policy == nil {
			return errors.New("upstream: nil IP policy")
		}
		o.policy = policy
		return nil
	}
}

// WithTransport overrides the HTTP transport. When set, the client does not
// install its guarded dialer, so the caller is responsible for the equivalent
// dial-time checks. It exists for tests that need a custom TLS trust or
// connection setup.
func WithTransport(rt http.RoundTripper) Option {
	return func(o *clientOptions) error {
		if rt == nil {
			return errors.New("upstream: nil transport")
		}
		o.transport = rt
		return nil
	}
}

// WithClock sets the clock used for latency measurement.
func WithClock(clk clock.Clock) Option {
	return func(o *clientOptions) error {
		if clk == nil {
			return errors.New("upstream: nil clock")
		}
		o.clk = clk
		return nil
	}
}

// WithResolver overrides the dial-time resolver (tests use a fake).
func WithResolver(resolver IPResolver) Option {
	return func(o *clientOptions) error {
		if resolver == nil {
			return errors.New("upstream: nil IP resolver")
		}
		o.ipResolver = resolver
		return nil
	}
}

// WithTLSConfig replaces the client TLS configuration while keeping the
// mandatory minimum of TLS 1.2 and certificate verification. Tests use it to
// trust an httptest server certificate. InsecureSkipVerify is rejected.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(o *clientOptions) error {
		if cfg == nil {
			return errors.New("upstream: nil TLS config")
		}
		if cfg.InsecureSkipVerify {
			return ErrInsecureTLS
		}
		o.tlsConfig = cfg.Clone()
		return nil
	}
}

// WithMaxBodyBytes bounds the response body read for tests and for
// deployments that want a tighter limit than server.max_body_bytes.
func WithMaxBodyBytes(n int64) Option {
	return func(o *clientOptions) error {
		if n <= 0 {
			return fmt.Errorf("upstream: max body bytes must be positive, got %d", n)
		}
		o.maxBodyBytes = n
		return nil
	}
}

// httpClient implements Client and Streamer on top of net/http.
type httpClient struct {
	cfg          *config.Config
	catalog      Catalog
	tracker      HealthTracker
	secret       SecretResolver
	logger       observability.Logger
	metrics      observability.Metrics
	clk          clock.Clock
	client       *http.Client
	endpoints    map[string]*url.URL
	limits       map[string]chan struct{}
	maxBodyBytes int64
}

var (
	_ Client   = (*httpClient)(nil)
	_ Streamer = (*httpClient)(nil)
)

// NewHTTPClient builds the upstream client. The catalog supplies the immutable
// per-upstream view; the config supplies secret references, health-check paths
// and limits; the tracker records passive health.
//
// The client only ever talks https, validates every resolved address before
// dialing, refuses redirects, sends a freshly built header map (never a
// downstream header), verifies certificates with a TLS 1.2 minimum, and bounds
// both the attempt deadline and the response body.
func NewHTTPClient(
	cfg *config.Config,
	catalog Catalog,
	tracker HealthTracker,
	secret SecretResolver,
	logger observability.Logger,
	metrics observability.Metrics,
	opts ...Option,
) (Client, error) {
	if cfg == nil {
		return nil, errors.New("upstream: NewHTTPClient: nil config")
	}
	if catalog == nil {
		return nil, errors.New("upstream: NewHTTPClient: nil catalog")
	}

	o := clientOptions{
		policy:     NewStrictIPPolicy(),
		clk:        clock.Real{},
		ipResolver: net.DefaultResolver,
	}
	for _, opt := range opts {
		if err := opt(&o); err != nil {
			return nil, err
		}
	}
	if o.transport != nil && o.tlsConfig != nil {
		return nil, errors.New("upstream: WithTransport and WithTLSConfig are mutually exclusive")
	}

	endpoints := make(map[string]*url.URL, len(cfg.Upstreams))
	limits := make(map[string]chan struct{}, len(cfg.Upstreams))
	for _, uc := range cfg.Upstreams {
		base, err := parseBaseURL(uc.BaseURL, o.policy)
		if err != nil {
			return nil, fmt.Errorf("upstream: NewHTTPClient: upstream %q: %w", uc.ID, err)
		}
		endpoints[uc.ID] = base
		if uc.MaxInFlight > 0 {
			limits[uc.ID] = make(chan struct{}, uc.MaxInFlight)
		}
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if o.tlsConfig != nil {
		tlsConfig = o.tlsConfig.Clone()
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
		// Verification is never disabled, whatever the injected config says.
		tlsConfig.InsecureSkipVerify = false
	}

	c := &httpClient{
		cfg:          cfg,
		catalog:      catalog,
		tracker:      tracker,
		secret:       secret,
		logger:       logger,
		metrics:      metrics,
		clk:          o.clk,
		endpoints:    endpoints,
		limits:       limits,
		maxBodyBytes: o.maxBodyBytes,
	}
	if c.maxBodyBytes <= 0 {
		if cfg.Server.MaxBodyBytes > 0 {
			c.maxBodyBytes = cfg.Server.MaxBodyBytes
		} else {
			c.maxBodyBytes = defaultResponseBodyLimit
		}
	}

	var transport http.RoundTripper
	if o.transport != nil {
		transport = o.transport
	} else {
		dialer := &safeDialer{
			policy:   o.policy,
			resolver: o.ipResolver,
			dialer:   &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second},
		}
		transport = &http.Transport{
			// No proxy: a proxy would bypass the dial-time address checks.
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			ForceAttemptHTTP2:      true,
			MaxIdleConns:           100,
			MaxIdleConnsPerHost:    16,
			IdleConnTimeout:        90 * time.Second,
			TLSHandshakeTimeout:    10 * time.Second,
			ExpectContinueTimeout:  1 * time.Second,
			DisableCompression:     true, // no automatic Accept-Encoding header
			MaxResponseHeaderBytes: maxResponseHeaderBytes,
			TLSClientConfig:        tlsConfig,
		}
	}
	c.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return ErrRedirectNotAllowed
		},
	}
	return c, nil
}

// parseBaseURL validates an upstream base URL. Only https is accepted, and a
// literal IP host is checked against the IP policy immediately.
func parseBaseURL(raw string, policy IPPolicy) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("%w: empty or padded URL", ErrInvalidUpstreamURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidUpstreamURL, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("%w: scheme must be https", ErrInvalidUpstreamURL)
	}
	u.Scheme = "https"
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo is not allowed", ErrInvalidUpstreamURL)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("%w: opaque URLs are not allowed", ErrInvalidUpstreamURL)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: missing host", ErrInvalidUpstreamURL)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: query and fragment are not allowed", ErrInvalidUpstreamURL)
	}
	if forbiddenHost(u.Hostname()) {
		return nil, fmt.Errorf("%w: host %q is not allowed", ErrForbiddenAddress, u.Hostname())
	}
	if strings.Contains(u.Hostname(), ":") {
		// An explicit IPv6 literal that embeds an IPv4 address is rejected:
		// the mapped notation is never needed and only obscures the target.
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.To4() != nil {
			return nil, fmt.Errorf("%w: IPv4-mapped IPv6 literals are not allowed", ErrForbiddenAddress)
		}
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		if policy == nil {
			return nil, fmt.Errorf("%w: literal address without policy", ErrForbiddenAddress)
		}
		if err := policy.CheckIP(ip); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrForbiddenAddress, err)
		}
	}
	return u, nil
}

// openedAttempt owns the resources of one sent HTTP attempt. close must be
// called after the response body has been consumed.
type openedAttempt struct {
	resp    *http.Response
	start   time.Time
	release func()
	cancel  context.CancelFunc
}

func (a *openedAttempt) close() {
	if a == nil {
		return
	}
	if a.release != nil {
		a.release()
	}
	if a.cancel != nil {
		a.cancel()
	}
	if a.resp != nil && a.resp.Body != nil {
		_ = a.resp.Body.Close()
	}
}

// Do implements Client.Do.
func (c *httpClient) Do(ctx context.Context, req AttemptRequest) AttemptResult {
	opened, failure := c.openAttempt(ctx, req, "application/json")
	if failure != nil {
		return *failure
	}
	defer opened.close()
	return c.handleResponse(req.UpstreamID, req.Protocol, opened.resp, opened.start)
}

// Stream implements Client.Stream. It forwards the upstream SSE body line by
// line, parses completion deltas and usage, and never retries: the attempt loop
// decides what to do with the result.
func (c *httpClient) Stream(ctx context.Context, req AttemptRequest, sink StreamSink) AttemptResult {
	opened, failure := c.openAttempt(ctx, req, "text/event-stream")
	if failure != nil {
		return *failure
	}
	defer opened.close()
	return c.handleStream(ctx, req.UpstreamID, req.Protocol, opened.resp, opened.start, req.IdleTimeout, sink)
}

// openAttempt resolves the upstream, acquires the in-flight slot, builds the
// allowlisted request and sends it. On failure it returns a fully classified
// AttemptResult; on success the caller owns the returned openedAttempt.
func (c *httpClient) openAttempt(ctx context.Context, req AttemptRequest, accept string) (*openedAttempt, *AttemptResult) {
	start := c.clk.Now()
	fail := func(res AttemptResult) (*openedAttempt, *AttemptResult) {
		out := c.fail(req.UpstreamID, start, res)
		return nil, &out
	}

	up, ok := c.catalog.Upstream(req.UpstreamID)
	if !ok {
		return fail(AttemptResult{
			ErrorClass: ErrorClassUnknownUpstream,
			ErrorCode:  ErrorClassUnknownUpstream,
			Err:        fmt.Errorf("upstream: unknown upstream %q", req.UpstreamID),
		})
	}
	base, ok := c.endpoints[req.UpstreamID]
	if !ok {
		return fail(AttemptResult{
			ErrorClass: ErrorClassUnknownUpstream,
			ErrorCode:  ErrorClassUnknownUpstream,
			Err:        fmt.Errorf("upstream: upstream %q has no validated base URL", req.UpstreamID),
		})
	}

	timeout := attemptTimeout(up.Timeout, req.Deadline, start)
	if timeout <= 0 {
		return fail(AttemptResult{
			ErrorClass: ErrorClassTimeout,
			Err:        fmt.Errorf("upstream: attempt deadline already elapsed: %w", context.DeadlineExceeded),
		})
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)

	release, err := c.acquire(callCtx, req.UpstreamID)
	if err != nil {
		cancel()
		// The request never left this process, so it is classified as a
		// pre-connect failure. It is not recorded against upstream health:
		// the limit belongs to this service, not to the upstream.
		res := AttemptResult{
			Phase:      PhasePreConnectFailed,
			Latency:    c.clk.Now().Sub(start),
			ErrorClass: ErrorClassMaxInFlight,
			ErrorCode:  ErrorClassMaxInFlight,
			Err:        fmt.Errorf("%w: %v", ErrMaxInFlight, err),
		}
		c.observe(req.UpstreamID, res)
		return nil, &res
	}

	secret, err := c.resolveSecret(req.UpstreamID)
	if err != nil {
		release()
		cancel()
		return fail(AttemptResult{
			ErrorClass: ErrorClassSecretUnavailable,
			ErrorCode:  ErrorClassSecretUnavailable,
			Err:        err,
		})
	}

	body := req.Body
	if body == nil {
		body = []byte{}
	}
	// Path selection is per protocol and per upstream. An unknown config entry
	// (for example a catalog injected by a test) keeps the chat default.
	path := config.DefaultUpstreamChatPath
	if uc, ok := c.cfg.UpstreamByID(req.UpstreamID); ok {
		path = uc.EndpointPath(req.Protocol)
	}
	tracked := &trackedBody{reader: bytes.NewReader(body)}
	trace := &attemptTrace{}
	traceCtx := httptrace.WithClientTrace(callCtx, &httptrace.ClientTrace{
		WroteHeaders: func() { trace.wroteHeaders.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { trace.wroteRequest.Store(true) },
	})
	httpReq, err := http.NewRequestWithContext(traceCtx, http.MethodPost, endpointURL(base, path).String(), tracked)
	if err != nil {
		release()
		cancel()
		return fail(AttemptResult{
			ErrorClass: ErrorClassInvalidRequest,
			Err:        fmt.Errorf("upstream: build request: %w", err),
		})
	}
	headers := attemptHeaders(req.RequestID, secret, accept)
	copyForwardHeaders(headers, req.ForwardHeaders)
	httpReq.Header = headers
	httpReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	httpReq.ContentLength = int64(len(body))

	resp, err := c.client.Do(httpReq)
	if err != nil {
		latency := c.clk.Now().Sub(start)
		release()
		cancel()
		res := AttemptResult{Latency: latency, Err: err, ErrorClass: classifyError(err)}
		switch {
		case errors.Is(err, ErrRedirectNotAllowed):
			// The response headers arrived, so the request left this process.
			res.Phase = PhaseResponseStarted
			res.ErrorClass = ErrorClassRedirect
			res.ErrorCode = ErrorClassRedirect
			if resp != nil {
				res.HTTPStatus = resp.StatusCode
			}
		case trace.requestSent() || tracked.read > 0:
			res.Phase = PhaseExecutionUnknown
		default:
			res.Phase = PhasePreConnectFailed
		}
		if errors.Is(res.Err, ErrForbiddenAddress) {
			res.ErrorCode = ErrorClassForbiddenAddress
		}
		c.recordFailure(req.UpstreamID)
		c.observe(req.UpstreamID, res)
		return nil, &res
	}
	return &openedAttempt{resp: resp, start: start, release: release, cancel: cancel}, nil
}

func (c *httpClient) handleResponse(upstreamID string, protocol Protocol, resp *http.Response, start time.Time) AttemptResult {
	latency := c.clk.Now().Sub(start)
	body, readErr, truncated := c.readResponseBody(resp.Body)
	res := AttemptResult{
		HTTPStatus: resp.StatusCode,
		Body:       body,
		Latency:    latency,
	}
	switch {
	case truncated:
		res.Body = nil
		res.Phase = PhaseResponseStarted
		res.ErrorClass = ErrorClassResponseTooLarge
		res.Err = fmt.Errorf("%w: limit %d bytes", ErrResponseTooLarge, c.maxBodyBytes)
	case readErr != nil:
		res.Phase = PhaseResponseStarted
		res.ErrorClass = classifyReadError(readErr)
		res.Err = readErr
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		res.Phase = PhaseCompleted
		res.Usage, res.UsagePresent = parseUsageFor(protocol, body)
		c.recordSuccess(upstreamID, latency)
		c.observe(upstreamID, res)
		return res
	default:
		res.Phase = PhaseResponseStarted
		res.ErrorClass = ErrorClassUpstreamStatus
		res.Err = &StatusError{StatusCode: resp.StatusCode}
		// A 4xx is the upstream answering (bad request, model not entitled,
		// rate limit) — not an upstream outage. Counting it as a circuit
		// failure lets one unsupported model open the shared upstream circuit
		// and 503 every other model. Only 5xx/malformed responses are failures.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			c.recordSuccess(upstreamID, latency)
			c.observe(upstreamID, res)
			return res
		}
	}
	c.recordFailure(upstreamID)
	c.observe(upstreamID, res)
	return res
}

// handleStream consumes a 2xx SSE response.
//
// Chat keeps the existing OpenAI behavior: only "data: " lines are forwarded
// (including the terminal data: [DONE]); framework lines are dropped and usage
// is captured from any chunk that carries a non-null usage object.
//
// Anthropic Messages and OpenAI Responses are native passthrough: every
// upstream line (event:, data:, comments and blank separators) is forwarded
// unchanged. Usage is parsed from message_start/message_delta and
// response.completed/response.done respectively, and generated text is counted
// for the fallback estimate.
func (c *httpClient) handleStream(
	ctx context.Context,
	upstreamID string,
	protocol Protocol,
	resp *http.Response,
	start time.Time,
	idleTimeout time.Duration,
	sink StreamSink,
) AttemptResult {
	result := AttemptResult{HTTPStatus: resp.StatusCode}
	finish := func() AttemptResult {
		result.Latency = c.clk.Now().Sub(start)
		return result
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Error bytes are never forwarded. Drain a bounded prefix so the
		// connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		result.Phase = PhaseResponseStarted
		result.ErrorClass = ErrorClassUpstreamStatus
		result.Err = &StatusError{StatusCode: resp.StatusCode}
		// 4xx is the upstream answering (bad request, model not entitled,
		// rate limit), not an upstream outage. Counting it as a circuit
		// failure lets one unsupported model open the shared upstream circuit
		// and 503 every other model. Mirror handleResponse: 4xx is a success
		// for health accounting; only 5xx/malformed responses fail the circuit.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			c.recordSuccess(upstreamID, result.Latency)
		} else {
			c.recordFailure(upstreamID)
		}
		c.observe(upstreamID, result)
		return finish()
	}
	if sink == nil {
		result.Phase = PhaseResponseStarted
		result.ErrorClass = ErrorClassInvalidRequest
		result.Err = errors.New("upstream: nil stream sink")
		c.recordFailure(upstreamID)
		c.observe(upstreamID, result)
		return finish()
	}

	reader := &idleReader{body: resp.Body, timeout: idleTimeout}
	defer reader.stop()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLineBytes)
	native := protocol == ProtocolMessages || protocol == ProtocolResponses

	var (
		sawData         bool
		sawDone         bool
		completionChars int64
		usage           TokenUsage
		usagePresent    bool
		terminalSeen    bool
	)

	// failAfterBytes classifies a failure that happened after the upstream
	// returned 2xx. The gateway decides from SawData whether it may still write
	// the JSON error envelope; once bytes were forwarded it settles instead.
	failAfterBytes := func(class string, err error, penalize bool) AttemptResult {
		result.Phase = PhaseResponseStarted
		result.ErrorClass = class
		result.Err = err
		result.SawData = sawData
		result.SawDone = sawDone
		result.CompletionChars = completionChars
		result.Usage = usage
		result.UsagePresent = usagePresent
		if penalize {
			c.recordFailure(upstreamID)
		}
		c.observe(upstreamID, result)
		return finish()
	}

	for scanner.Scan() {
		line := scanner.Bytes()
		if native {
			if payload, ok := sseDataPayload(line); ok {
				chunk := parseNativeStreamChunk(protocol, payload)
				if chunk.usagePresent {
					usagePresent = true
					usage.apply(chunk.usage)
				}
				completionChars += chunk.contentChars
				if chunk.terminal || bytes.Equal(bytes.TrimSpace(payload), streamDoneMarker) {
					terminalSeen = true
				}
			}
			if err := sink(line); err != nil {
				// Headers may already be on the wire. A downstream write
				// failure is not an upstream fault.
				sawData = true
				return failAfterBytes(ErrorClassClientWrite, err, false)
			}
			sawData = true
			// The terminal event is followed by a blank line that closes the
			// SSE frame. Forward it and stop, so an upstream that keeps the
			// connection open cannot hold the relay after a completed stream.
			if terminalSeen && len(bytes.TrimSpace(line)) == 0 {
				sawDone = true
				break
			}
			continue
		}
		if !bytes.HasPrefix(line, streamDataPrefix) {
			// SSE comments, event: and id: lines are not forwarded.
			continue
		}
		payload := line[len(streamDataPrefix):]
		if bytes.Equal(bytes.TrimSpace(payload), streamDoneMarker) {
			if err := sink(line); err != nil {
				// Headers may already be on the wire. A downstream write
				// failure is not an upstream fault.
				sawData = true
				return failAfterBytes(ErrorClassClientWrite, err, false)
			}
			sawData = true
			sawDone = true
			break
		}
		chunk, parsed := parseStreamChunk(payload)
		if !parsed {
			// Preserve vendor-specific non-JSON data lines verbatim.
			if err := sink(line); err != nil {
				sawData = true
				return failAfterBytes(ErrorClassClientWrite, err, false)
			}
			sawData = true
			continue
		}
		if chunk.usagePresent {
			usage = chunk.usage
			usagePresent = true
		}
		completionChars += chunk.contentChars
		if chunk.choiceCount == 0 && !chunk.usagePresent {
			// An empty keep-alive chunk adds nothing for the client.
			continue
		}
		if err := sink(line); err != nil {
			sawData = true
			return failAfterBytes(ErrorClassClientWrite, err, false)
		}
		sawData = true
	}
	if native && terminalSeen {
		sawDone = true
	}

	result.SawData = sawData
	result.SawDone = sawDone
	result.CompletionChars = completionChars
	result.Usage = usage
	result.UsagePresent = usagePresent
	if sawDone {
		result.Phase = PhaseCompleted
		result.Latency = c.clk.Now().Sub(start)
		c.recordSuccess(upstreamID, result.Latency)
		c.observe(upstreamID, result)
		return result
	}

	// 2xx but the body ended before the terminal event. Bytes already forwarded
	// cannot be taken back; the gateway will settle what was delivered.
	scanErr := scanner.Err()
	switch {
	case ctx.Err() != nil:
		// Downstream disconnect or request deadline: do not trip the upstream
		// circuit breaker for the client going away.
		return failAfterBytes(ErrorClassCanceled, ctx.Err(), false)
	case reader.timedOut():
		return failAfterBytes(ErrorClassTimeout, ErrStreamIdleTimeout, true)
	case scanErr != nil:
		return failAfterBytes(classifyReadError(scanErr), scanErr, true)
	default:
		return failAfterBytes(ErrorClassStreamIncomplete, io.ErrUnexpectedEOF, true)
	}
}

// sseDataPayload returns the payload of an SSE data line. It accepts both
// "data: " and "data:" framing so native protocol streams are forwarded and
// parsed regardless of the producer's spacing.
func sseDataPayload(line []byte) ([]byte, bool) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return nil, false
	}
	payload := line[len("data:"):]
	if len(payload) > 0 && payload[0] == ' ' {
		payload = payload[1:]
	}
	return payload, true
}

// usageDelta is a partial usage object. Message lifecycle events (Anthropic
// message_start/message_delta, Responses response.completed) only carry the
// fields they update, so a patch is applied field by field.
type usageDelta struct {
	usage      TokenUsage
	input      bool
	output     bool
	cacheRead  bool
	cacheWrite bool
}

func (u *TokenUsage) apply(d usageDelta) {
	if d.input {
		u.Input = d.usage.Input
	}
	if d.output {
		u.Output = d.usage.Output
	}
	if d.cacheRead {
		u.CacheRead = d.usage.CacheRead
	}
	if d.cacheWrite {
		u.CacheWrite = d.usage.CacheWrite
	}
}

// nativeStreamChunk is the billing-relevant part of one native SSE event.
type nativeStreamChunk struct {
	contentChars int64
	usage        usageDelta
	usagePresent bool
	terminal     bool
}

// parseNativeStreamChunk dispatches one native SSE data payload.
func parseNativeStreamChunk(protocol Protocol, payload []byte) nativeStreamChunk {
	switch protocol {
	case ProtocolMessages:
		return parseAnthropicStreamChunk(payload)
	case ProtocolResponses:
		return parseResponsesStreamChunk(payload)
	default:
		return nativeStreamChunk{}
	}
}

// anthropicUsagePayload mirrors the Anthropic usage object. Pointers keep
// "absent" distinct from "reported zero", which matters for message_delta.
type anthropicUsagePayload struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

func (p *anthropicUsagePayload) delta() usageDelta {
	var d usageDelta
	if p == nil {
		return d
	}
	if p.InputTokens != nil {
		d.usage.Input = nonNegative(*p.InputTokens)
		d.input = true
	}
	if p.OutputTokens != nil {
		d.usage.Output = nonNegative(*p.OutputTokens)
		d.output = true
	}
	if p.CacheReadInputTokens != nil {
		d.usage.CacheRead = nonNegative(*p.CacheReadInputTokens)
		d.cacheRead = true
	}
	if p.CacheCreationInputTokens != nil {
		d.usage.CacheWrite = nonNegative(*p.CacheCreationInputTokens)
		d.cacheWrite = true
	}
	return d
}

// parseAnthropicStreamChunk parses one Anthropic Messages SSE event. Input and
// cache tokens arrive in message_start; message_delta updates output_tokens.
func parseAnthropicStreamChunk(payload []byte) nativeStreamChunk {
	var decoded struct {
		Type    string `json:"type"`
		Message *struct {
			Usage *anthropicUsagePayload `json:"usage"`
		} `json:"message"`
		Usage *anthropicUsagePayload `json:"usage"`
		Delta *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nativeStreamChunk{}
	}
	out := nativeStreamChunk{}
	switch decoded.Type {
	case "message_start":
		if decoded.Message != nil && decoded.Message.Usage != nil {
			out.usage = decoded.Message.Usage.delta()
			out.usagePresent = true
		}
	case "message_delta":
		if decoded.Usage != nil {
			out.usage = decoded.Usage.delta()
			out.usagePresent = true
		}
	case "content_block_delta":
		if decoded.Delta != nil && decoded.Delta.Type == "text_delta" {
			out.contentChars = int64(len(decoded.Delta.Text))
		}
	case "message_stop":
		out.terminal = true
	}
	return out
}

// responsesUsagePayload mirrors the OpenAI Responses usage object.
type responsesUsagePayload struct {
	InputTokens        *int64 `json:"input_tokens"`
	OutputTokens       *int64 `json:"output_tokens"`
	InputTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (p *responsesUsagePayload) delta() usageDelta {
	var d usageDelta
	if p == nil {
		return d
	}
	if p.InputTokens != nil {
		d.usage.Input = nonNegative(*p.InputTokens)
		d.input = true
	}
	if p.OutputTokens != nil {
		d.usage.Output = nonNegative(*p.OutputTokens)
		d.output = true
	}
	if p.InputTokensDetails != nil && p.InputTokensDetails.CachedTokens != nil {
		d.usage.CacheRead = nonNegative(*p.InputTokensDetails.CachedTokens)
		d.cacheRead = true
	}
	return d
}

// parseResponsesStreamChunk parses one OpenAI Responses SSE event.
func parseResponsesStreamChunk(payload []byte) nativeStreamChunk {
	var decoded struct {
		Type     string `json:"type"`
		Delta    string `json:"delta"`
		Response *struct {
			Usage *responsesUsagePayload `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nativeStreamChunk{}
	}
	out := nativeStreamChunk{}
	switch decoded.Type {
	case "response.output_text.delta":
		out.contentChars = int64(len(decoded.Delta))
	case "response.completed", "response.done":
		out.terminal = true
		if decoded.Response != nil && decoded.Response.Usage != nil {
			out.usage = decoded.Response.Usage.delta()
			out.usagePresent = true
		}
	}
	return out
}

// parseUsageFor dispatches non-stream usage parsing by protocol.
func parseUsageFor(protocol Protocol, body []byte) (TokenUsage, bool) {
	switch protocol {
	case ProtocolMessages:
		return parseAnthropicUsage(body)
	case ProtocolResponses:
		return parseResponsesUsage(body)
	default:
		return parseUsage(body)
	}
}

// parseAnthropicUsage extracts the non-stream Anthropic usage object.
// Anthropic reports input_tokens excluding cache reads and cache creation;
// those stay separate billing components.
func parseAnthropicUsage(body []byte) (TokenUsage, bool) {
	if len(body) == 0 {
		return TokenUsage{}, false
	}
	var payload struct {
		Usage *anthropicUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return TokenUsage{}, false
	}
	if payload.Usage == nil {
		return TokenUsage{}, false
	}
	d := payload.Usage.delta()
	return d.usage, true
}

// parseResponsesUsage extracts the non-stream OpenAI Responses usage object.
func parseResponsesUsage(body []byte) (TokenUsage, bool) {
	if len(body) == 0 {
		return TokenUsage{}, false
	}
	var payload struct {
		Usage *responsesUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return TokenUsage{}, false
	}
	if payload.Usage == nil {
		return TokenUsage{}, false
	}
	d := payload.Usage.delta()
	return d.usage, true
}

// streamChunk is the part of one SSE data chunk the relay needs for billing.
type streamChunk struct {
	choiceCount  int
	contentChars int64
	usage        TokenUsage
	usagePresent bool
}

// parseStreamChunk reports false when payload is not a JSON object the relay
// understands; such vendor lines are still forwarded verbatim.
func parseStreamChunk(payload []byte) (streamChunk, bool) {
	var decoded struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return streamChunk{}, false
	}
	chunk := streamChunk{choiceCount: len(decoded.Choices)}
	for _, choice := range decoded.Choices {
		chunk.contentChars += int64(len(choice.Delta.Content))
	}
	chunk.usage, chunk.usagePresent = parseUsage(payload)
	return chunk, true
}

// idleReader closes the response body when no Read makes progress within the
// configured idle timeout. Closing the body unblocks the scanner; the
// resulting read error is surfaced as ErrStreamIdleTimeout by handleStream.
type idleReader struct {
	body    io.ReadCloser
	timeout time.Duration

	mu      sync.Mutex
	timer   *time.Timer
	expired bool
}

func (r *idleReader) Read(p []byte) (int, error) {
	if r.timeout <= 0 {
		return r.body.Read(p)
	}
	r.arm()
	n, err := r.body.Read(p)
	r.disarm()
	return n, err
}

func (r *idleReader) arm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer == nil {
		r.timer = time.AfterFunc(r.timeout, r.fire)
		return
	}
	r.timer.Reset(r.timeout)
}

func (r *idleReader) disarm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
	}
}

func (r *idleReader) fire() {
	r.mu.Lock()
	r.expired = true
	r.mu.Unlock()
	_ = r.body.Close()
}

func (r *idleReader) timedOut() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.expired
}

func (r *idleReader) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
	}
}

// Probe implements Client.Probe. It issues one GET against the configured
// health-check path. Probes never record health: the caller's probe scheduler
// decides what a probe result means.
func (c *httpClient) Probe(ctx context.Context, req ProbeRequest) ProbeResult {
	start := c.clk.Now()
	up, ok := c.catalog.Upstream(req.UpstreamID)
	if !ok {
		return ProbeResult{Err: fmt.Errorf("upstream: unknown upstream %q", req.UpstreamID)}
	}
	uc, ok := c.cfg.UpstreamByID(req.UpstreamID)
	if !ok {
		return ProbeResult{Err: fmt.Errorf("upstream: upstream %q is not in the configuration", req.UpstreamID)}
	}
	base, ok := c.endpoints[req.UpstreamID]
	if !ok {
		return ProbeResult{Err: fmt.Errorf("upstream: upstream %q has no validated base URL", req.UpstreamID)}
	}
	timeout := probeTimeout(up.Timeout, uc.HealthCheck.Timeout, req.Deadline, start)
	if timeout <= 0 {
		return ProbeResult{Err: fmt.Errorf("upstream: probe deadline already elapsed: %w", context.DeadlineExceeded)}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	secret, err := c.resolveSecret(req.UpstreamID)
	if err != nil {
		return ProbeResult{Err: err, Latency: c.clk.Now().Sub(start)}
	}
	path := uc.HealthCheck.Path
	if path == "" {
		path = "/"
	}
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodGet, endpointURL(base, path).String(), nil)
	if err != nil {
		return ProbeResult{Err: fmt.Errorf("upstream: build probe request: %w", err), Latency: c.clk.Now().Sub(start)}
	}
	headers := make(http.Header, 4)
	headers.Set("Accept", "application/json")
	headers.Set("User-Agent", userAgent)
	headers.Set("X-Request-Id", newRequestID())
	if secret != "" {
		headers.Set("Authorization", "Bearer "+secret)
	}
	httpReq.Header = headers

	resp, err := c.client.Do(httpReq)
	latency := c.clk.Now().Sub(start)
	if err != nil {
		return ProbeResult{Err: err, Latency: latency}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	// Drain a bounded prefix so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	expect := uc.HealthCheck.ExpectStatus
	if expect == 0 {
		expect = http.StatusOK
	}
	return ProbeResult{
		OK:         resp.StatusCode == expect,
		HTTPStatus: resp.StatusCode,
		Latency:    latency,
	}
}

// acquire takes one slot of the per-upstream in-flight limit, blocking until a
// slot is free or ctx expires.
func (c *httpClient) acquire(ctx context.Context, upstreamID string) (func(), error) {
	slots, ok := c.limits[upstreamID]
	if !ok {
		return func() {}, nil
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *httpClient) resolveSecret(upstreamID string) (string, error) {
	uc, ok := c.cfg.UpstreamByID(upstreamID)
	if !ok {
		return "", fmt.Errorf("%w: upstream %q not configured", ErrSecretUnavailable, upstreamID)
	}
	if uc.SecretRef == "" {
		return "", nil
	}
	if c.secret == nil {
		return "", fmt.Errorf("%w: upstream %q: no secret resolver configured", ErrSecretUnavailable, upstreamID)
	}
	secret, err := c.secret.Resolve(uc.SecretRef)
	if err != nil {
		// The wrapped error must never contain the resolved material; it
		// only comes from the resolver.
		return "", fmt.Errorf("%w: upstream %q: %v", ErrSecretUnavailable, upstreamID, err)
	}
	if secret == "" {
		return "", fmt.Errorf("%w: upstream %q: empty secret", ErrSecretUnavailable, upstreamID)
	}
	return secret, nil
}

// fail builds a pre-connect failure for errors raised before any request bytes
// could be written.
func (c *httpClient) fail(upstreamID string, start time.Time, res AttemptResult) AttemptResult {
	res.Phase = PhasePreConnectFailed
	res.Latency = c.clk.Now().Sub(start)
	c.recordFailure(upstreamID)
	c.observe(upstreamID, res)
	c.logSecurity(upstreamID, res)
	return res
}

func (c *httpClient) recordSuccess(upstreamID string, latency time.Duration) {
	if c.tracker != nil {
		c.tracker.RecordSuccess(upstreamID, latency)
	}
}

func (c *httpClient) recordFailure(upstreamID string) {
	if c.tracker != nil {
		c.tracker.RecordFailure(upstreamID)
	}
}

func (c *httpClient) observe(upstreamID string, res AttemptResult) {
	if c.metrics != nil {
		c.metrics.UpstreamRequest(upstreamID, statusClass(res))
		c.metrics.UpstreamLatency(upstreamID, res.Latency.Seconds())
	}
	c.logSecurity(upstreamID, res)
}

func (c *httpClient) logSecurity(upstreamID string, res AttemptResult) {
	if c.logger == nil {
		return
	}
	switch res.ErrorClass {
	case ErrorClassForbiddenAddress, ErrorClassSecretUnavailable, ErrorClassInvalidUpstreamURL:
		c.logger.Log(context.Background(), observability.LevelWarn, "upstream rejected before sending", observability.Fields{
			UpstreamID: upstreamID,
			Phase:      string(res.Phase),
			ErrorCode:  res.ErrorCode,
			Status:     "rejected",
		})
	}
}

func (c *httpClient) readResponseBody(r io.Reader) (body []byte, readErr error, truncated bool) {
	limited := io.LimitReader(r, c.maxBodyBytes+1)
	var buf bytes.Buffer
	n, err := io.Copy(&buf, limited)
	if err != nil {
		return buf.Bytes(), err, false
	}
	if n > c.maxBodyBytes {
		return buf.Bytes()[:c.maxBodyBytes], nil, true
	}
	return buf.Bytes(), nil, false
}

// attemptTrace records whether request bytes reached the wire. It is written
// from transport goroutines and read after RoundTrip returns, so the flags are
// atomic.
type attemptTrace struct {
	wroteHeaders atomic.Bool
	wroteRequest atomic.Bool
}

// requestSent reports whether at least the request headers were handed to the
// connection. Once true, a failure is execution-unknown rather than
// pre-connect and the request must not be retried on another upstream.
func (t *attemptTrace) requestSent() bool {
	return t.wroteHeaders.Load() || t.wroteRequest.Load()
}

// trackedBody counts the request body bytes the transport asked for. If none
// were read, no request bytes reached the wire and a failure is pre-connect.
type trackedBody struct {
	reader io.Reader
	read   int64
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += int64(n)
	return n, err
}

func (b *trackedBody) Close() error { return nil }

func attemptHeaders(requestID, secret, accept string) http.Header {
	headers := make(http.Header, 7)
	headers.Set("Content-Type", "application/json")
	if accept == "" {
		accept = "application/json"
	}
	headers.Set("Accept", accept)
	headers.Set("User-Agent", userAgent)
	headers.Set("X-Request-Id", sanitizeRequestID(requestID))
	if secret != "" {
		headers.Set("Authorization", "Bearer "+secret)
	}
	return headers
}

// copyForwardHeaders copies only the documented downstream protocol headers.
// Any other name in src is ignored, so a client cannot inject arbitrary
// upstream headers through the passthrough routes.
func copyForwardHeaders(dst, src http.Header) {
	if src == nil {
		return
	}
	for name, values := range src {
		if !forwardHeaderAllowed(name) {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

// forwardHeaderAllowed reports whether name is in the fixed allowlist. Header
// names are case-insensitive and may arrive in a non-canonical form.
func forwardHeaderAllowed(name string) bool {
	for _, allowed := range forwardHeaderAllowlist {
		if strings.EqualFold(name, allowed) {
			return true
		}
	}
	return false
}

// endpointURL applies a configured endpoint path to the base URL. Configured
// paths are absolute and replace the path component of the base, so
// base "https://host/v1" plus "/v1/messages" is "https://host/v1/messages".
// A suffix without a leading slash keeps the legacy base+"/"+suffix join.
func endpointURL(base *url.URL, path string) *url.URL {
	u := *base
	if path == "" {
		path = "/"
	}
	if strings.HasPrefix(path, "/") {
		u.Path = path
	} else {
		u.Path = strings.TrimSuffix(base.Path, "/") + "/" + path
	}
	u.RawPath = ""
	return &u
}

func attemptTimeout(upstreamTimeout time.Duration, deadline, now time.Time) time.Duration {
	if upstreamTimeout <= 0 {
		upstreamTimeout = defaultUpstreamTimeout
	}
	if deadline.IsZero() {
		return upstreamTimeout
	}
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return 0
	}
	if remaining < upstreamTimeout {
		return remaining
	}
	return upstreamTimeout
}

func probeTimeout(upstreamTimeout, healthTimeout time.Duration, deadline, now time.Time) time.Duration {
	timeout := attemptTimeout(upstreamTimeout, deadline, now)
	if healthTimeout > 0 && healthTimeout < timeout {
		timeout = healthTimeout
	}
	return timeout
}

func classifyError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return ErrorClassCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorClassTimeout
	case errors.Is(err, ErrRedirectNotAllowed):
		return ErrorClassRedirect
	case errors.Is(err, ErrForbiddenAddress):
		return ErrorClassForbiddenAddress
	case errors.Is(err, ErrInvalidUpstreamURL):
		return ErrorClassInvalidUpstreamURL
	case errors.Is(err, ErrSecretUnavailable):
		return ErrorClassSecretUnavailable
	case errors.Is(err, syscall.ECONNREFUSED):
		return ErrorClassConnectionRefused
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return ErrorClassConnectionReset
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return ErrorClassDNS
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrorClassTimeout
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return ErrorClassTLS
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return ErrorClassTLS
	}
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &certInvalid) {
		return ErrorClassTLS
	}
	var recordHeader tls.RecordHeaderError
	if errors.As(err, &recordHeader) {
		return ErrorClassTLS
	}
	if strings.Contains(err.Error(), "tls: ") || strings.Contains(err.Error(), "x509: ") {
		return ErrorClassTLS
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "dial" {
			return ErrorClassConnect
		}
		return ErrorClassConnectionReset
	}
	return ErrorClassConnect
}

func classifyReadError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ErrorClassTimeout
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return ErrorClassConnectionReset
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrorClassTimeout
	}
	return ErrorClassRead
}

func statusClass(res AttemptResult) string {
	switch res.Phase {
	case PhaseCompleted:
		return "ok"
	case PhasePreConnectFailed:
		return "pre_connect"
	case PhaseExecutionUnknown:
		return "timeout"
	case PhaseResponseStarted:
		switch {
		case res.HTTPStatus >= 500:
			return "5xx"
		case res.HTTPStatus >= 400:
			return "4xx"
		case res.HTTPStatus >= 300:
			return "redirect"
		}
		return "error"
	default:
		return "error"
	}
}

func sanitizeRequestID(requestID string) string {
	trimmed := strings.TrimSpace(requestID)
	if trimmed == "" || len(trimmed) > maxRequestIDLen {
		return newRequestID()
	}
	for _, r := range trimmed {
		// Printable ASCII without spaces: the id must be a safe header value.
		if r < 0x21 || r > 0x7e {
			return newRequestID()
		}
	}
	return trimmed
}

func newRequestID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// crypto/rand.Read never fails on supported platforms; fall back to a
		// timestamp-derived value rather than dropping the header.
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}

type tokenUsagePayload struct {
	Usage *struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// parseUsage extracts the OpenAI-compatible usage object. present is false when
// the body is not JSON or carries no usage object; a present usage object with
// zero tokens is reported as present with zero values.
func parseUsage(body []byte) (usage TokenUsage, present bool) {
	if len(body) == 0 {
		return TokenUsage{}, false
	}
	var payload tokenUsagePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return TokenUsage{}, false
	}
	if payload.Usage == nil {
		return TokenUsage{}, false
	}
	u := TokenUsage{
		Input:  nonNegative(payload.Usage.PromptTokens),
		Output: nonNegative(payload.Usage.CompletionTokens),
	}
	if payload.Usage.PromptTokensDetails != nil {
		u.CacheRead = nonNegative(payload.Usage.PromptTokensDetails.CachedTokens)
	}
	// Cache write is not exposed by the OpenAI-compatible response schema; it
	// stays zero and is never treated as billed.
	return u, true
}

func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
