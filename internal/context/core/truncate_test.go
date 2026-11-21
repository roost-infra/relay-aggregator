package core

import (
	"strings"
	"testing"
)

func TestEmergencyTruncateBelowThreshold(t *testing.T) {
	msg := []Message{testUser("u1", strings.Repeat("x", 4000))}
	state := State{}
	out, dropped := emergencyTruncate(msg, &state, testConfig(), 100)
	if len(out) != 1 || len(dropped) != 0 {
		t.Fatalf("unexpected truncation: out=%d dropped=%v", len(out), dropped)
	}
	if out[0].Text != msg[0].Text {
		t.Fatal("text was modified below threshold")
	}
}

func TestEmergencyTruncateNoWindow(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 0
	msg := []Message{testUser("u1", "text")}
	out, _ := emergencyTruncate(msg, &State{}, cfg, 999999)
	if len(out) != 1 {
		t.Fatalf("out=%+v", out)
	}
}

func TestEmergencyTruncateDropsOldestToolPair(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 1000
	cfg.PreserveRecentMessages = 1
	cfg.PreserveRecentTokens = 0
	msgs := []Message{
		testUser("u1", "first"),
		testToolCall("c1", "call-old", "read", strings.Repeat("arg ", 300)),
		testToolResult("r1", "call-old", "read", strings.Repeat("body ", 300)),
		testAssistant("a1", "after"),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	out, dropped := emergencyTruncate(msgs, &state, cfg, 960)
	if _, ok := findMessage(out, "c1"); ok {
		t.Fatalf("old tool call survived: %+v", out)
	}
	if _, ok := findMessage(out, "r1"); ok {
		t.Fatalf("old tool result survived: %+v", out)
	}
	if _, ok := findMessage(out, "u1"); !ok {
		t.Fatal("first user dropped")
	}
	if _, ok := findMessage(out, "u2"); !ok {
		t.Fatal("last user dropped")
	}
	if !pairIsComplete(out) {
		t.Fatalf("pair broken: %+v", out)
	}
	if len(dropped) == 0 {
		t.Fatal("no dropped refs recorded")
	}
}

func TestEmergencyTruncatePreservesRecentPair(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 1000
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a0", strings.Repeat("filler ", 100)),
		testToolCall("c1", "call-recent", "read", "{}"),
		testToolResult("r1", "call-recent", "read", strings.Repeat("body ", 100)),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	out, _ := emergencyTruncate(msgs, &state, cfg, 990)
	if _, ok := findMessage(out, "c1"); !ok {
		t.Fatalf("protected call dropped: %+v", out)
	}
	if _, ok := findMessage(out, "r1"); !ok {
		t.Fatalf("protected result dropped: %+v", out)
	}
	if !pairIsComplete(out) {
		t.Fatalf("pair broken: %+v", out)
	}
}

func TestEmergencyTruncateFoldsOldSpan(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 1000
	cfg.PreserveRecentMessages = 1
	cfg.PreserveRecentTokens = 0
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", strings.Repeat("old work ", 100)),
		testAssistant("a2", strings.Repeat("more work ", 100)),
		testAssistant("a3", strings.Repeat("still old ", 100)),
		testUser("u2", "latest"),
	}
	state := State{}
	assignRefs(msgs, &state)
	out, _ := emergencyTruncate(msgs, &state, cfg, 960)
	found := false
	for _, m := range out {
		if strings.HasPrefix(m.RawID, emergencySummaryID) {
			found = true
			if !strings.Contains(m.Text, "context limit fold") {
				t.Fatalf("fold summary text=%q", m.Text)
			}
		}
	}
	if !found {
		t.Fatalf("no emergency fold summary: %+v", out)
	}
	if _, ok := findMessage(out, "u1"); !ok {
		t.Fatal("first user dropped")
	}
	if _, ok := findMessage(out, "u2"); !ok {
		t.Fatal("last user dropped")
	}
}

func TestEmergencyTruncateHardDropsWhenStillOver(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 1000
	cfg.PreserveRecentMessages = 1
	cfg.PreserveRecentTokens = 0
	var msgs []Message
	msgs = append(msgs, testUser("u1", "first"))
	for i := 0; i < 2; i++ {
		msgs = append(msgs, testAssistant("a"+itoa(i), strings.Repeat("old ", 200)))
	}
	msgs = append(msgs, testUser("u2", "latest"))
	state := State{}
	assignRefs(msgs, &state)
	out, dropped := emergencyTruncate(msgs, &state, cfg, 100000)
	if _, ok := findMessage(out, "u1"); !ok {
		t.Fatal("first user dropped under hard truncation")
	}
	if _, ok := findMessage(out, "u2"); !ok {
		t.Fatal("last user dropped under hard truncation")
	}
	if len(dropped) == 0 {
		t.Fatal("hard truncation dropped nothing")
	}
	if len(out) >= len(msgs) {
		t.Fatalf("output did not shrink: %d -> %d", len(msgs), len(out))
	}
}

func TestEmergencyTruncateNeverBreaksPair(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 500
	cfg.PreserveRecentMessages = 1
	cfg.PreserveRecentTokens = 0
	var msgs []Message
	msgs = append(msgs, testUser("u1", "first"))
	for i := 0; i < 5; i++ {
		id := "call-" + itoa(i)
		msgs = append(msgs,
			testToolCall("c"+itoa(i), id, "read", strings.Repeat("arg ", 50)),
			testToolResult("r"+itoa(i), id, "read", strings.Repeat("body ", 50)),
			testAssistant("a"+itoa(i), "ok"),
		)
	}
	msgs = append(msgs, testUser("u2", "latest"))
	state := State{}
	assignRefs(msgs, &state)
	out, _ := emergencyTruncate(msgs, &state, cfg, 490)
	if !pairIsComplete(out) {
		t.Fatalf("pair incomplete after truncation: %+v", out)
	}
	if _, ok := findMessage(out, "u1"); !ok {
		t.Fatal("first user dropped")
	}
	if _, ok := findMessage(out, "u2"); !ok {
		t.Fatal("last user dropped")
	}
}

func TestEmergencyTruncateEmptyInput(t *testing.T) {
	out, dropped := emergencyTruncate(nil, &State{}, testConfig(), 999999)
	if len(out) != 0 || len(dropped) != 0 {
		t.Fatalf("out=%+v dropped=%v", out, dropped)
	}
}

func TestProcessTurnEmergencyTruncationIntegration(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 1000
	cfg.PreserveRecentMessages = 1
	cfg.PreserveRecentTokens = 0
	var msgs []Message
	msgs = append(msgs, testUser("u1", "first question"))
	for i := 0; i < 10; i++ {
		msgs = append(msgs, testAssistant("a"+itoa(i), strings.Repeat("old answer ", 200)))
	}
	msgs = append(msgs, testUser("u2", "latest question"))
	before := CountMessagesTokens(msgs)
	res := mustProcess(t, msgs, State{}, cfg, 990)
	after := CountMessagesTokens(res.Messages)
	if after >= before {
		t.Fatalf("emergency truncation did not shrink: %d -> %d", before, after)
	}
	if _, ok := findMessage(res.Messages, "u1"); !ok {
		t.Fatal("first user dropped by ProcessTurn")
	}
	if _, ok := findMessage(res.Messages, "u2"); !ok {
		t.Fatal("last user dropped by ProcessTurn")
	}
	if !pairIsComplete(res.Messages) {
		t.Fatalf("pairs broken: %+v", res.Messages)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
