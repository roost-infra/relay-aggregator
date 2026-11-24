package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// relayRequest is the protocol-neutral view of a downstream request. The full
// body is forwarded upstream unchanged; only these fields are inspected.
type relayRequest struct {
	protocol            upstream.Protocol
	model               string
	stream              bool
	maxTokens           *int64
	maxCompletionTokens *int64
	inputEstimate       int64
	// memoryPrincipal is the authenticated user, or a key fingerprint when the
	// platform has not bound a user. It is never a raw API key.
	memoryPrincipal  string
	skipLegacyMemory bool
	personalMemory   *billing.PersonalMemoryCall
	// sessionID is the resolved analytics session (explicit/standard carrier,
	// or the anonymous prefix fallback). It drives only the cache_control
	// canary bucket; identity precedence is untouched.
	sessionID string
	// cacheKey is the cache_prefix_key of the body about to be routed. It is
	// used for upstream cache affinity (and refreshed per actual attempt).
	cacheKey string
}

// requestedOutputCap returns the client-requested output limit, or zero when
// the request did not carry one.
func (r *relayRequest) requestedOutputCap() int64 {
	if r.maxTokens != nil {
		return *r.maxTokens
	}
	if r.maxCompletionTokens != nil {
		return *r.maxCompletionTokens
	}
	return 0
}

// anthropicMessagesRequest is the subset of POST /v1/messages the relay
// inspects. Content may be a string or a block array; RawMessage covers both
// and lets the original bytes pass through untouched.
type anthropicMessagesRequest struct {
	Model     string             `json:"model"`
	MaxTokens *int64             `json:"max_tokens"`
	Stream    bool               `json:"stream"`
	Messages  []anthropicMessage `json:"messages"`
	System    json.RawMessage    `json:"system"`
	Tools     json.RawMessage    `json:"tools"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// responsesRequest is the subset of POST /v1/responses the relay inspects.
// Input may be a string or an array; RawMessage covers both.
type responsesRequest struct {
	Model           string          `json:"model"`
	Input           json.RawMessage `json:"input"`
	MaxOutputTokens *int64          `json:"max_output_tokens"`
	Stream          bool            `json:"stream"`
}

// parseDownstreamRequest parses raw according to protocol and returns the
// protocol-neutral view plus the exact body to forward. Only chat needs body
// rewriting (the stream_options default); native passthrough forwards raw
// unchanged.
func parseDownstreamRequest(protocol upstream.Protocol, raw []byte, cfg *config.Config) (*relayRequest, []byte, *apiError) {
	switch protocol {
	case upstream.ProtocolMessages:
		req, apiErr := parseAnthropicMessagesRequest(raw)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		return &relayRequest{
			protocol:      protocol,
			model:         req.Model,
			stream:        req.Stream,
			maxTokens:     req.MaxTokens,
			inputEstimate: estimateAnthropicInputTokens(req),
		}, raw, nil

	case upstream.ProtocolResponses:
		req, apiErr := parseResponsesRequest(raw)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		return &relayRequest{
			protocol:      protocol,
			model:         req.Model,
			stream:        req.Stream,
			maxTokens:     req.MaxOutputTokens,
			inputEstimate: estimateResponsesInputTokens(req),
		}, raw, nil

	default:
		req, apiErr := parseChatRequest(raw)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		body := raw
		if cfg != nil {
			body, apiErr = prepareUpstreamBody(raw, req, cfg.Stream.EnforceIncludeUsage)
			if apiErr != nil {
				return nil, nil, apiErr
			}
		}
		return &relayRequest{
			protocol:            protocol,
			model:               req.Model,
			stream:              req.Stream,
			maxTokens:           req.MaxTokens,
			maxCompletionTokens: req.MaxCompletionTokens,
			inputEstimate:       estimateInputTokens(req),
		}, body, nil
	}
}

// parseAnthropicMessagesRequest parses and sanity checks POST /v1/messages.
func parseAnthropicMessagesRequest(body []byte) (*anthropicMessagesRequest, *apiError) {
	var req anthropicMessagesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "request body is not valid JSON"}
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "model is required"}
	}
	if len(req.Messages) == 0 {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "messages is required"}
	}
	return &req, nil
}

// parseResponsesRequest parses and sanity checks POST /v1/responses.
func parseResponsesRequest(body []byte) (*responsesRequest, *apiError) {
	var req responsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "request body is not valid JSON"}
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "model is required"}
	}
	if !responsesInputPresent(req.Input) {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "input is required"}
	}
	return &req, nil
}

// responsesInputPresent reports whether input is a non-empty string or array.
func responsesInputPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return false
		}
		return strings.TrimSpace(text) != ""
	case '[':
		return !bytes.Equal(trimmed, []byte("[]"))
	default:
		return true
	}
}

// estimateAnthropicInputTokens mirrors the chat estimator: three tokens of
// request overhead, four tokens per message and four bytes per token over the
// message content, system prompt and tool definitions. It is only used for the
// reservation and for the local count_tokens endpoint; provider usage remains
// the source of truth for charging.
func estimateAnthropicInputTokens(req *anthropicMessagesRequest) int64 {
	total := int64(3)
	for _, m := range req.Messages {
		total += 4
		total += (int64(len(m.Content)) + 3) / 4
	}
	total += blockTokens(req.System)
	total += blockTokens(req.Tools)
	return total
}

// estimateResponsesInputTokens applies the same heuristic to the Responses
// input field.
func estimateResponsesInputTokens(req *responsesRequest) int64 {
	total := int64(3)
	if len(bytes.TrimSpace(req.Input)) > 0 {
		total += 4
		total += (int64(len(req.Input)) + 3) / 4
	}
	return total
}

// blockTokens estimates a JSON block (system prompt, tools) at four bytes per
// token, ignoring an absent or explicit null value.
func blockTokens(raw json.RawMessage) int64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	return (int64(len(trimmed)) + 3) / 4
}

// downstreamAPIKey extracts the relay API key from either the Anthropic
// x-api-key header or an OpenAI-style Authorization: Bearer header. An
// Authorization header takes precedence when both are present.
func downstreamAPIKey(header http.Header) (string, *apiError) {
	if auth := strings.TrimSpace(header.Get("Authorization")); auth != "" {
		return bearerToken(auth)
	}
	if key := strings.TrimSpace(header.Get("x-api-key")); key != "" {
		return key, nil
	}
	return "", &apiError{
		status:  http.StatusUnauthorized,
		code:    CodeUnauthorized,
		message: "missing Authorization header or x-api-key",
	}
}

// protocolForwardHeaders returns the downstream protocol headers that must be
// forwarded upstream verbatim. Only Anthropic clients send them.
func protocolForwardHeaders(protocol upstream.Protocol, header http.Header) http.Header {
	if protocol != upstream.ProtocolMessages {
		return nil
	}
	forward := make(http.Header, 2)
	for _, name := range []string{"anthropic-version", "anthropic-beta"} {
		if values := header.Values(name); len(values) > 0 {
			for _, value := range values {
				forward.Add(name, value)
			}
		}
	}
	return forward
}
