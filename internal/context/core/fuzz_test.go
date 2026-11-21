package core

import (
	"strings"
	"testing"
)

func FuzzParseCompressRanges(f *testing.F) {
	seeds := []string{
		`{"content":[{"startRef":"m00001","endRef":"m00005","summary":"done"}]}`,
		"```json\n{\"content\":[{\"startRef\":\"m1\",\"endRef\":\"m2\",\"summary\":\"x\"}]}\n```",
		`{"content":[{"startRef":"m1","endRef":"m2","summary":"a"},{"startRef":"m3"`,
		"m00001-m00010 topic\nsummary body",
		"",
		"not json",
		`{"content":null}`,
		`{'content':[{'startRef':'m1','endRef':'m2','summary':'single'}]}`,
		`{"content":[{"startRef":"raw","endRef":"raw2","topic":"topic only"}]}`,
		"用户摘要 m00001 m00002",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 1<<20 {
			t.Skip("input too large for unit fuzz target")
		}
		ranges, err := ParseCompressRanges(raw)
		if err != nil {
			if len(ranges) != 0 {
				t.Fatalf("error with non-empty ranges: %v %+v", err, ranges)
			}
			return
		}
		if len(ranges) == 0 {
			t.Fatal("nil error with no ranges")
		}
		for _, r := range ranges {
			if strings.TrimSpace(r.StartRef) == "" || strings.TrimSpace(r.EndRef) == "" {
				t.Fatalf("recovered range has empty refs: %+v", r)
			}
			if strings.TrimSpace(r.Summary) == "" {
				t.Fatalf("recovered range has empty summary: %+v", r)
			}
		}
		// Parsing must be deterministic.
		ranges2, err2 := ParseCompressRanges(raw)
		if (err2 == nil) != (err == nil) || len(ranges2) != len(ranges) {
			t.Fatalf("non-deterministic parse: %v/%d vs %v/%d", err, len(ranges), err2, len(ranges2))
		}
	})
}

func FuzzProcessTurnDoesNotPanic(f *testing.F) {
	f.Add("user\x00hello\x00assistant\x00world")
	f.Add("")
	f.Add("user\x00first\x00tool-call\x00compress")
	f.Add(strings.Repeat("user\x00", 200))
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 1<<16 {
			t.Skip("input too large")
		}
		parts := strings.Split(raw, "\x00")
		var msgs []Message
		for i := 0; i+2 < len(parts); i += 3 {
			role := parts[i]
			contentType := parts[i+1]
			text := parts[i+2]
			m := Message{
				RawID:       "f" + itoa(i),
				Role:        role,
				ContentType: contentType,
				Text:        text,
			}
			if strings.Contains(contentType, "tool") {
				m.ToolCallID = "call-" + itoa(i)
				m.ToolName = text
			}
			msgs = append(msgs, m)
		}
		cfg := Config{
			Enabled:                true,
			ContextWindow:          int64(len(raw) + 1),
			FillFloorPct:           0.3,
			GrowthFloorTokens:      int64(len(raw) / 2),
			GrowthEffectiveFloor:   0.4,
			PreserveRecentMessages: 2,
			PreserveRecentTokens:   10,
			MaxSummaryTokens:       100,
			MaxCompressionRatio:    0.9,
			MaxBlocks:              4,
			PromotionThreshold:     2,
			Tier2TriggerTokens:     10,
			Tier3TriggerTokens:     20,
		}
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("ProcessTurn panicked: %v", r)
			}
		}()
		res := New().ProcessTurn(msgs, State{}, cfg, int64(len(raw)))
		for i, m := range res.Messages {
			if m.Role == "assistant" && strings.Contains(m.Text, "[ref=") {
				t.Fatalf("assistant message %d was tagged: %q", i, m.Text)
			}
		}
	})
}
