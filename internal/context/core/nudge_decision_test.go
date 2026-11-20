package core

import (
	"strings"
	"testing"
)

func decisionTestRanges() []RangeStat {
	return []RangeStat{
		{StartRef: "m00010", EndRef: "m00020", Messages: 11, Tokens: 12_000, ToolRatio: 0.80},
		{StartRef: "m00030", EndRef: "m00040", Messages: 11, Tokens: 3_000, ToolRatio: 0.10},
	}
}

func TestDecisionPromptMatchesReferenceShape(t *testing.T) {
	prompt := DecisionPrompt(decisionTestRanges())
	for _, want := range []string{
		"[bili-compress-decision] Side-channel question",
		`{"compress": false}`,
		`"range": "mNNNNN-mNNNNN"`,
		"m00010\u2013m00020  11 msgs  12.0K [tool 80% | text 20%]",
		"m00030\u2013m00040  11 msgs  3.0K [tool 10% | text 90%]",
		"Compressible spans (oldest first):",
		"Do NOT perform the compression now",
		"Do not continue your task, do not call any tools.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt does not contain %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "Context upkeep suggestion") {
		t.Fatal("decision prompt must not carry the advisory nudge text")
	}
}

func TestDecisionPromptCapsSpansAndHandlesEmptyView(t *testing.T) {
	many := make([]RangeStat, 10)
	for i := range many {
		many[i] = RangeStat{
			StartRef:  "m00001",
			EndRef:    "m00009",
			Messages:  9,
			Tokens:    int64(1000 + i),
			ToolRatio: 0.5,
		}
	}
	prompt := DecisionPrompt(many)
	if !strings.Contains(prompt, "m00001\u2013m00009") {
		t.Fatal("first span missing")
	}
	if strings.Contains(prompt, "1009") {
		t.Fatalf("prompt listed more than %d spans:\n%s", SpansShown, prompt)
	}
	if !strings.Contains(DecisionPrompt(nil), "No pre-detected compressible spans") {
		t.Fatal("empty range view should fall back to the ACP-tags wording")
	}
}

func TestDirectiveTextNamesSpanAndTopic(t *testing.T) {
	plain := DirectiveText("m00010", "m00020", "")
	if !strings.Contains(plain, "[bili-compress-directive] Compress NOW") {
		t.Fatalf("missing directive marker: %s", plain)
	}
	if !strings.Contains(plain, "Target span: m00010\u2013m00020.") {
		t.Fatalf("missing target span: %s", plain)
	}
	withTopic := DirectiveText("m00010", "m00020", "old research")
	if !strings.Contains(withTopic, `(topic: "old research")`) {
		t.Fatalf("missing topic: %s", withTopic)
	}
}

func TestParseDecisionAcceptsCleanAnswers(t *testing.T) {
	cases := []struct {
		raw      string
		compress bool
		span     string
		topic    string
	}{
		{`{"compress": false}`, false, "", ""},
		{`{"compress": true}`, true, "", ""},
		{`{"compress": true, "range": "m00010-m00020"}`, true, "m00010-m00020", ""},
		{"```json\n{\"compress\": false}\n```", false, "", ""},
		{`  {"compress": true, "topic": "  old research  "}  `, true, "", "old research"},
	}
	for _, tc := range cases {
		decision, err := ParseDecision(tc.raw)
		if err != nil {
			t.Fatalf("ParseDecision(%q) error: %v", tc.raw, err)
		}
		if decision.Compress != tc.compress || decision.Range != tc.span || decision.Topic != tc.topic {
			t.Fatalf("ParseDecision(%q) = %+v", tc.raw, decision)
		}
	}
	longTopic := strings.Repeat("x", 120)
	decision, err := ParseDecision(`{"compress": true, "topic": "` + longTopic + `"}`)
	if err != nil {
		t.Fatalf("long topic: %v", err)
	}
	if len([]rune(decision.Topic)) != TopicMaxChars {
		t.Fatalf("topic length = %d, want %d", len([]rune(decision.Topic)), TopicMaxChars)
	}
}

func TestParseDecisionRejectsNonVerdicts(t *testing.T) {
	cases := []struct {
		raw    string
		detail string
	}{
		{"", "empty response"},
		{`sure, here you go: {"compress": true}`, "not a bare JSON object"},
		{`[true]`, "not a bare JSON object"},
		{`"no"`, "not a bare JSON object"},
		{`{"compress":`, "not a bare JSON object"},
		{`{"compress": }`, "invalid JSON"},
		{`null`, "not a bare JSON object"},
		{`{"compress": "yes"}`, "compress must be boolean"},
		{`{"compress": null}`, "compress must be boolean"},
		{`{"compress": true, "range": "m10-m20"}`, "malformed range"},
		{`{"compress": true, "range": 42}`, "malformed range"},
		{`{"compress": true, "range": null}`, "malformed range"},
		{`{"compress": true, "topic": 7}`, "topic must be a string"},
		{`{"compress": true, "topic": null}`, "topic must be a string"},
		{`{"compress": true} extra`, "not a bare JSON object"},
	}
	for _, tc := range cases {
		_, err := ParseDecision(tc.raw)
		if err == nil {
			t.Fatalf("ParseDecision(%q) succeeded, want failure", tc.raw)
		}
		if !strings.HasPrefix(err.Error(), tc.detail) {
			t.Fatalf("ParseDecision(%q) error = %q, want prefix %q", tc.raw, err, tc.detail)
		}
	}
}

func TestResolveDecisionRangeFinalizesAgainstLiveView(t *testing.T) {
	ranges := decisionTestRanges()
	cases := []struct {
		name     string
		decision Decision
		start    string
		end      string
		ok       bool
	}{
		{name: "largest live range when no proposal", decision: Decision{Compress: true}, start: "m00010", end: "m00020", ok: true},
		{name: "contained proposal snaps to live endpoints", decision: Decision{Compress: true, Range: "m00030-m00035"}, start: "m00030", end: "m00040", ok: true},
		{name: "cross-range proposal falls back to largest", decision: Decision{Compress: true, Range: "m00015-m00035"}, start: "m00010", end: "m00020", ok: true},
		{name: "out-of-view proposal falls back to largest", decision: Decision{Compress: true, Range: "m00900-m00999"}, start: "m00010", end: "m00020", ok: true},
		{name: "garbage proposal falls back to largest", decision: Decision{Compress: true, Range: "garbage"}, start: "m00010", end: "m00020", ok: true},
		{name: "inverted proposal falls back to largest", decision: Decision{Compress: true, Range: "m00040-m00030"}, start: "m00010", end: "m00020", ok: true},
		{name: "no live range means no target", decision: Decision{Compress: true}, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end, ok := ResolveDecisionRange(tc.decision, ranges)
			if tc.name == "no live range means no target" {
				start, end, ok = ResolveDecisionRange(tc.decision, nil)
			}
			if ok != tc.ok || start != tc.start || end != tc.end {
				t.Fatalf("ResolveDecisionRange = %q..%q,%v want %q..%q,%v", start, end, ok, tc.start, tc.end, tc.ok)
			}
		})
	}
}

func TestExtractDecisionTextPerProtocol(t *testing.T) {
	cases := []struct {
		name     string
		protocol Protocol
		body     string
		want     string
	}{
		{name: "anthropic", protocol: ProtocolAnthropic, body: `{"content":[{"type":"text","text":"{\"compress\": false}"},{"type":"tool_use","name":"x"}]}`, want: `{"compress": false}`},
		{name: "anthropic empty", protocol: ProtocolAnthropic, body: `{"content":[]}`, want: ""},
		{name: "chat", protocol: ProtocolOpenAIChat, body: `{"choices":[{"message":{"content":"{\"compress\": true}"}}]}`, want: `{"compress": true}`},
		{name: "responses output_text", protocol: ProtocolOpenAIResponses, body: `{"output_text":"{\"compress\": true}"}`, want: `{"compress": true}`},
		{name: "responses output blocks", protocol: ProtocolOpenAIResponses, body: `{"output":[{"content":[{"type":"output_text","text":"{\"compress\": false}"}]}]}`, want: `{"compress": false}`},
		{name: "responses empty", protocol: ProtocolOpenAIResponses, body: `{"output":[]}`, want: ""},
		{name: "invalid json", protocol: ProtocolOpenAIChat, body: `{`, want: ""},
	}
	for _, tc := range cases {
		if got := ExtractDecisionText(tc.protocol, []byte(tc.body)); got != tc.want {
			t.Fatalf("%s: ExtractDecisionText = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDecisionRangeRegexRequiresFourDigits(t *testing.T) {
	if _, err := ParseDecision(`{"compress": true, "range": "m10-m20"}`); err == nil {
		t.Fatal("three-digit refs must be rejected")
	}
	if _, err := ParseDecision(`{"compress": true, "range": "m00010 - m00020"}`); err == nil {
		t.Fatal("spaces inside the range must be rejected")
	}
}
