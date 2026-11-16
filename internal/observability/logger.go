package observability

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// NewLogger returns the production JSON logger. It writes one JSON object per
// line and only ever emits the fields declared in Fields.
//
// Log records are field-allowlisted: there is no variadic or map-based
// attributes argument, so prompt text, completions, keys and raw
// Authorization headers have no path into the log stream. A nil Writer and a
// nil Now are replaced with io.Discard and time.Now.
func NewLogger(opts Options) Logger {
	writer := opts.Writer
	if writer == nil {
		writer = io.Discard
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &jsonLogger{writer: writer, minLevel: opts.MinLevel, now: now}
}

// NewNopLogger returns a logger that discards every record.
func NewNopLogger() Logger { return nopLogger{} }

type nopLogger struct{}

func (nopLogger) Log(context.Context, Level, string, Fields) {}

// jsonLogger writes one JSON object per line. The mutex keeps records from
// interleaving when several goroutines share the same writer.
type jsonLogger struct {
	mu       sync.Mutex
	writer   io.Writer
	minLevel Level
	now      func() time.Time
}

func (l *jsonLogger) Log(_ context.Context, level Level, msg string, fields Fields) {
	if level < l.minLevel {
		return
	}
	record := make(map[string]any, 24)
	record["ts"] = l.now().UTC().Format(time.RFC3339Nano)
	record["level"] = levelName(level)
	record["msg"] = msg
	addLogFields(record, fields)
	line, err := json.Marshal(record)
	if err != nil {
		// The record only contains strings, numbers and a timestamp, so this
		// cannot happen in practice. Discard rather than emit a partial line.
		return
	}
	line = append(line, '\n')
	l.mu.Lock()
	_, _ = l.writer.Write(line)
	l.mu.Unlock()
}

// addLogFields copies the non-zero allowlisted fields into the record. Empty
// strings and zero numbers are omitted. AmountMinor is a pointer precisely so
// that "cost unknown" (nil, omitted) stays distinguishable from a known zero
// cost (non-nil 0, emitted).
func addLogFields(record map[string]any, f Fields) {
	addString(record, "request_id", f.RequestID)
	addString(record, "attempt_id", f.AttemptID)
	addString(record, "subject_ref", f.SubjectRef)
	addString(record, "model", f.Model)
	addString(record, "upstream_id", f.UpstreamID)
	addString(record, "strategy", f.Strategy)
	addString(record, "status", f.Status)
	addString(record, "phase", f.Phase)
	addString(record, "result", f.Result)
	addString(record, "error_code", f.ErrorCode)
	addString(record, "currency", f.Currency)
	addString(record, "config_version", f.ConfigVersion)
	addString(record, "cost_status", f.CostStatus)
	if f.HTTPStatus != 0 {
		record["http_status"] = f.HTTPStatus
	}
	if f.LatencyMS != 0 {
		record["latency_ms"] = f.LatencyMS
	}
	if f.InputTokens != 0 {
		record["input_tokens"] = f.InputTokens
	}
	if f.OutputTokens != 0 {
		record["output_tokens"] = f.OutputTokens
	}
	if f.CacheReadTokens != 0 {
		record["cache_read_tokens"] = f.CacheReadTokens
	}
	if f.CacheWriteTokens != 0 {
		record["cache_write_tokens"] = f.CacheWriteTokens
	}
	if f.AmountMinor != nil {
		record["cost_minor"] = *f.AmountMinor
	}
}

func addString(record map[string]any, key, value string) {
	if value != "" {
		record[key] = value
	}
}

func levelName(level Level) string {
	switch level {
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	default:
		return "unknown"
	}
}
