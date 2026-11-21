package acp

import "testing"

func ptr[T any](value T) *T {
	return &value
}

func testMessage(id string, role MessageRole) CoreMessage {
	text := id
	return CoreMessage{ID: id, Role: role, ContentType: ContentTypeText, Text: &text}
}

func testAssistantText(id string, text string) CoreMessage {
	return CoreMessage{ID: id, Role: RoleAssistant, ContentType: ContentTypeText, Text: &text}
}

func newTestBlock(blockID string) *CompressionBlock {
	return &CompressionBlock{
		BlockID:             blockID,
		RunID:               "r1",
		Tier:                Tier1,
		Summary:             "summary",
		DirectMessageIDs:    []string{},
		EffectiveMessageIDs: []string{},
		DirectBlockIDs:      []string{},
		CompressedTokens:    0,
		CreatedAt:           0,
		SurvivedCount:       0,
		Generation:          GenerationYoung,
		Active:              true,
	}
}

func messageIDs(messages []CoreMessage) []string {
	ids := make([]string, len(messages))
	for i := range messages {
		ids[i] = messages[i].ID
	}
	return ids
}

func requireIDs(t *testing.T, messages []CoreMessage, want ...string) {
	t.Helper()
	got := messageIDs(messages)
	if len(got) != len(want) {
		t.Fatalf("message ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("message ids = %v, want %v", got, want)
		}
	}
}

func refMap(byRaw map[string]string) MessageRefMap {
	refs := EmptyRefMap()
	for rawID, ref := range byRaw {
		refs.ByRaw[rawID] = ref
		if ref != "" && ref != BlockedRef {
			refs.ByRef[ref] = rawID
		}
	}
	return refs
}
