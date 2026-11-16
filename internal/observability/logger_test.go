package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

var allowedLogKeys = map[string]bool{
	"ts":                 true,
	"level":              true,
	"msg":                true,
	"request_id":         true,
	"attempt_id":         true,
	"subject_ref":        true,
	"model":              true,
	"upstream_id":        true,
	"strategy":           true,
	"status":             true,
	"phase":              true,
	"result":             true,
	"error_code":         true,
	"currency":           true,
	"config_version":     true,
	"cost_status":        true,
	"http_status":        true,
	"latency_ms":         true,
	"input_tokens":       true,
	"output_tokens":      true,
	"cache_read_tokens":  true,
	"cache_write_tokens": true,
	"cost_minor":         true,
}

func testNow() time.Time {
	return time.Date(2026, 11, 16, 12, 0, 0, 123456789, time.UTC)
}

func decodeLogRecords(t *testing.T, data string) []map[string]any {
	t.Helper()
	if data == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(data, "\n")
	lines := strings.Split(trimmed, "\n")
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q is not a JSON object: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func TestLoggerEmitsOnlyAllowlistedFields(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, MinLevel: LevelDebug, Now: testNow})
	amount := int64(2400)
	fields := Fields{
		RequestID:        "req-1",
		AttemptID:        "attempt-1",
		SubjectRef:       "subject-1",
		Model:            "placeholder-chat",
		UpstreamID:       "upstream-a",
		Strategy:         "cheapest",
		Status:           "settled",
		Phase:            "completed",
		Result:           "ok",
		ErrorCode:        "none",
		Currency:         "CREDIT",
		ConfigVersion:    "abc123",
		CostStatus:       "known",
		HTTPStatus:       200,
		LatencyMS:        42,
		InputTokens:      1000,
		OutputTokens:     500,
		CacheReadTokens:  10,
		CacheWriteTokens: 20,
		AmountMinor:      &amount,
	}
	logger.Log(context.Background(), LevelInfo, "settled request", fields)

	records := decodeLogRecords(t, buf.String())
	if len(records) != 1 {
		t.Fatalf("len(records) = %d, want 1", len(records))
	}
	record := records[0]
	for key := range record {
		if !allowedLogKeys[key] {
			t.Errorf("unexpected log key %q", key)
		}
	}
	if got := record["ts"]; got != testNow().Format(time.RFC3339Nano) {
		t.Errorf("ts = %v, want %q", got, testNow().Format(time.RFC3339Nano))
	}
	if got := record["level"]; got != "info" {
		t.Errorf("level = %v, want info", got)
	}
	if got := record["msg"]; got != "settled request" {
		t.Errorf("msg = %v", got)
	}
	wantValues := map[string]any{
		"request_id":         "req-1",
		"attempt_id":         "attempt-1",
		"subject_ref":        "subject-1",
		"model":              "placeholder-chat",
		"upstream_id":        "upstream-a",
		"strategy":           "cheapest",
		"status":             "settled",
		"phase":              "completed",
		"result":             "ok",
		"error_code":         "none",
		"currency":           "CREDIT",
		"config_version":     "abc123",
		"cost_status":        "known",
		"http_status":        float64(200),
		"latency_ms":         float64(42),
		"input_tokens":       float64(1000),
		"output_tokens":      float64(500),
		"cache_read_tokens":  float64(10),
		"cache_write_tokens": float64(20),
		"cost_minor":         float64(2400),
	}
	for key, want := range wantValues {
		if got, ok := record[key]; !ok || got != want {
			t.Errorf("record[%q] = %v (present=%t), want %v", key, got, ok, want)
		}
	}
}

func TestLoggerCannotInjectKeys(t *testing.T) {
	const canary = `canary_key":{"injected":true},"second":"value`
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, MinLevel: LevelDebug, Now: testNow})
	logger.Log(context.Background(), LevelInfo, canary, Fields{
		RequestID:  canary,
		Status:     canary,
		ErrorCode:  canary,
		SubjectRef: canary,
	})

	records := decodeLogRecords(t, buf.String())
	if len(records) != 1 {
		t.Fatalf("len(records) = %d, want 1", len(records))
	}
	for key := range records[0] {
		if !allowedLogKeys[key] {
			t.Errorf("canary value became a log key: %q", key)
		}
	}
	// The canary text may only appear as a value, never as a key.
	if count := strings.Count(buf.String(), `"request_id":`); count != 1 {
		t.Errorf(`occurrences of "request_id": = %d, want 1`, count)
	}
	for _, key := range []string{"canary_key", "injected", "second"} {
		if strings.Contains(buf.String(), `"`+key+`":`) {
			t.Errorf("injected key %q appears in log output", key)
		}
	}
}

func TestLoggerOmitsZeroFields(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, Now: testNow})
	logger.Log(context.Background(), LevelInfo, "partial", Fields{RequestID: "req-1"})

	records := decodeLogRecords(t, buf.String())
	if len(records) != 1 {
		t.Fatalf("len(records) = %d, want 1", len(records))
	}
	record := records[0]
	wantKeys := map[string]bool{"ts": true, "level": true, "msg": true, "request_id": true}
	if len(record) != len(wantKeys) {
		t.Errorf("record has %d keys (%v), want only %v", len(record), record, wantKeys)
	}
	for key := range record {
		if !wantKeys[key] {
			t.Errorf("unexpected zero-value field %q in record", key)
		}
	}
	if _, ok := record["cost_minor"]; ok {
		t.Error("cost_minor present for nil AmountMinor, want omitted (never 0)")
	}
}

func TestLoggerKnownZeroCostIsEmitted(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, Now: testNow})
	zero := int64(0)
	logger.Log(context.Background(), LevelInfo, "not billed", Fields{
		RequestID:   "req-1",
		CostStatus:  "known",
		AmountMinor: &zero,
	})

	records := decodeLogRecords(t, buf.String())
	if len(records) != 1 {
		t.Fatalf("len(records) = %d, want 1", len(records))
	}
	value, ok := records[0]["cost_minor"]
	if !ok {
		t.Fatal("cost_minor missing for a known zero cost")
	}
	if value != float64(0) {
		t.Errorf("cost_minor = %v, want 0", value)
	}
}

func TestLoggerMinLevelFilter(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, MinLevel: LevelWarn, Now: testNow})
	logger.Log(context.Background(), LevelDebug, "debug", Fields{})
	logger.Log(context.Background(), LevelInfo, "info", Fields{})
	logger.Log(context.Background(), LevelWarn, "warn", Fields{})
	logger.Log(context.Background(), LevelError, "error", Fields{})

	records := decodeLogRecords(t, buf.String())
	if len(records) != 2 {
		t.Fatalf("len(records) = %d, want 2 (warn and error)", len(records))
	}
	if records[0]["level"] != "warn" || records[1]["level"] != "error" {
		t.Errorf("levels = %v, %v, want warn, error", records[0]["level"], records[1]["level"])
	}
}

func TestLoggerOneLinePerRecord(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, Now: testNow})
	for i := 0; i < 3; i++ {
		logger.Log(context.Background(), LevelInfo, "message", Fields{RequestID: "req"})
	}
	if got := strings.Count(buf.String(), "\n"); got != 3 {
		t.Errorf("newline count = %d, want 3", got)
	}
}

func TestNopLogger(t *testing.T) {
	logger := NewNopLogger()
	if logger == nil {
		t.Fatal("NewNopLogger() = nil")
	}
	// Must not panic and has nowhere to write.
	logger.Log(context.Background(), LevelError, "discarded", Fields{RequestID: "req"})
}

func TestLoggerDefaults(t *testing.T) {
	// Nil Writer and nil Now fall back to io.Discard and time.Now.
	logger := NewLogger(Options{})
	if logger == nil {
		t.Fatal("NewLogger(Options{}) = nil")
	}
	logger.Log(context.Background(), LevelInfo, "discarded", Fields{RequestID: "req"})
}

func TestLoggerConcurrentWrites(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(Options{Writer: &buf, Now: testNow})
	const goroutines = 16
	const recordsPerGoroutine = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(id int) {
			defer wg.Done()
			for j := 0; j < recordsPerGoroutine; j++ {
				logger.Log(context.Background(), LevelInfo, "concurrent", Fields{RequestID: "req"})
			}
		}(i)
	}
	wg.Wait()
	records := decodeLogRecords(t, buf.String())
	if len(records) != goroutines*recordsPerGoroutine {
		t.Fatalf("len(records) = %d, want %d", len(records), goroutines*recordsPerGoroutine)
	}
}
