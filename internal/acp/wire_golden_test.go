package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"testing"
)

// Golden fixture generated from kernel/src/wire/* with node --import tsx
// (testdata/gen/wire.mts). Every expected value is the real TypeScript output,
// so these tests pin cross-language parity, not a hand-written expectation.

var wireFixtureCache map[string]any

func wireFixture(t *testing.T) map[string]any {
	t.Helper()
	if wireFixtureCache != nil {
		return wireFixtureCache
	}
	data, err := os.ReadFile("testdata/wire.json")
	if err != nil {
		t.Fatalf("read wire fixture: %v", err)
	}
	var fixture map[string]any
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode wire fixture: %v", err)
	}
	wireFixtureCache = fixture
	return fixture
}

func fixtureValue(t *testing.T, path ...string) any {
	t.Helper()
	var current any = wireFixture(t)
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("fixture path %v: %q is not an object", path, key)
		}
		current, ok = object[key]
		if !ok {
			t.Fatalf("fixture path %v: missing %q", path, key)
		}
	}
	return current
}

func fixtureList(t *testing.T, path ...string) []any {
	t.Helper()
	value := fixtureValue(t, path...)
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("fixture path %v is not a list", path)
	}
	return list
}

func canonicalJSON(t *testing.T, value any) any {
	t.Helper()
	data, err := json.Marshal(wirePlain(value))
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	var normalized any
	if err := json.Unmarshal(data, &normalized); err != nil {
		t.Fatalf("decode value: %v", err)
	}
	return normalized
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(wirePlain(value))
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	return string(data)
}

func assertWireEqual(t *testing.T, label string, got any, want any) {
	t.Helper()
	gotValue := canonicalJSON(t, got)
	wantValue := canonicalJSON(t, want)
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("%s:\n got %s\nwant %s", label, mustJSON(t, gotValue), mustJSON(t, wantValue))
	}
}

// coreMessageJSON renders a CoreMessage the way the TypeScript BiliMessage
// serializes: defined fields only, sidecars as plain JSON.
func coreMessageJSON(message CoreMessage) map[string]any {
	out := map[string]any{
		"id":          message.ID,
		"role":        string(message.Role),
		"contentType": string(message.ContentType),
	}
	if message.Text != nil {
		out["text"] = *message.Text
	}
	if message.ToolName != nil {
		out["toolName"] = *message.ToolName
	}
	if message.ToolCallID != nil {
		out["toolCallId"] = *message.ToolCallID
	}
	if message.ThinkingTokens != nil {
		out["thinkingTokens"] = *message.ThinkingTokens
	}
	if message.SummaryOfBlockID != nil {
		out["summaryOfBlockId"] = *message.SummaryOfBlockID
	}
	if message.ImageBase64 != nil {
		out["imageBase64"] = *message.ImageBase64
	}
	if message.ImageMediaType != nil {
		out["imageMediaType"] = *message.ImageMediaType
	}
	if message.RawOpenAIContent != nil {
		out["rawOpenaiContent"] = message.RawOpenAIContent
	}
	if len(message.RawOpenAIContentPart) > 0 {
		out["rawOpenaiContentParts"] = message.RawOpenAIContentPart
	}
	if message.RawAnthropicBlock != nil {
		out["rawAnthropicBlock"] = message.RawAnthropicBlock
	}
	if message.RawAnthropicMessage != nil {
		out["rawAnthropicMessage"] = message.RawAnthropicMessage
	}
	if message.RawOpenAIMessage != nil {
		out["rawOpenaiMessage"] = message.RawOpenAIMessage
	}
	if message.RawResponsesItem != nil {
		out["rawResponsesItem"] = message.RawResponsesItem
	}
	if len(message.RawGoogleParts) > 0 {
		out["rawGoogleParts"] = message.RawGoogleParts
	}
	if message.ImagePart != nil {
		out["imagePart"] = *message.ImagePart
	}
	if message.ThinkingSignature != nil {
		out["thinkingSignature"] = *message.ThinkingSignature
	}
	if message.GoogleThoughtSignature != nil {
		out["googleThoughtSignature"] = *message.GoogleThoughtSignature
	}
	if message.ReasoningContent != nil {
		out["reasoningContent"] = *message.ReasoningContent
	}
	if message.ReasoningPresent != nil {
		out["reasoningPresent"] = *message.ReasoningPresent
	}
	if message.ToolIsError != nil {
		out["toolIsError"] = *message.ToolIsError
	}
	if message.OriginalRole != nil {
		out["originalRole"] = *message.OriginalRole
	}
	if message.WireIndex != nil {
		out["wireIndex"] = *message.WireIndex
	}
	return out
}

func coreMessagesJSON(messages []CoreMessage) []any {
	out := make([]any, len(messages))
	for index, message := range messages {
		out[index] = coreMessageJSON(message)
	}
	return out
}

// decodeCoreMessages rebuilds CoreMessage values from fixture JSON, including
// the process-local wireIndex sidecar. It understands both the ordered model
// (messagesText) and encoding/json's plain maps.
func decodeCoreMessages(t *testing.T, value any) []CoreMessage {
	t.Helper()
	list, ok := wireArrayItems(value)
	if !ok {
		t.Fatalf("messages value is not a list: %T", value)
	}
	out := make([]CoreMessage, 0, len(list))
	for _, entry := range list {
		message := CoreMessage{}
		message.ID, _ = wireGetString(entry, "id")
		if role, ok := wireGetString(entry, "role"); ok {
			message.Role = MessageRole(role)
		}
		if contentType, ok := wireGetString(entry, "contentType"); ok {
			message.ContentType = MessageContentType(contentType)
		}
		if text, ok := wireGetString(entry, "text"); ok {
			message.Text = stringPtr(text)
		}
		if toolName, ok := wireGetString(entry, "toolName"); ok {
			message.ToolName = stringPtr(toolName)
		}
		if toolCallID, ok := wireGetString(entry, "toolCallId"); ok {
			message.ToolCallID = stringPtr(toolCallID)
		}
		if imageBase64, ok := wireGetString(entry, "imageBase64"); ok {
			message.ImageBase64 = stringPtr(imageBase64)
		}
		if imageMediaType, ok := wireGetString(entry, "imageMediaType"); ok {
			message.ImageMediaType = stringPtr(imageMediaType)
		}
		if wireHas(entry, "rawOpenaiContent") {
			message.RawOpenAIContent = wireGet(entry, "rawOpenaiContent")
		}
		if parts, ok := wireArrayItems(wireGet(entry, "rawOpenaiContentParts")); ok {
			message.RawOpenAIContentPart = parts
		}
		if wireHas(entry, "rawAnthropicBlock") {
			message.RawAnthropicBlock = wireGet(entry, "rawAnthropicBlock")
		}
		if wireHas(entry, "rawAnthropicMessage") {
			message.RawAnthropicMessage = wireGet(entry, "rawAnthropicMessage")
		}
		if wireHas(entry, "rawOpenaiMessage") {
			message.RawOpenAIMessage = wireGet(entry, "rawOpenaiMessage")
		}
		if wireHas(entry, "rawResponsesItem") {
			message.RawResponsesItem = wireGet(entry, "rawResponsesItem")
		}
		if parts, ok := wireArrayItems(wireGet(entry, "rawGoogleParts")); ok {
			message.RawGoogleParts = parts
		}
		if imagePart, ok := wireGet(entry, "imagePart").(bool); ok {
			message.ImagePart = boolPtr(imagePart)
		}
		if signature, ok := wireGetString(entry, "thinkingSignature"); ok {
			message.ThinkingSignature = stringPtr(signature)
		}
		if signature, ok := wireGetString(entry, "googleThoughtSignature"); ok {
			message.GoogleThoughtSignature = stringPtr(signature)
		}
		if reasoning, ok := wireGetString(entry, "reasoningContent"); ok {
			message.ReasoningContent = stringPtr(reasoning)
		}
		if present, ok := wireGet(entry, "reasoningPresent").(bool); ok {
			message.ReasoningPresent = boolPtr(present)
		}
		if isError, ok := wireGet(entry, "toolIsError").(bool); ok {
			message.ToolIsError = boolPtr(isError)
		}
		if originalRole, ok := wireGetString(entry, "originalRole"); ok {
			message.OriginalRole = stringPtr(originalRole)
		}
		if wireIndex, ok := wireGet(entry, "wireIndex").(float64); ok {
			message.WireIndex = intPtr(int(wireIndex))
		}
		out = append(out, message)
	}
	return out
}

// fixtureCoreMessages decodes a rebuild case's message array. messagesText is
// the raw JSON, parsed with ParseWireJSON so sidecar key order survives (the
// byte-parity assertions depend on it).
func fixtureCoreMessages(t *testing.T, object map[string]any) []CoreMessage {
	t.Helper()
	if text, ok := object["messagesText"].(string); ok {
		value, ok := ParseWireJSON(text)
		if !ok {
			t.Fatalf("messagesText is not JSON: %s", text)
		}
		return decodeCoreMessages(t, value)
	}
	return decodeCoreMessages(t, object["messages"])
}

func decodeStringAnyMap(t *testing.T, value any) map[string]any {
	t.Helper()
	if value == nil {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value is not an object: %T", value)
	}
	return object
}

func decodeStringMap(t *testing.T, value any) map[string]string {
	t.Helper()
	object := decodeStringAnyMap(t, value)
	out := make(map[string]string, len(object))
	for key, entry := range object {
		text, ok := entry.(string)
		if !ok {
			t.Fatalf("value for %q is not a string", key)
		}
		out[key] = text
	}
	return out
}

func decodeStringSet(t *testing.T, value any) map[string]struct{} {
	t.Helper()
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("value is not a list: %T", value)
	}
	out := make(map[string]struct{}, len(list))
	for _, entry := range list {
		text, ok := entry.(string)
		if !ok {
			t.Fatalf("set member is not a string: %T", entry)
		}
		out[text] = struct{}{}
	}
	return out
}

func sortedStrings(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func TestWireGoldenFormats(t *testing.T) {
	var formats []WireFormat
	for _, entry := range fixtureList(t, "wireFormats") {
		formats = append(formats, WireFormat(entry.(string)))
	}
	if !reflect.DeepEqual(formats, WireFormats) {
		t.Fatalf("WireFormats = %v, want %v", WireFormats, formats)
	}
	for _, entry := range fixtureList(t, "wireFormatProbes") {
		probe := entry.(map[string]any)["probe"]
		want, _ := entry.(map[string]any)["is"].(bool)
		if got := IsWireFormat(probe); got != want {
			t.Fatalf("IsWireFormat(%v) = %v, want %v", probe, got, want)
		}
	}
	for _, entry := range fixtureList(t, "detect") {
		object := entry.(map[string]any)
		name, _ := object["name"].(string)
		format, _ := object["format"].(string)
		got, ok := DetectWireFormat(object["payload"])
		if format == "" {
			if ok {
				t.Fatalf("%s: DetectWireFormat = %v, want none", name, got)
			}
			continue
		}
		if !ok || string(got) != format {
			t.Fatalf("%s: DetectWireFormat = %v/%v, want %s", name, got, ok, format)
		}
	}
}

func TestWireGoldenIdentity(t *testing.T) {
	for _, entry := range fixtureList(t, "identity", "canonicalToolArgs") {
		object := entry.(map[string]any)
		input, _ := object["input"].(string)
		want, _ := object["output"].(string)
		if got := CanonicalToolArgs(input); got != want {
			t.Fatalf("CanonicalToolArgs(%q) = %q, want %q", input, got, want)
		}
	}
	for _, entry := range fixtureList(t, "identity", "canonicalOpaqueSeed") {
		object := entry.(map[string]any)
		text, _ := object["itemText"].(string)
		item, ok := ParseWireJSON(text)
		if !ok {
			t.Fatalf("fixture item is not JSON: %s", text)
		}
		want, _ := object["seed"].(string)
		if got := CanonicalOpaqueSeed(item); got != want {
			t.Fatalf("CanonicalOpaqueSeed(%s) = %q, want %q", text, got, want)
		}
	}
	for _, entry := range fixtureList(t, "identity", "derive") {
		object := entry.(map[string]any)
		role, _ := object["role"].(string)
		contentType, _ := object["contentType"].(string)
		text, _ := object["text"].(string)
		optionsObject, _ := object["options"].(map[string]any)
		var options CanonicalMessageIDOptions
		if toolName, ok := optionsObject["toolName"].(string); ok {
			options.ToolName = &toolName
		}
		if presence, ok := optionsObject["mediaFingerprint"]; ok {
			fingerprint, _ := presence.(string)
			options.MediaFingerprint = &fingerprint
		}
		want, _ := object["id"].(string)
		if got := DeriveCanonicalMessageID(role, contentType, text, options); got != want {
			t.Fatalf("DeriveCanonicalMessageID(%s|%s|%s) = %q, want %q", role, contentType, text, got, want)
		}
	}
	{
		salt := "s1"
		SetMessageIDSaltForTests(&salt)
		got := []string{
			DeriveCanonicalMessageID("user", "text", "hello", CanonicalMessageIDOptions{}),
			DeriveCanonicalMessageID("assistant", "tool-call", "{}", CanonicalMessageIDOptions{ToolName: stringPtr("bash")}),
		}
		SetMessageIDSaltForTests(nil)
		assertWireEqual(t, "salted ids", got, fixtureValue(t, "identity", "saltedIds"))
	}
	messageIDExpectations := []string{
		DeriveMessageID("user", "text", "hello", MessageIDOptions{}),
		DeriveMessageID("assistant", "tool-call", "{}", MessageIDOptions{ToolCallID: stringPtr("call_1"), ToolName: stringPtr("bash")}),
	}
	for index, entry := range fixtureList(t, "identity", "messageIds") {
		object := entry.(map[string]any)
		want, _ := object["id"].(string)
		if index >= len(messageIDExpectations) || messageIDExpectations[index] != want {
			t.Fatalf("DeriveMessageID case %d = %q, want %q", index, messageIDExpectations[index], want)
		}
	}
	{
		counter := NewClusterCounter()
		var got []string
		for index := 0; index < 4; index++ {
			base := "h_base"
			if index == 2 {
				base = "h_other"
			}
			got = append(got, counter.Next(base))
		}
		assertWireEqual(t, "cluster", got, fixtureValue(t, "identity", "cluster"))
	}
	for _, entry := range fixtureList(t, "identity", "imageFingerprint") {
		object := entry.(map[string]any)
		input, _ := object["input"].(string)
		want, _ := object["fingerprint"].(string)
		if got := ImageMediaFingerprint(input); got != want {
			t.Fatalf("ImageMediaFingerprint(%q) = %q, want %q", input, got, want)
		}
	}
	for _, entry := range fixtureList(t, "hash") {
		object := entry.(map[string]any)
		input, _ := object["input"].(string)
		want, _ := object["hash"].(string)
		if got := HashID(input); got != want {
			t.Fatalf("HashID(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestWireGoldenDemotedThinking(t *testing.T) {
	for _, entry := range fixtureList(t, "demotedThinking") {
		object := entry.(map[string]any)
		content, _ := object["content"].(string)
		got := SplitDemotedThinking(content)
		var encoded any
		if got != nil {
			encoded = map[string]any{"reasoning": got.Reasoning, "text": got.Text}
		}
		assertWireEqual(t, "SplitDemotedThinking("+content+")", encoded, object["split"])
	}
}

func TestWireGoldenParseDataURL(t *testing.T) {
	for _, entry := range fixtureList(t, "parseDataURL") {
		object := entry.(map[string]any)
		url, _ := object["url"].(string)
		mediaType, base64Data, ok := ParseDataURL(url)
		var got any
		if ok {
			got = map[string]any{"mediaType": mediaType, "base64": base64Data}
		}
		assertWireEqual(t, "ParseDataURL("+url+")", got, object["parsed"])
	}
}
