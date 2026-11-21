package acp

import (
	"reflect"
	"testing"
)

func TestMatchToolPattern(t *testing.T) {
	cases := []struct {
		toolName string
		pattern  string
		want     bool
	}{
		{"bash", "bash", true},
		{"Bash", "bash", true},
		{"bash", "BA*", true},
		{"bashful", "bash", false},
		{"read_file", "read*", true},
		{"read_file", "*file", false},
	}
	for _, test := range cases {
		if got := matchToolPattern(test.toolName, test.pattern); got != test.want {
			t.Fatalf("matchToolPattern(%q, %q) = %v", test.toolName, test.pattern, got)
		}
	}
}

func TestToolPathOf(t *testing.T) {
	text := func(value string) *string { return &value }
	skill := "skill"
	read := "read"

	cases := []struct {
		name    string
		message CoreMessage
		want    string
	}{
		{
			name: "skill tool name field",
			message: CoreMessage{
				ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
				ToolName: &skill, Text: text(`{"name":"review-loop"}`),
			},
			want: "skill/review-loop",
		},
		{
			name: "skill tool skill field",
			message: CoreMessage{
				ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
				ToolName: &skill, Text: text(`{"skill":"deploy"}`),
			},
			want: "skill/deploy",
		},
		{
			name: "SKILL.md path anchor",
			message: CoreMessage{
				ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
				ToolName: &read, Text: text(`{"path":"/home/u/skills/review-loop/SKILL.md"}`),
			},
			want: "skill/review-loop",
		},
		{
			name: "escaped windows backslashes",
			message: CoreMessage{
				ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
				ToolName: &read, Text: text(`{"path":"C:\\work\\review-loop\\SKILL.md"}`),
			},
			want: "skill/review-loop",
		},
		{
			name: "single backslash",
			message: CoreMessage{
				ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
				ToolName: &read, Text: text(`C:\work\review-loop\SKILL.md`),
			},
			want: "skill/review-loop",
		},
		{
			name: "plain tool call",
			message: CoreMessage{
				ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
				ToolName: &read, Text: text(`{"path":"/tmp/x"}`),
			},
			want: "read",
		},
		{
			name: "result is bare tool name",
			message: CoreMessage{
				ID: "r1", Role: RoleTool, ContentType: ContentTypeToolResult,
				ToolName: &read, Text: text(`/home/u/skill/SKILL.md`),
			},
			want: "read",
		},
	}
	for _, test := range cases {
		if got := toolPathOf(test.message); got != test.want {
			t.Fatalf("%s: toolPathOf = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestMatchToolPathSegmentSemantics(t *testing.T) {
	cases := []struct {
		path    string
		pattern string
		want    bool
	}{
		{"skill/review-loop", "skill", true},
		{"skill/review-loop", "skill/*", true},
		{"skill/review-loop", "skill/review-loop", true},
		{"skill/review-loop", "skill/review-*", true},
		{"skill/review-loop", "skill/deploy", false},
		{"durable/skill-catalog", "durable", true},
		{"durable/skill-catalog", "durable/*", true},
		{"durable/skill-catalog", "*", true},
		{"read", "read", true},
	}
	for _, test := range cases {
		if got := matchToolPath(test.path, test.pattern); got != test.want {
			t.Fatalf("matchToolPath(%q, %q) = %v", test.path, test.pattern, got)
		}
	}
}

func TestIsMessageProtectedSources(t *testing.T) {
	text := func(value string) *string { return &value }
	compress := "compress"
	bash := "bash"
	marker := "failed-compress-call"
	failedResult := CoreMessage{
		ID: "r1", Role: RoleUser, ContentType: ContentTypeToolResult,
		ToolName: &compress, ToolCallID: text(marker),
		Text: text("[Compression FAILED: nothing applied]"),
	}
	failedCall := CoreMessage{
		ID: "c1", Role: RoleAssistant, ContentType: ContentTypeToolCall,
		ToolName: &compress, ToolCallID: text(marker),
		Text: text(`{"content":[]}`),
	}
	config := DefaultConfig(100000, ConfigOverrides{})
	failed := collectFailedCompressCallIDs([]CoreMessage{failedCall, failedResult}, config)
	if len(failed) != 1 {
		t.Fatalf("failed set = %v", failed)
	}
	if isMessageProtected(failedResult, config, nil) {
		t.Fatal("failed compress result must lose always-protected status")
	}
	if isMessageProtected(failedCall, config, failed) {
		t.Fatal("failed compress call must lose always-protected status")
	}
	protectedCalls := collectProtectedToolCallIDs([]CoreMessage{failedCall, failedResult}, config)
	if len(protectedCalls) != 0 {
		t.Fatalf("failed exchange must not protect calls: %v", protectedCalls)
	}

	okCall := CoreMessage{
		ID: "c2", Role: RoleAssistant, ContentType: ContentTypeToolCall,
		ToolName: &compress, ToolCallID: text("ok-call"), Text: text(`{"content":[]}`),
	}
	okResult := CoreMessage{
		ID: "r2", Role: RoleUser, ContentType: ContentTypeToolResult,
		ToolName: &compress, ToolCallID: text("ok-call"), Text: text("[Compressed m1-m2]"),
	}
	protectedCalls = collectProtectedToolCallIDs([]CoreMessage{okCall, okResult}, config)
	if _, ok := protectedCalls["ok-call"]; !ok {
		t.Fatal("successful compress exchange stays protected")
	}
	if !isMessageProtectedWithPairing(okResult, config, protectedCalls, nil) {
		t.Fatal("pairing should protect the result half")
	}

	normalResult := CoreMessage{
		ID: "r3", Role: RoleTool, ContentType: ContentTypeToolResult,
		ToolName: &bash, ToolCallID: text("bash-call"), Text: text("output"),
	}
	if isMessageProtected(normalResult, config, nil) {
		t.Fatal("ordinary tool result should not be protected")
	}
	protectedConfig := DefaultConfig(100000, ConfigOverrides{ProtectedTools: []string{"vault_*"}})
	vault := "vault_tool"
	vaultResult := CoreMessage{ID: "r4", Role: RoleTool, ContentType: ContentTypeToolResult, ToolName: &vault}
	if !isMessageProtected(vaultResult, protectedConfig, nil) {
		t.Fatal("protectedTools pattern should match")
	}

	virtualConfig := DefaultConfig(100000, ConfigOverrides{
		ProtectedTools: []string{"durable"},
		MessagePathOf: func(msg CoreMessage) *string {
			path := "durable/skill-catalog"
			return &path
		},
	})
	plain := ccrTextMessage("m1", RoleSystem, "skill catalog bytes")
	if !isMessageProtected(plain, virtualConfig, nil) {
		t.Fatal("host-projected virtual path should be protected by protectedTools")
	}

	hostConfig := DefaultConfig(100000, ConfigOverrides{
		IsToolProtected: func(toolName string, toolInputText *string) bool {
			return toolName == "bash"
		},
	})
	if !isMessageProtected(normalResult, hostConfig, nil) {
		t.Fatal("isToolProtected hook should protect")
	}
}

func TestCollectFailedCompressCallIDsPrefixes(t *testing.T) {
	compress := "compress"
	messages := []CoreMessage{
		{ID: "r1", ContentType: ContentTypeToolResult, ToolName: &compress, ToolCallID: ptr("a"), Text: ptr("[Compression FAILED: x]")},
		{ID: "r2", ContentType: ContentTypeToolResult, ToolName: &compress, ToolCallID: ptr("b"), Text: ptr("[Compression refused: x]")},
		{ID: "r3", ContentType: ContentTypeToolResult, ToolName: &compress, ToolCallID: ptr("c"), Text: ptr("[Compression no-op: x]")},
		{ID: "r4", ContentType: ContentTypeToolResult, ToolName: &compress, ToolCallID: ptr("d"), Text: ptr("[Compressed m1-m2]")},
	}
	ids := collectFailedCompressCallIDs(messages, DefaultConfig(100000, ConfigOverrides{}))
	want := map[string]struct{}{"a": {}, "b": {}, "c": {}}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("failed ids = %v", ids)
	}
}
