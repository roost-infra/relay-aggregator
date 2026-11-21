package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// ClientConfig is the resolved MCP client configuration.
type ClientConfig struct {
	// MCPURL is the Streamable HTTP JSON-RPC endpoint.
	MCPURL string
	// ClientName and ClientVersion identify the relay in initialize.
	ClientName    string
	ClientVersion string
	// InitializeTimeout bounds the one-per-process initialize handshake.
	InitializeTimeout time.Duration
	// RetrieveTimeout and WriteTimeout bound one tool call.
	RetrieveTimeout time.Duration
	WriteTimeout    time.Duration
	// Limit and MaxTokens are search_memory arguments.
	Limit     int
	MaxTokens int
	// DetailLevel is optional (default summary).
	DetailLevel string
}

// Client is a causal-memory MCP JSON-RPC client. It initializes once per
// process (guarded by initMu) and is safe for concurrent use after that.
type Client struct {
	endpoint      string
	clientName    string
	clientVersion string
	initTimeout   time.Duration
	retrieveTO    time.Duration
	writeTO       time.Duration
	limit         int
	maxTokens     int
	detailLevel   string

	httpClient *http.Client
	tokens     TokenSource
	nextID     atomic.Int64

	initMu      sync.Mutex
	initialized bool
}

// ClientOption customizes the client. It is intended for tests and the
// composition root.
type ClientOption func(*Client) error

// WithHTTPClient replaces the HTTP client.
const unauthorizedAttempts = 3

// waitRetry backs off after a 401 so a freshly minted token has time to reach
// the causal gateway's token map. The push path normally makes this instant;
// the periodic sync remains the fallback.
func waitRetry(ctx context.Context, attempt int) error {
	delay := time.Duration(300*(1<<attempt)) * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func WithHTTPClient(client *http.Client) ClientOption {
	return func(c *Client) error {
		if client == nil {
			return fmt.Errorf("%w: nil HTTP client", ErrInvalidConfig)
		}
		c.httpClient = client
		return nil
	}
}

// WithTokenSource attaches the per-org token source. It is required before
// Search/RecordDecision/Remember can succeed.
func WithTokenSource(tokens TokenSource) ClientOption {
	return func(c *Client) error {
		if tokens == nil {
			return fmt.Errorf("%w: nil token source", ErrInvalidConfig)
		}
		c.tokens = tokens
		return nil
	}
}

// NewClient validates cfg and builds an MCP client.
func NewClient(cfg ClientConfig, opts ...ClientOption) (*Client, error) {
	parsed, err := validateBaseURL("memory.mcp_url", cfg.MCPURL)
	if err != nil {
		return nil, err
	}
	clientName := strings.TrimSpace(cfg.ClientName)
	if clientName == "" {
		clientName = ClientName
	}
	clientVersion := strings.TrimSpace(cfg.ClientVersion)
	if clientVersion == "" {
		clientVersion = ClientVersion
	}
	initTimeout := cfg.InitializeTimeout
	if initTimeout <= 0 {
		initTimeout = defaultInitializeTimeout
	}
	if initTimeout > 30*time.Second {
		return nil, fmt.Errorf("%w: initialize_timeout must be <= 30s", ErrInvalidConfig)
	}
	retrieveTO := cfg.RetrieveTimeout
	if retrieveTO <= 0 {
		retrieveTO = 3 * time.Second
	}
	writeTO := cfg.WriteTimeout
	if writeTO <= 0 {
		writeTO = 5 * time.Second
	}
	if retrieveTO > 30*time.Second || writeTO > 30*time.Second {
		return nil, fmt.Errorf("%w: tool timeouts must be <= 30s", ErrInvalidConfig)
	}
	limit := cfg.Limit
	if limit <= 0 {
		limit = 5
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 512
	}
	detail := strings.TrimSpace(cfg.DetailLevel)
	if detail == "" {
		detail = DetailLevel
	}
	c := &Client{
		endpoint:      parsed.String(),
		clientName:    clientName,
		clientVersion: clientVersion,
		initTimeout:   initTimeout,
		retrieveTO:    retrieveTO,
		writeTO:       writeTO,
		limit:         limit,
		maxTokens:     maxTokens,
		detailLevel:   detail,
		httpClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(c); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// endpointURL returns the MCP endpoint (no secret).
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.endpoint
}

// Search calls search_memory. The returned text is bounded by the server's
// max_tokens argument and is safe to inject, but it is untrusted content.
func (c *Client) Search(ctx context.Context, orgID, query string) (SearchResult, error) {
	return c.SearchScoped(ctx, orgID, query, Namespace{})
}

// SearchScoped calls search_memory inside one structured namespace. The
// namespace is a sibling of the query, not a string the model can put in the
// query to change who the result belongs to.
func (c *Client) SearchScoped(ctx context.Context, orgID, query string, namespace Namespace) (SearchResult, error) {
	if c == nil {
		return SearchResult{}, ErrMCPUnavailable
	}
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return SearchResult{}, ErrMissingOrganization
	}
	query = strings.TrimSpace(boundedText(query, 4000))
	if query == "" {
		return SearchResult{}, ErrMissingQuery
	}
	if err := c.ensureInitialized(ctx, orgID); err != nil {
		return SearchResult{}, err
	}
	arguments := map[string]any{
		"query":        query,
		"limit":        c.limit,
		"max_tokens":   c.maxTokens,
		"detail_level": c.detailLevel,
	}
	if ns := namespaceArgument(namespace); ns != nil {
		arguments["namespace"] = ns
	}
	raw, err := c.callTool(ctx, orgID, ToolSearchMemory, arguments, c.retrieveTO)
	if err != nil {
		return SearchResult{}, err
	}
	return decodeSearchResult(raw)
}

// RecordDecision calls record_decision. Every field is prompt-derived content
// and must never be logged by this package.
func (c *Client) RecordDecision(ctx context.Context, orgID string, d Decision) error {
	if c == nil {
		return ErrMCPUnavailable
	}
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return ErrMissingOrganization
	}
	if err := c.ensureInitialized(ctx, orgID); err != nil {
		return err
	}
	arguments := map[string]any{
		"decision": boundedText(d.Decision, 1000+scopeEnvelopeOverhead),
		"outcome":  boundedText(d.Outcome, 1000),
		"relation": boundedText(d.Relation, 128),
		"task_tag": boundedText(d.TaskTag, 128),
	}
	if ns := namespaceArgument(d.Namespace); ns != nil {
		arguments["namespace"] = ns
	}
	if contextText := boundedText(d.Context, 1000); contextText != "" {
		arguments["context"] = contextText
	}
	_, err := c.callTool(ctx, orgID, ToolRecordDecision, arguments, c.writeTO)
	return err
}

// Remember calls remember with bounded conversation text.
func namespaceArgument(namespace Namespace) map[string]any {
	if strings.TrimSpace(namespace.Scope) == "" {
		return nil
	}
	return map[string]any{
		"scope":     namespace.Scope,
		"principal": namespace.Principal,
	}
}

func (c *Client) Remember(ctx context.Context, orgID string, input RememberInput) error {
	if c == nil {
		return ErrMCPUnavailable
	}
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return ErrMissingOrganization
	}
	conversation := input.Messages
	if !strings.Contains(conversation, scopeMarkerLead) {
		conversation = strings.TrimSpace(conversation)
	}
	conversation = boundedText(conversation, 16000+scopeEnvelopeOverhead)
	if conversation == "" {
		return fmt.Errorf("%w: remember messages are empty", ErrInvalidConfig)
	}
	if err := c.ensureInitialized(ctx, orgID); err != nil {
		return err
	}
	arguments := map[string]any{"messages": conversation}
	if ns := namespaceArgument(input.Namespace); ns != nil {
		arguments["namespace"] = ns
	}
	if date := strings.TrimSpace(input.Date); date != "" {
		arguments["date"] = boundedText(date, 32)
	}
	_, err := c.callTool(ctx, orgID, ToolRemember, arguments, c.writeTO)
	return err
}

// ensureInitialized performs the MCP initialize handshake exactly once after a
// success. A failed handshake leaves the flag false so a later request retries
// (the gateway treats every failure as fail-open).
func (c *Client) ensureInitialized(ctx context.Context, orgID string) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.initialized {
		return nil
	}
	if c.tokens == nil {
		return newError("initialize", ErrorCodeTokenUnavailable, 0, ErrTokenUnavailable)
	}

	initCtx, cancel := context.WithTimeout(ctx, c.initTimeout)
	defer cancel()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID.Add(1),
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    c.clientName,
				"version": c.clientVersion,
			},
		},
	}

	var status int
	var body []byte
	var err error
	lastToken := ""
	for attempt := 0; attempt < unauthorizedAttempts; attempt++ {
		token, tokenErr := c.tokens.Token(initCtx, orgID)
		if tokenErr != nil {
			return tokenErr
		}
		lastToken = token
		status, body, err = c.post(initCtx, token, payload)
		if err != nil {
			return err
		}
		if status != http.StatusUnauthorized {
			break
		}
		c.tokens.Invalidate(orgID, token)
		if attempt+1 < unauthorizedAttempts {
			if err := waitRetry(initCtx, attempt); err != nil {
				return err
			}
		}
	}
	if status < 200 || status > 299 {
		code := ErrorCodeMCPHTTPStatus
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			code = ErrorCodeUnauthorized
		}
		return newError("initialize", code, status, nil)
	}
	response, err := decodeRPCBody(body)
	if err != nil {
		return newError("initialize", ErrorCodeMCPResponse, status, nil)
	}
	if response.Error != nil {
		return newError("initialize", ErrorCodeMCPRPC, status, nil)
	}
	if len(response.Result) == 0 {
		return newError("initialize", ErrorCodeMCPResponse, status, nil)
	}
	c.initialized = true
	// Streamable HTTP requires an initialized notification after a successful
	// handshake. It is best-effort: a server that does not need it, or rejects
	// it, must not disable memory retrieval.
	c.notifyInitialized(ctx, lastToken)
	return nil
}

func (c *Client) notifyInitialized(ctx context.Context, token string) {
	notifyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}
	_, _, _ = c.post(notifyCtx, token, payload)
}

// callTool sends one tools/call JSON-RPC request. A 401 invalidates the cached
// token and retries exactly once with a freshly minted token.
func (c *Client) callTool(ctx context.Context, orgID, name string, arguments any, timeout time.Duration) (json.RawMessage, error) {
	if c.tokens == nil {
		return nil, newError("tools/call", ErrorCodeTokenUnavailable, 0, ErrTokenUnavailable)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body []byte
	var status int
	var err error
	for attempt := 0; attempt < unauthorizedAttempts; attempt++ {
		token, tokenErr := c.tokens.Token(callCtx, orgID)
		if tokenErr != nil {
			return nil, tokenErr
		}
		body, status, err = c.toolCall(callCtx, token, name, arguments)
		if err != nil {
			return nil, err
		}
		if status != http.StatusUnauthorized {
			break
		}
		c.tokens.Invalidate(orgID, token)
		if attempt+1 < unauthorizedAttempts {
			if err := waitRetry(callCtx, attempt); err != nil {
				return nil, err
			}
		}
	}
	if status < 200 || status > 299 {
		code := ErrorCodeMCPHTTPStatus
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			code = ErrorCodeUnauthorized
		}
		return nil, newError("tools/call", code, status, nil)
	}
	response, err := decodeRPCBody(body)
	if err != nil {
		return nil, newError("tools/call", ErrorCodeMCPResponse, status, nil)
	}
	if response.Error != nil {
		return nil, newError("tools/call", ErrorCodeMCPRPC, status, nil)
	}
	if len(response.Result) == 0 {
		return nil, newError("tools/call", ErrorCodeMCPResponse, status, nil)
	}
	var toolResult struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(response.Result, &toolResult); err == nil && toolResult.IsError {
		return nil, newError("tools/call", ErrorCodeMCPTool, status, nil)
	}
	return response.Result, nil
}

// toolCall performs the HTTP exchange and returns the raw response body. It does
// not interpret the JSON-RPC envelope.
func (c *Client) toolCall(ctx context.Context, token, name string, arguments any) ([]byte, int, error) {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID.Add(1),
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": arguments,
		},
	}
	status, body, err := c.post(ctx, token, payload)
	if err != nil {
		return nil, 0, err
	}
	return body, status, nil
}

// post sends one JSON-RPC message with the bearer token. The body is bounded
// and never included in an error.
func (c *Client) post(ctx context.Context, token string, payload any) (int, []byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, newError("post", ErrorCodeMCPResponse, 0, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(encoded))
	if err != nil {
		return 0, nil, newError("post", ErrorCodeMCPHTTPStatus, 0, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return 0, nil, newError("post", ErrorCodeTransport, 0, err)
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if readErr != nil {
		return response.StatusCode, nil, newError("post", ErrorCodeTransport, response.StatusCode, readErr)
	}
	if len(data) > maxResponseBytes {
		return response.StatusCode, nil, newError("post", ErrorCodeResponseTooLarge, response.StatusCode, ErrResponseTooLarge)
	}
	return response.StatusCode, data, nil
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code int `json:"code"`
}

// decodeRPCBody accepts a plain JSON response and the SSE framing some
// Streamable HTTP servers use. Only the JSON-RPC envelope is inspected; the
// server's error message is intentionally not retained.
func decodeRPCBody(body []byte) (*rpcResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, ErrMCPResponseInvalid
	}
	if trimmed[0] == '{' {
		var response rpcResponse
		if err := json.Unmarshal(trimmed, &response); err != nil {
			return nil, ErrMCPResponseInvalid
		}
		return &response, nil
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var response rpcResponse
		if err := json.Unmarshal(payload, &response); err != nil {
			continue
		}
		if len(response.Result) > 0 || response.Error != nil {
			return &response, nil
		}
	}
	return nil, ErrMCPResponseInvalid
}

// decodeSearchResult extracts the text and a content-free item count from a
// search_memory tool result. The count is a best-effort, stable heuristic: a
// structured count/total wins, then a results/memories/items array length, then
// the number of content blocks, then one non-empty text.
func decodeSearchResult(raw json.RawMessage) (SearchResult, error) {
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		// A plain string result is still useful text.
		var text string
		if stringErr := json.Unmarshal(raw, &text); stringErr == nil {
			text = boundSearchText(text)
			return SearchResult{Text: text, Count: boolCount(text != ""), Chars: int64(len(text))}, nil
		}
		return SearchResult{}, newError("search", ErrorCodeMCPResponse, 0, nil)
	}
	parts := make([]string, 0, len(result.Content))
	for _, block := range result.Content {
		if strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if strings.TrimSpace(text) == "" && len(result.StructuredContent) > 0 {
		text = string(result.StructuredContent)
	}
	text = boundSearchText(text)
	count := searchResultCount(result.StructuredContent, len(result.Content), text != "")
	return SearchResult{Text: text, Count: count, Chars: int64(len(text))}, nil
}

func searchResultCount(structured json.RawMessage, contentBlocks int, hasText bool) int64 {
	if len(structured) > 0 {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(structured, &object); err == nil {
			for _, key := range []string{"count", "total", "total_count"} {
				if raw, ok := object[key]; ok {
					var count float64
					if err := json.Unmarshal(raw, &count); err == nil && count >= 0 {
						return int64(count)
					}
				}
			}
			for _, key := range []string{"results", "memories", "items", "matches"} {
				if raw, ok := object[key]; ok {
					var items []json.RawMessage
					if err := json.Unmarshal(raw, &items); err == nil {
						return int64(len(items))
					}
				}
			}
		}
	}
	if contentBlocks > 0 {
		return int64(contentBlocks)
	}
	return boolCount(hasText)
}

func boolCount(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func boundSearchText(text string) string {
	if strings.Contains(text, scopeMarkerLead) {
		return boundedText(text, 16000+scopeEnvelopeOverhead)
	}
	return boundedText(strings.TrimSpace(text), 16000)
}

// boundedText truncates text to at most max bytes on a UTF-8 boundary.
func boundedText(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}
