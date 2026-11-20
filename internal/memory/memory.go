// Package memory implements the relay's causal-memory adapter.
//
// The adapter speaks the causal-memory MCP endpoint over Streamable HTTP
// JSON-RPC. It retrieves prior context with the search_memory tool and writes
// decisions or conversation snippets with record_decision / remember. Each
// organization is authorized with a short-lived token minted by the console API
// and cached per process.
//
// Every failure is fail-open by contract: the caller (the gateway) forwards the
// user request unchanged when a token mint, MCP initialize or tool call fails.
// Log records and errors returned by this package are content-free and never
// contain a token, prompt text, memory text or an upstream response body.
package memory

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// MCP protocol and client identity used by initialize.
const (
	ProtocolVersion = "2025-03-26"
	ClientName      = "relay-aggregator"
	ClientVersion   = "0.1.0"

	// Tool names exposed by the causal-memory MCP server.
	ToolSearchMemory   = "search_memory"
	ToolRecordDecision = "record_decision"
	ToolRemember       = "remember"

	// DetailLevel bounds the retrieved note. The causal-memory MCP tool uses
	// l0/l1/l2; l1 is a compact overview (~60 tokens per item).
	DetailLevel = "l1"

	// maxResponseBytes bounds one MCP or console response body.
	maxResponseBytes = 2 << 20

	// defaultMaxEntries bounds the per-org token cache.
	defaultMaxEntries = 1024

	// defaultInitializeTimeout bounds one initialize handshake when the caller
	// did not configure one.
	defaultInitializeTimeout = 10 * time.Second
)

// Stable, content-free error codes. They are safe to log but never include
// prompt text, memory text, an Authorization header or an upstream body.
const (
	ErrorCodeInvalidConfig     = "memory_config_invalid"
	ErrorCodeTokenUnavailable  = "memory_token_unavailable"
	ErrorCodeUnauthorized      = "memory_unauthorized"
	ErrorCodeMCPHTTPStatus     = "memory_mcp_http_status"
	ErrorCodeMCPRPC            = "memory_mcp_rpc_error"
	ErrorCodeMCPTool           = "memory_mcp_tool_error"
	ErrorCodeMCPResponse       = "memory_mcp_invalid_response"
	ErrorCodeResponseTooLarge  = "memory_response_too_large"
	ErrorCodeTransport         = "memory_transport_error"
	ErrorCodeMintHTTPStatus    = "memory_mint_http_status"
	ErrorCodeMintInvalid       = "memory_mint_invalid_response"
	ErrorCodeMissingServiceKey = "memory_service_secret_unavailable"
	ErrorCodeMissingOrg        = "memory_org_missing"
	ErrorCodeMissingQuery      = "memory_query_missing"
)

// Sentinel errors. Their messages never contain token or memory material.
var (
	ErrInvalidConfig       = errors.New("memory: invalid configuration")
	ErrTokenUnavailable    = errors.New("memory: organization token unavailable")
	ErrUnauthorized        = errors.New("memory: organization token rejected")
	ErrMCPUnavailable      = errors.New("memory: MCP endpoint unavailable")
	ErrMCPResponseInvalid  = errors.New("memory: MCP response is invalid")
	ErrToolFailed          = errors.New("memory: MCP tool call failed")
	ErrResponseTooLarge    = errors.New("memory: response exceeds size limit")
	ErrMissingServiceKey   = errors.New("memory: service secret is unavailable")
	ErrMissingOrganization = errors.New("memory: organization id is required")
	ErrMissingQuery        = errors.New("memory: retrieval query is empty")
)

// Error is the content-free adapter error. Code is a stable label safe for
// logs; HTTPStatus is the peer status when one was received. Err carries an
// underlying transport/context error only.
type Error struct {
	Op         string
	Code       string
	HTTPStatus int
	Err        error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	message := "memory"
	if e.Op != "" {
		message += ": " + e.Op
	}
	if e.Code != "" {
		message += ": " + e.Code
	}
	if e.HTTPStatus != 0 {
		message += fmt.Sprintf(" (HTTP %d)", e.HTTPStatus)
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *Error) Unwrap() error { return e.Err }

// Is lets callers match stable sentinel categories without parsing strings.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrTokenUnavailable:
		return e.Code == ErrorCodeTokenUnavailable || e.Code == ErrorCodeMintHTTPStatus || e.Code == ErrorCodeMissingServiceKey
	case ErrUnauthorized:
		return e.Code == ErrorCodeUnauthorized || e.Code == ErrorCodeMintHTTPStatus && e.HTTPStatus == 401
	case ErrMCPUnavailable:
		return e.Code == ErrorCodeMCPHTTPStatus || e.Code == ErrorCodeTransport
	case ErrToolFailed:
		return e.Code == ErrorCodeMCPTool
	case ErrMCPResponseInvalid:
		return e.Code == ErrorCodeMCPResponse
	case ErrResponseTooLarge:
		return e.Code == ErrorCodeResponseTooLarge
	}
	return false
}

func newError(op, code string, status int, err error) *Error {
	return &Error{Op: op, Code: code, HTTPStatus: status, Err: err}
}

// TokenSource resolves and invalidates the per-organization bearer token.
// Implementations must never log or expose the token.
type TokenSource interface {
	Token(ctx context.Context, orgID string) (string, error)
	// Invalidate drops token for orgID. It must only drop the entry when it
	// still matches token, so a concurrent refresh is not discarded.
	Invalidate(orgID, token string)
}

// TokenSourceFunc adapts a function to TokenSource. Invalidate is a no-op.
type TokenSourceFunc func(ctx context.Context, orgID string) (string, error)

// Token implements TokenSource.
func (f TokenSourceFunc) Token(ctx context.Context, orgID string) (string, error) {
	return f(ctx, orgID)
}

// Invalidate implements TokenSource.
func (TokenSourceFunc) Invalidate(string, string) {}

// StaticTokenSource returns one fixed token. It exists for tests and local
// adapters; production uses the minting cache.
type StaticTokenSource struct{ TokenValue string }

// Token implements TokenSource.
func (s StaticTokenSource) Token(context.Context, string) (string, error) {
	if strings.TrimSpace(s.TokenValue) == "" {
		return "", ErrTokenUnavailable
	}
	return s.TokenValue, nil
}

// Invalidate implements TokenSource.
func (StaticTokenSource) Invalidate(string, string) {}

// MintedToken is one console mint result. Token is secret and must never be
// logged or included in an error.
type MintedToken struct {
	Token     string
	TokenHash string
	OrgID     string
	MCPURL    string
}

// TokenMinter mints one short-lived per-org token.
type TokenMinter interface {
	Mint(ctx context.Context, orgID string) (MintedToken, error)
}

// SearchResult is the bounded search_memory result returned to the gateway.
// Count and Chars are content-free and safe to log.
type SearchResult struct {
	Text  string
	Count int64
	Chars int64
}

// Decision is the record_decision payload. Every field is prompt-derived
// content and must never be logged by this package.
// Namespace is the structured memory partition. It is chosen by the relay from
// the authenticated caller, never from text inside the memory body.
type Namespace struct {
	Scope     string
	Principal string
}

type Decision struct {
	Decision  string
	Outcome   string
	Relation  string
	TaskTag   string
	Context   string
	Namespace Namespace
}

// RememberInput is the remember payload. The tool expects raw conversation text,
// not a role/content array: it extracts facts and causal edges with its own LLM.
// Every field is prompt-derived content and must never be logged by this
// package.
type RememberInput struct {
	Messages  string
	Date      string
	Namespace Namespace
}

// validateBaseURL accepts https, or http only for a loopback host. It rejects
// userinfo, queries and fragments.
func validateBaseURL(field, raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: %s must not be empty", ErrInvalidConfig, field)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not a valid URL", ErrInvalidConfig, field)
	}
	if parsed.Scheme == "" || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("%w: %s must be an absolute URL with a host", ErrInvalidConfig, field)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: %s must not embed credentials", ErrInvalidConfig, field)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: %s must not carry a query or fragment", ErrInvalidConfig, field)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return nil, fmt.Errorf("%w: %s must use https unless the host is loopback", ErrInvalidConfig, field)
		}
	default:
		return nil, fmt.Errorf("%w: %s must use https", ErrInvalidConfig, field)
	}
	return parsed, nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
