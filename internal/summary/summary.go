// Package summary implements the optional external summary provider used by
// the relay's compression lanes (currently the preflight summary call).
//
// The provider is deliberately small and self-contained: it owns its own base
// URL, wire protocol, model and API key environment name, so a compression
// summary can go to an official provider (for example DeepSeek) while the main
// user request keeps going to the configured relay upstream. The API key is
// resolved from the environment at call time and is never logged, echoed in an
// error or returned in a Result.
//
// Every call is one non-streaming completion. The caller parses the response;
// this package only extracts usage and computes the configured cost.
package summary

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// Supported wire protocols. They are intentionally the two protocols DeepSeek
// serves natively: the OpenAI Chat Completions shape and the Anthropic
// Messages shape.
const (
	ProtocolOpenAI    = "openai"
	ProtocolAnthropic = "anthropic"
)

// Defaults mirror config.DefaultSummaryProviderConfig and
// engine.DefaultSummaryProviderConfig. The price defaults are DeepSeek's
// published off-peak USD prices per million tokens for deepseek-flash:
// cache-miss input, output and cache-hit input. Peak hours are 01:00-04:00 and
// 06:00-10:00 UTC on weekdays; operators must override the price for peak
// traffic. They are accounting defaults only, never a user charge.
const (
	DefaultBaseURL        = "https://api.deepseek.com"
	DefaultModel          = "deepseek-flash"
	DefaultAPIKeyEnv      = "DEEPSEEK_API_KEY"
	DefaultTimeout        = 60 * time.Second
	DefaultCurrency       = "USD"
	DefaultInputPrice     = 0.15
	DefaultOutputPrice    = 0.6
	DefaultCacheReadPrice = 0.003

	// AttemptUpstreamID is the usage-attempt upstream identifier recorded for an
	// external summary call. It is a stable, content-free label, never a URL or
	// a credential.
	AttemptUpstreamID = "external-summary"

	// AnthropicVersion is the Messages API version sent to an Anthropic-wire
	// provider.
	AnthropicVersion = "2023-06-01"

	// maxResponseBytes bounds the provider response we are willing to read.
	maxResponseBytes = 8 << 20
)

// Attempt phases mirror upstream.Phase's string values without importing the
// upstream package (which would pull the relay's catalog and transport rules
// into this leaf package).
const (
	PhasePreConnectFailed = "pre_connect_failed"
	PhaseExecutionUnknown = "execution_unknown"
	PhaseResponseStarted  = "response_started"
	PhaseCompleted        = "completed"
)

// Content-free error classes, aligned with upstream.ErrorClass vocabulary.
const (
	ErrorClassTimeout        = "timeout"
	ErrorClassCanceled       = "canceled"
	ErrorClassConnect        = "connect"
	ErrorClassTLS            = "tls"
	ErrorClassUpstreamStatus = "upstream_status"
	ErrorClassRead           = "read"
	ErrorClassResponseTooBig = "response_too_large"
	ErrorClassRedirect       = "redirect"
	ErrorClassSecret         = "secret_unavailable"
	ErrorClassInvalidURL     = "invalid_upstream_url"
	ErrorClassInvalidRequest = "invalid_request"
)

// Stable, content-free error codes recorded on attempts/logs.
const (
	ErrorCodeKeyUnavailable = "summary_key_unavailable"
	ErrorCodeRequestFailed  = "summary_request_failed"
	ErrorCodeHTTPStatus     = "summary_http_status"
	ErrorCodeResponseTooBig = "summary_response_too_large"
	ErrorCodeConfigInvalid  = "summary_provider_invalid"
)

// Sentinel errors. Their messages never contain key material.
var (
	ErrMissingAPIKey      = errors.New("summary: provider API key is not available")
	ErrRedirectNotAllowed = errors.New("summary: provider redirects are not followed")
	ErrResponseTooLarge   = errors.New("summary: provider response exceeds limit")
	ErrInvalidConfig      = errors.New("summary: invalid provider configuration")
)

// Price is the operator-configured price of the external provider, in the
// major unit of Currency per one million tokens.
type Price struct {
	Currency            string
	InputPerMillion     float64
	OutputPerMillion    float64
	CacheReadPerMillion float64
}

// Config is the resolved external-provider configuration.
type Config struct {
	Protocol  string
	BaseURL   string
	Model     string
	APIKeyEnv string
	Timeout   time.Duration
	Price     Price
	// MinorUnitScale converts one major currency unit to the relay's minor
	// unit (config billing.minor_unit_scale). It must be positive.
	MinorUnitScale int64
}

// Usage is the summary call's reported token usage. Input excludes cache reads
// when the provider reports them separately.
type Usage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// Result is the outcome of one non-streaming summary call.
type Result struct {
	Phase        string
	HTTPStatus   int
	Body         []byte
	Usage        Usage
	UsagePresent bool
	// CostMinor is the configured external cost when usage was reported and the
	// configured price could be applied. Nil means "unknown", never zero.
	CostMinor  *int64
	ErrorClass string
	ErrorCode  string
	Err        error
	Latency    time.Duration
}

// Option customizes the provider for tests and the composition root.
type Option func(*options) error

type options struct {
	httpClient *http.Client
	getenv     func(string) string
}

// WithHTTPClient overrides the HTTP client. It exists for tests that need a
// custom transport or trust store.
func WithHTTPClient(client *http.Client) Option {
	return func(o *options) error {
		if client == nil {
			return errors.New("summary: nil HTTP client")
		}
		o.httpClient = client
		return nil
	}
}

// WithGetenv overrides the API key lookup. Tests use it to avoid mutating the
// process environment.
func WithGetenv(getenv func(string) string) Option {
	return func(o *options) error {
		if getenv == nil {
			return errors.New("summary: nil getenv")
		}
		o.getenv = getenv
		return nil
	}
}

// Provider calls one external summary endpoint. It is safe for concurrent use.
type Provider struct {
	protocol  string
	baseURL   string
	endpoint  string
	model     string
	apiKeyEnv string
	timeout   time.Duration
	price     pricing.Price
	client    *http.Client
	getenv    func(string) string
}

// New validates cfg and builds a provider. A missing API key does NOT fail
// construction: the key is resolved at call time so the process can start (and
// the rest of the relay can serve traffic) before an operator exports it.
func New(cfg Config, opts ...Option) (*Provider, error) {
	o := options{
		getenv: os.Getenv,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&o); err != nil {
			return nil, err
		}
	}

	protocol, err := NormalizeProtocol(cfg.Protocol)
	if err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURLFor(protocol)
	}
	if err := ValidateBaseURL(baseURL); err != nil {
		return nil, err
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultModel
	}
	apiKeyEnv := strings.TrimSpace(cfg.APIKeyEnv)
	if apiKeyEnv == "" {
		apiKeyEnv = DefaultAPIKeyEnv
	}
	if !ValidEnvName(apiKeyEnv) {
		return nil, fmt.Errorf("%w: api_key_env must be an environment variable name", ErrInvalidConfig)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	scale := cfg.MinorUnitScale
	if scale <= 0 {
		return nil, fmt.Errorf("%w: minor_unit_scale must be positive", ErrInvalidConfig)
	}
	price, err := priceInMinor(cfg.Price, scale)
	if err != nil {
		return nil, err
	}
	client := o.httpClient
	if client == nil {
		client = defaultHTTPClient(timeout)
	}
	return &Provider{
		protocol:  protocol,
		baseURL:   baseURL,
		endpoint:  endpointFor(baseURL, protocol),
		model:     model,
		apiKeyEnv: apiKeyEnv,
		timeout:   timeout,
		price:     price,
		client:    client,
		getenv:    o.getenv,
	}, nil
}

// Endpoint returns the URL one summary call is sent to.
func (p *Provider) Endpoint() string { return p.endpoint }

// Model returns the configured external model.
func (p *Provider) Model() string { return p.model }

// Protocol returns the normalized wire protocol.
func (p *Provider) Protocol() string { return p.protocol }

// Complete performs one non-streaming completion with body. The returned error
// is always content-free and identical to Result.Err.
func (p *Provider) Complete(ctx context.Context, body []byte) Result {
	started := time.Now()
	result := Result{}
	apiKey := strings.TrimSpace(p.getenv(p.apiKeyEnv))
	if apiKey == "" {
		result.Phase = PhasePreConnectFailed
		result.ErrorClass = ErrorClassSecret
		result.ErrorCode = ErrorCodeKeyUnavailable
		result.Err = ErrMissingAPIKey
		result.Latency = time.Since(started)
		return result
	}

	attemptCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		result.Phase = PhasePreConnectFailed
		result.ErrorClass = ErrorClassInvalidRequest
		result.ErrorCode = ErrorCodeRequestFailed
		result.Err = errors.New("summary: summary request could not be built")
		result.Latency = time.Since(started)
		return result
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	switch p.protocol {
	case ProtocolAnthropic:
		// The standard Anthropic auth header. DeepSeek's Anthropic-compatible
		// endpoint supports it as well as Authorization: Bearer; using one
		// method keeps the request valid against either vendor.
		request.Header.Set("x-api-key", apiKey)
		request.Header.Set("anthropic-version", AnthropicVersion)
	default:
		request.Header.Set("Authorization", "Bearer "+apiKey)
	}

	response, err := p.client.Do(request)
	if err != nil {
		result.Phase, result.ErrorClass, result.ErrorCode = classifyTransportError(attemptCtx, err)
		result.Err = errors.New("summary: summary request failed")
		result.Latency = time.Since(started)
		return result
	}
	defer func() { _ = response.Body.Close() }()
	result.HTTPStatus = response.StatusCode

	limited := io.LimitReader(response.Body, maxResponseBytes+1)
	data, readErr := io.ReadAll(limited)
	if readErr != nil {
		result.Phase = PhaseResponseStarted
		result.ErrorClass = ErrorClassRead
		result.ErrorCode = ErrorCodeRequestFailed
		result.Err = errors.New("summary: summary response could not be read")
		result.Latency = time.Since(started)
		return result
	}
	if int64(len(data)) > maxResponseBytes {
		result.Phase = PhaseResponseStarted
		result.ErrorClass = ErrorClassResponseTooBig
		result.ErrorCode = ErrorCodeResponseTooBig
		result.Err = ErrResponseTooLarge
		result.Latency = time.Since(started)
		return result
	}
	result.Latency = time.Since(started)
	if response.StatusCode < 200 || response.StatusCode > 299 {
		// A failed response body is never retained: it can echo request material
		// and has no accounting value.
		result.Phase = PhaseResponseStarted
		result.ErrorClass = ErrorClassUpstreamStatus
		result.ErrorCode = ErrorCodeHTTPStatus
		result.Err = fmt.Errorf("summary: provider returned HTTP status %d", response.StatusCode)
		return result
	}
	result.Body = data
	result.Phase = PhaseCompleted
	usage, present := parseUsageFor(p.protocol, data)
	result.Usage = usage
	result.UsagePresent = present
	if present {
		if cost, err := costOf(usage, p.price); err == nil {
			result.CostMinor = cost
		}
	}
	return result
}

// classifyTransportError maps a transport failure onto a phase and a bounded,
// content-free class. A timeout may have executed (and been charged), so it is
// "execution_unknown"; a generic dial failure is "pre_connect_failed".
func classifyTransportError(ctx context.Context, err error) (phase, class, code string) {
	switch {
	case errors.Is(err, ErrRedirectNotAllowed):
		return PhasePreConnectFailed, ErrorClassRedirect, ErrorCodeRequestFailed
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return PhaseExecutionUnknown, ErrorClassTimeout, ErrorCodeRequestFailed
	case errors.Is(err, context.Canceled):
		return PhaseExecutionUnknown, ErrorClassCanceled, ErrorCodeRequestFailed
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return PhaseExecutionUnknown, ErrorClassTimeout, ErrorCodeRequestFailed
	}
	return PhasePreConnectFailed, ErrorClassConnect, ErrorCodeRequestFailed
}

// defaultHTTPClient builds the production client. Redirects are never
// followed, so the provider credential cannot be replayed to another origin.
func defaultHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectNotAllowed
		},
	}
}

// endpointFor appends the protocol-native path to the configured base. The base
// is a base URL, not a complete endpoint: DeepSeek accepts both
// https://api.deepseek.com and https://api.deepseek.com/v1 for the OpenAI
// shape, and https://api.deepseek.com/anthropic for the Anthropic shape.
func endpointFor(baseURL, protocol string) string {
	if protocol == ProtocolAnthropic {
		return strings.TrimRight(baseURL, "/") + "/v1/messages"
	}
	return strings.TrimRight(baseURL, "/") + "/chat/completions"
}

// DefaultBaseURLFor returns the documented base URL for a wire protocol.
// DeepSeek serves the Anthropic wire shape under /anthropic.
func DefaultBaseURLFor(protocol string) string {
	if protocol == ProtocolAnthropic {
		return "https://api.deepseek.com/anthropic"
	}
	return DefaultBaseURL
}

// NormalizeProtocol returns the canonical protocol name. An empty value keeps
// the documented OpenAI default.
func NormalizeProtocol(protocol string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "", ProtocolOpenAI:
		return ProtocolOpenAI, nil
	case ProtocolAnthropic:
		return ProtocolAnthropic, nil
	default:
		return "", fmt.Errorf("%w: protocol must be %q or %q", ErrInvalidConfig, ProtocolOpenAI, ProtocolAnthropic)
	}
}

// ValidateBaseURL accepts an https URL, or an http URL only for a loopback
// host (the test and local-provider case). Userinfo, queries and fragments are
// rejected so a credential can never ride in the URL.
func ValidateBaseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: base_url is not a valid URL", ErrInvalidConfig)
	}
	if parsed.Scheme == "" || parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("%w: base_url must be an absolute URL with a host", ErrInvalidConfig)
	}
	if parsed.User != nil {
		return fmt.Errorf("%w: base_url must not embed credentials", ErrInvalidConfig)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%w: base_url must not carry a query or fragment", ErrInvalidConfig)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		if !IsLoopbackHost(parsed.Hostname()) {
			return fmt.Errorf("%w: base_url must use https unless the host is loopback", ErrInvalidConfig)
		}
		return nil
	default:
		return fmt.Errorf("%w: base_url must use https", ErrInvalidConfig)
	}
}

// IsLoopbackHost reports whether host is localhost or a loopback IP literal.
func IsLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

// ValidEnvName reports whether name is a portable environment-variable name:
// a letter or underscore followed by letters, digits or underscores.
func ValidEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		case c == '_':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// priceInMinor converts the operator's major-unit price into the relay's
// integer minor-unit-per-million representation.
func priceInMinor(price Price, scale int64) (pricing.Price, error) {
	input, err := toMinorPerMillion(price.InputPerMillion, scale)
	if err != nil {
		return pricing.Price{}, fmt.Errorf("%w: price.input_per_million: %v", ErrInvalidConfig, err)
	}
	output, err := toMinorPerMillion(price.OutputPerMillion, scale)
	if err != nil {
		return pricing.Price{}, fmt.Errorf("%w: price.output_per_million: %v", ErrInvalidConfig, err)
	}
	cacheRead, err := toMinorPerMillion(price.CacheReadPerMillion, scale)
	if err != nil {
		return pricing.Price{}, fmt.Errorf("%w: price.cache_read_per_million: %v", ErrInvalidConfig, err)
	}
	return pricing.Price{
		Currency:  strings.TrimSpace(price.Currency),
		Input:     input,
		Output:    output,
		CacheRead: cacheRead,
	}, nil
}

func toMinorPerMillion(amount float64, scale int64) (int64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0, errors.New("must be a finite number")
	}
	if amount < 0 {
		return 0, errors.New("must be >= 0")
	}
	scaled := amount * float64(scale)
	if scaled > float64(math.MaxInt64) {
		return 0, errors.New("is too large")
	}
	return int64(math.Round(scaled)), nil
}

// costOf applies the configured price to reported usage. A zero price still
// yields a known zero cost.
func costOf(usage Usage, price pricing.Price) (*int64, error) {
	amounts, err := pricing.UpstreamCost(pricing.Usage{
		Input:      usage.Input,
		Output:     usage.Output,
		CacheRead:  usage.CacheRead,
		CacheWrite: usage.CacheWrite,
	}, price)
	if err != nil {
		return nil, err
	}
	total, err := amounts.Total()
	if err != nil {
		return nil, err
	}
	return &total, nil
}

// parseUsageFor dispatches the response usage parser by wire protocol.
func parseUsageFor(protocol string, body []byte) (Usage, bool) {
	if protocol == ProtocolAnthropic {
		return parseAnthropicUsage(body)
	}
	return parseOpenAIUsage(body)
}

type openAIUsagePayload struct {
	Usage *struct {
		PromptTokens          *int64 `json:"prompt_tokens"`
		CompletionTokens      *int64 `json:"completion_tokens"`
		PromptCacheHitTokens  *int64 `json:"prompt_cache_hit_tokens"`
		PromptCacheMissTokens *int64 `json:"prompt_cache_miss_tokens"`
		PromptTokensDetails   *struct {
			CachedTokens *int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// parseOpenAIUsage handles both the OpenAI schema and DeepSeek's extension:
// DeepSeek reports prompt_cache_hit_tokens/prompt_cache_miss_tokens, which are
// the non-overlapping input components. Without them, the cached-token detail
// is subtracted from prompt_tokens so cached tokens are not billed twice.
func parseOpenAIUsage(body []byte) (Usage, bool) {
	if len(body) == 0 {
		return Usage{}, false
	}
	var payload openAIUsagePayload
	if err := json.Unmarshal(body, &payload); err != nil || payload.Usage == nil {
		return Usage{}, false
	}
	u := Usage{}
	if payload.Usage.PromptTokens != nil {
		u.Input = nonNegative(*payload.Usage.PromptTokens)
	}
	if payload.Usage.CompletionTokens != nil {
		u.Output = nonNegative(*payload.Usage.CompletionTokens)
	}
	switch {
	case payload.Usage.PromptCacheMissTokens != nil || payload.Usage.PromptCacheHitTokens != nil:
		if payload.Usage.PromptCacheMissTokens != nil {
			u.Input = nonNegative(*payload.Usage.PromptCacheMissTokens)
		}
		if payload.Usage.PromptCacheHitTokens != nil {
			u.CacheRead = nonNegative(*payload.Usage.PromptCacheHitTokens)
		}
	case payload.Usage.PromptTokensDetails != nil && payload.Usage.PromptTokensDetails.CachedTokens != nil:
		u.CacheRead = nonNegative(*payload.Usage.PromptTokensDetails.CachedTokens)
		if u.Input > u.CacheRead {
			u.Input -= u.CacheRead
		} else {
			u.Input = 0
		}
	}
	return u, true
}

type anthropicUsagePayload struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

// parseAnthropicUsage reads the Messages usage object. Anthropic reports input
// tokens excluding cache reads/creation, so the components stay separate.
func parseAnthropicUsage(body []byte) (Usage, bool) {
	if len(body) == 0 {
		return Usage{}, false
	}
	var payload struct {
		Usage *anthropicUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Usage == nil {
		return Usage{}, false
	}
	u := Usage{}
	if payload.Usage.InputTokens != nil {
		u.Input = nonNegative(*payload.Usage.InputTokens)
	}
	if payload.Usage.OutputTokens != nil {
		u.Output = nonNegative(*payload.Usage.OutputTokens)
	}
	if payload.Usage.CacheReadInputTokens != nil {
		u.CacheRead = nonNegative(*payload.Usage.CacheReadInputTokens)
	}
	if payload.Usage.CacheCreationInputTokens != nil {
		u.CacheWrite = nonNegative(*payload.Usage.CacheCreationInputTokens)
	}
	return u, true
}

func nonNegative(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}
