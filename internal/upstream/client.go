package upstream

import (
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

const (
	// chatCompletionsPath is appended to the configured upstream base URL.
	chatCompletionsPath = "/chat/completions"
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
)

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

// httpClient implements Client on top of net/http.
type httpClient struct {
	cfg          *config.Config
	catalog      Catalog
	tracker      HealthTracker
	secret       SecretResolver
	logger       observability.Logger
	metrics      observability.Metrics
	clk          clock.Clock
	policy       IPPolicy
	ipResolver   IPResolver
	dialer       *net.Dialer
	client       *http.Client
	endpoints    map[string]*url.URL
	limits       map[string]chan struct{}
	maxBodyBytes int64
}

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
		policy:       o.policy,
		ipResolver:   o.ipResolver,
		dialer:       &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second},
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
		transport = &http.Transport{
			// No proxy: a proxy would bypass the dial-time address checks.
			Proxy:                  nil,
			DialContext:            c.dialContext,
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

// dialContext resolves the host on every dial (defeating DNS rebinding),
// validates every returned address and dials a checked address directly.
func (c *httpClient) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("upstream: dial %q: %w", addr, err)
	}
	ips, err := c.resolveHost(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("upstream: resolve %q: no addresses", host)
	}
	// Every resolved address must pass before any connection is attempted.
	for _, ip := range ips {
		if err := c.policy.CheckIP(ip); err != nil {
			return nil, fmt.Errorf("upstream: resolve %q: %w", host, err)
		}
	}
	var lastErr error
	for _, ip := range ips {
		conn, dialErr := c.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no address could be dialed")
	}
	return nil, fmt.Errorf("upstream: dial %q: %w", host, lastErr)
}

func (c *httpClient) resolveHost(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	addrs, err := c.ipResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("upstream: resolve %q: %w", host, err)
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

// Do implements Client.Do.
func (c *httpClient) Do(ctx context.Context, req AttemptRequest) AttemptResult {
	start := c.clk.Now()
	up, ok := c.catalog.Upstream(req.UpstreamID)
	if !ok {
		return c.fail(req.UpstreamID, start, AttemptResult{
			ErrorClass: ErrorClassUnknownUpstream,
			ErrorCode:  ErrorClassUnknownUpstream,
			Err:        fmt.Errorf("upstream: unknown upstream %q", req.UpstreamID),
		})
	}
	base, ok := c.endpoints[req.UpstreamID]
	if !ok {
		return c.fail(req.UpstreamID, start, AttemptResult{
			ErrorClass: ErrorClassUnknownUpstream,
			ErrorCode:  ErrorClassUnknownUpstream,
			Err:        fmt.Errorf("upstream: upstream %q has no validated base URL", req.UpstreamID),
		})
	}

	timeout := attemptTimeout(up.Timeout, req.Deadline, start)
	if timeout <= 0 {
		return c.fail(req.UpstreamID, start, AttemptResult{
			ErrorClass: ErrorClassTimeout,
			Err:        fmt.Errorf("upstream: attempt deadline already elapsed: %w", context.DeadlineExceeded),
		})
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	release, err := c.acquire(callCtx, req.UpstreamID)
	if err != nil {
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
		return res
	}
	defer release()

	secret, err := c.resolveSecret(req.UpstreamID)
	if err != nil {
		return c.fail(req.UpstreamID, start, AttemptResult{
			ErrorClass: ErrorClassSecretUnavailable,
			ErrorCode:  ErrorClassSecretUnavailable,
			Err:        err,
		})
	}

	body := req.Body
	if body == nil {
		body = []byte{}
	}
	tracked := &trackedBody{reader: bytes.NewReader(body)}
	trace := &attemptTrace{}
	traceCtx := httptrace.WithClientTrace(callCtx, &httptrace.ClientTrace{
		WroteHeaders: func() { trace.wroteHeaders.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { trace.wroteRequest.Store(true) },
	})
	httpReq, err := http.NewRequestWithContext(traceCtx, http.MethodPost, endpointURL(base, chatCompletionsPath).String(), tracked)
	if err != nil {
		return c.fail(req.UpstreamID, start, AttemptResult{
			ErrorClass: ErrorClassInvalidRequest,
			Err:        fmt.Errorf("upstream: build request: %w", err),
		})
	}
	httpReq.Header = attemptHeaders(req.RequestID, secret)
	httpReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	httpReq.ContentLength = int64(len(body))

	resp, err := c.client.Do(httpReq)
	latency := c.clk.Now().Sub(start)
	if err != nil {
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
		return res
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	return c.handleResponse(req.UpstreamID, resp, start)
}

func (c *httpClient) handleResponse(upstreamID string, resp *http.Response, start time.Time) AttemptResult {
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
		res.Usage, res.UsagePresent = parseUsage(body)
		c.recordSuccess(upstreamID, latency)
		c.observe(upstreamID, res)
		return res
	default:
		res.Phase = PhaseResponseStarted
		res.ErrorClass = ErrorClassUpstreamStatus
		res.Err = &StatusError{StatusCode: resp.StatusCode}
	}
	c.recordFailure(upstreamID)
	c.observe(upstreamID, res)
	return res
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

func attemptHeaders(requestID, secret string) http.Header {
	headers := make(http.Header, 5)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json")
	headers.Set("User-Agent", userAgent)
	headers.Set("X-Request-Id", sanitizeRequestID(requestID))
	if secret != "" {
		headers.Set("Authorization", "Bearer "+secret)
	}
	return headers
}

func endpointURL(base *url.URL, suffix string) *url.URL {
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + "/" + strings.TrimPrefix(suffix, "/")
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
