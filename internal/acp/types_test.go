package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStateJSONTags(t *testing.T) {
	blob, err := json.Marshal(CreateInitialState())
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(blob)
	for _, key := range []string{
		`"blocks"`, `"messageRefs"`, `"byRaw"`, `"byRef"`, `"tokenSnapshot"`,
		`"nudge"`, `"stats"`, `"nextBlockId"`, `"nextRunId"`, `"nextRuleId"`,
		`"lastShownByTier"`, `"lastPerMessageNudgeTokens"`,
	} {
		if !strings.Contains(encoded, key) {
			t.Fatalf("state JSON missing %s: %s", key, encoded)
		}
	}
	for _, key := range []string{`"message_refs"`, `"next_block_id"`, `"token_snapshot"`} {
		if strings.Contains(encoded, key) {
			t.Fatalf("state JSON has non-TS key %s: %s", key, encoded)
		}
	}
}

func TestBlockJSONTagsPreserveOptionalAbsenceAndZeroPointers(t *testing.T) {
	block := newTestBlock("b1")
	block.DirectMessageIDs = []string{"m1"}
	block.StartSeq = ptr(0)
	block.EndSeq = ptr(0)

	blob, err := json.Marshal(block)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(blob)
	for _, key := range []string{`"blockId"`, `"directMessageIds"`, `"effectiveMessageIds"`, `"startSeq":0`, `"endSeq":0`} {
		if !strings.Contains(encoded, key) {
			t.Fatalf("block JSON missing %s: %s", key, encoded)
		}
	}
	for _, key := range []string{`"topic"`, `"direct_message_ids"`, `"start_seq"`} {
		if strings.Contains(encoded, key) {
			t.Fatalf("block JSON unexpectedly has %s: %s", key, encoded)
		}
	}
}

func TestCoreMessageWireIndexIsNotSerialized(t *testing.T) {
	text := "hello"
	message := CoreMessage{
		ID:          "m1",
		Role:        RoleUser,
		ContentType: ContentTypeText,
		Text:        &text,
		WireIndex:   ptr(2),
	}
	blob, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(blob)
	if !strings.Contains(encoded, `"contentType":"text"`) {
		t.Fatalf("contentType tag missing: %s", encoded)
	}
	if strings.Contains(encoded, "wireIndex") || strings.Contains(encoded, "WireIndex") {
		t.Fatalf("WireIndex must not serialize: %s", encoded)
	}
}
