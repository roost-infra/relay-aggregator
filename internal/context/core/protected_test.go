package core

import (
	"testing"
)

func protectionFixture() []Message {
	return []Message{
		testUser("u1", "first request"),
		testAssistant("a1", "first answer"),
		testAssistant("a2", "working"),
		testToolCall("c1", "call-read", "read", `{"path":"a.go"}`),
		testToolResult("r1", "call-read", "read", "file body"),
		testUser("u2", "second request"),
		testAssistant("a3", "second answer"),
		testUser("u3", "third request"),
	}
}

func TestFirstUserIsPinnedNotHardProtected(t *testing.T) {
	cfg := testConfig()
	msgs := protectionFixture()
	pm := computeProtection(msgs, State{}, cfg)
	info, ok := pm[0]
	if !ok || info.Kind != ProtectionPinned {
		t.Fatalf("first user protection=%+v ok=%v", info, ok)
	}
	if _, hard := pm.hardProtectionReason(0); hard {
		t.Fatal("first user must not block compression")
	}
}

func TestLastUserHardProtected(t *testing.T) {
	cfg := testConfig()
	msgs := protectionFixture()
	pm := computeProtection(msgs, State{}, cfg)
	last := len(msgs) - 1
	kind, hard := pm.hardProtectionReason(last)
	if !hard || kind != ProtectionLastUser {
		t.Fatalf("last user kind=%s hard=%v", kind, hard)
	}
}

func TestRecentMessagesHardProtected(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	msgs := protectionFixture()
	pm := computeProtection(msgs, State{}, cfg)
	for _, idx := range []int{len(msgs) - 2, len(msgs) - 1} {
		if _, hard := pm.hardProtectionReason(idx); !hard {
			t.Fatalf("recent index %d not protected", idx)
		}
	}
	if _, hard := pm.hardProtectionReason(0); hard {
		t.Fatal("old first user should remain pinned-only")
	}
}

func TestRecentTokensHardProtected(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 10
	msgs := []Message{
		testUser("u1", "old "+repeatText("x", 40)),
		testAssistant("a1", "old answer "+repeatText("y", 40)),
		testUser("u2", "new question"),
	}
	pm := computeProtection(msgs, State{}, cfg)
	if _, hard := pm.hardProtectionReason(2); !hard {
		t.Fatal("tail not protected by token window")
	}
	if _, hard := pm.hardProtectionReason(1); !hard {
		t.Fatal("token window should expand backward")
	}
}

func TestContextToolsAlwaysProtectedAndPaired(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	msgs := []Message{
		testUser("u1", "start"),
		testToolCall("c1", "call-compress", "compress", `{"content":[]}`),
		testToolResult("r1", "call-compress", "compress", "[Compressed]"),
		testAssistant("a1", "done"),
		testUser("u2", "next"),
	}
	pm := computeProtection(msgs, State{}, cfg)
	for _, idx := range []int{1, 2} {
		kind, hard := pm.hardProtectionReason(idx)
		if !hard || kind != ProtectionTool {
			t.Fatalf("index %d kind=%s hard=%v", idx, kind, hard)
		}
	}
}

func TestConfiguredProtectedToolsAndPairing(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	cfg.ProtectedTools = []string{"read", "bash*"}
	msgs := []Message{
		testUser("u1", "start"),
		testToolCall("c1", "call-read", "read", "{}"),
		testToolResult("r1", "call-read", "read", "body"),
		testToolCall("c2", "call-bash", "bash", "{}"),
		testToolResult("r2", "call-bash", "Bash", "out"),
		testAssistant("a1", "done"),
		testUser("u2", "next"),
	}
	pm := computeProtection(msgs, State{}, cfg)
	for idx := 1; idx <= 4; idx++ {
		kind, hard := pm.hardProtectionReason(idx)
		if !hard || kind != ProtectionConfigured {
			t.Fatalf("index %d kind=%s hard=%v", idx, kind, hard)
		}
	}
	if _, hard := pm.hardProtectionReason(5); hard {
		t.Fatal("assistant text should not be protected")
	}
}

func TestToolResultProtectedViaPairWhenNameMissing(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	cfg.ProtectedTools = []string{"read"}
	msgs := []Message{
		testUser("u1", "start"),
		testToolCall("c1", "call-read", "read", "{}"),
		{RawID: "r1", Role: "tool", ContentType: "tool-result", ToolCallID: "call-read", Text: "body"},
		testAssistant("a1", "done"),
		testUser("u2", "next"),
	}
	pm := computeProtection(msgs, State{}, cfg)
	kind, hard := pm.hardProtectionReason(2)
	if !hard {
		t.Fatal("result without a name was not protected through pairing")
	}
	if kind != ProtectionConfigured && kind != ProtectionToolPair {
		t.Fatalf("kind=%s", kind)
	}
}

func TestPendingToolCallProtected(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	msgs := []Message{
		testUser("u1", "start"),
		testAssistant("a1", "thinking"),
		testToolCall("c1", "call-pending", "write", "{}"),
	}
	pm := computeProtection(msgs, State{}, cfg)
	kind, hard := pm.hardProtectionReason(2)
	if !hard || kind != ProtectionPending {
		t.Fatalf("pending call kind=%s hard=%v", kind, hard)
	}
}

func TestSummaryProtectedKind(t *testing.T) {
	cfg := testConfig()
	msgs := []Message{
		testUser("u1", "start"),
		{RawID: SummaryMessageID("b1"), Role: "system", ContentType: "text", Text: SummaryHeader + "\nold"},
	}
	pm := computeProtection(msgs, State{}, cfg)
	info := pm[1]
	if info.Kind != ProtectionSummary {
		t.Fatalf("summary kind=%s", info.Kind)
	}
	if _, hard := pm.hardProtectionReason(1); hard {
		t.Fatal("summary should not hard-block range validation")
	}
}

func TestBuildCompressibleRangesSkipsProtectedAndCovered(t *testing.T) {
	cfg := testConfig()
	cfg.PreserveRecentMessages = 2
	cfg.PreserveRecentTokens = 0
	cfg.ProtectedTools = []string{"read"}
	state := State{Blocks: []Block{{
		BlockID: "b1", Tier: 1, Active: true, Summary: "old", EffectiveMessageIDs: []string{"u0"},
	}}}
	msgs := []Message{
		testUser("u0", "covered"),
		testUser("u1", "old one"),
		testAssistant("a1", "old answer"),
		testUser("u2", "old two"),
		testToolCall("c1", "call-read", "read", "{}"),
		testToolResult("r1", "call-read", "read", "body"),
		testAssistant("a3", "recent"),
		testUser("u3", "latest"),
	}
	assignRefs(msgs, &state)
	pm := computeProtection(msgs, state, cfg)
	ranges := buildCompressibleRanges(msgs, state, cfg, pm)
	if len(ranges) == 0 {
		t.Fatal("expected at least one compressible range")
	}
	for _, r := range ranges {
		for _, ref := range []string{r.StartRef, r.EndRef} {
			if ref == "m00001" || ref == "m00006" || ref == "m00008" {
				t.Fatalf("range %+v includes a protected/covered edge", r)
			}
		}
	}
}

func TestProtectionMessageText(t *testing.T) {
	msg := testMessage("x", "tool", "tool-result", "body")
	got := protectionMessage(3, ProtectionRecent, msg, "read")
	if got == "" {
		t.Fatal("empty protection message")
	}
}

func TestMatchToolPattern(t *testing.T) {
	cases := []struct {
		name, pattern string
		want          bool
	}{
		{"read", "read", true},
		{"Read", "read", true},
		{"bash", "bash*", true},
		{"bashful", "bash*", true},
		{"bash", "ba*", true},
		{"read", "wr*", false},
		{"", "read", false},
		{"read", "", false},
		{"mcp__x__read", "read", true},
	}
	for _, tt := range cases {
		if got := MatchToolPattern(tt.name, tt.pattern); got != tt.want {
			t.Errorf("MatchToolPattern(%q,%q)=%v want %v", tt.name, tt.pattern, got, tt.want)
		}
	}
}

func TestIsContextToolName(t *testing.T) {
	yes := []string{"compress", "decompress", "search", "status", "acp_compress", "context_status", "mcp__relay__compress", "search_context", "acp_decompress_block"}
	for _, name := range yes {
		if !IsContextToolName(name) {
			t.Errorf("%q should be a context tool", name)
		}
	}
	no := []string{"read", "write", "bash", "compressor", "statusline", ""}
	for _, name := range no {
		if IsContextToolName(name) {
			t.Errorf("%q should not be a context tool", name)
		}
	}
}

func TestIsCompressionToolName(t *testing.T) {
	for _, name := range []string{"compress", "acp_compress", "context_compress", "mcp__x__compress"} {
		if !IsCompressionToolName(name) {
			t.Errorf("%q should be a compression tool", name)
		}
	}
	for _, name := range []string{"decompress", "search", "status", "read"} {
		if IsCompressionToolName(name) {
			t.Errorf("%q should not be a compression tool", name)
		}
	}
}

func TestIsProtectedMessageConvenience(t *testing.T) {
	cfg := testConfig()
	cfg.ProtectedTools = []string{"read"}
	if !IsProtectedMessage(testToolCall("c", "id", "read", "{}"), cfg) {
		t.Fatal("read call should be protected")
	}
	if !IsProtectedMessage(testToolCall("c", "id", "compress", "{}"), cfg) {
		t.Fatal("compress call should be protected")
	}
	if IsProtectedMessage(testAssistant("a", "text"), cfg) {
		t.Fatal("assistant text should not be protected")
	}
}

func repeatText(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}
