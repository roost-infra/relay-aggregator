package deepseek

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/url"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

// fetchEnvelope is the tolerant view of the DeepSeek fetch response. Some
// deployments wrap the payload in data, so both shapes are accepted.
type fetchEnvelope struct {
	Title   string         `json:"title"`
	Content string         `json:"content"`
	Text    string         `json:"text"`
	URL     string         `json:"url"`
	Data    *fetchEnvelope `json:"data"`
}

func (p *Provider) fetch(ctx context.Context, call tools.Call) (tools.Result, error) {
	var input struct {
		URL string `json:"url"`
	}
	if err := decodeInput(call.Input, &input); err != nil {
		return tools.Result{Content: tools.ErrorContent("fetch", tools.ErrorCodeInvalidArguments, "fetch arguments must be a JSON object with a url"), ErrorCode: tools.ErrorCodeInvalidArguments}, nil
	}
	rawURL := strings.TrimSpace(input.URL)
	if err := validateFetchURL(rawURL); err != nil {
		return tools.Result{Content: tools.ErrorContent("fetch", tools.ErrorCodeInvalidArguments, err.Error()), ErrorCode: tools.ErrorCodeInvalidArguments}, nil
	}
	payload := map[string]any{"url": rawURL}
	data, status, callErr := p.post(ctx, "/v1/tools/fetch", payload)
	if callErr != nil {
		return failureResult("fetch", callErr), nil
	}
	var envelope fetchEnvelope
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return tools.Result{
			Content:    tools.ErrorContent("fetch", tools.ErrorCodeInvalidResponse, "tool provider returned an invalid fetch response"),
			HTTPStatus: status,
			ErrorCode:  tools.ErrorCodeInvalidResponse,
		}, nil
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return tools.Result{
			Content:    tools.ErrorContent("fetch", tools.ErrorCodeInvalidResponse, "tool provider returned an invalid fetch response"),
			HTTPStatus: status,
			ErrorCode:  tools.ErrorCodeInvalidResponse,
		}, nil
	}
	title := firstNonEmpty(envelope.Title)
	content := firstNonEmpty(envelope.Content, envelope.Text)
	if content == "" && envelope.Data != nil {
		title = firstNonEmpty(title, envelope.Data.Title)
		content = firstNonEmpty(envelope.Data.Content, envelope.Data.Text)
	}
	if content == "" {
		return tools.Result{
			Content:    tools.ErrorContent("fetch", tools.ErrorCodeEmptyContent, "the page had no extractable content"),
			HTTPStatus: status,
			ErrorCode:  tools.ErrorCodeEmptyContent,
		}, nil
	}
	result := map[string]any{
		"ok":      true,
		"tool":    "fetch",
		"url":     rawURL,
		"content": tools.TruncateText(content, fetchContentLimit),
	}
	if title != "" {
		result["title"] = tools.TruncateText(title, 2048)
	}
	encoded, err := tools.MarshalResult(result)
	if err != nil {
		return tools.Result{Content: tools.ErrorContent("fetch", tools.ErrorCodeProviderError, "tool result could not be encoded"), ErrorCode: tools.ErrorCodeProviderError}, nil
	}
	return tools.Result{
		Content:    encoded,
		Usage:      tools.Usage{Calls: 1},
		Billable:   true,
		HTTPStatus: status,
	}, nil
}

// validateFetchURL allows only absolute public http(s) URLs. The DeepSeek
// service also applies its own fetch policy, but rejecting obvious internal
// targets here keeps a misconfigured model from using the relay as an SSRF
// proxy.
func validateFetchURL(raw string) error {
	if raw == "" {
		return errInvalidURL("url is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return errInvalidURL("url is not a valid absolute URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errInvalidURL("url must use http or https")
	}
	host := parsed.Hostname()
	if host == "" {
		return errInvalidURL("url must include a host")
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return errInvalidURL("url must point at a public host")
	}
	if ip := net.ParseIP(lower); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return errInvalidURL("url must point at a public host")
		}
	}
	return nil
}

func errInvalidURL(message string) error { return &invalidURLError{message: message} }

type invalidURLError struct{ message string }

func (e *invalidURLError) Error() string { return e.message }
