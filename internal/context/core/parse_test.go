package core

import (
	"strings"
	"testing"
	"time"
)

func TestParseCompressArgsCanonical(t *testing.T) {
	raw := `{"content":[{"startRef":"m00001","endRef":"m00005","summary":"The team chose Postgres because the workload is transactional.","topic":"storage"}]}`
	ranges, diag := ParseCompressArgs(raw)
	if !diag.OK || len(ranges) != 1 {
		t.Fatalf("ranges=%+v diag=%+v", ranges, diag)
	}
	got := ranges[0]
	if got.StartRef != "m00001" || got.EndRef != "m00005" || got.Topic != "storage" {
		t.Fatalf("range=%+v", got)
	}
	if !strings.Contains(got.Summary, "Postgres") {
		t.Fatalf("summary=%q", got.Summary)
	}
}

func TestParseCompressArgsTable(t *testing.T) {
	tests := []struct {
		name      string
		input     any
		wantN     int
		wantStart string
		wantEnd   string
		wantOK    bool
		wantKind  string
	}{
		{
			name:      "bare array",
			input:     `[{"startRef":"m00001","endRef":"m00002","summary":"one"}]`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "object without content single range",
			input:     `{"startRef":"m00003","endRef":"m00004","summary":"two"}`,
			wantN:     1,
			wantStart: "m00003",
			wantEnd:   "m00004",
			wantOK:    true,
		},
		{
			name:      "fenced json",
			input:     "```json\n{\"content\":[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"fenced\"}]}\n```",
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "fence without language",
			input:     "```\n{\"content\":[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"fenced\"}]}\n```",
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "trailing commas",
			input:     `{"content":[{"startRef":"m1","endRef":"m2","summary":"trailing",},],}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "raw newline in summary",
			input:     "{\"content\":[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"line one\nline two\"}]}",
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "single quotes",
			input:     `{'content':[{'startRef':'m1','endRef':'m2','summary':'quoted'}]}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "start underscore variants",
			input:     `{"content":[{"start_ref":"m7","end_ref":"m9","summary":"variants"}]}`,
			wantN:     1,
			wantStart: "m00007",
			wantEnd:   "m00009",
			wantOK:    true,
		},
		{
			name:      "startId endId variants",
			input:     `{"content":[{"startId":"m11","endId":"m12","summary":"ids"}]}`,
			wantN:     1,
			wantStart: "m00011",
			wantEnd:   "m00012",
			wantOK:    true,
		},
		{
			name:      "messageId single ref",
			input:     `{"content":[{"messageId":"m13","summary":"single"}]}`,
			wantN:     1,
			wantStart: "m00013",
			wantEnd:   "m00013",
			wantOK:    true,
		},
		{
			name:      "topic as summary fallback",
			input:     `{"content":[{"startRef":"m1","endRef":"m2","topic":"fallback summary"}]}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "content string json array",
			input:     `{"content":"[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"nested\"}]"}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "content object",
			input:     `{"content":{"startRef":"m1","endRef":"m2","summary":"object slot"}}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "nested ranges array",
			input:     `{"content":{"ranges":[{"startRef":"m1","endRef":"m2","summary":"nested array"}]}}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
		{
			name:      "line form string",
			input:     "m00021-m00025 Refactoring plan\nKeep the public API stable.\nMove internals behind an interface.",
			wantN:     1,
			wantStart: "m00021",
			wantEnd:   "m00025",
			wantOK:    true,
		},
		{
			name:      "flat summary with top refs",
			input:     `{"content":"summary text","startRef":"m1","endRef":"m3","topic":"flat"}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00003",
			wantOK:    true,
		},
		{
			name:      "raw ids preserved",
			input:     `{"content":[{"startRef":"raw-a","endRef":"raw-b","summary":"raw refs"}]}`,
			wantN:     1,
			wantStart: "raw-a",
			wantEnd:   "raw-b",
			wantOK:    true,
		},
		{
			name:      "block refs preserved",
			input:     `{"content":[{"startRef":"b1","endRef":"b2","summary":"blocks"}]}`,
			wantN:     1,
			wantStart: "b1",
			wantEnd:   "b2",
			wantOK:    true,
		},
		{
			name:     "empty input",
			input:    "",
			wantN:    0,
			wantOK:   false,
			wantKind: ParseEmptyInput,
		},
		{
			name:     "not an object",
			input:    42,
			wantN:    0,
			wantOK:   false,
			wantKind: ParseNotObject,
		},
		{
			name:     "missing content",
			input:    `{"other":1}`,
			wantN:    0,
			wantOK:   false,
			wantKind: ParseMissingContent,
		},
		{
			name:     "content number",
			input:    `{"content":42}`,
			wantN:    0,
			wantOK:   false,
			wantKind: ParseContentNotArray,
		},
		{
			name:     "invalid ranges only",
			input:    `{"content":[{"startRef":"m1"}]}`,
			wantN:    0,
			wantOK:   false,
			wantKind: ParseNoValidRanges,
		},
		{
			name:      "one valid one invalid",
			input:     `{"content":[{"startRef":"m1","endRef":"m2","summary":"ok"},{"startRef":"m3"}]}`,
			wantN:     1,
			wantStart: "m00001",
			wantEnd:   "m00002",
			wantOK:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranges, diag := ParseCompressArgs(tt.input)
			if diag.OK != tt.wantOK {
				t.Fatalf("OK=%v want %v (diag=%+v ranges=%+v)", diag.OK, tt.wantOK, diag, ranges)
			}
			if len(ranges) != tt.wantN {
				t.Fatalf("n=%d want %d (diag=%+v ranges=%+v)", len(ranges), tt.wantN, diag, ranges)
			}
			if tt.wantKind != "" && diag.Kind != tt.wantKind {
				t.Fatalf("kind=%q want %q", diag.Kind, tt.wantKind)
			}
			if tt.wantN > 0 {
				if ranges[0].StartRef != tt.wantStart || ranges[0].EndRef != tt.wantEnd {
					t.Fatalf("range=%+v", ranges[0])
				}
			}
		})
	}
}

func TestParseCompressArgsTruncatedSalvage(t *testing.T) {
	cases := []string{
		`{"content":[{"startRef":"m1","endRef":"m2","summary":"complete"},{"startRef":"m3","endRef":"m4","summary":"cut`,
		`{"content":[{"startRef":"m1","endRef":"m2","summary":"complete"},{"startRef":"m3"`,
		`{"content": [{"startRef":"m1","endRef":"m2","summary":"one"} , {"startRef":"m3","endRef":"m4","summary":"two"} `,
	}
	for i, raw := range cases {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			ranges, diag := ParseCompressArgs(raw)
			if len(ranges) == 0 {
				t.Fatalf("salvage recovered nothing (diag=%+v)", diag)
			}
			if ranges[0].Summary != "complete" && ranges[0].Summary != "one" {
				t.Fatalf("first range=%+v", ranges[0])
			}
			if diag.Kind != ParseTruncated {
				t.Fatalf("kind=%q want %q", diag.Kind, ParseTruncated)
			}
		})
	}
}

func TestParseCompressArgsDoubleEncoded(t *testing.T) {
	inner := `{"content":[{"startRef":"m00001","endRef":"m00002","summary":"double"}]}`
	encoded := mustJSON(t, inner)
	ranges, diag := ParseCompressArgs(encoded)
	if len(ranges) != 1 || !diag.OK {
		t.Fatalf("diag=%+v ranges=%+v", diag, ranges)
	}
	if ranges[0].Summary != "double" {
		t.Fatalf("summary=%q", ranges[0].Summary)
	}
}

func TestParseCompressArgsLineFormSiblings(t *testing.T) {
	input := `{"content":["m00001-m00003 first topic","Summary body line one.","m00004-m00006 second topic","Second summary."]}`
	ranges, diag := ParseCompressArgs(input)
	if !diag.OK || len(ranges) != 2 {
		t.Fatalf("diag=%+v ranges=%+v", diag, ranges)
	}
	if ranges[0].Topic != "first topic" || ranges[1].Topic != "second topic" {
		t.Fatalf("topics=%q,%q", ranges[0].Topic, ranges[1].Topic)
	}
	if !strings.Contains(ranges[0].Summary, "body line one") {
		t.Fatalf("summary0=%q", ranges[0].Summary)
	}
}

func TestParseCompressArgsTruncatedLineForm(t *testing.T) {
	input := `{"content":"m00001-m00010 topic\nsome summary text that continues`
	ranges, diag := ParseCompressArgs(input)
	if len(ranges) != 1 {
		t.Fatalf("ranges=%+v diag=%+v", ranges, diag)
	}
	if !strings.Contains(ranges[0].Summary, "some summary text") {
		t.Fatalf("summary=%q", ranges[0].Summary)
	}
}

func TestParseCompressArgsInvalidReasons(t *testing.T) {
	_, diag := ParseCompressArgs(`{"content":[{"startRef":"m1"},{"startRef":"m2","endRef":"m3"},{"startRef":"m4","endRef":"m5","summary":""}]}`)
	if diag.OK {
		t.Fatal("expected failure")
	}
	if diag.InvalidItems != 3 {
		t.Fatalf("invalid=%d reasons=%v", diag.InvalidItems, diag.InvalidReasons)
	}
	if len(diag.InvalidReasons) != 3 {
		t.Fatalf("reasons=%v", diag.InvalidReasons)
	}
	for i, reason := range diag.InvalidReasons {
		if !strings.Contains(reason, "entry") {
			t.Fatalf("reason %d=%q", i, reason)
		}
	}
}

func TestParseCompressArgsDiagnosticsMetadata(t *testing.T) {
	_, diag := ParseCompressArgs(`{"content":[]}`)
	if diag.Length == 0 || diag.RawPrefix == "" {
		t.Fatalf("missing raw metadata: %+v", diag)
	}
	if len(diag.Keys) == 0 || diag.Keys[0] != "content" {
		t.Fatalf("keys=%v", diag.Keys)
	}
}

func TestParseCompressRangesWrapper(t *testing.T) {
	ranges, err := ParseCompressRanges(`{"content":[{"startRef":"m1","endRef":"m2","summary":"ok"}]}`)
	if err != nil || len(ranges) != 1 {
		t.Fatalf("ranges=%+v err=%v", ranges, err)
	}
	if _, err := ParseCompressRanges(`not json at all`); err == nil {
		t.Fatal("expected error for unparseable input")
	} else if _, ok := err.(*ParseError); !ok {
		t.Fatalf("error type=%T", err)
	}
}

func TestParseCompressArgsNilAndSlices(t *testing.T) {
	if ranges, diag := ParseCompressArgs(nil); ranges != nil || diag.Kind != ParseEmptyInput {
		t.Fatalf("nil: %+v %+v", ranges, diag)
	}
	if ranges, diag := ParseCompressArgs([]Range{{StartRef: "m1", EndRef: "m2", Summary: "s"}}); len(ranges) != 1 || !diag.OK {
		t.Fatalf("[]Range: %+v %+v", ranges, diag)
	}
	if ranges, diag := ParseCompressArgs(map[string]string{"startRef": "m1", "endRef": "m2", "summary": "s"}); len(ranges) != 1 || !diag.OK {
		t.Fatalf("map[string]string: %+v %+v", ranges, diag)
	}
	if ranges, diag := ParseCompressArgs([]byte(`{"content":[{"startRef":"m1","endRef":"m2","summary":"s"}]}`)); len(ranges) != 1 || !diag.OK {
		t.Fatalf("[]byte: %+v %+v", ranges, diag)
	}
}

func TestParseCompressArgsMalformedDoesNotPanic(t *testing.T) {
	inputs := []string{
		"",
		"{",
		"[",
		`{"content":[`,
		`{"content":[{}]}`,
		`{"content":null}`,
		`{"content":[null]}`,
		`{"content":[[]]}`,
		`{"content":[1,2,3]}`,
		`{"content":true}`,
		`{"content":"\u0000"}`,
		`{"content":[{"startRef":null,"endRef":42,"summary":false}]}`,
		strings.Repeat("{", 100),
		strings.Repeat(`{"content":`, 30),
		"```json\n```",
		"```\n{\"content\":[",
	}
	for i, input := range inputs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("input %d panicked: %v", i, r)
				}
			}()
			_, _ = ParseCompressArgs(input)
		}()
	}
}

func TestParseCompressArgsSummaryWhitespace(t *testing.T) {
	ranges, diag := ParseCompressArgs(`{"content":[{"startRef":"m1","endRef":"m2","summary":"   "}]}`)
	if diag.OK || len(ranges) != 0 {
		t.Fatalf("blank summary accepted: %+v %+v", ranges, diag)
	}
	ranges, diag = ParseCompressArgs(`{"content":[{"startRef":" m1 ","endRef":" m2 ","summary":"  trimmed  "}]}`)
	if !diag.OK || ranges[0].Summary != "trimmed" {
		t.Fatalf("trim failed: %+v %+v", ranges, diag)
	}
}

func TestParseCompressArgsDerivedTopic(t *testing.T) {
	ranges, _ := ParseCompressArgs(`{"content":[{"startRef":"m1","endRef":"m2","summary":"# Architecture decision\nWe chose X."}]}`)
	if len(ranges) != 1 || ranges[0].Topic != "Architecture decision" {
		t.Fatalf("topic=%q", ranges[0].Topic)
	}
}

func TestParseCompressArgsUnicodeSummary(t *testing.T) {
	ranges, diag := ParseCompressArgs(`{"content":[{"startRef":"m1","endRef":"m2","summary":"用户决定使用 Postgres，因为需要事务。"}]}`)
	if !diag.OK || len(ranges) != 1 {
		t.Fatalf("%+v %+v", ranges, diag)
	}
	if !strings.Contains(ranges[0].Summary, "Postgres") {
		t.Fatalf("summary=%q", ranges[0].Summary)
	}
}

func TestParseCompressArgsRefNormalization(t *testing.T) {
	ranges, _ := ParseCompressArgs(`{"content":[{"startRef":"M1","endRef":"M22","summary":"x"}]}`)
	if ranges[0].StartRef != "m00001" || ranges[0].EndRef != "m00022" {
		t.Fatalf("refs=%q..%q", ranges[0].StartRef, ranges[0].EndRef)
	}
}

func TestParseCompressArgsTopTopicFallback(t *testing.T) {
	ranges, _ := ParseCompressArgs(`{"topic":"top level","content":[{"startRef":"m1","endRef":"m2","summary":"body"}]}`)
	if len(ranges) != 1 || ranges[0].Topic != "top level" {
		t.Fatalf("topic=%q", ranges[0].Topic)
	}
}

func TestParseCompressArgsNestedRangeField(t *testing.T) {
	ranges, _ := ParseCompressArgs(`{"content":[{"range":{"startRef":"m1","endRef":"m2","summary":"nested"}}]}`)
	if len(ranges) != 1 || ranges[0].Summary != "nested" {
		t.Fatalf("ranges=%+v", ranges)
	}
}

func TestParseCompressArgsCyclicMapDoesNotRecurseForever(t *testing.T) {
	m := map[string]any{}
	m["content"] = m
	done := make(chan struct{})
	go func() {
		defer close(done)
		ranges, diag := ParseCompressArgs(m)
		if len(ranges) != 0 || diag.OK {
			t.Errorf("cyclic map unexpectedly parsed: %+v %+v", ranges, diag)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cyclic map parser did not terminate")
	}
}

func TestParseCompressArgsDeeplyNestedDoesNotPanic(t *testing.T) {
	inner := map[string]any{"startRef": "m1", "endRef": "m2", "summary": "deep"}
	for i := 0; i < 100; i++ {
		inner = map[string]any{"content": inner}
	}
	ranges, diag := ParseCompressArgs(inner)
	if len(ranges) != 0 || diag.OK {
		t.Fatalf("deep nesting unexpectedly parsed: %+v %+v", ranges, diag)
	}
}

func TestParseCompressArgsTypedSlices(t *testing.T) {
	objects := []map[string]any{{"startRef": "m1", "endRef": "m2", "summary": "typed map slice"}}
	ranges, diag := ParseCompressArgs(objects)
	if !diag.OK || len(ranges) != 1 {
		t.Fatalf("[]map: %+v %+v", ranges, diag)
	}
	lines := []string{"m00003-m00005 line form", "line summary"}
	ranges, diag = ParseCompressArgs(lines)
	if !diag.OK || len(ranges) != 1 || !strings.Contains(ranges[0].Summary, "line summary") {
		t.Fatalf("[]string: %+v %+v", ranges, diag)
	}
	ptr := &Range{StartRef: "m1", EndRef: "m2", Summary: "pointer"}
	ranges, diag = ParseCompressArgs(ptr)
	if !diag.OK || len(ranges) != 1 {
		t.Fatalf("*Range: %+v %+v", ranges, diag)
	}
}
