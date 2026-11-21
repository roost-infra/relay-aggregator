package core

import (
	"encoding/json"
	"testing"
)

func testConfig() Config {
	return Config{
		Enabled:                true,
		ContextWindow:          200000,
		GrowthFloorTokens:      20000,
		GrowthEffectiveFloor:   0.45,
		FillFloorPct:           0.45,
		PreserveRecentMessages: 3,
		PreserveRecentTokens:   500,
		MaxSummaryTokens:       2000,
		MaxCompressionRatio:    0.9,
		MaxBlocks:              100,
		PromotionThreshold:     3,
		Tier2TriggerTokens:     100000,
		Tier3TriggerTokens:     200000,
	}
}

func testMessage(rawID, role, contentType, text string) Message {
	return Message{RawID: rawID, Role: role, ContentType: contentType, Text: text}
}

func testUser(rawID, text string) Message {
	return testMessage(rawID, "user", "text", text)
}

func testAssistant(rawID, text string) Message {
	return testMessage(rawID, "assistant", "text", text)
}

func testSystem(rawID, text string) Message {
	return testMessage(rawID, "system", "text", text)
}

func testToolCall(rawID, callID, name, args string) Message {
	m := testMessage(rawID, "assistant", "tool-call", args)
	m.ToolCallID = callID
	m.ToolName = name
	return m
}

func testToolResult(rawID, callID, name, output string) Message {
	m := testMessage(rawID, "tool", "tool-result", output)
	m.ToolCallID = callID
	m.ToolName = name
	return m
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	return string(b)
}

func mustProcess(t *testing.T, messages []Message, state State, cfg Config, tokenCount int64) ProcessResult {
	t.Helper()
	return New().ProcessTurn(messages, state, cfg, tokenCount)
}

func refsOf(messages []Message) []string {
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		out = append(out, m.Ref)
	}
	return out
}

func findMessage(messages []Message, rawID string) (Message, bool) {
	for _, m := range messages {
		if m.RawID == rawID {
			return m, true
		}
	}
	return Message{}, false
}

func hasRole(messages []Message, role string) bool {
	for _, m := range messages {
		if m.Role == role {
			return true
		}
	}
	return false
}

func countRole(messages []Message, role string) int {
	n := 0
	for _, m := range messages {
		if m.Role == role {
			n++
		}
	}
	return n
}

func countContentType(messages []Message, contentType string) int {
	n := 0
	for _, m := range messages {
		if m.ContentType == contentType {
			n++
		}
	}
	return n
}

func pairIsComplete(messages []Message) bool {
	calls := make(map[string]bool)
	results := make(map[string]bool)
	for _, m := range messages {
		switch m.ContentType {
		case "tool-call":
			if m.ToolCallID != "" {
				calls[m.ToolCallID] = true
			}
		case "tool-result":
			if m.ToolCallID != "" {
				results[m.ToolCallID] = true
			}
		}
	}
	for id := range calls {
		if !results[id] && !IsContextToolName(toolNameOfCall(messages, id)) {
			return false
		}
	}
	for id := range results {
		if !calls[id] {
			return false
		}
	}
	return true
}

func toolNameOfCall(messages []Message, id string) string {
	for _, m := range messages {
		if m.ContentType == "tool-call" && m.ToolCallID == id {
			return m.ToolName
		}
	}
	return ""
}
