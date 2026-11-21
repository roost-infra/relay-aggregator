package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// readFixture loads a testdata file.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

// decodeAny decodes JSON into a generic value with float64 numbers, which is
// what the round-trip comparisons use on both sides.
func decodeAny(t *testing.T, data []byte) any {
	t.Helper()
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", data, err)
	}
	return out
}

// decodeObject decodes JSON into a generic object.
func decodeObject(t *testing.T, data []byte) map[string]any {
	t.Helper()
	out := decodeAny(t, data)
	obj, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("decode JSON: got %T, want object", out)
	}
	return obj
}

// assertJSONEqual compares two JSON documents semantically.
func assertJSONEqual(t *testing.T, got, want []byte) {
	t.Helper()
	gotValue := decodeAny(t, got)
	wantValue := decodeAny(t, want)
	if !reflect.DeepEqual(gotValue, wantValue) {
		gotPretty, _ := json.MarshalIndent(gotValue, "", "  ")
		wantPretty, _ := json.MarshalIndent(wantValue, "", "  ")
		t.Fatalf("JSON mismatch\n got: %s\nwant: %s", gotPretty, wantPretty)
	}
}

// feedSSE pushes every fixture line through ParseStreamLine and returns the
// collected usage/tool deltas.
func feedSSE(t *testing.T, adapter Adapter, acc *StreamAcc, stream []byte) ([]UsageDelta, []ToolCallDelta) {
	t.Helper()
	var (
		usageDeltas []UsageDelta
		toolDeltas  []ToolCallDelta
	)
	scanner := bufio.NewScanner(bytes.NewReader(stream))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		usage, tools, err := adapter.ParseStreamLine(line, acc)
		if err != nil {
			t.Fatalf("ParseStreamLine(%q): %v", line, err)
		}
		if usage != nil {
			usageDeltas = append(usageDeltas, *usage)
		}
		toolDeltas = append(toolDeltas, tools...)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan stream: %v", err)
	}
	return usageDeltas, toolDeltas
}

// TestProtocolAliases verifies the wire protocol constants are the core values
// and that NewAdapter dispatches to the right dialect.
func TestProtocolAliases(t *testing.T) {
	t.Parallel()

	var coreProtocol core.Protocol = ProtocolAnthropic
	if coreProtocol != "anthropic" {
		t.Fatalf("Protocol alias = %q, want anthropic", coreProtocol)
	}
	cases := []struct {
		protocol core.Protocol
		want     core.Protocol
	}{
		{ProtocolAnthropic, core.ProtocolAnthropic},
		{ProtocolOpenAIChat, core.ProtocolOpenAIChat},
		{ProtocolOpenAIResponses, core.ProtocolOpenAIResponses},
	}
	for _, tc := range cases {
		adapter, err := NewAdapter(tc.protocol)
		if err != nil {
			t.Fatalf("NewAdapter(%q): %v", tc.protocol, err)
		}
		if adapter.Protocol() != tc.want {
			t.Fatalf("adapter.Protocol() = %q, want %q", adapter.Protocol(), tc.want)
		}
	}
	if _, err := NewAdapter("gemini"); !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("NewAdapter(gemini) error = %v, want ErrUnsupportedProtocol", err)
	}
	if _, err := NewAdapter(""); !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("NewAdapter(empty) error = %v, want ErrUnsupportedProtocol", err)
	}
}

// TestAdapterConstructors verifies the concrete constructor helpers agree with
// NewAdapter.
func TestAdapterConstructors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		adapter Adapter
		want    core.Protocol
	}{
		{"anthropic", NewAnthropicAdapter(), ProtocolAnthropic},
		{"chat", NewChatAdapter(), ProtocolOpenAIChat},
		{"responses", NewResponsesAdapter(), ProtocolOpenAIResponses},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.adapter.Protocol(); got != tc.want {
				t.Fatalf("Protocol() = %q, want %q", got, tc.want)
			}
			if _, ok := tc.adapter.(ToolCallParser); !ok {
				t.Fatalf("%s adapter does not expose ParseToolCalls", tc.name)
			}
		})
	}
}

// TestCompressionTools verifies the hidden tool surface.
func TestCompressionTools(t *testing.T) {
	t.Parallel()

	defs := CompressionToolDefs()
	if len(defs) != 4 {
		t.Fatalf("len(CompressionToolDefs()) = %d, want 4", len(defs))
	}
	wantNames := []string{ToolCompress, ToolDecompress, ToolSearchContext, ToolACPStatus}
	for i, def := range defs {
		if def.Name != wantNames[i] {
			t.Fatalf("tool %d name = %q, want %q", i, def.Name, wantNames[i])
		}
		if def.Description == "" {
			t.Fatalf("tool %q has no description", def.Name)
		}
		if def.Schema == nil {
			t.Fatalf("tool %q has no schema", def.Name)
		}
		if !IsCompressionTool(def.Name) {
			t.Fatalf("IsCompressionTool(%q) = false", def.Name)
		}
	}
	for _, name := range []string{"lookup", "", "Compress", "compress_"} {
		if IsCompressionTool(name) {
			t.Fatalf("IsCompressionTool(%q) = true, want false", name)
		}
	}
	if got := CompressionToolNames(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("CompressionToolNames() = %v, want %v", got, wantNames)
	}

	// The compress schema must be an object with the single 'content' string
	// argument (billion-context's compress tool batches every range into ONE
	// content string) and must not use top-level combinators, which Anthropic
	// rejects.
	compress := defs[0].Schema
	if typ, _ := compress["type"].(string); typ != "object" {
		t.Fatalf("compress schema type = %v, want object", compress["type"])
	}
	if _, ok := compress["oneOf"]; ok {
		t.Fatalf("compress schema has oneOf")
	}
	props, ok := compress["properties"].(map[string]any)
	if !ok {
		t.Fatalf("compress schema properties = %T", compress["properties"])
	}
	if _, ok := props["content"]; !ok {
		t.Fatalf("compress schema has no content property: %v", sortedKeys(props))
	}
	if _, ok := props["ranges"]; ok {
		t.Fatalf("compress schema still advertises the per-range array; the tool takes one content string")
	}
	if _, ok := compress["required"]; ok {
		t.Fatalf("compress schema has a top-level required list")
	}

	// Returned schemas must be writable without corrupting package state.
	defs[0].Schema["type"] = "mutated"
	props["content"] = "mutated"
	again := CompressionToolDefs()
	if typ, _ := again[0].Schema["type"].(string); typ != "object" {
		t.Fatalf("CompressionToolDefs returned shared state: %v", again[0].Schema["type"])
	}
}

// TestUsageDeltaApply verifies presence-aware merging.
func TestUsageDeltaApply(t *testing.T) {
	t.Parallel()
	base := Usage{Input: 10, Output: 20, CacheRead: 30, CacheWrite: 40, RawInput: 50}
	cases := []struct {
		name  string
		delta UsageDelta
		want  Usage
	}{
		{
			name:  "empty",
			delta: UsageDelta{},
			want:  base,
		},
		{
			name:  "all",
			delta: UsageDelta{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, HasInput: true, HasOutput: true, HasCacheRead: true, HasCacheWrite: true},
			want:  Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, RawInput: 50},
		},
		{
			name:  "output only",
			delta: UsageDelta{Output: 99, HasOutput: true},
			want:  Usage{Input: 10, Output: 99, CacheRead: 30, CacheWrite: 40, RawInput: 50},
		},
		{
			name:  "explicit zero",
			delta: UsageDelta{Input: 0, HasInput: true},
			want:  Usage{Input: 0, Output: 20, CacheRead: 30, CacheWrite: 40, RawInput: 50},
		},
		{
			name:  "cache read only",
			delta: UsageDelta{CacheRead: 7, HasCacheRead: true},
			want:  Usage{Input: 10, Output: 20, CacheRead: 7, CacheWrite: 40, RawInput: 50},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := base
			tc.delta.Apply(&got)
			if got != tc.want {
				t.Fatalf("Apply = %+v, want %+v", got, tc.want)
			}
			if !tc.delta.Any() && tc.delta != (UsageDelta{}) {
				t.Fatalf("Any() = false for a delta with fields: %+v", tc.delta)
			}
		})
	}

	// A nil Usage must not panic.
	var nilUsage *Usage
	UsageDelta{Input: 1, HasInput: true}.Apply(nilUsage)
}

// TestToolCallInput verifies argument decoding.
func TestToolCallInput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		args    string
		want    map[string]any
		wantErr bool
	}{
		{"object", `{"a":1}`, map[string]any{"a": float64(1)}, false},
		{"empty", "", map[string]any{}, false},
		{"blank", "  \n ", map[string]any{}, false},
		{"null", "null", map[string]any{}, false},
		{"array", `[1,2]`, nil, true},
		{"invalid", `{`, nil, true},
		{"trailing", `{"a":1} trailing`, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := ToolCall{ID: "c1", Name: "compress", Arguments: tc.args}
			got, err := call.Input()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Input() = %v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Input(): %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Input() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestParseToolCallsDispatch verifies the package-level dispatcher.
func TestParseToolCallsDispatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		protocol core.Protocol
		body     string
		wantName string
	}{
		{
			name:     "anthropic",
			protocol: ProtocolAnthropic,
			body:     `{"content":[{"type":"tool_use","id":"t1","name":"compress","input":{"x":1}}]}`,
			wantName: "compress",
		},
		{
			name:     "chat",
			protocol: ProtocolOpenAIChat,
			body:     `{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"decompress","arguments":"{}"}}]}}]}`,
			wantName: "decompress",
		},
		{
			name:     "responses",
			protocol: ProtocolOpenAIResponses,
			body:     `{"output":[{"type":"function_call","call_id":"r1","name":"search_context","arguments":"{}"}]}`,
			wantName: "search_context",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls, err := ParseToolCalls(tc.protocol, []byte(tc.body))
			if err != nil {
				t.Fatalf("ParseToolCalls: %v", err)
			}
			if len(calls) != 1 || calls[0].Name != tc.wantName {
				t.Fatalf("ParseToolCalls = %+v, want one %q", calls, tc.wantName)
			}
		})
	}
	if _, err := ParseToolCalls("google", []byte(`{}`)); !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("ParseToolCalls unsupported error = %v", err)
	}
}

// TestMarshalNoEscape verifies HTML-sensitive text is not rewritten and no
// trailing newline is emitted.
func TestMarshalNoEscape(t *testing.T) {
	t.Parallel()
	value := map[string]any{
		"text": "<system-reminder>a & b</system-reminder>",
		"cjk":  "山东省",
	}
	out, err := marshalNoEscape(value)
	if err != nil {
		t.Fatalf("marshalNoEscape: %v", err)
	}
	if bytes.HasSuffix(out, []byte("\n")) {
		t.Fatalf("marshalNoEscape output has trailing newline: %q", out)
	}
	if !bytes.Contains(out, []byte("<system-reminder>")) {
		t.Fatalf("marshalNoEscape escaped HTML: %s", out)
	}
	if !bytes.Contains(out, []byte("山东省")) {
		t.Fatalf("marshalNoEscape escaped CJK: %s", out)
	}
}

// TestDecodeJSONObjectRejectsMalformed verifies strict object decoding.
func TestDecodeJSONObjectRejectsMalformed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"array", `[]`},
		{"string", `"x"`},
		{"truncated", `{"a":`},
		{"trailing", `{"a":1} {"b":2}`},
		{"trailing garbage", `{"a":1} garbage`},
		{"null", `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeJSONObject([]byte(tc.body)); err == nil {
				t.Fatalf("decodeJSONObject(%q) = nil error", tc.body)
			} else if !errors.Is(err, ErrMalformedRequest) {
				t.Fatalf("decodeJSONObject(%q) error = %v, want ErrMalformedRequest", tc.body, err)
			}
		})
	}
}

// TestHelpers verifies the small shared helpers used by every renderer.
func TestHelpers(t *testing.T) {
	t.Parallel()
	if got := joinNonEmpty("|", " a ", "", "b", "  "); got != "a|b" {
		t.Fatalf("joinNonEmpty = %q", got)
	}
	cases := []struct {
		base, extra, want string
	}{
		{"", "", ""},
		{"", "x", "x"},
		{"base", "", "base"},
		{"base", "x", "base\n\nx"},
		{"base\n", " x ", "base\n\nx"},
	}
	for _, tc := range cases {
		if got := appendSystemText(tc.base, tc.extra); got != tc.want {
			t.Fatalf("appendSystemText(%q,%q) = %q, want %q", tc.base, tc.extra, got, tc.want)
		}
	}
	if got := firstNonEmpty("", "b", "c"); got != "b" {
		t.Fatalf("firstNonEmpty = %q", got)
	}
	if got := nonNegative(-5); got != 0 {
		t.Fatalf("nonNegative(-5) = %d", got)
	}
	if got := nonNegative(5); got != 5 {
		t.Fatalf("nonNegative(5) = %d", got)
	}
}

// TestNilInputs verifies every adapter rejects a nil request/accumulator
// instead of panicking.
func TestNilInputs(t *testing.T) {
	t.Parallel()
	for _, protocol := range []core.Protocol{ProtocolAnthropic, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
		adapter, err := NewAdapter(protocol)
		if err != nil {
			t.Fatalf("NewAdapter(%q): %v", protocol, err)
		}
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			if _, err := adapter.RenderRequest(nil, nil, RenderOptions{}); !errors.Is(err, ErrNilRequest) {
				t.Fatalf("RenderRequest(nil) error = %v, want ErrNilRequest", err)
			}
			if _, _, err := adapter.ParseStreamLine([]byte("data: {}"), nil); !errors.Is(err, ErrNilAccumulator) {
				t.Fatalf("ParseStreamLine(nil acc) error = %v, want ErrNilAccumulator", err)
			}
		})
	}
}

// TestProtocolMismatch verifies feeding a line to the wrong accumulator fails.
func TestProtocolMismatch(t *testing.T) {
	t.Parallel()
	acc := NewStreamAcc(ProtocolAnthropic)
	adapter := NewChatAdapter()
	_, _, err := adapter.ParseStreamLine([]byte(`data: {"choices":[]}`), acc)
	if err == nil {
		t.Fatalf("ParseStreamLine with mismatched accumulator = nil error")
	}
	var mismatch *ProtocolMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("error = %T %v, want *ProtocolMismatchError", err, err)
	}
	if mismatch.Accumulator != ProtocolAnthropic || mismatch.Adapter != ProtocolOpenAIChat {
		t.Fatalf("mismatch = %+v", mismatch)
	}
	if !strings.Contains(err.Error(), "anthropic") || !strings.Contains(err.Error(), "openai-chat") {
		t.Fatalf("error text = %q", err)
	}
}

// TestStreamAccZeroValue verifies a zero StreamAcc works once fed.
func TestStreamAccZeroValue(t *testing.T) {
	t.Parallel()
	var acc StreamAcc
	adapter := NewAnthropicAdapter()
	lines := [][]byte{
		[]byte(`event: content_block_start`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi"}}`),
		[]byte(`event: content_block_stop`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`event: message_stop`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	for _, line := range lines {
		if _, _, err := adapter.ParseStreamLine(line, &acc); err != nil {
			t.Fatalf("ParseStreamLine(%q): %v", line, err)
		}
	}
	if !acc.Done {
		t.Fatalf("Done = false")
	}
	if got := acc.Text(); got != "hi" {
		t.Fatalf("Text() = %q, want hi", got)
	}
}

// TestStreamAccReset verifies Reset drops all state.
func TestStreamAccReset(t *testing.T) {
	t.Parallel()
	acc := NewStreamAcc(ProtocolAnthropic)
	adapter := NewAnthropicAdapter()
	feedSSE(t, adapter, acc, []byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}
data: {"type":"message_delta","usage":{"output_tokens":5}}
data: {"type":"message_stop"}
`))
	if acc.Text() != "x" || !acc.Done || !acc.HasUsage() {
		t.Fatalf("precondition failed: text=%q done=%v usage=%v", acc.Text(), acc.Done, acc.HasUsage())
	}
	acc.Reset(ProtocolOpenAIChat)
	if acc.Protocol != ProtocolOpenAIChat || acc.Done || acc.Text() != "" || acc.HasUsage() {
		t.Fatalf("Reset did not clear: %+v", acc)
	}
	if len(acc.ToolCalls()) != 0 {
		t.Fatalf("ToolCalls after Reset = %+v", acc.ToolCalls())
	}
	var nilAcc *StreamAcc
	nilAcc.Reset(ProtocolAnthropic)
	if nilAcc.Usage() != (Usage{}) || nilAcc.Text() != "" || nilAcc.ToolCalls() != nil {
		t.Fatalf("nil accumulator accessors returned non-zero values")
	}
}

// TestErrorSentinels verifies malformed inputs wrap the documented sentinels.
func TestErrorSentinels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		protocol core.Protocol
		body     string
		want     error
	}{
		{"anthropic request", ProtocolAnthropic, `{"messages":`, ErrMalformedRequest},
		{"chat request", ProtocolOpenAIChat, `[]`, ErrMalformedRequest},
		{"responses request", ProtocolOpenAIResponses, `{"input":`, ErrMalformedRequest},
		{"anthropic response", ProtocolAnthropic, `{`, ErrMalformedResponse},
		{"chat response", ProtocolOpenAIChat, `{`, ErrMalformedResponse},
		{"responses response", ProtocolOpenAIResponses, `{`, ErrMalformedResponse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter, err := NewAdapter(tc.protocol)
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			if strings.HasSuffix(tc.name, "request") {
				if _, err := adapter.ParseRequest([]byte(tc.body)); !errors.Is(err, tc.want) {
					t.Fatalf("ParseRequest error = %v, want %v", err, tc.want)
				}
				return
			}
			if _, _, err := adapter.ParseResponse([]byte(tc.body)); !errors.Is(err, tc.want) {
				t.Fatalf("ParseResponse error = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestUpstreamErrorMessages verifies extraction from error envelopes.
func TestUpstreamErrorMessages(t *testing.T) {
	t.Parallel()
	if got := upstreamErrorMessage(json.RawMessage(`{"message":"boom","type":"x"}`)); got != "boom" {
		t.Fatalf("upstreamErrorMessage = %q", got)
	}
	if got := upstreamErrorMessage(json.RawMessage(`"plain"`)); got != "plain" {
		t.Fatalf("upstreamErrorMessage string = %q", got)
	}
	if got := upstreamErrorMessage(json.RawMessage(`{}`)); got != "" {
		t.Fatalf("upstreamErrorMessage empty = %q", got)
	}
	err := upstreamError("chat", json.RawMessage(`{"message":"rate limited"}`))
	if !errors.Is(err, ErrUpstreamError) || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("upstreamError = %v", err)
	}
}
