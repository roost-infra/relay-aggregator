package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// geminiCountPrefix is the Gemini countTokens path prefix, relative to the
// configured origin (which may or may not include /v1beta).
const geminiCountPrefix = "/v1beta/models/"

// NewGeminiCounter returns a counter backed by Gemini's
// POST /v1beta/models/{model}:countTokens. Gemini is optional: construct this
// counter only when GEMINI_API_KEY (or GOOGLE_API_KEY) and a base URL are
// configured. CountBody expects a Gemini-native body with a "contents" array.
//
// Unlike Anthropic, Gemini's countTokens is trusted by default because it is a
// real provider endpoint and the relay has no evidence of it being proxied by a
// lossy compatibility layer. Pass WithTrust(false) to use it only as a
// cross-check.
//
// Configuration is read from options first, then from GEMINI_BASE_URL,
// GEMINI_API_KEY/GOOGLE_API_KEY. By default the key travels in the
// x-goog-api-key header; WithGeminiKeyInQuery(true) uses ?key= for proxies that
// require it. The key is redacted from every returned error.
//
// The returned counter is safe for concurrent use.
func NewGeminiCounter(opts ...Option) *Counter {
	o := applyOptions(options{
		baseURL:    envOr("GEMINI_BASE_URL", DefaultGeminiBaseURL),
		apiKey:     envFirst("GEMINI_API_KEY", "GOOGLE_API_KEY"),
		httpClient: defaultHTTPClient(),
		timeout:    defaultTimeout,
		trust:      true,
	}, opts)
	if o.baseURL == "" {
		o.baseURL = envOr("GEMINI_BASE_URL", DefaultGeminiBaseURL)
	}
	if o.apiKey == "" {
		o.apiKey = envFirst("GEMINI_API_KEY", "GOOGLE_API_KEY")
	}

	base, baseErr := normalizeBase(o.baseURL, "v1beta")

	c := &Counter{
		Name:       "gemini",
		Source:     tokenize.SourceProvider,
		Confidence: tokenize.ConfidenceMedium,
		Trust:      o.trust,
		encodeText: encodeGeminiText,
	}
	c.Fn = func(ctx context.Context, model string, body []byte) (int64, error) {
		if baseErr != nil {
			return 0, fmt.Errorf("%w: gemini: %v", ErrProvider, baseErr)
		}
		if o.apiKey == "" {
			return 0, fmt.Errorf("%w: gemini api key is not configured", ErrProvider)
		}
		endpoint := base + geminiCountPrefix + escapeGeminiModel(model) + ":countTokens"

		header := make(http.Header, 2)
		header.Set("content-type", "application/json")
		if o.geminiKeyInQuery {
			u, err := url.Parse(endpoint)
			if err != nil {
				return 0, fmt.Errorf("%w: gemini: build endpoint", ErrProvider)
			}
			query := u.Query()
			query.Set("key", o.apiKey)
			u.RawQuery = query.Encode()
			endpoint = u.String()
		} else {
			header.Set("x-goog-api-key", o.apiKey)
		}

		status, data, err := postJSON(ctx, o.httpClient, o.timeout, endpoint, header, body, o.apiKey)
		if err != nil {
			return 0, fmt.Errorf("%w: gemini: %v", ErrProvider, err)
		}
		if status < http.StatusOK || status > 299 {
			return 0, statusError("gemini", status, data, o.apiKey)
		}
		return parseGeminiCount(data)
	}
	return c
}

// geminiPart is one parts[] entry of a Gemini content.
type geminiPart struct {
	Text string `json:"text"`
}

// geminiContent is one contents[] entry of a Gemini countTokens request.
type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

// geminiCountBody is the minimal countTokens request shape.
type geminiCountBody struct {
	Contents []geminiContent `json:"contents"`
}

// encodeGeminiText builds a minimal countTokens body for one user text part.
func encodeGeminiText(model, text string) ([]byte, error) {
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("model is required")
	}
	return json.Marshal(geminiCountBody{
		Contents: []geminiContent{{Role: "user", Parts: []geminiPart{{Text: text}}}},
	})
}

// escapeGeminiModel converts a model id into URL path segments. A leading
// "models/" is stripped so callers can pass either form; any remaining slashes
// are preserved as path separators while each segment is escaped.
func escapeGeminiModel(model string) string {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	parts := strings.Split(model, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// parseGeminiCount extracts and validates {"totalTokens": N}.
func parseGeminiCount(data []byte) (int64, error) {
	var response struct {
		TotalTokens *int64 `json:"totalTokens"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return 0, fmt.Errorf("%w: gemini response is not valid JSON: %v", ErrProvider, err)
	}
	if response.TotalTokens == nil {
		return 0, fmt.Errorf("%w: gemini response has no totalTokens", ErrProvider)
	}
	return validateCount(*response.TotalTokens, "totalTokens")
}
