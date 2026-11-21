package core

import (
	"errors"
	"testing"
)

func boundaryFixture(t *testing.T) ([]Message, State) {
	t.Helper()
	msgs := []Message{
		testUser("u1", "first"),
		testAssistant("a1", "answer one"),
		testUser("u2", "second"),
		testAssistant("a2", "answer two"),
		testUser("u3", "third"),
	}
	state := State{}
	assignRefs(msgs, &state)
	return msgs, state
}

func TestResolveBoundariesMessageRefs(t *testing.T) {
	msgs, state := boundaryFixture(t)
	k := New()
	tests := []struct {
		start, end string
		wantStart  int
		wantEnd    int
	}{
		{"m00001", "m00003", 0, 2},
		{"m1", "m3", 0, 2},
		{"m00003", "m00003", 2, 2},
		{"m00005", "m00005", 4, 4},
	}
	for _, tt := range tests {
		start, end, err := k.ResolveBoundaries(tt.start, tt.end, msgs, state)
		if err != nil {
			t.Fatalf("%s..%s error: %v", tt.start, tt.end, err)
		}
		if start != tt.wantStart || end != tt.wantEnd {
			t.Fatalf("%s..%s = %d,%d want %d,%d", tt.start, tt.end, start, end, tt.wantStart, tt.wantEnd)
		}
	}
}

func TestResolveBoundariesReversedNormalizes(t *testing.T) {
	msgs, state := boundaryFixture(t)
	start, end, err := New().ResolveBoundaries("m00004", "m00002", msgs, state)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if start != 1 || end != 3 {
		t.Fatalf("range=%d..%d want 1..3", start, end)
	}
}

func TestResolveBoundariesRawIDs(t *testing.T) {
	msgs, state := boundaryFixture(t)
	start, end, err := New().ResolveBoundaries("u2", "a2", msgs, state)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if start != 2 || end != 3 {
		t.Fatalf("range=%d..%d", start, end)
	}
}

func TestResolveBoundariesBlockWithSummary(t *testing.T) {
	msgs, state := boundaryFixture(t)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "sum", Active: true,
		EffectiveMessageIDs: []string{"u1", "a1"},
	}}
	msgs = append([]Message{renderSummaryMessage(state.Blocks[0])}, msgs...)
	state.Refs = RefMap{} // refs intentionally absent: summary/block lookup must work
	start, end, err := New().ResolveBoundaries("b1", "b1", msgs, state)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if start != 0 || end != 0 {
		t.Fatalf("range=%d..%d", start, end)
	}
}

func TestResolveBoundariesBlockWithoutSummaryUsesEffective(t *testing.T) {
	msgs, state := boundaryFixture(t)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "sum", Active: true,
		EffectiveMessageIDs: []string{"u2", "a2"},
	}}
	start, end, err := New().ResolveBoundaries("b1", "b1", msgs, state)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if start != 2 || end != 2 {
		t.Fatalf("range=%d..%d", start, end)
	}
}

func TestResolveBoundariesInactiveBlock(t *testing.T) {
	msgs, state := boundaryFixture(t)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "sum", Active: false,
		EffectiveMessageIDs: []string{"u1"},
	}}
	_, _, err := New().ResolveBoundaries("b1", "b1", msgs, state)
	assertBoundaryCode(t, err, "consumed_ref")
}

func TestResolveBoundariesUnknownBlock(t *testing.T) {
	msgs, state := boundaryFixture(t)
	_, _, err := New().ResolveBoundaries("b99", "b99", msgs, state)
	assertBoundaryCode(t, err, "unknown_ref")
}

func TestResolveBoundariesUnknownAboveHighest(t *testing.T) {
	msgs, state := boundaryFixture(t)
	_, _, err := New().ResolveBoundaries("m99999", "m99999", msgs, state)
	assertBoundaryCode(t, err, "unknown_ref")
}

func TestResolveBoundariesConsumedMessage(t *testing.T) {
	msgs, state := boundaryFixture(t)
	state.Blocks = []Block{{
		BlockID: "b1", Tier: 1, Summary: "sum", Active: true,
		EffectiveMessageIDs: []string{"u2"},
	}}
	// Remove the raw message but keep the ref mapping.
	msgs = append(msgs[:2], msgs[3:]...)
	_, _, err := New().ResolveBoundaries("m00003", "m00003", msgs, state)
	assertBoundaryCode(t, err, "consumed_ref")
}

func TestResolveBoundariesInvalidAndEmpty(t *testing.T) {
	msgs, state := boundaryFixture(t)
	cases := []string{"", "not-a-ref", "m0", "m", "b0"}
	for _, ref := range cases {
		_, _, err := New().ResolveBoundaries(ref, "m00001", msgs, state)
		if err == nil {
			t.Fatalf("ref %q did not fail", ref)
		}
	}
}

func TestResolveBoundariesEndpointAttribution(t *testing.T) {
	msgs, state := boundaryFixture(t)
	_, _, err := New().ResolveBoundaries("m00001", "nope", msgs, state)
	var be *BoundaryError
	if !errors.As(err, &be) {
		t.Fatalf("error type %T", err)
	}
	if be.Endpoint != "end" {
		t.Fatalf("endpoint=%q", be.Endpoint)
	}
	_, _, err = New().ResolveBoundaries("nope", "m00001", msgs, state)
	if !errors.As(err, &be) || be.Endpoint != "start" {
		t.Fatalf("start endpoint wrong: %+v", be)
	}
}

func TestResolveBoundariesMissingStateRefsFallsBackToMessageRefs(t *testing.T) {
	msgs := []Message{
		{RawID: "u1", Ref: "m00001", Role: "user", ContentType: "text", Text: "a"},
		{RawID: "a1", Ref: "m00002", Role: "assistant", ContentType: "text", Text: "b"},
	}
	start, end, err := New().ResolveBoundaries("m00001", "m00002", msgs, State{})
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if start != 0 || end != 1 {
		t.Fatalf("range=%d..%d", start, end)
	}
}

func assertBoundaryCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %q", code)
	}
	var be *BoundaryError
	if !errors.As(err, &be) {
		t.Fatalf("error type %T: %v", err, err)
	}
	if be.Code != code {
		t.Fatalf("code=%q want %q (%v)", be.Code, code, err)
	}
}
