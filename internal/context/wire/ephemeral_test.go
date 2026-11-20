package wire

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func renderedMessages(t *testing.T, body []byte) []any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	messages, _ := doc["messages"].([]any)
	return messages
}

func messageRoles(messages []any) []string {
	roles := make([]string, 0, len(messages))
	for _, message := range messages {
		roles = append(roles, renderedRole(message))
	}
	return roles
}

func userMessage(text string) map[string]any {
	return map[string]any{"role": "user", "content": text}
}

func systemMessage(text string) map[string]any {
	return map[string]any{"role": "system", "content": text}
}

// TestInsertBeforeTrailingSystemRunEmptyAdditions pins the reference's zero-cost
// guard: no additions returns the SAME slice, so a legal shape keeps
// byte-identical bytes and allocates nothing.
func TestInsertBeforeTrailingSystemRunEmptyAdditions(t *testing.T) {
	messages := []any{userMessage("a"), systemMessage("s")}
	got := InsertBeforeTrailingSystemRun(messages, nil)
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(messages).Pointer() {
		t.Fatal("empty additions reallocated the message array")
	}
}

func TestInsertBeforeTrailingSystemRunSplicesBeforeRun(t *testing.T) {
	messages := []any{userMessage("u1"), systemMessage("s1"), systemMessage("s2")}
	additions := []any{userMessage("directive")}

	got := InsertBeforeTrailingSystemRun(messages, additions)
	want := []string{"user", "user", "system", "system"}
	if roles := messageRoles(got); !reflect.DeepEqual(roles, want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	if got[1].(map[string]any)["content"] != "directive" {
		t.Fatalf("directive landed at %#v", got[1])
	}
	// The input array is untouched.
	if roles := messageRoles(messages); !reflect.DeepEqual(roles, []string{"user", "system", "system"}) {
		t.Fatalf("input was mutated: %v", roles)
	}
}

func TestInsertBeforeTrailingSystemRunWithoutRunAppends(t *testing.T) {
	messages := []any{userMessage("u1"), map[string]any{"role": "assistant", "content": "a1"}}
	additions := []any{userMessage("directive"), userMessage("note")}

	got := InsertBeforeTrailingSystemRun(messages, additions)
	plain := append(append([]any{}, messages...), additions...)
	if !reflect.DeepEqual(got, plain) {
		t.Fatalf("no-trailing-run result is not a plain append: %v", got)
	}
}

func TestPlaceEphemeralTail(t *testing.T) {
	messages := []any{userMessage("u1"), systemMessage("s1")}
	additions := []any{userMessage("note"), userMessage("directive")}

	appended := PlaceEphemeralTail(messages, additions, TailAppend)
	if roles := messageRoles(appended); !reflect.DeepEqual(roles, []string{"user", "system", "user", "user"}) {
		t.Fatalf("append placement roles = %v", roles)
	}
	placed := PlaceEphemeralTail(messages, additions, TailBeforeTrailingSystemRun)
	if roles := messageRoles(placed); !reflect.DeepEqual(roles, []string{"user", "user", "user", "system"}) {
		t.Fatalf("trailing-system placement roles = %v", roles)
	}
}

// TestAnthropicRenderPlacementIsByteIdenticalWithoutTrailingRun pins the
// reference's "guard for legal shapes" property on the real renderer: asking
// for the trailing-system placement must not change the bytes of a request
// that has no trailing system run.
func TestAnthropicRenderPlacementIsByteIdenticalWithoutTrailingRun(t *testing.T) {
	adapter, err := NewAdapter(core.ProtocolAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	req.Original = body
	opts := RenderOptions{
		SystemNotes: []string{"standing note"},
		NudgeText:   "[bili-compress-directive] Compressed NOW",
	}
	appended, err := adapter.RenderRequest(req, req.Messages, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.NudgePlacement = TailBeforeTrailingSystemRun
	placed, err := adapter.RenderRequest(req, req.Messages, opts)
	if err != nil {
		t.Fatal(err)
	}
	if string(appended) != string(placed) {
		t.Fatalf("placement changed legal-shape bytes:\nappend: %s\nplaced: %s", appended, placed)
	}
	roles := messageRoles(renderedMessages(t, placed))
	if want := []string{"user", "assistant", "user", "user"}; !reflect.DeepEqual(roles, want) {
		t.Fatalf("rendered roles = %v, want %v", roles, want)
	}
}

func TestRenderedTailPositionAnthropic(t *testing.T) {
	const marker = core.DirectiveMarker
	body := func(messages string) []byte {
		return []byte(`{"model":"m","messages":[` + messages + `]}`)
	}

	last := body(`{"role":"user","content":"u"},{"role":"assistant","content":"a"},{"role":"user","content":"` + marker + ` do it"}`)
	got, err := RenderedTailPosition(core.ProtocolAnthropic, last, marker)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Index != 2 || got.Total != 3 || got.Role != "user" || got.After != 0 || got.AfterSystem != 0 {
		t.Fatalf("last-message position = %+v", got)
	}
	if !got.EphemeralTail() {
		t.Fatal("trailing directive is not reported as the ephemeral tail")
	}

	// A trailing system run may follow the directive (Anthropic allows the run
	// only at the array end — the placement helper preserves exactly that).
	withRun := body(`{"role":"user","content":"` + marker + `"},{"role":"system","content":"s1"},{"role":"system","content":"s2"}`)
	got, err = RenderedTailPosition(core.ProtocolAnthropic, withRun, marker)
	if err != nil {
		t.Fatal(err)
	}
	if got.Index != 0 || got.After != 2 || got.AfterSystem != 2 || !got.EphemeralTail() {
		t.Fatalf("trailing-system position = %+v", got)
	}

	// A user note behind the directive means the directive is buried, not at
	// the ephemeral tail: the engine must refuse to forward it.
	buried := body(`{"role":"user","content":"` + marker + `"},{"role":"user","content":"note"}`)
	got, err = RenderedTailPosition(core.ProtocolAnthropic, buried, marker)
	if err != nil {
		t.Fatal(err)
	}
	if got.Index != 0 || got.After != 1 || got.EphemeralTail() {
		t.Fatalf("buried position = %+v", got)
	}

	missing := body(`{"role":"user","content":"u"}`)
	got, err = RenderedTailPosition(core.ProtocolAnthropic, missing, marker)
	if err != nil {
		t.Fatal(err)
	}
	if got.Found || got.EphemeralTail() || got.Index != -1 {
		t.Fatalf("missing marker position = %+v", got)
	}
}

// TestRenderedTailPositionProtocols covers the two OpenAI lanes, whose marker
// lives in chat messages[].content and responses input[].content[].text.
func TestRenderedTailPositionProtocols(t *testing.T) {
	const marker = core.DirectiveMarker

	chat := []byte(`{"messages":[{"role":"user","content":"u"},{"role":"assistant","content":"a"},{"role":"user","content":"` + marker + ` now"}]}`)
	got, err := RenderedTailPosition(core.ProtocolOpenAIChat, chat, marker)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Index != 2 || !got.EphemeralTail() {
		t.Fatalf("chat position = %+v", got)
	}

	responses := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + marker + ` now"}]},{"type":"function_call_output","call_id":"c1","output":"{}"}]}`)
	got, err = RenderedTailPosition(core.ProtocolOpenAIResponses, responses, marker)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Index != 0 || got.After != 1 || got.EphemeralTail() {
		t.Fatalf("responses position = %+v", got)
	}
}

func TestRenderedTailPositionRejectsBadInput(t *testing.T) {
	if _, err := RenderedTailPosition(core.ProtocolAnthropic, []byte(`not json`), core.DirectiveMarker); err == nil {
		t.Fatal("expected a decode error")
	}
	if _, err := RenderedTailPosition(core.ProtocolAnthropic, []byte(`{}`), ""); err == nil {
		t.Fatal("expected an empty-marker error")
	}
	if _, err := RenderedTailPosition(core.Protocol("unknown"), []byte(`{}`), "m"); err == nil {
		t.Fatal("expected an unsupported-protocol error")
	}
}

// TestRenderedTailPositionIgnoresToolArguments guards the content-free scan:
// a compress call whose arguments happen to quote the marker must not be
// mistaken for the injected directive.
func TestRenderedTailPositionIgnoresToolArguments(t *testing.T) {
	const marker = core.DirectiveMarker
	body := []byte(`{"messages":[{"role":"user","content":"` + marker + `"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"compress","input":{"ranges":[],"note":"` + marker + `"}}]}]}`)
	got, err := RenderedTailPosition(core.ProtocolAnthropic, body, marker)
	if err != nil {
		t.Fatal(err)
	}
	if got.Index != 0 {
		t.Fatalf("marker found inside tool arguments: %+v", got)
	}
}
