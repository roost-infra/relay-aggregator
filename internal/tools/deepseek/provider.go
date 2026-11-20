// Package deepseek implements the DeepSeek tool provider used by the relay.
//
// It speaks the DeepSeek tool API with the platform's own API key, which is
// injected at construction time and never logged, echoed to the model or
// returned to the downstream client. Search and Fetch are the Phase 1 tools.
package deepseek

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

const (
	// ProviderName is the registry name of this provider.
	ProviderName = "deepseek"
	// DefaultBaseURL is the production DeepSeek API base.
	DefaultBaseURL = "https://api.deepseek.com"
	// DefaultTimeout bounds one tool provider attempt.
	DefaultTimeout = 30 * time.Second
	// DefaultRetryBackoff is the first retry delay for 429/5xx/timeout.
	DefaultRetryBackoff = 200 * time.Millisecond
	// search content caps. The provider returns a compact tool_result whose
	// content never exceeds these character budgets.
	searchContentLimit = 20000
	searchItemLimit    = 5000
	fetchContentLimit  = 40000
	// maxResponseBytes bounds the provider response we are willing to read.
	maxResponseBytes = 4 << 20
	// maxRetries is the number of retries after the first attempt for a
	// retryable failure (429, 5xx, timeout, network). A 4xx never retries.
	maxRetries = 1
)

// Options configures a DeepSeek provider. APIKey is required and is never
// serialized or logged.
type Options struct {
	BaseURL string
	APIKey  string
	// HTTPClient is optional; the default has no redirects beyond net/http's
	// standard policy and uses the default transport.
	HTTPClient *http.Client
	// Timeout bounds one attempt (default DefaultTimeout).
	Timeout time.Duration
	// RetryBackoff is the first backoff delay (default DefaultRetryBackoff).
	RetryBackoff time.Duration
	// Sleep is a test hook; nil uses a context-aware timer.
	Sleep func(context.Context, time.Duration) bool
}

// Provider is the DeepSeek search/fetch tool provider.
type Provider struct {
	baseURL      string
	apiKey       string
	client       *http.Client
	timeout      time.Duration
	retryBackoff time.Duration
	sleep        func(context.Context, time.Duration) bool
}

// New validates the options and builds the provider.
func New(opts Options) (*Provider, error) {
	apiKey := strings.TrimSpace(opts.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("deepseek: api key is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, fmt.Errorf("deepseek: base URL must be an absolute http(s) URL")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	backoff := opts.RetryBackoff
	if backoff <= 0 {
		backoff = DefaultRetryBackoff
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = sleepContext
	}
	return &Provider{
		baseURL:      baseURL,
		apiKey:       apiKey,
		client:       client,
		timeout:      timeout,
		retryBackoff: backoff,
		sleep:        sleep,
	}, nil
}

// Name implements tools.Provider.
func (p *Provider) Name() string { return ProviderName }

// Definitions implements tools.Provider.
func (p *Provider) Definitions() []wire.ToolDef {
	return []wire.ToolDef{
		{
			Name:        "search",
			Description: "Search the public web with DeepSeek Search. Use for fresh facts, news, prices or anything not in the conversation. Returns titles, URLs and page content or snippets.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "The search query.",
					},
					"count": map[string]any{
						"type":        "integer",
						"description": "Number of results to return, 1-20. Optional; default 5.",
					},
					"need_content": map[string]any{
						"type":        "boolean",
						"description": "Request full page content instead of snippets. Optional; default false.",
					},
				},
				"required": []any{"query"},
			},
		},
		{
			Name:        "fetch",
			Description: "Fetch one public web page by URL and return its readable title and content. Use after search when a specific page must be read in full.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{
						"type":        "string",
						"description": "Absolute http(s) URL of a public web page.",
					},
				},
				"required": []any{"url"},
			},
		},
	}
}

// Execute implements tools.Provider. Tool-level failures are returned as a
// Result carrying a compact error object and Billable=false; they never
// propagate as a transport error to the user request.
func (p *Provider) Execute(ctx context.Context, call tools.Call) (tools.Result, error) {
	switch call.Name {
	case "search":
		return p.search(ctx, call)
	case "fetch":
		return p.fetch(ctx, call)
	default:
		return tools.Result{
			Content:   tools.ErrorContent(call.Name, tools.ErrorCodeUnknownTool, "unknown tool"),
			ErrorCode: tools.ErrorCodeUnknownTool,
		}, nil
	}
}

// callError is an internal provider failure with a content-free code.
type callError struct {
	status  int
	code    string
	message string
}

func (e *callError) Error() string { return e.message }

// post sends one JSON request to the DeepSeek tool API with a single retry for
// retryable failures. It returns the provider's HTTP status (zero for a
// transport failure) and a content-free error.
func (p *Provider) post(ctx context.Context, path string, payload any) ([]byte, int, *callError) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, &callError{code: tools.ErrorCodeProviderError, message: "tool request could not be encoded"}
	}
	endpoint := p.endpoint(path)
	attempts := maxRetries + 1
	var last *callError
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := p.retryBackoff
			for i := 1; i < attempt; i++ {
				delay *= 2
				if delay > 2*time.Second {
					delay = 2 * time.Second
					break
				}
			}
			if !p.sleep(ctx, delay) {
				return nil, 0, &callError{status: 0, code: tools.ErrorCodeTimeout, message: "tool request timed out"}
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, p.timeout)
		request, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			cancel()
			return nil, 0, &callError{code: tools.ErrorCodeProviderError, message: "tool request could not be built"}
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Authorization", "Bearer "+p.apiKey)

		response, err := p.client.Do(request)
		if err != nil {
			timedOut := attemptCtx.Err() == context.DeadlineExceeded || ctx.Err() != nil
			cancel()
			if timedOut {
				last = &callError{code: tools.ErrorCodeTimeout, message: "tool request timed out"}
			} else {
				last = &callError{code: tools.ErrorCodeNetwork, message: "tool request failed"}
			}
			if attempt+1 < attempts {
				continue
			}
			return nil, 0, last
		}
		data, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
		status := response.StatusCode
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
		cancel()
		if readErr != nil {
			// The provider already answered 2xx; the request may have executed
			// and been charged. Never retry an ambiguous success.
			return nil, status, &callError{status: status, code: tools.ErrorCodeNetwork, message: "tool response could not be read"}
		}
		if status >= 200 && status <= 299 {
			return data, status, nil
		}
		switch {
		case status == http.StatusTooManyRequests:
			last = &callError{status: status, code: tools.ErrorCodeRateLimited, message: "tool provider is rate limiting requests"}
		case status >= 500:
			last = &callError{status: status, code: tools.ErrorCodeUpstream5xx, message: fmt.Sprintf("tool provider returned HTTP %d", status)}
		default:
			// A 4xx is the model's or the caller's fault; retrying cannot help.
			return nil, status, &callError{status: status, code: tools.ErrorCodeProvider4xx, message: fmt.Sprintf("tool provider returned HTTP %d", status)}
		}
		if attempt+1 < attempts {
			continue
		}
		return nil, status, last
	}
	if last == nil {
		last = &callError{code: tools.ErrorCodeProviderError, message: "tool request failed"}
	}
	return nil, last.status, last
}

// endpoint joins the configured base URL and the versioned tool path. A base URL
// that already ends in /v1 is not duplicated.
func (p *Provider) endpoint(path string) string {
	if strings.HasSuffix(p.baseURL, "/v1") && strings.HasPrefix(path, "/v1/") {
		return p.baseURL + strings.TrimPrefix(path, "/v1")
	}
	return p.baseURL + path
}

// failureResult renders a provider error as a tool_result the model can read.
func failureResult(tool string, callErr *callError) tools.Result {
	if callErr == nil {
		callErr = &callError{code: tools.ErrorCodeProviderError, message: "tool request failed"}
	}
	return tools.Result{
		Content:    tools.ErrorContent(tool, callErr.code, callErr.message),
		Billable:   false,
		HTTPStatus: callErr.status,
		ErrorCode:  callErr.code,
	}
}

// sleepContext waits for d unless ctx is cancelled.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
