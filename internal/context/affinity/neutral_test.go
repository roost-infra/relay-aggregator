package affinity

import (
	"reflect"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func turnsFor(t *testing.T, protocol core.Protocol, body string) []Turn {
	t.Helper()
	messages, err := ExtractMessages(protocol, []byte(body))
	if err != nil {
		t.Fatalf("ExtractMessages(%s): %v", protocol, err)
	}
	return ProjectMessages(messages)
}

func hashesFor(t *testing.T, protocol core.Protocol, body string) []string {
	t.Helper()
	return ChainHashes(turnsFor(t, protocol, body))
}

func assertSameChain(t *testing.T, want, got []string, label string) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s: chains differ\nwant %v\ngot  %v", label, want, got)
	}
}

func assertDifferentChain(t *testing.T, a, b []string, label string) {
	t.Helper()
	if reflect.DeepEqual(a, b) {
		t.Fatalf("%s: chains unexpectedly equal", label)
	}
}

// The same conversation rendered on OpenAI Chat and Anthropic Messages must
// project to the same turns, even though the tool call, tool result and
// thinking shapes differ completely.
func TestProjectionCrossProtocolToolConversation(t *testing.T) {
	chat := `{
		"model": "gpt-test",
		"messages": [
			{"role": "system", "content": "You are a coding agent."},
			{"role": "user", "content": "Please inspect the repository layout and report the top-level directories."},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "list_dir", "arguments": "{\"path\": \".\", \"depth\": 2}"}}
			]},
			{"role": "tool", "tool_call_id": "call_1", "content": "cmd\nconfigs\ninternal"},
			{"role": "assistant", "content": "The repository has three top-level directories."},
			{"role": "user", "content": "Now read the README and summarize the deployment section."}
		]
	}`
	anthropic := `{
		"model": "claude-test",
		"system": "You are a different coding agent with a rotated prompt.",
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Please inspect the repository layout and report the top-level directories."}]},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "I should list the files first.", "signature": "sig-abc"},
				{"type": "tool_use", "id": "toolu_1", "name": "list_dir", "input": {"depth": 2, "path": "."}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_1", "content": [{"type": "text", "text": "cmd\nconfigs\ninternal"}]}
			]},
			{"role": "assistant", "content": [{"type": "text", "text": "The repository has three top-level directories."}]},
			{"role": "user", "content": "Now read the README and summarize the deployment section."}
		]
	}`
	chatTurns := turnsFor(t, core.ProtocolOpenAIChat, chat)
	anthropicTurns := turnsFor(t, core.ProtocolAnthropic, anthropic)
	if !reflect.DeepEqual(chatTurns, anthropicTurns) {
		t.Fatalf("neutral turns differ\nchat:      %#v\nanthropic: %#v", chatTurns, anthropicTurns)
	}
	if got, want := len(chatTurns), 5; got != want {
		t.Fatalf("turn count = %d, want %d: %#v", got, want, chatTurns)
	}
	// The assistant call turn must drop its thinking text and carry the call.
	call := chatTurns[1]
	if !call.HasCalls || call.Text != "" || len(call.Calls) != 1 {
		t.Fatalf("call turn = %#v", call)
	}
	assertSameChain(t, ChainHashes(chatTurns), ChainHashes(anthropicTurns), "cross-protocol")
}

// A user message carrying several tool_result blocks must split into one tool
// turn per result, matching OpenAI's one-message-per-result render. A text block
// in the same message stays a user turn after the results.
func TestProjectionSplitsMultiToolResult(t *testing.T) {
	anthropic := `{"messages": [
		{"role": "user", "content": "Run both checks and report back with the results please."},
		{"role": "assistant", "content": [
			{"type": "tool_use", "id": "t1", "name": "run", "input": {"cmd": "go build ./..."}},
			{"type": "tool_use", "id": "t2", "name": "run", "input": {"cmd": "go vet ./..."}}
		]},
		{"role": "user", "content": [
			{"type": "tool_result", "tool_use_id": "t1", "content": "build ok"},
			{"type": "tool_result", "tool_use_id": "t2", "content": "vet ok"},
			{"type": "text", "text": "Both checks passed; what should I look at next?"}
		]}
	]}`
	chat := `{"messages": [
		{"role": "user", "content": "Run both checks and report back with the results please."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"id": "c1", "type": "function", "function": {"name": "run", "arguments": "{\"cmd\":\"go build ./...\"}"}},
			{"id": "c2", "type": "function", "function": {"name": "run", "arguments": "{\"cmd\":\"go vet ./...\"}"}}
		]},
		{"role": "tool", "tool_call_id": "c1", "content": "build ok"},
		{"role": "tool", "tool_call_id": "c2", "content": "vet ok"},
		{"role": "user", "content": "Both checks passed; what should I look at next?"}
	]}`
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, chat),
		hashesFor(t, core.ProtocolAnthropic, anthropic),
		"multi tool result")
}

// Environment is out of identity: the leading system run (including per-turn
// harness state), tools and model never enter the chain. Consecutive assistant
// messages merge, and the client's model-change marker is dropped.
func TestProjectionEnvironmentAndClientChurnDropped(t *testing.T) {
	base := `{"model": "gpt-4o", "messages": [
		{"role": "system", "content": "Today is 2026-01-01, cwd=/repo, budget=1000."},
		{"role": "assistant", "content": "Earlier assistant prose that was replayed verbatim."},
		{"role": "assistant", "content": " Continued in a second assistant message by the client."},
		{"role": "user", "content": "Please explain how the session resolver chooses a session."}
	]}`
	changed := `{"model": "claude-sonnet", "tools": [{"type": "function", "function": {"name": "x"}}], "messages": [
		{"role": "system", "content": "Today is 2026-11-18, cwd=/other, budget=999999."},
		{"role": "developer", "content": "Extra leading developer instruction that must be stripped too."},
		{"role": "assistant", "content": "Earlier assistant prose that was replayed verbatim."},
		{"role": "assistant", "content": " Continued in a second assistant message by the client."},
		{"role": "user", "content": "[model changed: gpt-4o -> claude-sonnet]"},
		{"role": "user", "content": "Please explain how the session resolver chooses a session."}
	]}`
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, base),
		hashesFor(t, core.ProtocolOpenAIChat, changed),
		"environment churn")
}

// A system item in the MIDDLE of the history is conversation data, not the
// out-of-band environment run: dropping it would let different conversations
// collide.
func TestProjectionKeepsMidConversationSystemTurn(t *testing.T) {
	withMidSystem := `{"messages": [
		{"role": "system", "content": "Leading environment prompt."},
		{"role": "user", "content": "First actual user question in this conversation."},
		{"role": "system", "content": "A mid-conversation instruction that is part of the history."},
		{"role": "user", "content": "Second actual user question in this conversation."}
	]}`
	withoutMidSystem := `{"messages": [
		{"role": "system", "content": "Leading environment prompt."},
		{"role": "user", "content": "First actual user question in this conversation."},
		{"role": "user", "content": "Second actual user question in this conversation."}
	]}`
	assertDifferentChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, withMidSystem),
		hashesFor(t, core.ProtocolOpenAIChat, withoutMidSystem),
		"mid-conversation system")
}

// Unknown shapes fall back to canonical JSON of the raw message: stable for a
// replay, distinct for different content, and never collapsed into a shared
// placeholder. Transport churn keys are dropped in the fallback.
func TestProjectionUnknownShapesNeverFalseMatch(t *testing.T) {
	a := `{"messages": [
		{"role": "user", "content": "An opening turn with a shape the projection does not model."},
		{"role": "assistant", "content": 12345}
	]}`
	b := `{"messages": [
		{"role": "user", "content": "An opening turn with a shape the projection does not model."},
		{"role": "assistant", "content": 67890}
	]}`
	assertDifferentChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, a),
		hashesFor(t, core.ProtocolOpenAIChat, b),
		"unknown shape distinct")
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, a),
		hashesFor(t, core.ProtocolOpenAIChat, a),
		"unknown shape replay")

	churnA := `{"messages": [
		{"role": "user", "content": "An opening turn with a shape the projection does not model."},
		{"role": "assistant", "content": 12345, "id": "msg_a", "cache_control": {"type": "ephemeral"}}
	]}`
	churnB := `{"messages": [
		{"role": "user", "content": "An opening turn with a shape the projection does not model."},
		{"role": "assistant", "content": 12345, "id": "msg_b", "cache_control": {"type": "persistent"}}
	]}`
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, churnA),
		hashesFor(t, core.ProtocolOpenAIChat, churnB),
		"churn keys")
}

// Tool arguments canonicalize across the wire shapes: JSON string vs object,
// key order, numeric formatting and unparseable fallbacks.
func TestProjectionToolArgumentCanonicalization(t *testing.T) {
	chat := `{"messages": [
		{"role": "user", "content": "Please write the file with these exact settings now."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"id": "a", "type": "function", "function": {"name": "write", "arguments": "{\"b\": 1.50, \"a\": [2, 3], \"path\": \"x\"}"}}
		]}
	]}`
	anthropic := `{"messages": [
		{"role": "user", "content": [{"type": "text", "text": "Please write the file with these exact settings now."}]},
		{"role": "assistant", "content": [
			{"type": "tool_use", "id": "b", "name": "write", "input": {"path": "x", "a": [2, 3], "b": 1.5}}
		]}
	]}`
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, chat),
		hashesFor(t, core.ProtocolAnthropic, anthropic),
		"tool argument canonicalization")

	unparseableChat := `{"messages": [
		{"role": "user", "content": "Please write the file with these exact settings now."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"id": "a", "type": "function", "function": {"name": "write", "arguments": "not json"}}
		]}
	]}`
	unparseableAnthropic := `{"messages": [
		{"role": "user", "content": "Please write the file with these exact settings now."},
		{"role": "assistant", "content": [{"type": "tool_use", "id": "b", "name": "write", "input": "not json"}]}
	]}`
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, unparseableChat),
		hashesFor(t, core.ProtocolAnthropic, unparseableAnthropic),
		"unparseable arguments")

	// Integer precision must never be lost: two nearby large ids are different
	// tool calls, not one.
	hugeA := `{"messages": [
		{"role": "user", "content": "Please write the file with these exact settings now."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"type": "function", "function": {"name": "write", "arguments": "{\"id\": 9007199254740993}"}}
		]}
	]}`
	hugeB := `{"messages": [
		{"role": "user", "content": "Please write the file with these exact settings now."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"type": "function", "function": {"name": "write", "arguments": "{\"id\": 9007199254740992}"}}
		]}
	]}`
	assertDifferentChain(t,
		hashesFor(t, core.ProtocolOpenAIChat, hugeA),
		hashesFor(t, core.ProtocolOpenAIChat, hugeB),
		"numeric precision")
}

// Responses input items map onto the same neutral turns as the other wires.
func TestProjectionResponsesFunctionItems(t *testing.T) {
	responses := `{"input": [
		{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Please inspect the repository layout now."}]},
		{"type": "function_call", "name": "list_dir", "arguments": "{\"path\": \".\"}", "call_id": "c1"},
		{"type": "function_call_output", "call_id": "c1", "output": "cmd\nconfigs\ninternal"}
	]}`
	chat := `{"messages": [
		{"role": "user", "content": "Please inspect the repository layout now."},
		{"role": "assistant", "content": null, "tool_calls": [
			{"type": "function", "function": {"name": "list_dir", "arguments": "{\"path\": \".\"}"}}
		]},
		{"role": "tool", "tool_call_id": "c1", "content": "cmd\nconfigs\ninternal"}
	]}`
	assertSameChain(t,
		hashesFor(t, core.ProtocolOpenAIResponses, responses),
		hashesFor(t, core.ProtocolOpenAIChat, chat),
		"responses items")
}

func TestExtractMessagesRejectsMalformedBodies(t *testing.T) {
	if _, err := ExtractMessages(core.ProtocolOpenAIChat, []byte(`{`)); err == nil {
		t.Fatal("malformed body accepted")
	}
	if _, err := ExtractMessages(core.ProtocolOpenAIChat, []byte(`[]`)); err == nil {
		t.Fatal("non-object body accepted")
	}
	messages, err := ExtractMessages(core.ProtocolAnthropic, []byte(`{"model":"m"}`))
	if err != nil || messages != nil {
		t.Fatalf("missing messages = %v, %v; want nil, nil", messages, err)
	}
}

func TestChainHashesAreProgressiveAndDomainVersioned(t *testing.T) {
	turns := []Turn{{Kind: "user", Text: "hello"}, {Kind: "assistant", Text: "hi"}}
	hashes := ChainHashes(turns)
	if len(hashes) != 2 || hashes[0] == hashes[1] {
		t.Fatalf("hashes = %v", hashes)
	}
	// Prepending a turn changes every subsequent hash (head-anchored identity).
	longer := append([]Turn{{Kind: "user", Text: "prefix"}}, turns...)
	longerHashes := ChainHashes(longer)
	assertDifferentChain(t, hashes, longerHashes[1:], "prepended prefix")
	if Domain != "roost-affinity-v1" {
		t.Fatalf("unexpected domain %q", Domain)
	}
}
