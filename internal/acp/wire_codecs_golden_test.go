package acp

import (
	"testing"
)

func parseFixtureBody(t *testing.T, object map[string]any, key string) any {
	t.Helper()
	text, ok := object[key].(string)
	if !ok {
		t.Fatalf("fixture is missing %q body text", key)
	}
	body, ok := ParseWireJSON(text)
	if !ok {
		t.Fatalf("fixture %q body is not JSON: %s", key, text)
	}
	return body
}

func decodeOptionalInt(t *testing.T, object map[string]any, key string) (int, bool) {
	t.Helper()
	value, present := object[key]
	if !present {
		return 0, false
	}
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("%q is not a number", key)
	}
	return int(number), true
}

func decodeMirrorMessages(t *testing.T, value any) []MirrorMessage {
	t.Helper()
	list, ok := wireArrayItems(value)
	if !ok {
		t.Fatalf("mirror view is not a list")
	}
	out := make([]MirrorMessage, 0, len(list))
	for _, entry := range list {
		message := MirrorMessage{}
		message.Role, _ = wireGetString(entry, "role")
		if blocks, ok := wireArrayItems(wireGet(entry, "blocks")); ok {
			for _, rawBlock := range blocks {
				block := MirrorBlock{}
				block.Type, _ = wireGetString(rawBlock, "type")
				block.Text, _ = wireGetString(rawBlock, "text")
				block.Thinking, _ = wireGetString(rawBlock, "thinking")
				block.Name, _ = wireGetString(rawBlock, "name")
				if signature, ok := wireGetString(rawBlock, "signature"); ok {
					block.Signature = stringPtr(signature)
				}
				if id, ok := wireGetString(rawBlock, "id"); ok {
					block.ID = stringPtr(id)
				}
				block.Arguments = wireGet(rawBlock, "arguments")
				message.Blocks = append(message.Blocks, block)
			}
		}
		if toolCallID, ok := wireGetString(entry, "toolCallId"); ok {
			message.ToolCallID = stringPtr(toolCallID)
		}
		if text, ok := wireGetString(entry, "text"); ok {
			message.Text = stringPtr(text)
		}
		out = append(out, message)
	}
	return out
}

func TestWireGoldenAnthropic(t *testing.T) {
	for _, entry := range fixtureList(t, "anthropic", "parse") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		flat := AnthropicToCore(parseFixtureBody(t, object, "bodyText"))
		assertWireEqual(t, name+": msgs", coreMessagesJSON(flat.Msgs), object["msgs"])
		assertWireEqual(t, name+": cacheControls", flat.CacheControls, object["cacheControls"])
	}
	for _, entry := range fixtureList(t, "anthropic", "system") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		if system, present := object["system"]; present {
			want, _ := object["extracted"].(string)
			if got := ExtractSystem(system); got != want {
				t.Fatalf("%s: ExtractSystem = %q, want %q", name, got, want)
			}
		}
		if _, present := object["built"]; present {
			text, _ := object["text"].(string)
			got := BuildSystem(text, object["original"])
			assertWireEqual(t, name+": BuildSystem", got, object["built"])
		}
	}
	for _, entry := range fixtureList(t, "anthropic", "rebuild") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		messages := fixtureCoreMessages(t, object)
		cacheControls := decodeStringAnyMap(t, object["cacheControls"])
		got := CoreToAnthropic(messages, cacheControls)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "anthropic", "heal") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		got := HealAnthropicSystemPositions(object["input"].([]any))
		assertWireEqual(t, name, got, object["output"])
		// The input array must not be mutated.
		assertWireEqual(t, name+": input unchanged", object["input"], object["input"])
	}
	for _, entry := range fixtureList(t, "anthropic", "insert") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		got := InsertBeforeTrailingSystemRun(object["messages"].([]any), object["additions"].([]any))
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "anthropic", "signals") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		header, _ := object["header"].(string)
		body := parseFixtureBody(t, object, "bodyText")
		want, _ := object["expected"].(string)
		if got := ConversationSignalAnthropic(body, header); got != want {
			t.Fatalf("%s: ConversationSignalAnthropic = %q, want %q", name, got, want)
		}
	}
}

func TestWireGoldenOpenAI(t *testing.T) {
	for _, entry := range fixtureList(t, "openai", "parse") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		flat := OpenAIToCore(parseFixtureBody(t, object, "bodyText"))
		assertWireEqual(t, name+": msgs", coreMessagesJSON(flat.Msgs), object["msgs"])
		want, _ := object["systemText"].(string)
		if flat.SystemText != want {
			t.Fatalf("%s: SystemText = %q, want %q", name, flat.SystemText, want)
		}
	}
	for _, entry := range fixtureList(t, "openai", "rebuild") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		got := CoreToOpenAI(fixtureCoreMessages(t, object))
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "openai", "inject") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		parts := make([]string, 0)
		for _, part := range object["parts"].([]any) {
			parts = append(parts, part.(string))
		}
		got := InjectOpenAISystem(object["messages"].([]any), parts)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "openai", "signals") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		header, _ := object["header"].(string)
		want, _ := object["expected"].(string)
		got := ConversationSignalOpenai(parseFixtureBody(t, object, "bodyText"), header)
		if got != want {
			t.Fatalf("%s: ConversationSignalOpenai = %q, want %q", name, got, want)
		}
	}
}

func projectionJSON(projection ResponsesProjection) map[string]any {
	out := map[string]any{
		"msgs":              coreMessagesJSON(projection.Msgs),
		"systemParts":       projection.SystemParts,
		"preamble":          projection.Preamble,
		"customToolCallIds": sortedStrings(projection.CustomToolCallIDs),
		"droppedReasoning":  projection.DroppedReasoning,
	}
	layout := make([]any, 0, len(projection.Layout))
	for _, slot := range projection.Layout {
		entry := map[string]any{"original": slot.Original}
		if slot.CoreID != nil {
			entry["coreId"] = *slot.CoreID
		}
		if len(slot.CoreIDs) > 1 {
			entry["coreIds"] = slot.CoreIDs
		}
		layout = append(layout, entry)
	}
	out["layout"] = layout
	if projection.StringInput != nil {
		out["stringInput"] = map[string]any{
			"original": projection.StringInput.Original,
			"coreId":   projection.StringInput.CoreID,
		}
	}
	if projection.HeadRole != "" {
		out["headRole"] = projection.HeadRole
	}
	return out
}

func TestWireGoldenResponses(t *testing.T) {
	for _, entry := range fixtureList(t, "responses", "parse") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		projection := ResponsesToCore(parseFixtureBody(t, object, "bodyText"))
		assertWireEqual(t, name+": projection", projectionJSON(projection), object["projection"])
	}
	{
		dropped := fixtureValue(t, "responses", "droppedReasoning").(map[string]any)
		t.Setenv("ACP_REASONING_KEEP", "none")
		projection := ResponsesToCore(parseFixtureBody(t, dropped, "bodyText"))
		assertWireEqual(t, "dropped reasoning projection", projectionJSON(projection), dropped["projection"])
	}
	for _, entry := range fixtureList(t, "responses", "rebuild") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		custom := decodeStringSet(t, object["customToolCallIds"])
		got := CoreToResponses(fixtureCoreMessages(t, object), custom)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "responses", "patch") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		projection := ResponsesToCore(parseFixtureBody(t, object, "bodyText"))
		messages := fixtureCoreMessages(t, object)
		got := PatchResponsesInput(projection, messages)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "responses", "identity") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		header, _ := object["header"].(string)
		identity := ConversationIdentityResponses(parseFixtureBody(t, object, "bodyText"), header)
		got := map[string]any{
			"value":          identity.Value,
			"source":         string(identity.Source),
			"clientProvided": identity.ClientProvided,
		}
		assertWireEqual(t, name+": identity", got, object["identity"])
		want, _ := object["signal"].(string)
		if identity.Value != want {
			t.Fatalf("%s: signal = %q, want %q", name, identity.Value, want)
		}
	}
	{
		steps := fixtureList(t, "responses", "namespaces", "steps")
		store := CreateSubagentNamespaces()
		for _, rawStep := range steps {
			step := rawStep.(map[string]any)
			identityValue, _ := step["identity"].(string)
			var instructions any
			if value, present := step["instructions"]; present && value != nil {
				instructions = value
			}
			want, _ := step["output"].(string)
			if got := store.NamespaceFor(identityValue, instructions); got != want {
				t.Fatalf("NamespaceFor(%q, %v) = %q, want %q", identityValue, instructions, got, want)
			}
		}
		// A fresh instance re-anchors on its first request.
		fresh := CreateSubagentNamespaces()
		first := steps[0].(map[string]any)
		if got := fresh.NamespaceFor(first["identity"].(string), first["instructions"]); got != first["output"] {
			t.Fatalf("fresh namespace anchor = %q, want %v", got, first["output"])
		}
	}
	for _, entry := range fixtureList(t, "responses", "inject") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		content, _ := object["content"].(string)
		role, _ := object["role"].(string)
		got := InjectResponsesDeveloperMessage(object["input"], content, role)
		assertWireEqual(t, name, got, object["output"])
	}
}

func TestWireGoldenGoogle(t *testing.T) {
	for _, entry := range fixtureList(t, "google", "parse") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		flat := GoogleToCore(parseFixtureBody(t, object, "bodyText"))
		assertWireEqual(t, name+": msgs", coreMessagesJSON(flat.Msgs), object["msgs"])
		want, _ := object["systemText"].(string)
		if flat.SystemText != want {
			t.Fatalf("%s: SystemText = %q, want %q", name, flat.SystemText, want)
		}
	}
	for _, entry := range fixtureList(t, "google", "rebuild") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		model, _ := object["model"].(string)
		got := CoreToGoogle(fixtureCoreMessages(t, object), model)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "google", "normalize") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		model, _ := object["model"].(string)
		parts := object["parts"].([]any)
		got := NormalizeGoogleUserPartOrder(parts, model)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "google", "inject") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		var parts []string
		for _, part := range object["parts"].([]any) {
			parts = append(parts, part.(string))
		}
		got := InjectGoogleSystem(object["contents"].([]any), parts)
		assertWireEqual(t, name, got, object["output"])
	}
	for _, entry := range fixtureList(t, "google", "signals") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		header, _ := object["header"].(string)
		want, _ := object["expected"].(string)
		got := ConversationSignalGoogle(parseFixtureBody(t, object, "bodyText"), header)
		if got != want {
			t.Fatalf("%s: ConversationSignalGoogle = %q, want %q", name, got, want)
		}
	}
}

func TestWireGoldenMirror(t *testing.T) {
	for _, entry := range fixtureList(t, "mirror") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		viewValue, ok := ParseWireJSON(object["viewText"].(string))
		if !ok {
			t.Fatalf("%s: view is not JSON", name)
		}
		view := decodeMirrorMessages(t, viewValue)
		systemText, _ := object["systemText"].(string)
		assertWireEqual(t, name+": openai messages", MirrorOpenaiMessages(view, systemText), object["openaiMessages"])
		assertWireEqual(t, name+": anthropic messages", MirrorAnthropicMessages(view), object["anthropicMessages"])
		assertWireEqual(t, name+": responses input", MirrorResponsesInput(view), object["responsesInput"])
		openaiIDs := make([]string, 0)
		for _, message := range MirrorOpenaiToCore(view, systemText) {
			openaiIDs = append(openaiIDs, message.ID)
		}
		assertWireEqual(t, name+": openai ids", openaiIDs, object["openaiIds"])
		anthropicIDs := make([]string, 0)
		for _, message := range MirrorAnthropicToCore(view) {
			anthropicIDs = append(anthropicIDs, message.ID)
		}
		assertWireEqual(t, name+": anthropic ids", anthropicIDs, object["anthropicIds"])
		responsesIDs := make([]string, 0)
		for _, message := range MirrorResponsesToCore(view, systemText) {
			responsesIDs = append(responsesIDs, message.ID)
		}
		assertWireEqual(t, name+": responses ids", responsesIDs, object["responsesIds"])
	}
}

func compressArgsJSON(args CompressArgs) map[string]any {
	out := map[string]any{"content": args.Content}
	if args.Topic != nil {
		out["topic"] = args.Topic
	}
	if args.SummaryMaxChars != nil {
		out["summaryMaxChars"] = args.SummaryMaxChars
	}
	return out
}

func compressCallsJSON(calls []StreamCompressCall) []any {
	out := make([]any, 0, len(calls))
	for _, call := range calls {
		ranges := make([]any, 0, len(call.Ranges))
		for _, r := range call.Ranges {
			entry := map[string]any{
				"startRef":       r.StartRef,
				"endRef":         r.EndRef,
				"summary":        r.Summary,
				"compressCallId": r.CompressCallID,
			}
			if r.Topic != nil {
				entry["topic"] = *r.Topic
			}
			if r.SummaryMaxChars != nil {
				entry["summaryMaxChars"] = *r.SummaryMaxChars
			}
			ranges = append(ranges, entry)
		}
		out = append(out, map[string]any{"id": call.ID, "ranges": ranges})
	}
	return out
}

func verdictJSON(verdict ReplayRangeVerdict) map[string]any {
	out := map[string]any{}
	if verdict.Reject != nil {
		out["reject"] = *verdict.Reject
	}
	if verdict.RemapStartRef != nil || verdict.RemapEndRef != nil {
		remap := map[string]any{}
		if verdict.RemapStartRef != nil {
			remap["startRef"] = *verdict.RemapStartRef
		}
		if verdict.RemapEndRef != nil {
			remap["endRef"] = *verdict.RemapEndRef
		}
		out["remap"] = remap
	}
	if verdict.Hint {
		out["hint"] = true
	}
	if verdict.Recovered != nil {
		out["recovered"] = map[string]any{
			"pos":      verdict.Recovered.Pos,
			"startIdx": verdict.Recovered.StartIdx,
			"endIdx":   verdict.Recovered.EndIdx,
		}
	}
	return out
}

func TestWireGoldenCompressDetect(t *testing.T) {
	for _, entry := range fixtureList(t, "compressDetect", "toolArgs") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		call, ok := ParseWireJSON(object["callText"].(string))
		if !ok {
			t.Fatalf("%s: call is not JSON", name)
		}
		callName, _ := wireGetString(call, "name")
		args, ok := CompressToolArgs(CompressToolCall{Name: callName, Arguments: wireGet(call, "arguments")})
		var got any
		if ok {
			got = compressArgsJSON(args)
		}
		assertWireEqual(t, name+": tool args", got, object["args"])
	}
	spanCoreMessages := decodeCoreMessages(t, fixtureValue(t, "compressDetect", "spanCoreMessages"))
	for _, entry := range fixtureList(t, "compressDetect", "findCalls") {
		object := entry.(map[string]any)
		messages := decodeCoreMessages(t, []any{object["message"]})
		if len(messages) != 1 {
			t.Fatalf("findCalls case has no message")
		}
		assertWireEqual(t, "find compress calls", compressCallsJSON(FindCompressCallsCore(messages[0])), object["calls"])
	}
	for _, entry := range fixtureList(t, "compressDetect", "pieceKeys") {
		object := entry.(map[string]any)
		message := decodeCoreMessages(t, []any{object["message"]})[0]
		want, _ := object["key"].(string)
		if got := CorePieceKey(message); got != want {
			t.Fatalf("CorePieceKey = %q, want %q", got, want)
		}
	}
	for _, entry := range fixtureList(t, "compressDetect", "spanFingerprints") {
		object := entry.(map[string]any)
		startID, _ := object["startId"].(string)
		endID, _ := object["endId"].(string)
		want, _ := object["fingerprint"].(string)
		if got := SpanFingerprintCore(spanCoreMessages, startID, endID); got != want {
			t.Fatalf("SpanFingerprintCore(%s, %s) = %q, want %q", startID, endID, got, want)
		}
	}
	for _, entry := range fixtureList(t, "compressDetect", "spanIdx") {
		object := entry.(map[string]any)
		startIdx, _ := decodeOptionalInt(t, object, "startIdx")
		endIdx, _ := decodeOptionalInt(t, object, "endIdx")
		want, _ := object["fingerprint"].(string)
		if got := SpanFingerprintCoreIdx(spanCoreMessages, startIdx, endIdx); got != want {
			t.Fatalf("SpanFingerprintCoreIdx(%d, %d) = %q, want %q", startIdx, endIdx, got, want)
		}
	}
	boundaryMessages := decodeCoreMessages(t, fixtureValue(t, "compressDetect", "coreMessages"))
	byRef := decodeStringMap(t, fixtureValue(t, "compressDetect", "byRef"))
	blocks := decodeBlockLikes(t, fixtureValue(t, "compressDetect", "blocks"))
	for _, entry := range fixtureList(t, "compressDetect", "boundaries") {
		object := entry.(map[string]any)
		ref, _ := object["ref"].(string)
		pick, _ := object["pick"].(string)
		wantRaw, _ := object["raw"].(string)
		if got := BoundaryRawCore(ref, byRef, blocks, boundaryMessages, BoundaryPick(pick)); got != wantRaw {
			t.Fatalf("BoundaryRawCore(%s, %s) = %q, want %q", ref, pick, got, wantRaw)
		}
		wantIndex, _ := decodeOptionalInt(t, object, "index")
		if got := BoundaryIndexCore(ref, byRef, blocks, boundaryMessages, BoundaryPick(pick), 3); got != wantIndex {
			t.Fatalf("BoundaryIndexCore(%s, %s) = %d, want %d", ref, pick, got, wantIndex)
		}
	}
	for _, entry := range fixtureList(t, "compressDetect", "stale") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		rangeObject := object["range"].(map[string]any)
		rangeRef := RangeRef{StartRef: rangeObject["startRef"].(string), EndRef: rangeObject["endRef"].(string)}
		rangeIndex, _ := decodeOptionalInt(t, object, "rangeIndex")
		resultText, _ := object["resultText"].(string)
		callIndex, _ := decodeOptionalInt(t, object, "callIndex")
		got := StaleRangeCore(rangeRef, rangeIndex, resultText, boundaryMessages, callIndex, byRef, blocks)
		assertWireEqual(t, name+": verdict", verdictJSON(got), object["verdict"])
	}
	rangesFixture := fixtureValue(t, "compressDetect", "ranges").(map[string]any)
	var ranges []RangeRef
	for _, rawRange := range rangesFixture["ranges"].([]any) {
		entry := rawRange.(map[string]any)
		ranges = append(ranges, RangeRef{StartRef: entry["startRef"].(string), EndRef: entry["endRef"].(string)})
	}
	assertWireEqual(t, "range fingerprints", RangeFingerprintsCore(ranges, boundaryMessages, byRef, blocks), rangesFixture["fingerprints"])
	assertWireEqual(t, "range positions", RangePositionsCore(ranges, boundaryMessages, byRef, blocks), rangesFixture["positions"])
	{
		names := ToolCallNames(spanCoreMessages)
		gotNames := make(map[string]any, len(names))
		for key, value := range names {
			gotNames[key] = value
		}
		results := ToolResultTextsCore(spanCoreMessages)
		gotResults := make(map[string]any, len(results))
		for key, value := range results {
			gotResults[key] = value
		}
		object := fixtureValue(t, "compressDetect", "toolCallNames").(map[string]any)
		assertWireEqual(t, "tool call names", gotNames, object["names"])
		assertWireEqual(t, "tool result texts", gotResults, object["results"])
	}
	for _, entry := range fixtureList(t, "compressDetect", "refOfPiece") {
		object := entry.(map[string]any)
		idx, _ := decodeOptionalInt(t, object, "idx")
		want, _ := object["ref"].(string)
		if got := RefOfPieceCore(spanCoreMessages, idx, byRef); got != want {
			t.Fatalf("RefOfPieceCore(%d) = %q, want %q", idx, got, want)
		}
	}
}

func decodeBlockLikes(t *testing.T, value any) []BlockLike {
	t.Helper()
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("blocks value is not a list")
	}
	out := make([]BlockLike, 0, len(list))
	for _, entry := range list {
		object := entry.(map[string]any)
		block := BlockLike{BlockID: object["blockId"].(string)}
		for _, id := range object["effectiveMessageIds"].([]any) {
			block.EffectiveMessageIDs = append(block.EffectiveMessageIDs, id.(string))
		}
		out = append(out, block)
	}
	return out
}
