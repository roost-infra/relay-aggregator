// Package tools implements the relay-owned ("Roost") tool surface.
//
// A Provider advertises one or more function tools to the upstream model and
// executes a complete tool call with the platform's own credential. The
// gateway hides the resulting tool_use/tool_result exchange from the client and
// only forwards the model's final answer.
//
// Phase 1 deliberately does not bill tool calls: providers report a
// content-free Usage and the gateway records it in logs. Billing line items are
// a later phase.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// Unit is the metering unit of one provider's usage. Only calls are produced in
// Phase 1; the other units exist so the billing phase can add OCR/ASR/TTS
// without changing the surface.
type Unit string

const (
	UnitCall      Unit = "call"
	UnitPage      Unit = "page"
	UnitSecond    Unit = "second"
	UnitCharacter Unit = "character"
)

// Usage is the content-free metering of one executed tool call. Calls is the
// number of provider calls (always 1 for search/fetch); Pages, Seconds and
// Characters are reserved for the later media tools.
type Usage struct {
	Calls      int64 `json:"calls"`
	Pages      int64 `json:"pages"`
	Seconds    int64 `json:"seconds"`
	Characters int64 `json:"characters"`
}

// Add accumulates other into u.
func (u *Usage) Add(other Usage) {
	if u == nil {
		return
	}
	u.Calls += other.Calls
	u.Pages += other.Pages
	u.Seconds += other.Seconds
	u.Characters += other.Characters
}

// Empty reports whether no unit was metered.
func (u Usage) Empty() bool {
	return u.Calls == 0 && u.Pages == 0 && u.Seconds == 0 && u.Characters == 0
}

// Call is one complete tool call extracted from an upstream response. Input is
// the raw argument object the model produced; providers validate it.
type Call struct {
	ID        string
	Name      string
	Input     json.RawMessage
	Model     string
	OrgID     string
	UserID    string
	RequestID string
}

// Result is the outcome of one tool call.
//
// Content is always safe to hand to the model: a compact JSON success or error
// object. ErrorCode is a stable, content-free code. Billable is true only for a
// successful provider execution, so failed calls never enter metering.
type Result struct {
	Content    []byte
	Usage      Usage
	Billable   bool
	HTTPStatus int
	ErrorCode  string
}

// Provider is one enabled tool backend. Definitions returns the function tools
// it contributes; Execute runs exactly one complete call.
type Provider interface {
	Name() string
	Definitions() []wire.ToolDef
	Execute(ctx context.Context, call Call) (Result, error)
}

// Stable error codes used in tool_result payloads. They are content-free and
// safe to log.
const (
	ErrorCodeInvalidArguments = "invalid_arguments"
	ErrorCodeUnknownTool      = "unknown_tool"
	ErrorCodeProviderError    = "provider_error"
	ErrorCodeRateLimited      = "rate_limited"
	ErrorCodeUpstream5xx      = "upstream_5xx"
	ErrorCodeProvider4xx      = "provider_4xx"
	ErrorCodeTimeout          = "timeout"
	ErrorCodeNetwork          = "network_error"
	ErrorCodeInvalidResponse  = "invalid_response"
	ErrorCodeEmptyContent     = "empty_content"
	ErrorCodeLimitExceeded    = "tool_limit_exceeded"
)

// truncationMarker is appended when a provider payload exceeds its content cap.
const truncationMarker = "\n…[truncated]"

// ErrorContent renders the compact tool_result error object handed to the
// model. message must never contain credentials or tool payload content.
func ErrorContent(tool, code, message string) []byte {
	if code == "" {
		code = ErrorCodeProviderError
	}
	payload := map[string]any{
		"ok":    false,
		"tool":  tool,
		"error": map[string]any{"code": code, "message": message},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return []byte(`{"ok":false,"error":{"code":"provider_error","message":"tool failed"}}`)
	}
	return encoded
}

// LimitErrorContent is the tool_result handed to the model when a call exceeds
// the per-request call or round budget.
func LimitErrorContent(tool string) []byte {
	return ErrorContent(tool, ErrorCodeLimitExceeded, "the per-request tool call limit was reached; answer with the information already available")
}

// TruncateText caps text at max characters (runes), appending a visible marker
// when it had to cut. The result never exceeds max runes.
func TruncateText(text string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	markerLen := utf8.RuneCountInString(truncationMarker)
	if max <= markerLen {
		return string(runes[:max])
	}
	keep := max - markerLen
	return string(runes[:keep]) + truncationMarker
}

// MarshalResult encodes a provider success payload. It is a small helper so a
// provider cannot accidentally return a nil or non-JSON Content. HTML escaping
// is disabled so fetched text keeps readable "<", ">" and "&" characters; the
// wire layer embeds this object as a JSON string, where a \u003c escape would
// otherwise reach the model as literal backslash-u text.
func MarshalResult(payload map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, fmt.Errorf("tools: encode result: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
