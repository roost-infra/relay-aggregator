// Package provider implements tokenize counters that delegate counting to a
// provider's own HTTP counting endpoint.
//
// Two providers are supported:
//
//   - Anthropic: POST {base}/v1/messages/count_tokens, response
//     {"input_tokens": N}. It is NOT trusted by default because the FYT relay
//     in front of Claude is known to return counts that are unrelated to the
//     upstream usage (for example "hello world" -> 5 while the real request
//     bills 32 input tokens). Operating a trusted endpoint (an official
//     Anthropic key) requires an explicit WithTrust(true).
//   - Gemini: POST {base}/v1beta/models/{model}:countTokens, response
//     {"totalTokens": N}. It is trusted by default, but is only mounted when
//     the operator configures a base URL/key (Gemini is optional).
//
// The package is deliberately fail-closed: every error path returns a sentinel
// error (ErrUntrusted or ErrProvider) and never a made-up number, so a registry
// can fall back to its calibrated heuristic. Callers must use errors.Is.
//
// # Counting the real request
//
// Count(text) wraps a single string into the provider's minimal request body
// and is convenient for prompts or snippets. It is not the billing path. The
// engine should call CountBody with the exact request body it is about to send
// upstream (wire.Request.Original for native Anthropic passthrough). That body
// carries the system prompt, tool definitions, images and cache-control markers
// that the provider actually bills, so CountBody is the only exact count this
// package can produce.
//
// For Gemini, CountBody expects a Gemini-native body (a "contents" array);
// relay requests in Anthropic/Responses shape are not convertible to Gemini
// without rewriting, so callers that mount Gemini must construct that body.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// Source values and confidence levels come from the shared tokenize package:
// this package always reports tokenize.SourceProvider, with
// tokenize.ConfidenceLow for Anthropic and tokenize.ConfidenceMedium for
// Gemini. Those levels feed the registry's billing-degradation policy.

// Sentinel errors. All failures wrap one of these so callers can fall back with
// errors.Is and never need to parse error strings.
var (
	// ErrUntrusted means the counter is configured with Trust=false. No HTTP
	// request is made; the registry must fall back to its calibrated estimate.
	ErrUntrusted = errors.New("tokenize/provider: counter is not trusted")

	// ErrProvider means the count could not be obtained: missing credentials,
	// transport error, timeout, non-2xx status, malformed body, or a
	// non-positive/absurd token value. The registry must fall back.
	ErrProvider = errors.New("tokenize/provider: provider count failed")
)

const (
	// MaxReasonableCount is the upper bound accepted from a provider. A count
	// above this is treated as a defect rather than a truth worth forwarding.
	// 10^7 tokens is far beyond any real request and catches 32-bit garbage or
	// an endpoint that returns bytes instead of tokens.
	MaxReasonableCount int64 = 10_000_000

	// maxResponseBytes bounds how much of a count response is read.
	maxResponseBytes int64 = 1 << 20

	// maxErrorSnippet is how much of an error response body is quoted back.
	maxErrorSnippet = 200

	// defaultTimeout bounds one count call when the caller does not set one.
	defaultTimeout = 5 * time.Second

	// DefaultAnthropicVersion is the anthropic-version sent when neither an
	// option nor the environment provides one.
	DefaultAnthropicVersion = "2023-06-01"

	// DefaultAnthropicBaseURL is the official Anthropic API origin.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"

	// DefaultGeminiBaseURL is the official Gemini API origin.
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
)

// CountFunc performs one provider count. The body must already be in the
// provider's native request shape. Implementations must be safe for concurrent
// use and must not retain body or ctx after returning.
type CountFunc func(ctx context.Context, model string, body []byte) (int64, error)

// Counter is an immutable provider counter. Construct one with
// NewAnthropicCounter or NewGeminiCounter; the zero value is unusable and
// returns ErrProvider instead of panicking.
//
// A Counter is safe for concurrent use: after construction all fields except
// the closure's captured HTTP client are read-only, and http.Client is
// concurrency-safe.
type Counter struct {
	// Name is the provider name ("anthropic" or "gemini"), used in errors.
	Name string
	// Source is always tokenize.SourceProvider for this package.
	Source tokenize.Source
	// Confidence is the family confidence carried into tokenize.CountResult.
	Confidence tokenize.Confidence
	// Trust reports whether this counter may be used for billing. When false,
	// Count and CountBody return ErrUntrusted without any HTTP call.
	Trust bool
	// Fn is the bound provider call. It is exported so a deployment can wrap it
	// (for example to add metrics), but normally it is used through CountBody.
	Fn CountFunc

	// encodeText builds the provider's minimal one-message body for Count.
	// It is set by the constructors.
	encodeText func(model, text string) ([]byte, error)
}

// Counter implements the registry's text-only ModelCounter interface. The
// registry uses it for prompt text; the engine should still prefer CountBody
// with the original request for billing (it includes system/tools/images).
var _ tokenize.ModelCounter = (*Counter)(nil)

// CountModel implements tokenize.ModelCounter. It is equivalent to Count and
// exists so a Counter can be mounted directly in a tokenize registry.
func (c *Counter) CountModel(ctx context.Context, model, text string) (int64, error) {
	return c.Count(ctx, model, text)
}

// Count counts one text string by wrapping it in the provider's minimal
// request body. It is meant for prompts and diagnostics, not for billing a full
// request: use CountBody with the original request body for that.
//
// Empty or whitespace-only text returns (0, nil) without an HTTP call when the
// counter is trusted. When Trust is false, Count returns ErrUntrusted even for
// empty text, so a misconfigured trusted-path cannot silently appear healthy.
func (c *Counter) Count(ctx context.Context, model, text string) (int64, error) {
	if c == nil {
		return 0, fmt.Errorf("%w: nil counter", ErrProvider)
	}
	if !c.Trust {
		return 0, fmt.Errorf("%w: %s count is disabled (trust=false)", ErrUntrusted, c.displayName())
	}
	if strings.TrimSpace(text) == "" {
		return 0, nil
	}
	if c.encodeText == nil {
		return 0, fmt.Errorf("%w: %s counter has no text encoder", ErrProvider, c.displayName())
	}
	body, err := c.encodeText(model, text)
	if err != nil {
		return 0, fmt.Errorf("%w: encode %s text body: %v", ErrProvider, c.displayName(), err)
	}
	return c.CountBody(ctx, model, body)
}

// CountBody counts the exact bytes the relay is about to send upstream. For
// Anthropic, body should be the client's original POST /v1/messages body
// (wire.Request.Original) so system/tools/images are included. The model
// argument is used for validation and for Gemini's URL path; Anthropic takes
// the model from the body itself.
//
// body is validated as a JSON object before any HTTP request. Errors wrap
// ErrUntrusted or ErrProvider, including provider counts that are <= 0 or
// greater than MaxReasonableCount.
func (c *Counter) CountBody(ctx context.Context, model string, body []byte) (int64, error) {
	if c == nil {
		return 0, fmt.Errorf("%w: nil counter", ErrProvider)
	}
	if !c.Trust {
		return 0, fmt.Errorf("%w: %s count is disabled (trust=false)", ErrUntrusted, c.displayName())
	}
	if c.Fn == nil {
		return 0, fmt.Errorf("%w: %s counter has no count function", ErrProvider, c.displayName())
	}
	if strings.TrimSpace(model) == "" {
		return 0, fmt.Errorf("%w: %s count requires a model", ErrProvider, c.displayName())
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return 0, fmt.Errorf("%w: %s count requires a request body", ErrProvider, c.displayName())
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return 0, fmt.Errorf("%w: %s count body must be a JSON object", ErrProvider, c.displayName())
	}
	if ctx == nil {
		ctx = context.Background()
	}

	n, err := c.Fn(ctx, model, body)
	if err != nil {
		// Preserve the sentinel the provider returned, but never let an
		// arbitrary error leak out without one: a caller that only checks
		// ErrProvider must still see a fallback signal.
		if errors.Is(err, ErrProvider) || errors.Is(err, ErrUntrusted) {
			return 0, err
		}
		return 0, fmt.Errorf("%w: %s: %v", ErrProvider, c.displayName(), err)
	}
	return validateCount(n, "token count")
}

// displayName returns a stable label for error messages.
func (c *Counter) displayName() string {
	if c == nil || strings.TrimSpace(c.Name) == "" {
		return "provider"
	}
	return c.Name
}

// validateCount rejects values that cannot be a real token count. A bad number
// is never returned to the caller: returning 0,nil would silently under-bill,
// so every invalid value is an ErrProvider.
func validateCount(n int64, field string) (int64, error) {
	if n <= 0 {
		return 0, fmt.Errorf("%w: %s=%d is not positive", ErrProvider, field, n)
	}
	if n > MaxReasonableCount {
		return 0, fmt.Errorf("%w: %s=%d exceeds the sanity limit %d", ErrProvider, field, n, MaxReasonableCount)
	}
	return n, nil
}

// options holds the resolved configuration shared by both providers.
type options struct {
	baseURL          string
	apiKey           string
	httpClient       *http.Client
	timeout          time.Duration
	trust            bool
	anthropicVersion string
	geminiKeyInQuery bool
}

// Option customises a Counter. Options that do not apply to a provider are
// ignored by that provider's constructor.
type Option func(*options)

// WithBaseURL sets the API origin, for example https://api.anthropic.com or a
// proxy such as https://fyt.example.com. A trailing /v1 or /v1beta is accepted
// and not duplicated. An empty value falls back to the provider default/env.
func WithBaseURL(base string) Option {
	return func(o *options) { o.baseURL = strings.TrimSpace(base) }
}

// WithAPIKey sets the provider credential. The key is sent only in provider
// headers (or the Gemini key query when WithGeminiKeyInQuery is used) and is
// redacted from every error string. An empty value falls back to the env var.
func WithAPIKey(key string) Option {
	return func(o *options) { o.apiKey = strings.TrimSpace(key) }
}

// WithHTTPClient injects the HTTP client used for count calls, typically for
// tests, proxies or a client with custom TLS. nil is ignored.
func WithHTTPClient(client *http.Client) Option {
	return func(o *options) {
		if client != nil {
			o.httpClient = client
		}
	}
}

// WithTimeout bounds one count call, including connection setup and reading the
// response. Non-positive values are ignored.
func WithTimeout(timeout time.Duration) Option {
	return func(o *options) {
		if timeout > 0 {
			o.timeout = timeout
		}
	}
}

// WithTrust enables or disables billing use of the counter. WithTrust(false) is
// the safe default for Anthropic; WithTrust(true) is only appropriate after the
// operator has verified the endpoint's counts against upstream usage.
func WithTrust(trust bool) Option {
	return func(o *options) { o.trust = trust }
}

// WithAnthropicVersion overrides the anthropic-version header. Empty values are
// ignored. It is ignored by the Gemini constructor.
func WithAnthropicVersion(version string) Option {
	return func(o *options) {
		if strings.TrimSpace(version) != "" {
			o.anthropicVersion = strings.TrimSpace(version)
		}
	}
}

// WithGeminiKeyInQuery sends the Gemini API key as ?key= instead of the
// x-goog-api-key header. Some proxies only accept the query form. It is ignored
// by the Anthropic constructor.
func WithGeminiKeyInQuery(inQuery bool) Option {
	return func(o *options) { o.geminiKeyInQuery = inQuery }
}

// applyOptions resolves opts on top of defaults.
func applyOptions(defaults options, opts []Option) options {
	for _, opt := range opts {
		if opt != nil {
			opt(&defaults)
		}
	}
	return defaults
}

// envFirst returns the first non-empty environment value among names.
func envFirst(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

// envOr returns the environment value for name, or fallback when unset.
func envOr(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

// defaultHTTPClient returns a client with conservative transport timeouts. The
// per-call deadline still comes from context so a slow upstream cannot pin a
// request forever.
//
// Redirects are never followed: a redirected POST could turn into a GET or
// forward x-api-key/x-goog-api-key to another host. The 3xx is returned to the
// caller, which reports ErrProvider.
func defaultHTTPClient() *http.Client {
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return client
	}
	clone := transport.Clone()
	clone.ResponseHeaderTimeout = 10 * time.Second
	client.Transport = clone
	return client
}

// normalizeBase validates a configured origin and strips a duplicated API
// version suffix, so a base of https://host/v1 and the path /v1/messages/...
// produce one /v1 rather than /v1/v1. The returned URL has no trailing slash.
func normalizeBase(raw, version string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "", fmt.Errorf("base URL is empty")
	}
	u, err := url.Parse(base)
	if err != nil {
		// Do not echo the raw URL: a misconfigured base may embed credentials.
		return "", fmt.Errorf("base URL is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("base URL must use http or https")
	}
	if u.Host == "" {
		return "", fmt.Errorf("base URL has no host")
	}
	if u.User != nil {
		return "", fmt.Errorf("base URL must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("base URL must not contain a query or fragment")
	}
	if strings.HasSuffix(u.Path, "/"+version) {
		base = strings.TrimSuffix(base, "/"+version)
	}
	return base, nil
}

// postJSON performs one JSON POST and returns the status and a bounded body.
// secret is scrubbed from transport errors (a Gemini query key appears inside
// *url.Error). The caller must wrap the returned error with ErrProvider.
func postJSON(ctx context.Context, client *http.Client, timeout time.Duration, endpoint string, header http.Header, body []byte, secret string) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %s", redact(err.Error(), secret))
	}
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %s", redact(err.Error(), secret))
	}
	defer resp.Body.Close()

	data, err := readLimited(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("read response: %s", redact(err.Error(), secret))
	}
	return resp.StatusCode, data, nil
}

// readLimited reads at most maxResponseBytes and rejects anything larger.
func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxResponseBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", maxResponseBytes)
	}
	return data, nil
}

// statusError formats a non-2xx count response with a short, redacted body
// snippet for diagnostics.
func statusError(provider string, status int, data []byte, secret string) error {
	snippet := sanitizeSnippet(data)
	if snippet == "" {
		return fmt.Errorf("%w: %s count endpoint returned HTTP %d", ErrProvider, provider, status)
	}
	return fmt.Errorf("%w: %s count endpoint returned HTTP %d: %s", ErrProvider, provider, status, redact(snippet, secret))
}

// sanitizeSnippet flattens and truncates an upstream error body.
func sanitizeSnippet(data []byte) string {
	s := strings.Join(strings.Fields(string(data)), " ")
	if len(s) > maxErrorSnippet {
		s = s[:maxErrorSnippet] + "..."
	}
	return s
}

// redact removes secret (raw and URL-encoded) from a diagnostic string. It is
// applied to every transport error and response snippet; request headers and
// bodies are never logged.
func redact(message, secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return message
	}
	message = strings.ReplaceAll(message, secret, "[REDACTED]")
	if encoded := url.QueryEscape(secret); encoded != secret {
		message = strings.ReplaceAll(message, encoded, "[REDACTED]")
	}
	return message
}
