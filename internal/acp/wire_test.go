package acp

import (
	"sort"
	"testing"
)

// Representative Go ports of the upstream kernel wire unit tests
// (kernel/tests/wire-*.test.ts, compress-detect.test.ts,
// cross-protocol-identity.test.ts). The golden fixture pins byte/structural
// parity; these tests pin the behavioral invariants the module docs promise.

func wireBody(pairs ...any) any {
	return wireObjectOf(pairs...)
}

func wireIDs(messages []CoreMessage) []string {
	ids := make([]string, len(messages))
	for index, message := range messages {
		ids[index] = message.ID
	}
	return ids
}

func wireShape(messages []CoreMessage) []string {
	shape := make([]string, len(messages))
	for index, message := range messages {
		toolName := ""
		if message.ToolName != nil {
			toolName = *message.ToolName
		}
		shape[index] = string(message.Role) + "/" + string(message.ContentType) + ":" + toolName
	}
	return shape
}

func wireText(message CoreMessage) string {
	if message.Text == nil {
		return ""
	}
	return *message.Text
}

func TestWireCrossProtocolIdentity(t *testing.T) {
	const userText = "list the files, then read package.json"
	anthropicBody := wireBody(
		"model", "claude-x",
		"system", "be terse",
		"messages", &jsArray{items: []any{
			wireBody("role", "user", "content", userText),
			wireBody("role", "assistant", "content", &jsArray{items: []any{
				wireBody("type", "tool_use", "id", "tu_a", "name", "bash", "input", wireBody("cmd", "ls")),
			}}),
			wireBody("role", "user", "content", &jsArray{items: []any{
				wireBody("type", "tool_result", "tool_use_id", "tu_a", "content", "a.ts\nb.ts"),
			}}),
			wireBody("role", "assistant", "content", "done"),
		}},
	)
	openaiBody := wireBody(
		"model", "gpt-x",
		"messages", &jsArray{items: []any{
			wireBody("role", "system", "content", "be terse"),
			wireBody("role", "user", "content", userText),
			wireBody("role", "assistant", "content", nil, "tool_calls", &jsArray{items: []any{
				wireBody("id", "call_xyz", "type", "function", "function", wireBody("name", "bash", "arguments", `{"cmd":"ls"}`)),
			}}),
			wireBody("role", "tool", "tool_call_id", "call_xyz", "content", "a.ts\nb.ts"),
			wireBody("role", "assistant", "content", "done"),
		}},
	)
	responsesBody := wireBody(
		"model", "gpt-x",
		"instructions", "be terse",
		"input", &jsArray{items: []any{
			wireBody("type", "message", "role", "user", "content", userText),
			wireBody("type", "function_call", "call_id", "fc_9", "name", "bash", "arguments", `{"cmd":"ls"}`),
			wireBody("type", "function_call_output", "call_id", "fc_9", "output", "a.ts\nb.ts"),
			wireBody("type", "message", "role", "assistant", "content", "done"),
		}},
	)
	googleBody := wireBody(
		"systemInstruction", wireBody("parts", &jsArray{items: []any{wireBody("text", "be terse")}}),
		"contents", &jsArray{items: []any{
			wireBody("role", "user", "parts", &jsArray{items: []any{wireBody("text", userText)}}),
			wireBody("role", "model", "parts", &jsArray{items: []any{
				wireBody("functionCall", wireBody("name", "bash", "args", wireBody("cmd", "ls"), "id", "call_g")),
			}}),
			wireBody("role", "user", "parts", &jsArray{items: []any{
				wireBody("functionResponse", wireBody("name", "bash", "response", wireBody("output", "a.ts\nb.ts"), "id", "call_g")),
			}}),
			wireBody("role", "model", "parts", &jsArray{items: []any{wireBody("text", "done")}}),
		}},
	)

	cores := [][]CoreMessage{
		AnthropicToCore(anthropicBody).Msgs,
		OpenAIToCore(openaiBody).Msgs,
		ResponsesToCore(responsesBody).Msgs,
		GoogleToCore(googleBody).Msgs,
	}
	wantShape := []string{"user/text:", "assistant/tool-call:bash", "tool/tool-result:bash", "assistant/text:"}
	for index, messages := range cores {
		shape := wireShape(messages)
		if len(shape) != len(wantShape) {
			t.Fatalf("codec %d shape = %v, want %v", index, shape, wantShape)
		}
		for position := range wantShape {
			if shape[position] != wantShape[position] {
				t.Fatalf("codec %d shape = %v, want %v", index, shape, wantShape)
			}
		}
		if got := wireText(messages[0]); got != userText {
			t.Fatalf("codec %d first text = %q", index, got)
		}
		if got := wireText(messages[3]); got != "done" {
			t.Fatalf("codec %d last text = %q", index, got)
		}
	}
	wantIDs := wireIDs(cores[0])
	for index := 1; index < len(cores); index++ {
		got := wireIDs(cores[index])
		if len(got) != len(wantIDs) {
			t.Fatalf("codec %d ids = %v, want %v", index, got, wantIDs)
		}
		for position := range wantIDs {
			if got[position] != wantIDs[position] {
				t.Fatalf("codec %d ids = %v, want %v", index, got, wantIDs)
			}
		}
	}
}

func TestWireImagePartIdentity(t *testing.T) {
	const imageData = "aGVsbG8="
	anthropicBody := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", &jsArray{items: []any{
			wireBody("type", "text", "text", "see this"),
			wireBody("type", "image", "source", wireBody("type", "base64", "media_type", "image/png", "data", imageData)),
		}}),
	}})
	openaiBody := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", &jsArray{items: []any{
			wireBody("type", "text", "text", "see this"),
			wireBody("type", "image_url", "image_url", wireBody("url", "data:image/png;base64,"+imageData)),
		}}),
	}})
	responsesBody := wireBody("input", &jsArray{items: []any{
		wireBody("type", "message", "role", "user", "content", &jsArray{items: []any{
			wireBody("type", "input_text", "text", "see this"),
			wireBody("type", "input_image", "image_url", "data:image/png;base64,"+imageData),
		}}),
	}})
	googleBody := wireBody("contents", &jsArray{items: []any{
		wireBody("role", "user", "parts", &jsArray{items: []any{
			wireBody("text", "see this"),
			wireBody("inlineData", wireBody("mimeType", "image/png", "data", imageData)),
		}}),
	}})

	cores := [][]CoreMessage{
		AnthropicToCore(anthropicBody).Msgs,
		OpenAIToCore(openaiBody).Msgs,
		ResponsesToCore(responsesBody).Msgs,
		GoogleToCore(googleBody).Msgs,
	}
	for index, messages := range cores {
		if len(messages) != 2 {
			t.Fatalf("codec %d produced %d cores, want 2", index, len(messages))
		}
		if wireText(messages[0]) != "see this" || wireText(messages[1]) != CanonicalImageText {
			t.Fatalf("codec %d texts = %q, %q", index, wireText(messages[0]), wireText(messages[1]))
		}
		if messages[1].ImageBase64 == nil || *messages[1].ImageBase64 != imageData {
			t.Fatalf("codec %d image base64 lost", index)
		}
		if messages[1].ImageMediaType == nil || *messages[1].ImageMediaType != "image/png" {
			t.Fatalf("codec %d image media type lost", index)
		}
	}
	wantIDs := wireIDs(cores[0])
	for index := 1; index < len(cores); index++ {
		got := wireIDs(cores[index])
		if got[0] != wantIDs[0] || got[1] != wantIDs[1] {
			t.Fatalf("codec %d ids = %v, want %v", index, got, wantIDs)
		}
	}
}

func TestWireCanonicalToolArgsKeyOrder(t *testing.T) {
	anthropicBody := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", "go"),
		wireBody("role", "assistant", "content", &jsArray{items: []any{
			wireBody("type", "tool_use", "id", "tu_1", "name", "edit", "input", wireBody("file", "a.ts", "line", float64(3))),
		}}),
	}})
	openaiBody := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", "go"),
		wireBody("role", "assistant", "tool_calls", &jsArray{items: []any{
			wireBody("id", "call_1", "type", "function", "function", wireBody("name", "edit", "arguments", `{"line":3,"file":"a.ts"}`)),
		}}),
	}})
	anthropicMessages := AnthropicToCore(anthropicBody).Msgs
	openaiMessages := OpenAIToCore(openaiBody).Msgs
	if len(anthropicMessages) != 2 || len(openaiMessages) != 2 {
		t.Fatalf("unexpected core counts: %d/%d", len(anthropicMessages), len(openaiMessages))
	}
	if anthropicMessages[1].ID != openaiMessages[1].ID {
		t.Fatalf("key order changed the id: %q vs %q", anthropicMessages[1].ID, openaiMessages[1].ID)
	}
	if wireText(anthropicMessages[1]) != `{"file":"a.ts","line":3}` {
		t.Fatalf("anthropic tool text = %q", wireText(anthropicMessages[1]))
	}
	if wireText(openaiMessages[1]) != `{"line":3,"file":"a.ts"}` {
		t.Fatalf("openai tool text = %q", wireText(openaiMessages[1]))
	}
}

func TestWireClusterCounterDuplicates(t *testing.T) {
	body := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", "ok"),
		wireBody("role", "user", "content", "do work"),
		wireBody("role", "user", "content", "ok"),
	}})
	messages := AnthropicToCore(body).Msgs
	var okIDs []string
	for _, message := range messages {
		if wireText(message) == "ok" {
			okIDs = append(okIDs, message.ID)
		}
	}
	if len(okIDs) != 2 || okIDs[0] == okIDs[1] {
		t.Fatalf("duplicate ids = %v", okIDs)
	}
	if okIDs[0] != "h_"+HashID("user|text|||ok") {
		t.Fatalf("first duplicate id = %q", okIDs[0])
	}
	if okIDs[1] != okIDs[0]+"_1" {
		t.Fatalf("second duplicate id = %q", okIDs[1])
	}
}

func TestWireReasoningEchoRoundTrip(t *testing.T) {
	roundTrip := func(messages []any) []any {
		body := wireBody("messages", &jsArray{items: messages})
		return CoreToOpenAI(OpenAIToCore(body).Msgs)
	}
	blank := roundTrip([]any{
		wireBody(
			"role", "assistant",
			"content", ".",
			"reasoning_content", "",
			"tool_calls", &jsArray{items: []any{
				wireBody("id", "call_bash", "type", "function", "function", wireBody("name", "bash", "arguments", `{"cmd":"ls"}`)),
			}},
		),
		wireBody("role", "tool", "tool_call_id", "call_bash", "content", "ok"),
	})
	if !wireHas(blank[0], "reasoning_content") {
		t.Fatalf("blank reasoning_content key must be re-emitted")
	}
	if value, _ := wireGetString(blank[0], "reasoning_content"); value != "" {
		t.Fatalf("blank reasoning_content = %q", value)
	}
	absent := roundTrip([]any{
		wireBody(
			"role", "assistant",
			"content", ".",
			"tool_calls", &jsArray{items: []any{
				wireBody("id", "call_bash", "type", "function", "function", wireBody("name", "bash", "arguments", `{"cmd":"ls"}`)),
			}},
		),
		wireBody("role", "tool", "tool_call_id", "call_bash", "content", "ok"),
	})
	if wireHas(absent[0], "reasoning_content") {
		t.Fatalf("absent reasoning_content must not be invented")
	}
	inline := roundTrip([]any{
		wireBody(
			"role", "assistant",
			"content", "<think>\nreasoned about it\n</think>\n\n\nanswer",
			"reasoning_content", "",
		),
	})
	if value, _ := wireGetString(inline[0], "reasoning_content"); value != "reasoned about it" {
		t.Fatalf("inline reasoning_content = %q", value)
	}
	if value, _ := wireGetString(inline[0], "content"); value != "\n\nanswer" {
		t.Fatalf("inline content = %q", value)
	}
	// The inline form and the field form of one turn share the same core ids.
	inlineBody := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", "q"),
		wireBody("role", "assistant", "content", "<think>\nplan\n</think>\nanswer"),
	}})
	fieldBody := wireBody("messages", &jsArray{items: []any{
		wireBody("role", "user", "content", "q"),
		wireBody("role", "assistant", "content", "answer", "reasoning_content", "plan"),
	}})
	inlineIDs := wireIDs(OpenAIToCore(inlineBody).Msgs)
	fieldIDs := wireIDs(OpenAIToCore(fieldBody).Msgs)
	if len(inlineIDs) != len(fieldIDs) {
		t.Fatalf("inline/field core counts differ: %v vs %v", inlineIDs, fieldIDs)
	}
	for index := range inlineIDs {
		if inlineIDs[index] != fieldIDs[index] {
			t.Fatalf("inline/field ids differ: %v vs %v", inlineIDs, fieldIDs)
		}
	}
}

func TestWireOpenAISummaryCarrier(t *testing.T) {
	messages := []CoreMessage{
		{ID: "acp_summary_b1", Role: RoleUser, ContentType: ContentTypeText, Text: stringPtr("summary carrier")},
		{ID: "h_u2", Role: RoleUser, ContentType: ContentTypeText, Text: stringPtr("after summary")},
	}
	wire := CoreToOpenAI(messages)
	if len(wire) != 2 {
		t.Fatalf("wire = %s", mustJSON(t, wire))
	}
	if role, _ := wireGetString(wire[0], "role"); role != "user" {
		t.Fatalf("summary carrier role = %q", role)
	}
	if content, _ := wireGetString(wire[0], "content"); content != "summary carrier" {
		t.Fatalf("summary carrier content = %q", content)
	}
	if content, _ := wireGetString(wire[1], "content"); content != "after summary" {
		t.Fatalf("second content = %q", content)
	}
}

func TestWireAnthropicSystemHeal(t *testing.T) {
	input := []any{
		wireBody("role", "user", "content", "u"),
		wireBody("role", "system", "content", "late directive"),
		wireBody("role", "user", "content", "u2"),
	}
	healed := HealAnthropicSystemPositions(input)
	if len(healed) != 3 {
		t.Fatalf("healed = %s", mustJSON(t, healed))
	}
	if role, _ := wireGetString(healed[1], "role"); role != "user" {
		t.Fatalf("illegal system was not demoted: %s", mustJSON(t, healed))
	}
	if role, _ := wireGetString(healed[0], "role"); role != "user" {
		t.Fatalf("input was mutated: %s", mustJSON(t, healed))
	}
	legal := []any{
		wireBody("role", "user", "content", "u"),
		wireBody("role", "system", "content", "control"),
		wireBody("role", "assistant", "content", "a"),
	}
	healedLegal := HealAnthropicSystemPositions(legal)
	if len(healedLegal) != 3 {
		t.Fatalf("legal heal changed shape: %s", mustJSON(t, healedLegal))
	}
	if role, _ := wireGetString(healedLegal[1], "role"); role != "system" {
		t.Fatalf("legal mid system was demoted: %s", mustJSON(t, healedLegal))
	}
	// Empty additions return the SAME slice, no allocation.
	if got := InsertBeforeTrailingSystemRun(legal, nil); len(got) != len(legal) {
		t.Fatalf("empty insert changed shape")
	}
	inserted := InsertBeforeTrailingSystemRun(
		[]any{
			wireBody("role", "user", "content", "u"),
			wireBody("role", "system", "content", "tail"),
		},
		[]any{wireBody("role", "user", "content", "note")},
	)
	if role, _ := wireGetString(inserted[1], "role"); role != "user" {
		t.Fatalf("insert did not land before the trailing system run: %s", mustJSON(t, inserted))
	}
	if role, _ := wireGetString(inserted[2], "role"); role != "system" {
		t.Fatalf("trailing system run moved: %s", mustJSON(t, inserted))
	}
}

func TestWireGoogleUserPartOrder(t *testing.T) {
	parts := []any{
		wireBody("functionResponse", wireBody("name", "f", "response", wireBody())),
		wireBody("text", "tail"),
	}
	normalized := NormalizeGoogleUserPartOrder(parts, "")
	if len(normalized) != 2 {
		t.Fatalf("normalized = %s", mustJSON(t, normalized))
	}
	if text, ok := wireGetString(normalized[0], "text"); !ok || text != "tail" {
		t.Fatalf("text did not move first: %s", mustJSON(t, normalized))
	}
	if got := NormalizeGoogleUserPartOrder(parts, "claude-3"); len(got) != 2 {
		t.Fatalf("claude target order changed")
	} else if text, _ := wireGetString(got[0], "text"); text != "" {
		t.Fatalf("claude target text moved first: %s", mustJSON(t, got))
	}
	signed := []any{
		wireBody("functionResponse", wireBody("name", "f", "response", wireBody())),
		wireBody("text", "signed", "thoughtSignature", "sig"),
	}
	if got := NormalizeGoogleUserPartOrder(signed, ""); got[0] == nil {
		t.Fatalf("signed order")
	} else if text, _ := wireGetString(got[0], "text"); text != "" {
		t.Fatalf("signed text moved: %s", mustJSON(t, got))
	}
}

func TestWireResponsesUserRunVerbatim(t *testing.T) {
	body := wireBody("input", &jsArray{items: []any{
		wireBody("type", "message", "role", "user", "content", &jsArray{items: []any{
			wireBody("type", "input_text", "text", "see this"),
			wireBody("type", "input_image", "image_url", "data:image/png;base64,aGVsbG8="),
		}}),
	}})
	projection := ResponsesToCore(body)
	if len(projection.Msgs) != 2 {
		t.Fatalf("split cores = %d", len(projection.Msgs))
	}
	verbatim := CoreToResponses(projection.Msgs, projection.CustomToolCallIDs)
	if len(verbatim) != 1 {
		t.Fatalf("verbatim rebuild = %s", mustJSON(t, verbatim))
	}
	if content, ok := wireArrayItems(wireGet(verbatim[0], "content")); !ok || len(content) != 2 {
		t.Fatalf("verbatim content = %s", mustJSON(t, verbatim))
	}
	partial := CoreToResponses(projection.Msgs[:1], projection.CustomToolCallIDs)
	if len(partial) != 1 {
		t.Fatalf("partial rebuild = %s", mustJSON(t, partial))
	}
	if partialText, ok := wireGetString(partial[0], "content"); !ok || partialText != "see this" {
		t.Fatalf("partial content = %s", mustJSON(t, partial))
	}
}

func TestWireFormatsRoundTrip(t *testing.T) {
	probe := wireBody("system", "s", "messages", &jsArray{items: []any{wireBody("role", "user", "content", "hi")}})
	if got, ok := DetectWireFormat(probe); !ok || got != WireFormatAnthropic {
		t.Fatalf("DetectWireFormat = %v/%v", got, ok)
	}
	if IsWireFormat("anthropic") != true || IsWireFormat(42) != false {
		t.Fatalf("IsWireFormat mismatch")
	}
}

func TestWireOrderedJSONModel(t *testing.T) {
	parsed, ok := ParseWireJSON(`{"b":1,"a":{"z":[1,2]},"n":1e21}`)
	if !ok {
		t.Fatalf("ParseWireJSON failed")
	}
	if got := StringifyWireJSON(parsed); got != `{"b":1,"a":{"z":[1,2]},"n":1e+21}` {
		t.Fatalf("StringifyWireJSON = %q", got)
	}
}

// TestWireRoundTripIDStability pins the lossless-rebuild invariant through the
// Go JSON writer: parse → rebuild → stringify → parse must recover the same
// core ids (and texts/content types) for every codec. This exercises the bytes
// the port would put back on the wire, not just the in-memory cores.
func TestWireRoundTripIDStability(t *testing.T) {
	cases := []struct {
		name     string
		codec    string
		wrapper  string
		bodyText string
		parse    func(any) []CoreMessage
		rebuild  func([]CoreMessage) any
	}{
		{
			name: "anthropic", codec: "anthropic", wrapper: "messages",
			parse: func(body any) []CoreMessage { return AnthropicToCore(body).Msgs },
			rebuild: func(messages []CoreMessage) any {
				return &jsArray{items: CoreToAnthropic(messages, nil)}
			},
		},
		{
			name: "openai", codec: "openai", wrapper: "messages",
			parse: func(body any) []CoreMessage { return OpenAIToCore(body).Msgs },
			rebuild: func(messages []CoreMessage) any {
				return &jsArray{items: CoreToOpenAI(messages)}
			},
		},
		{
			name: "responses", codec: "responses", wrapper: "input",
			parse: func(body any) []CoreMessage { return ResponsesToCore(body).Msgs },
			rebuild: func(messages []CoreMessage) any {
				return &jsArray{items: CoreToResponses(messages, nil)}
			},
		},
		{
			name: "google", codec: "google", wrapper: "contents",
			parse: func(body any) []CoreMessage { return GoogleToCore(body).Msgs },
			rebuild: func(messages []CoreMessage) any {
				return &jsArray{items: CoreToGoogle(messages, "")}
			},
		},
	}
	// Alternating-role histories are the shapes every wire accepts and the ones
	// whose rebuild is lossless. Consecutive assistant cores legitimately MERGE
	// into one wire message (upstream coreToOpenai/coreToAnthropic behavior), so
	// those corpus cases are excluded from the identity round trip.
	lossless := map[string]map[string]struct{}{
		"anthropic": {"comprehensive": {}, "simple": {}},
		"openai":    {"plain": {}, "image only": {}, "opaque leading and trailing": {}},
		"responses": {"plain": {}, "string input": {}, "image only": {}},
		"google":    {"comprehensive": {}, "pairing": {}, "system instruction": {}},
	}
	for _, testCase := range cases {
		allowed := lossless[testCase.codec]
		for _, rawCase := range fixtureList(t, testCase.codec, "parse") {
			object := rawCase.(map[string]any)
			if _, ok := allowed[object["name"].(string)]; !ok {
				continue
			}
			body, ok := ParseWireJSON(object["bodyText"].(string))
			if !ok {
				t.Fatalf("%s: body is not JSON", testCase.name)
			}
			messages := testCase.parse(body)
			if len(messages) == 0 {
				continue
			}
			rebuilt := testCase.rebuild(messages)
			wireJSON := StringifyWireJSON(rebuilt)
			parsed, ok := ParseWireJSON(wireJSON)
			if !ok {
				t.Fatalf("%s: rebuilt wire is not JSON: %s", testCase.name, wireJSON)
			}
			wrapper := wireObjectOf(testCase.wrapper, parsed)
			reparsed := testCase.parse(wrapper)
			if len(reparsed) != len(messages) {
				t.Fatalf("%s/%v: round trip core count %d != %d (%s)",
					testCase.name, object["name"], len(reparsed), len(messages), wireJSON)
			}
			// The heals may reposition mid-conversation system messages, so
			// compare the content-addressed set: every core's identity must
			// survive, even when its position moved.
			identity := func(list []CoreMessage) []string {
				out := make([]string, len(list))
				for index, message := range list {
					out[index] = message.ID + "|" + string(message.ContentType) + "|" + wireText(message)
				}
				sort.Strings(out)
				return out
			}
			got := identity(reparsed)
			want := identity(messages)
			for index := range want {
				if got[index] != want[index] {
					t.Fatalf("%s/%v: round trip identity[%d] = %q, want %q (%s)",
						testCase.name, object["name"], index, got[index], want[index], wireJSON)
				}
			}
		}
	}
}

// TestWireRebuildByteParity compares the JSON.stringify bytes of Go rebuilds
// with the bytes the TypeScript codecs produce for the same ordered input.
// Inputs are re-parsed with ParseWireJSON so sidecar key order survives.
func TestWireRebuildByteParity(t *testing.T) {
	for _, entry := range fixtureList(t, "anthropic", "rebuild") {
		object := entry.(map[string]any)
		messages := fixtureCoreMessages(t, object)
		cacheControls := decodeStringAnyMap(t, object["cacheControls"])
		got := StringifyWireJSON(CoreToAnthropic(messages, cacheControls))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("anthropic/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "openai", "rebuild") {
		object := entry.(map[string]any)
		got := StringifyWireJSON(CoreToOpenAI(fixtureCoreMessages(t, object)))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("openai/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "responses", "rebuild") {
		object := entry.(map[string]any)
		custom := decodeStringSet(t, object["customToolCallIds"])
		got := StringifyWireJSON(CoreToResponses(fixtureCoreMessages(t, object), custom))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("responses/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "google", "rebuild") {
		object := entry.(map[string]any)
		model, _ := object["model"].(string)
		got := StringifyWireJSON(CoreToGoogle(fixtureCoreMessages(t, object), model))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("google/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "mirror") {
		object := entry.(map[string]any)
		viewValue, ok := ParseWireJSON(object["viewText"].(string))
		if !ok {
			t.Fatalf("mirror view is not JSON")
		}
		view := decodeMirrorMessages(t, viewValue)
		systemText, _ := object["systemText"].(string)
		if got, want := StringifyWireJSON(MirrorOpenaiMessages(view, systemText)), object["openaiMessagesText"].(string); got != want {
			t.Fatalf("mirror/%v openai bytes:\n got %s\nwant %s", object["name"], got, want)
		}
		if got, want := StringifyWireJSON(MirrorAnthropicMessages(view)), object["anthropicMessagesText"].(string); got != want {
			t.Fatalf("mirror/%v anthropic bytes:\n got %s\nwant %s", object["name"], got, want)
		}
		if got, want := StringifyWireJSON(MirrorResponsesInput(view)), object["responsesInputText"].(string); got != want {
			t.Fatalf("mirror/%v responses bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
}

func parseTextJSON(t *testing.T, text string) any {
	t.Helper()
	value, ok := ParseWireJSON(text)
	if !ok {
		t.Fatalf("fixture text is not JSON: %s", text)
	}
	return value
}

func textArray(t *testing.T, value any) []any {
	t.Helper()
	items, ok := wireArrayItems(value)
	if !ok {
		t.Fatalf("fixture value is not an array: %T", value)
	}
	return items
}

// TestWireTransformByteParity extends the byte-parity contract to the system
// heals, the injection helpers and the responses patch path.
func TestWireTransformByteParity(t *testing.T) {
	for _, entry := range fixtureList(t, "anthropic", "heal") {
		object := entry.(map[string]any)
		input := textArray(t, parseTextJSON(t, object["inputText"].(string)))
		got := StringifyWireJSON(HealAnthropicSystemPositions(input))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("heal/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "anthropic", "insert") {
		object := entry.(map[string]any)
		messages := textArray(t, parseTextJSON(t, object["messagesText"].(string)))
		additions := textArray(t, parseTextJSON(t, object["additionsText"].(string)))
		got := StringifyWireJSON(InsertBeforeTrailingSystemRun(messages, additions))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("insert/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "openai", "inject") {
		object := entry.(map[string]any)
		messages := textArray(t, parseTextJSON(t, object["messagesText"].(string)))
		parts := make([]string, 0)
		for _, part := range object["parts"].([]any) {
			parts = append(parts, part.(string))
		}
		got := StringifyWireJSON(InjectOpenAISystem(messages, parts))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("openai inject/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "google", "inject") {
		object := entry.(map[string]any)
		contents := textArray(t, parseTextJSON(t, object["contentsText"].(string)))
		parts := make([]string, 0)
		for _, part := range object["parts"].([]any) {
			parts = append(parts, part.(string))
		}
		got := StringifyWireJSON(InjectGoogleSystem(contents, parts))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("google inject/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "responses", "inject") {
		object := entry.(map[string]any)
		input := parseTextJSON(t, object["inputText"].(string))
		content, _ := object["content"].(string)
		role, _ := object["role"].(string)
		got := StringifyWireJSON(InjectResponsesDeveloperMessage(input, content, role))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("responses inject/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
	for _, entry := range fixtureList(t, "responses", "patch") {
		object := entry.(map[string]any)
		projection := ResponsesToCore(parseTextJSON(t, object["bodyText"].(string)))
		got := StringifyWireJSON(PatchResponsesInput(projection, fixtureCoreMessages(t, object)))
		if want := object["outputText"].(string); got != want {
			t.Fatalf("responses patch/%v bytes:\n got %s\nwant %s", object["name"], got, want)
		}
	}
}
