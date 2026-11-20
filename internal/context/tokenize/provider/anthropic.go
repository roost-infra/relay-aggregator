package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// anthropicCountPath is the Anthropic token-count endpoint, relative to the
// configured origin.
const anthropicCountPath = "/v1/messages/count_tokens"

// NewAnthropicCounter returns a counter backed by Anthropic's
// POST /v1/messages/count_tokens.
//
// Trust defaults to false on purpose: the FYT/roost relay used for Claude in
// this deployment answers count_tokens with numbers that do not match upstream
// usage (measured: "hello world" -> 5 vs 32 actual input tokens; a long prompt
// -> 10,647 vs 5,792 actual). A counter that is not trusted returns
// ErrUntrusted from Count/CountBody without making an HTTP request, so the
// registry falls back to calibration. Pass WithTrust(true) only for an official
// endpoint whose counts have been verified against usage.input_tokens.
//
// Configuration is read from options first, then from ANTHROPIC_BASE_URL,
// ANTHROPIC_API_KEY and ANTHROPIC_VERSION. Reading happens once, at
// construction; the result is never logged. A missing API key makes the
// closure return ErrProvider when called (and Count still returns ErrUntrusted
// while Trust is false).
//
// The returned counter is safe for concurrent use.
func NewAnthropicCounter(opts ...Option) *Counter {
	o := applyOptions(options{
		baseURL:          envOr("ANTHROPIC_BASE_URL", DefaultAnthropicBaseURL),
		apiKey:           envFirst("ANTHROPIC_API_KEY"),
		httpClient:       defaultHTTPClient(),
		timeout:          defaultTimeout,
		trust:            false,
		anthropicVersion: envOr("ANTHROPIC_VERSION", DefaultAnthropicVersion),
	}, opts)
	if o.baseURL == "" {
		o.baseURL = envOr("ANTHROPIC_BASE_URL", DefaultAnthropicBaseURL)
	}
	if o.apiKey == "" {
		o.apiKey = envFirst("ANTHROPIC_API_KEY")
	}
	if o.anthropicVersion == "" {
		o.anthropicVersion = DefaultAnthropicVersion
	}

	base, baseErr := normalizeBase(o.baseURL, "v1")
	endpoint := base + anthropicCountPath

	c := &Counter{
		Name:       "anthropic",
		Source:     tokenize.SourceProvider,
		Confidence: tokenize.ConfidenceLow,
		Trust:      o.trust,
		encodeText: encodeAnthropicText,
	}
	c.Fn = func(ctx context.Context, model string, body []byte) (int64, error) {
		if baseErr != nil {
			return 0, fmt.Errorf("%w: anthropic: %v", ErrProvider, baseErr)
		}
		if o.apiKey == "" {
			return 0, fmt.Errorf("%w: anthropic api key is not configured", ErrProvider)
		}
		header := make(http.Header, 3)
		header.Set("content-type", "application/json")
		header.Set("x-api-key", o.apiKey)
		header.Set("anthropic-version", o.anthropicVersion)
		status, data, err := postJSON(ctx, o.httpClient, o.timeout, endpoint, header, body, o.apiKey)
		if err != nil {
			return 0, fmt.Errorf("%w: anthropic: %v", ErrProvider, err)
		}
		if status < http.StatusOK || status > 299 {
			return 0, statusError("anthropic", status, data, o.apiKey)
		}
		return parseAnthropicCount(data)
	}
	return c
}

// anthropicCountMessage is the string-content form of one messages[] entry.
type anthropicCountMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// anthropicCountBody is the minimal count_tokens request shape.
type anthropicCountBody struct {
	Model    string                  `json:"model"`
	Messages []anthropicCountMessage `json:"messages"`
}

// encodeAnthropicText builds the smallest valid Anthropic count_tokens body for
// one user message. CountBody is preferred for real requests because it carries
// system/tools/images that this builder intentionally omits.
func encodeAnthropicText(model, text string) ([]byte, error) {
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("model is required")
	}
	return json.Marshal(anthropicCountBody{
		Model:    model,
		Messages: []anthropicCountMessage{{Role: "user", Content: text}},
	})
}

// parseAnthropicCount extracts and validates {"input_tokens": N}.
func parseAnthropicCount(data []byte) (int64, error) {
	var response struct {
		InputTokens *int64 `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return 0, fmt.Errorf("%w: anthropic response is not valid JSON: %v", ErrProvider, err)
	}
	if response.InputTokens == nil {
		return 0, fmt.Errorf("%w: anthropic response has no input_tokens", ErrProvider)
	}
	return validateCount(*response.InputTokens, "input_tokens")
}
