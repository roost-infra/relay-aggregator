package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/refold.ts (testdata/gen/refold.mts).
type refoldGoldenFixture struct {
	Cases []struct {
		Name         string           `json:"name"`
		State        CompressionState `json:"state"`
		StartRef     string           `json:"startRef"`
		EndRef       string           `json:"endRef"`
		ExpectedSpan *struct {
			Lo int `json:"lo"`
			Hi int `json:"hi"`
		} `json:"expectedSpan"`
		Expected struct {
			Kind    string             `json:"kind"`
			Blocks  []CompressionBlock `json:"blocks"`
			Reasons []string           `json:"reasons"`
		} `json:"expected"`
	} `json:"cases"`
}

func loadRefoldGolden(t *testing.T) refoldGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/refold.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture refoldGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func equalStringLists(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestRequestedRefoldSpanGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadRefoldGolden(t).Cases {
		state := test.State
		lo, hi, ok := RequestedRefoldSpan(&state, test.StartRef, test.EndRef)
		if test.ExpectedSpan == nil {
			if ok {
				t.Fatalf("%s: span = (%d,%d), want null", test.Name, lo, hi)
			}
			continue
		}
		if !ok || lo != test.ExpectedSpan.Lo || hi != test.ExpectedSpan.Hi {
			t.Fatalf("%s: span = (%d,%d,%v), want (%d,%d)", test.Name, lo, hi, ok,
				test.ExpectedSpan.Lo, test.ExpectedSpan.Hi)
		}
	}
}

func TestEvaluateRefoldGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadRefoldGolden(t).Cases {
		state := test.State
		decision := EvaluateRefold(&state, test.StartRef, test.EndRef)
		if decision.Kind != test.Expected.Kind {
			t.Fatalf("%s: kind = %q, want %q (reasons %v/%v)", test.Name, decision.Kind,
				test.Expected.Kind, decision.Reasons, test.Expected.Reasons)
		}
		if test.Expected.Kind == "blocked" {
			if !equalStringLists(decision.Reasons, test.Expected.Reasons) {
				t.Fatalf("%s: reasons = %v, want %v", test.Name, decision.Reasons, test.Expected.Reasons)
			}
			if decision.Blocks != nil && len(decision.Blocks) != 0 {
				t.Fatalf("%s: blocked decision carries blocks %v", test.Name, decision.Blocks)
			}
			continue
		}
		gotIDs := make([]string, 0, len(decision.Blocks))
		for _, block := range decision.Blocks {
			gotIDs = append(gotIDs, block.BlockID)
		}
		wantIDs := make([]string, 0, len(test.Expected.Blocks))
		for _, block := range test.Expected.Blocks {
			wantIDs = append(wantIDs, block.BlockID)
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("%s: blocks = %v, want %v", test.Name, gotIDs, wantIDs)
		}
	}
}
