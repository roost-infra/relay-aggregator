package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/handoff.ts (testdata/gen/handoff.mts).
type handoffGoldenFixture struct {
	RenderMessage []struct {
		Name     string      `json:"name"`
		Message  CoreMessage `json:"message"`
		Expected string      `json:"expected"`
	} `json:"renderMessage"`
	RenderHandoff []struct {
		Name     string       `json:"name"`
		Input    HandoffInput `json:"input"`
		Expected string       `json:"expected"`
	} `json:"renderHandoff"`
	MatchSession []struct {
		Name     string `json:"name"`
		Sessions []struct {
			ID    string  `json:"id"`
			Label *string `json:"label"`
		} `json:"sessions"`
		Selector    string   `json:"selector"`
		ExpectedIDs []string `json:"expectedIds"`
	} `json:"matchSession"`
}

func loadHandoffGolden(t *testing.T) handoffGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/handoff.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture handoffGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.RenderMessage) == 0 || len(fixture.RenderHandoff) == 0 || len(fixture.MatchSession) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestRenderMessageGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadHandoffGolden(t).RenderMessage {
		if got := RenderMessage(test.Message); got != test.Expected {
			t.Fatalf("%s:\n got %q\nwant %q", test.Name, got, test.Expected)
		}
	}
}

func TestRenderHandoffGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadHandoffGolden(t).RenderHandoff {
		if got := RenderHandoff(test.Input); got != test.Expected {
			t.Fatalf("%s:\n got %q\nwant %q", test.Name, got, test.Expected)
		}
	}
}

func TestMatchSessionGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadHandoffGolden(t).MatchSession {
		type session struct {
			id    string
			label *string
		}
		sessions := make([]session, 0, len(test.Sessions))
		for _, entry := range test.Sessions {
			sessions = append(sessions, session{id: entry.ID, label: entry.Label})
		}
		matched := MatchSession(sessions, test.Selector,
			func(value session) string { return value.id },
			func(value session) *string { return value.label })
		ids := make([]string, 0, len(matched))
		for _, value := range matched {
			ids = append(ids, value.id)
		}
		if !reflect.DeepEqual(ids, test.ExpectedIDs) {
			t.Fatalf("%s: ids = %v, want %v", test.Name, ids, test.ExpectedIDs)
		}
	}
}
