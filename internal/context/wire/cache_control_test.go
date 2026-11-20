package wire

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// cacheTestMessages builds n synthetic stable messages with host ids. Auto
// (content-hash) identity is exercised separately.
func cacheTestMessages(n int) []core.Message {
	out := make([]core.Message, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out = append(out, core.Message{
			RawID:       "cache-msg-" + string(rune('a'+i)),
			Role:        role,
			ContentType: "text",
			Text:        "message body " + string(rune('a'+i)),
		})
	}
	return out
}

func markKeys(messages []core.Message) []string {
	out := make([]string, 0, len(messages))
	for _, msg := range messages {
		out = append(out, core.MessageKey(msg))
	}
	return out
}

// TestComputeAnthropicMessageMarksCumulativeAndCapped is the wire-package port
// of billion-context's #1637 cadence: one new mark per turn on the last stable
// message, marks never retire while their message is live, and the cap stops
// new marks at three (plus the system breakpoint = Anthropic's four).
func TestComputeAnthropicMessageMarksCumulativeAndCapped(t *testing.T) {
	t.Parallel()
	if AnthropicMessageMarkCap != 3 {
		t.Fatalf("AnthropicMessageMarkCap = %d, want 3", AnthropicMessageMarkCap)
	}
	if AnthropicCacheBreakpointBudget != 4 {
		t.Fatalf("AnthropicCacheBreakpointBudget = %d, want 4", AnthropicCacheBreakpointBudget)
	}

	var prev []string
	first := cacheTestMessages(5)
	step := ComputeAnthropicMessageMarks(first, 0, prev)
	if len(step.Marks) != 1 || !step.Marks[core.MessageKey(first[4])] {
		t.Fatalf("first turn marks = %v, want only the last stable key", step.Marks)
	}
	if !reflect.DeepEqual(step.MessageIDs, []string{core.MessageKey(first[4])}) {
		t.Fatalf("first ledger = %v", step.MessageIDs)
	}
	prev = step.MessageIDs

	second := cacheTestMessages(6)
	step = ComputeAnthropicMessageMarks(second, 0, prev)
	if len(step.Marks) != 2 || !step.Marks[core.MessageKey(second[4])] || !step.Marks[core.MessageKey(second[5])] {
		t.Fatalf("second turn marks = %v", step.Marks)
	}
	prev = step.MessageIDs

	// Fill the cap, then grow again: no new mark may be added while none of the
	// covered messages folded away (a rolling drop would mutate the prefix).
	for n := 7; n <= 9; n++ {
		step = ComputeAnthropicMessageMarks(cacheTestMessages(n), 0, prev)
		prev = step.MessageIDs
	}
	if len(step.Marks) != AnthropicMessageMarkCap {
		t.Fatalf("capped marks = %v, want %d", step.Marks, AnthropicMessageMarkCap)
	}
	capped := cacheTestMessages(9)
	for _, idx := range []int{4, 5, 6} {
		if !step.Marks[core.MessageKey(capped[idx])] {
			t.Fatalf("mark for message %d retired without folding: %v", idx, step.Marks)
		}
	}
	for _, idx := range []int{7, 8} {
		if step.Marks[core.MessageKey(capped[idx])] {
			t.Fatalf("mark added above the cap at message %d: %v", idx, step.Marks)
		}
	}
	if len(step.MessageIDs) > AnthropicMessageMarkCap {
		t.Fatalf("ledger grew above the cap: %v", step.MessageIDs)
	}
}

// TestComputeAnthropicMessageMarksRetiresFoldedMessages verifies a mark dies
// only when its message leaves the view, and the freed slot goes to the new
// last stable message.
func TestComputeAnthropicMessageMarksRetiresFoldedMessages(t *testing.T) {
	t.Parallel()
	all := cacheTestMessages(9)
	var prev []string
	for n := 5; n <= 8; n++ {
		prev = ComputeAnthropicMessageMarks(all[:n], 0, prev).MessageIDs
	}
	if len(prev) != 3 {
		t.Fatalf("marks = %v, want the full cap", prev)
	}

	// Message 6 folds; message 8 arrives. Index 4 and 5 survive, 6 is retired
	// and 8 takes the freed slot.
	view := append([]core.Message(nil), all[:6]...)
	view = append(view, all[8])
	step := ComputeAnthropicMessageMarks(view, 0, prev)
	if step.Marks[core.MessageKey(all[6])] {
		t.Fatalf("folded message's mark survived: %v", step.Marks)
	}
	if !step.Marks[core.MessageKey(all[8])] {
		t.Fatalf("new last stable message was not marked: %v", step.Marks)
	}
	for _, idx := range []int{4, 5} {
		if !step.Marks[core.MessageKey(all[idx])] {
			t.Fatalf("surviving mark %d was dropped: %v", idx, step.Marks)
		}
	}
	if len(step.Marks) != 3 {
		t.Fatalf("marks = %v, want 3", step.Marks)
	}
}

// TestComputeAnthropicMessageMarksSkipsEphemeralTails verifies the candidate is
// the last STABLE message, not a trailing nudge/retrieval/note.
func TestComputeAnthropicMessageMarksSkipsEphemeralTails(t *testing.T) {
	t.Parallel()
	messages := cacheTestMessages(5)
	step := ComputeAnthropicMessageMarks(messages, 2, nil)
	if len(step.Marks) != 1 || !step.Marks[core.MessageKey(messages[2])] {
		t.Fatalf("marks = %v, want only the last stable message (index 2)", step.Marks)
	}
	for _, idx := range []int{3, 4} {
		if step.Marks[core.MessageKey(messages[idx])] {
			t.Fatalf("ephemeral tail %d was marked: %v", idx, step.Marks)
		}
	}

	// A view made entirely of ephemeral tails clears the ledger instead of
	// marking anything.
	cleared := ComputeAnthropicMessageMarks(messages, len(messages), []string{core.MessageKey(messages[0])})
	if !cleared.Empty() || len(cleared.MessageIDs) != 0 {
		t.Fatalf("ephemeral-only view = %+v, want empty", cleared)
	}
}

// TestComputeAnthropicMessageMarksStableIdentity verifies a content-hash id
// (no host RawID) retires when the content changes, exactly like the reference
// kernel's canonical message identity.
func TestComputeAnthropicMessageMarksStableIdentity(t *testing.T) {
	t.Parallel()
	messages := []core.Message{
		{Role: "user", ContentType: "text", Text: "first"},
		{Role: "assistant", ContentType: "text", Text: "second"},
	}
	step := ComputeAnthropicMessageMarks(messages, 0, nil)
	oldKey := core.MessageKey(messages[1])
	if !step.Marks[oldKey] {
		t.Fatalf("marks = %v, want auto key %q", step.Marks, oldKey)
	}

	edited := append([]core.Message(nil), messages...)
	edited[1].Text = "second, edited"
	next := ComputeAnthropicMessageMarks(edited, 0, step.MessageIDs)
	newKey := core.MessageKey(edited[1])
	if oldKey == newKey {
		t.Fatal("content-hash identity did not change with the text")
	}
	if next.Marks[oldKey] {
		t.Fatalf("stale content mark survived: %v", next.Marks)
	}
	if !next.Marks[newKey] {
		t.Fatalf("new content was not marked: %v", next.Marks)
	}

	// A host RawID is stable across content edits, so its mark must survive.
	hosted := cacheTestMessages(2)
	step = ComputeAnthropicMessageMarks(hosted, 0, nil)
	hosted[1].Text = "rewritten by the host"
	next = ComputeAnthropicMessageMarks(hosted, 0, step.MessageIDs)
	if !next.Marks[core.MessageKey(hosted[1])] {
		t.Fatalf("host-id mark dropped after edit: %v", next.Marks)
	}
}

// TestComputeAnthropicMessageMarksMetadataRoundTrip covers the reference-shaped
// session metadata ledger (session.metadata.anthropicCacheMarkIds).
func TestComputeAnthropicMessageMarksMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	metadata := map[string]any{}

	first := cacheTestMessages(4)
	step := ComputeAnthropicMessageMarksFromMetadata(first, 0, metadata)
	stored, ok := metadata[AnthropicCacheMarkIDsKey].([]string)
	if !ok {
		t.Fatalf("metadata ledger = %#v, want []string", metadata[AnthropicCacheMarkIDsKey])
	}
	if !reflect.DeepEqual(stored, step.MessageIDs) {
		t.Fatalf("stored ledger = %v, want %v", stored, step.MessageIDs)
	}
	if got := AnthropicCacheMarkIDs(metadata); !reflect.DeepEqual(got, step.MessageIDs) {
		t.Fatalf("decoded ledger = %v, want %v", got, step.MessageIDs)
	}

	// Next turn reads the ledger back and accumulates.
	second := cacheTestMessages(5)
	next := ComputeAnthropicMessageMarksFromMetadata(second, 0, metadata)
	if len(next.Marks) != 2 || !next.Marks[core.MessageKey(second[3])] || !next.Marks[core.MessageKey(second[4])] {
		t.Fatalf("second-turn marks = %v", next.Marks)
	}

	// A foreign producer may store []any or a JSON array; both decode.
	rawIDs := []string{core.MessageKey(second[3]), core.MessageKey(second[4])}
	metadata[AnthropicCacheMarkIDsKey] = []any{rawIDs[0], rawIDs[1], 42, ""}
	if got := AnthropicCacheMarkIDs(metadata); !reflect.DeepEqual(got, rawIDs) {
		t.Fatalf("[]any ledger = %v, want %v", got, rawIDs)
	}
	encoded, err := json.Marshal(rawIDs)
	if err != nil {
		t.Fatal(err)
	}
	metadata[AnthropicCacheMarkIDsKey] = string(encoded)
	if got := AnthropicCacheMarkIDs(metadata); !reflect.DeepEqual(got, rawIDs) {
		t.Fatalf("JSON-string ledger = %v, want %v", got, rawIDs)
	}
	metadata[AnthropicCacheMarkIDsKey] = json.RawMessage(encoded)
	if got := AnthropicCacheMarkIDs(metadata); !reflect.DeepEqual(got, rawIDs) {
		t.Fatalf("RawMessage ledger = %v, want %v", got, rawIDs)
	}

	// Corrupt or foreign shapes degrade to "start fresh".
	for _, corrupt := range []any{42, map[string]any{"x": 1}, "not json"} {
		metadata[AnthropicCacheMarkIDsKey] = corrupt
		if got := AnthropicCacheMarkIDs(metadata); got != nil {
			t.Fatalf("corrupt ledger %#v decoded to %v", corrupt, got)
		}
	}
	if got := AnthropicCacheMarkIDs(nil); got != nil {
		t.Fatalf("nil metadata ledger = %v", got)
	}
	SetAnthropicCacheMarkIDs(nil, rawIDs) // must not panic
}

// TestMessageMarkedAcceptsIDAndRef covers the "marks keyed by message id/ref"
// contract: either stable spelling resolves a mark.
func TestMessageMarkedAcceptsIDAndRef(t *testing.T) {
	t.Parallel()
	msg := core.Message{RawID: "host-1", Ref: "m00001", Role: "user", ContentType: "text", Text: "x"}
	if !messageMarked(msg, map[string]bool{"host-1": true}) {
		t.Fatal("raw id mark not resolved")
	}
	if !messageMarked(msg, map[string]bool{"m00001": true}) {
		t.Fatal("ref mark not resolved")
	}
	if !messageMarked(msg, map[string]bool{core.MessageKey(msg): true}) {
		t.Fatal("MessageKey mark not resolved")
	}
	if messageMarked(msg, map[string]bool{"other": true}) {
		t.Fatal("foreign mark resolved")
	}
	if messageMarked(msg, nil) {
		t.Fatal("nil marks resolved")
	}
}

// TestStampAnthropicSystemCacheControl covers the ported system stamp,
// including the `ours` gate, string→block conversion and client-wins rule.
func TestStampAnthropicSystemCacheControl(t *testing.T) {
	t.Parallel()
	blockA := map[string]any{"type": "text", "text": "head A"}
	blockB := map[string]any{"type": "text", "text": "head B"}
	clientMark := map[string]any{"type": "ephemeral", "ttl": "1h"}
	clientBlock := map[string]any{"type": "text", "text": "client", "cache_control": clientMark}

	cases := []struct {
		name string
		in   any
		ours bool
		want any
	}{
		{"ours false keeps the value", []any{blockA}, false, []any{blockA}},
		{"empty string", "", true, ""},
		{"empty array", []any{}, true, []any{}},
		{"nil", nil, true, nil},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := StampAnthropicSystemCacheControl(tc.in, tc.ours)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Stamp(%#v, %v) = %#v, want %#v", tc.in, tc.ours, got, tc.want)
			}
		})
	}

	// String → one text block with the breakpoint (deterministic shape).
	got := StampAnthropicSystemCacheControl("client head", true)
	blocks, ok := got.([]any)
	if !ok || len(blocks) != 1 {
		t.Fatalf("string stamp = %#v, want one block", got)
	}
	block, _ := blocks[0].(map[string]any)
	if block["type"] != "text" || block["text"] != "client head" {
		t.Fatalf("stamped string block = %#v", block)
	}
	if cc, _ := block["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("stamped string cache_control = %#v", block["cache_control"])
	}

	// Array without a client mark: only the LAST block is stamped, and the
	// input block is not mutated.
	original := []any{blockA, blockB}
	stamped := StampAnthropicSystemCacheControl(original, true)
	stampedBlocks, _ := stamped.([]any)
	if len(stampedBlocks) != 2 {
		t.Fatalf("stamped array = %#v", stamped)
	}
	if _, has := blockA["cache_control"]; has {
		t.Fatalf("input block mutated: %#v", blockA)
	}
	if cc, _ := stampedBlocks[1].(map[string]any)["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("last block not stamped: %#v", stampedBlocks[1])
	}
	if _, has := stampedBlocks[0].(map[string]any)["cache_control"]; has {
		t.Fatalf("non-last block stamped: %#v", stampedBlocks[0])
	}

	// Any client mark wins and is returned untouched.
	clientArray := []any{blockA, clientBlock}
	got = StampAnthropicSystemCacheControl(clientArray, true)
	if !reflect.DeepEqual(got, clientArray) {
		t.Fatalf("client system mark rewritten: %#v", got)
	}
	if !reflect.DeepEqual(clientBlock["cache_control"], clientMark) {
		t.Fatalf("client cache_control changed: %#v", clientBlock["cache_control"])
	}

	// A non-object last block cannot carry a breakpoint; the value is unchanged.
	if got := StampAnthropicSystemCacheControl([]any{blockA, "raw"}, true); !reflect.DeepEqual(got, []any{blockA, "raw"}) {
		t.Fatalf("non-object last block = %#v", got)
	}
}

// TestAnthropicSystemAndToolsSignals covers the #2648 global-scope signal and
// the WC-010 tools rule, including the reference's key-presence semantics.
func TestAnthropicSystemAndToolsSignals(t *testing.T) {
	t.Parallel()
	global := []any{map[string]any{
		"type":          "text",
		"text":          "host",
		"cache_control": map[string]any{"type": "ephemeral", "scope": "global"},
	}}
	ephemeral := []any{map[string]any{
		"type":          "text",
		"text":          "host",
		"cache_control": map[string]any{"type": "ephemeral"},
	}}
	if !AnthropicSystemValueGlobalScope(global) {
		t.Fatal("global scope not detected")
	}
	if AnthropicSystemValueGlobalScope(ephemeral) {
		t.Fatal("ephemeral scope misreported as global")
	}
	if AnthropicSystemValueGlobalScope("string") || AnthropicSystemValueGlobalScope(nil) {
		t.Fatal("string/nil system reported global")
	}
	if !AnthropicSystemValueCarriesCacheControl(global) || !AnthropicSystemValueCarriesCacheControl(ephemeral) {
		t.Fatal("system cache_control presence misdetected")
	}

	body := []byte(`{"model":"m","system":[{"type":"text","text":"h","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[]}`)
	if !AnthropicSystemGlobalScope(body) {
		t.Fatal("body global scope not detected")
	}

	nullMark := []byte(`{"model":"m","tools":[{"name":"x","input_schema":{"type":"object"},"cache_control":null}],"messages":[]}`)
	if !AnthropicToolsCarryCacheControl(nullMark) {
		t.Fatal("explicit null cache_control (key present) not detected")
	}
	if AnthropicToolsCarryCacheControl([]byte(`not json`)) {
		t.Fatal("malformed body reported tools cache_control")
	}
}

// TestAnthropicRenderCacheGolden pins the exact bytes of the cache-preserving
// render. encoding/json sorts object keys, so this golden is deterministic;
// any nondeterministic mark application or key ordering would break it.
func TestAnthropicRenderCacheGolden(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","max_tokens":16,"system":[{"type":"text","text":"head"}],"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"}]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	plan := ComputeAnthropicMessageMarks(req.Messages, 0, nil)
	if len(plan.MessageIDs) != 1 {
		t.Fatalf("ledger = %v, want one mark", plan.MessageIDs)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheMarks:   plan.Marks,
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	want := `{"max_tokens":16,"messages":[{"content":"one","role":"user"},{"content":[{"cache_control":{"type":"ephemeral"},"text":"two","type":"text"}],"role":"assistant"}],"model":"m","system":[{"cache_control":{"type":"ephemeral"},"text":"head","type":"text"}]}`
	if string(out) != want {
		t.Fatalf("golden mismatch\n got: %s\nwant: %s", out, want)
	}
}

// TestAnthropicRenderComputedMarksAndEphemeralTails is the integration test:
// computed marks land only on stable content, system stamping is deterministic,
// the tails never carry a breakpoint and the total stays inside Anthropic's
// four-breakpoint budget.
func TestAnthropicRenderComputedMarksAndEphemeralTails(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{
		"model":"m","max_tokens":32,
		"system":[{"type":"text","text":"head A"},{"type":"text","text":"head B"}],
		"messages":[
			{"role":"user","content":"one"},
			{"role":"assistant","content":"two"},
			{"role":"user","content":"three"},
			{"role":"assistant","content":"four"}
		]
	}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if got, want := len(req.Messages), 4; got != want {
		t.Fatalf("parsed messages = %d, want %d", got, want)
	}
	plan := ComputeAnthropicMessageMarks(req.Messages, 0, nil)
	if len(plan.Marks) != 1 || !plan.Marks[core.MessageKey(req.Messages[3])] {
		t.Fatalf("marks = %v, want the last stable message", plan.Marks)
	}

	opts := RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		SystemNotes:  []string{"[System context update] note"},
		NudgeText:    "nudge text",
		CacheMarks:   plan.Marks,
		CacheSystem:  true,
	}
	out, err := adapter.RenderRequest(req, req.Messages, opts)
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	system := rendered["system"].([]any)
	if len(system) != 2 {
		t.Fatalf("system = %#v", rendered["system"])
	}
	if _, has := system[0].(map[string]any)["cache_control"]; has {
		t.Fatalf("first system block stamped: %#v", system[0])
	}
	if cc, _ := system[1].(map[string]any)["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("last system block not stamped: %#v", system[1])
	}

	messages := rendered["messages"].([]any)
	if len(messages) != 6 {
		t.Fatalf("messages = %d, want 4 stable + note + nudge", len(messages))
	}
	marked := 0
	for i, entry := range messages {
		msg := entry.(map[string]any)
		for _, block := range messageBlocks(msg) {
			if block["cache_control"] == nil {
				continue
			}
			marked++
			if i != 3 {
				t.Fatalf("cache_control landed on message %d, want only 3: %#v", i, msg)
			}
		}
	}
	if marked != 1 {
		t.Fatalf("message breakpoints = %d, want 1", marked)
	}
	// The two ephemeral tails are plain user text without a breakpoint.
	for i := 4; i < len(messages); i++ {
		msg := messages[i].(map[string]any)
		if msg["role"] != "user" || msg["cache_control"] != nil {
			t.Fatalf("tail %d = %#v", i, msg)
		}
		for _, block := range messageBlocks(msg) {
			if block["cache_control"] != nil {
				t.Fatalf("tail %d block carries cache_control: %#v", i, block)
			}
		}
	}
	// System + one message mark = 2 breakpoints, inside the four-block budget.
	if total := 1 + marked; total > AnthropicCacheBreakpointBudget {
		t.Fatalf("breakpoints = %d, above budget %d", total, AnthropicCacheBreakpointBudget)
	}

	// Byte stability: repeated renders of the same inputs are identical, and a
	// marks map built in a different insertion order changes nothing.
	for i := 0; i < 5; i++ {
		again, err := adapter.RenderRequest(req, req.Messages, opts)
		if err != nil {
			t.Fatalf("RenderRequest repeat %d: %v", i, err)
		}
		if !bytes.Equal(again, out) {
			t.Fatalf("render %d differs:\n%s\n%s", i, out, again)
		}
	}
	reordered := map[string]bool{}
	ids := append([]string(nil), plan.MessageIDs...)
	for i := len(ids) - 1; i >= 0; i-- {
		reordered[ids[i]] = true
	}
	opts.CacheMarks = reordered
	again, err := adapter.RenderRequest(req, req.Messages, opts)
	if err != nil {
		t.Fatalf("RenderRequest reordered: %v", err)
	}
	if !bytes.Equal(again, out) {
		t.Fatalf("map insertion order changed bytes:\n%s\n%s", out, again)
	}
}

// TestAnthropicRenderPreservesClientCacheControlExactly verifies a client map
// on a message block survives a render that also names the message, including
// ttl/scope data the relay must not rewrite.
func TestAnthropicRenderPreservesClientCacheControlExactly(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{
		"model":"m","system":"head",
		"messages":[
			{"role":"user","content":[
				{"type":"text","text":"cached","cache_control":{"type":"ephemeral","ttl":"1h"}},
				{"type":"text","text":"plain"}
			]},
			{"role":"assistant","content":"done"}
		]
	}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	marks := map[string]bool{core.MessageKey(req.Messages[0]): true}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheMarks:   marks,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	messages := decodeObject(t, out)["messages"].([]any)
	blocks := messageBlocks(messages[0].(map[string]any))
	if len(blocks) != 2 {
		t.Fatalf("blocks = %#v", blocks)
	}
	clientCC, _ := blocks[0]["cache_control"].(map[string]any)
	if clientCC["type"] != "ephemeral" || clientCC["ttl"] != "1h" {
		t.Fatalf("client cache_control rewritten: %#v", blocks[0]["cache_control"])
	}
	if _, has := blocks[1]["cache_control"]; has {
		t.Fatalf("unmarked block gained a breakpoint: %#v", blocks[1])
	}
}

// TestAnthropicRenderBlockArraySystemAndContent covers the block-array shapes:
// the client's blocks and unknown vendor fields survive, and content-array
// messages keep every block.
func TestAnthropicRenderBlockArraySystemAndContent(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{
		"model":"m",
		"system":[
			{"type":"text","text":"head A","vendor":{"keep":true}},
			{"type":"text","text":"head B"}
		],
		"messages":[
			{"role":"user","content":[
				{"type":"text","text":"one","vendor":{"x":1}},
				{"type":"image","source":{"type":"url","url":"https://example.test/a.png"}}
			]}
		]
	}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	system := rendered["system"].([]any)
	if len(system) != 2 {
		t.Fatalf("system = %#v", system)
	}
	headA := system[0].(map[string]any)
	vendor, _ := headA["vendor"].(map[string]any)
	if vendor["keep"] != true {
		t.Fatalf("system vendor field lost: %#v", headA)
	}
	if cc, _ := system[1].(map[string]any)["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("last system block not stamped: %#v", system[1])
	}
	messages := rendered["messages"].([]any)
	blocks := messageBlocks(messages[0].(map[string]any))
	if len(blocks) != 2 || blocks[0]["type"] != "text" || blocks[1]["type"] != "image" {
		t.Fatalf("content blocks = %#v", blocks)
	}
	blockVendor, _ := blocks[0]["vendor"].(map[string]any)
	if blockVendor["x"] != float64(1) {
		t.Fatalf("content vendor field lost: %#v", blocks[0])
	}
}

// TestAnthropicRenderClientToolsPreserved verifies the tools side of the
// client-managed rule: an existing tools cache_control is never replaced by an
// upsert, and the client-managed render adds no relay breakpoints.
func TestAnthropicRenderClientToolsPreserved(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{
		"model":"m","system":"head",
		"tools":[{
			"name":"client_tool",
			"description":"old",
			"input_schema":{"type":"object"},
			"cache_control":{"type":"ephemeral","ttl":"1h"}
		}],
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if !AnthropicToolsCarryCacheControl(body) {
		t.Fatal("client tools cache_control not detected")
	}
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	// Client-managed session: the engine would pass no marks and no system
	// stamp. Render must leave the system and tools untouched.
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		Tools:        []ToolDef{{Name: "client_tool", Description: "updated", Schema: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	if got, _ := rendered["system"].(string); got != "head" {
		t.Fatalf("system = %#v, want the client string untouched", rendered["system"])
	}
	tools := rendered["tools"].([]any)
	tool := tools[0].(map[string]any)
	if tool["description"] != "updated" {
		t.Fatalf("tool upsert did not apply: %#v", tool)
	}
	cc, _ := tool["cache_control"].(map[string]any)
	if cc["ttl"] != "1h" {
		t.Fatalf("client tools cache_control rewritten: %#v", tool["cache_control"])
	}
	for _, entry := range rendered["messages"].([]any) {
		for _, block := range messageBlocks(entry.(map[string]any)) {
			if block["cache_control"] != nil {
				t.Fatalf("client-managed render added a message breakpoint: %#v", block)
			}
		}
	}
}

// TestAnthropicRenderGlobalScopeStaysUntouched verifies the #2648 signal wires
// through RenderRequest: a global-scope system block already carries the
// client's cache_control, so even a CacheSystem request must forward it
// unchanged.
func TestAnthropicRenderGlobalScopeStaysUntouched(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{
		"model":"m",
		"system":[{"type":"text","text":"host","cache_control":{"type":"ephemeral","scope":"global"}}],
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if !AnthropicSystemGlobalScope(body) {
		t.Fatal("global scope not signalled")
	}
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	original := decodeObject(t, body)
	assertJSONEqual(t, mustJSON(t, rendered["system"]), mustJSON(t, original["system"]))
	messages := rendered["messages"].([]any)
	for _, entry := range messages {
		for _, block := range messageBlocks(entry.(map[string]any)) {
			if block["cache_control"] != nil {
				t.Fatalf("global-scope session gained a message breakpoint: %#v", block)
			}
		}
	}
}

// TestAnthropicRenderMarkBudgetWithSharedHostID covers the Go identity edge
// case: an Anthropic wire message's id is shared by every content block, so a
// single mark would otherwise stamp all four blocks and blow the provider's
// budget. The renderer marks only the last carrier of the identity.
func TestAnthropicRenderMarkBudgetWithSharedHostID(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"head","messages":[
		{"role":"user","id":"wire-1","content":[
			{"type":"text","text":"one"},
			{"type":"text","text":"two"},
			{"type":"text","text":"three"},
			{"type":"text","text":"four"}
		]}
	]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if len(req.Messages) != 4 {
		t.Fatalf("parsed messages = %d", len(req.Messages))
	}
	for _, msg := range req.Messages {
		if msg.RawID != "wire-1" {
			t.Fatalf("raw id = %q, want the shared wire id", msg.RawID)
		}
	}
	plan := ComputeAnthropicMessageMarks(req.Messages, 0, nil)
	if len(plan.Marks) != 1 {
		t.Fatalf("marks = %v, want the shared identity only", plan.Marks)
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheMarks:   plan.Marks,
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages := rendered["messages"].([]any)
	blocks := messageBlocks(messages[0].(map[string]any))
	if len(blocks) != 4 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	marked := 0
	for i, block := range blocks {
		if block["cache_control"] == nil {
			continue
		}
		marked++
		if i != 3 {
			t.Fatalf("mark landed on block %d, want only the last carrier: %#v", i, blocks)
		}
	}
	if marked != 1 {
		t.Fatalf("message breakpoints = %d, want 1", marked)
	}
}

// TestAnthropicRenderMarkBudgetCapsCallerMarks verifies a caller map larger
// than the cap cannot push the body over the provider budget: the latest three
// targets in document order are stamped.
func TestAnthropicRenderMarkBudgetCapsCallerMarks(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"head","messages":[
		{"role":"user","content":"one"},
		{"role":"assistant","content":"two"},
		{"role":"user","content":"three"},
		{"role":"assistant","content":"four"},
		{"role":"user","content":"five"}
	]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	marks := map[string]bool{}
	for _, msg := range req.Messages {
		marks[core.MessageKey(msg)] = true
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheMarks:   marks,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	messages := rendered["messages"].([]any)
	if len(messages) != 5 {
		t.Fatalf("messages = %d", len(messages))
	}
	marked := make([]int, 0, 3)
	for i, entry := range messages {
		for _, block := range messageBlocks(entry.(map[string]any)) {
			if block["cache_control"] != nil {
				marked = append(marked, i)
			}
		}
	}
	if !reflect.DeepEqual(marked, []int{2, 3, 4}) {
		t.Fatalf("marked messages = %v, want the latest three [2 3 4]", marked)
	}
}

// TestAnthropicRenderMaxThreeMessageMarks is the end-to-end cap check: three
// turns fill three message marks, a fourth adds none, and the body never
// exceeds the provider's four-breakpoint budget (system + three messages).
func TestAnthropicRenderMaxThreeMessageMarks(t *testing.T) {
	t.Parallel()
	adapter := NewAnthropicAdapter()
	body := []byte(`{"model":"m","system":"head","messages":[
		{"role":"user","content":"one"},
		{"role":"assistant","content":"two"},
		{"role":"user","content":"three"},
		{"role":"assistant","content":"four"}
	]}`)
	req, err := adapter.ParseRequest(body)
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	// Grow the view one message at a time to fill the cap, as a session does.
	var prev []string
	for n := 1; n <= len(req.Messages)+1; n++ {
		view := req.Messages
		if n <= len(req.Messages) {
			view = req.Messages[:n]
		}
		prev = ComputeAnthropicMessageMarks(view, 0, prev).MessageIDs
	}
	if len(prev) != AnthropicMessageMarkCap {
		t.Fatalf("ledger = %v, want cap %d", prev, AnthropicMessageMarkCap)
	}
	marks := map[string]bool{}
	for _, key := range prev {
		marks[key] = true
	}
	out, err := adapter.RenderRequest(req, req.Messages, RenderOptions{
		StableSystem: &SystemOverride{Value: req.SystemValue},
		CacheMarks:   marks,
		CacheSystem:  true,
	})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	rendered := decodeObject(t, out)
	total := 0
	for _, entry := range rendered["system"].([]any) {
		if entry.(map[string]any)["cache_control"] != nil {
			total++
		}
	}
	for _, entry := range rendered["messages"].([]any) {
		for _, block := range messageBlocks(entry.(map[string]any)) {
			if block["cache_control"] != nil {
				total++
			}
		}
	}
	if total != AnthropicCacheBreakpointBudget {
		t.Fatalf("breakpoints = %d, want %d", total, AnthropicCacheBreakpointBudget)
	}
}
