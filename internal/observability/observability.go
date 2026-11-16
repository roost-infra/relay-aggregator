// Package observability defines the structured log and metric contracts.
//
// Logs are field-allowlisted: callers cannot attach arbitrary attributes, so
// prompt text, completions, keys and raw Authorization headers have no path
// into the log stream. Metrics expose only fixed method names with small
// label sets; request_id, attempt_id and subject_ref are never metric labels.
package observability

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Level is the log severity.
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// Fields is the allowlist of request-scoped log fields. Empty fields are
// omitted. Unknown cost is represented by a nil AmountMinor; it must never be
// logged as the number zero.
type Fields struct {
	RequestID        string
	AttemptID        string
	SubjectRef       string
	Model            string
	UpstreamID       string
	Strategy         string
	Status           string
	Phase            string
	Result           string
	ErrorCode        string
	Currency         string
	ConfigVersion    string
	CostStatus       string
	HTTPStatus       int
	LatencyMS        int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	AmountMinor      *int64
}

// Logger writes structured request-scoped logs.
type Logger interface {
	Log(ctx context.Context, level Level, msg string, fields Fields)
}

// Metrics records the signals named in docs/observability.md.
type Metrics interface {
	RouteDecision(strategy, result string)
	UpstreamRequest(upstreamID, statusClass string)
	UpstreamLatency(upstreamID string, seconds float64)
	OutboxPending(n int64)
	ReconciliationPending(n int64)
	PlatformCall(op, result string)
}

// Options configures the JSON logger.
type Options struct {
	Writer   io.Writer
	MinLevel Level
	Now      func() time.Time
}

// Registry is an in-memory metrics registry with a Prometheus text exposition
// handler.
type Registry interface {
	Metrics
	Handler() http.Handler
}
