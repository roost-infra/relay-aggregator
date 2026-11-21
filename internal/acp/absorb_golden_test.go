package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from the host lane of kernel/src/absorb.ts (testdata/gen/absorb.mts).
// Date.now is pinned to fixture.nowMillis; the Go test passes the same value
// through AbsorbInput.Now. The fixture's countTokens is Math.ceil(length/4),
// which the test mirrors with an ASCII byte-length counter.
type absorbGoldenFixture struct {
	NowMillis int64 `json:"nowMillis"`
	Apply     []struct {
		Name     string           `json:"name"`
		Messages []CoreMessage    `json:"messages"`
		State    CompressionState `json:"state"`
		Config   fixtureConfig    `json:"config"`
		Input    struct {
			Ref          string  `json:"ref"`
			Summary      string  `json:"summary"`
			AbsorbCallID *string `json:"absorbCallId"`
			NowMillis    int64   `json:"nowMillis"`
		} `json:"input"`
		Expected AbsorbOutcome `json:"expected"`
	} `json:"apply"`
	Parse []struct {
		Name      string        `json:"name"`
		InputType string        `json:"inputType"`
		InputJSON *string       `json:"inputJson"`
		CallID    *string       `json:"callId"`
		Expected  *ParsedAbsorb `json:"expected"`
		Warns     []string      `json:"warns"`
	} `json:"parse"`
}

func loadAbsorbGolden(t *testing.T) absorbGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/absorb.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture absorbGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Apply) == 0 || len(fixture.Parse) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

// ceilQuarterTokens mirrors the fixture's Math.ceil(length / 4): JavaScript
// length is UTF-16 code units.
func ceilQuarterTokens(text string) int {
	return (jsStringLength(text) + 3) / 4
}

func TestApplyAbsorbGoldenFromTypeScript(t *testing.T) {
	fixture := loadAbsorbGolden(t)
	for _, test := range fixture.Apply {
		state := test.State
		now := test.Input.NowMillis
		outcome := ApplyAbsorb(AbsorbInput{
			Ref:          test.Input.Ref,
			Summary:      test.Input.Summary,
			AbsorbCallID: test.Input.AbsorbCallID,
			Messages:     test.Messages,
			State:        &state,
			Config:       test.Config.toConfig(),
			CountTokens:  ceilQuarterTokens,
			Now:          func() int64 { return now },
		})
		if outcome.OK != test.Expected.OK || outcome.ResultText != test.Expected.ResultText {
			t.Fatalf("%s: outcome = %#v, want %#v", test.Name, outcome, test.Expected)
		}
		if !reflect.DeepEqual(outcome.State, test.Expected.State) {
			t.Fatalf("%s: state = %#v, want %#v", test.Name, outcome.State, test.Expected.State)
		}
	}
}

func TestParseAbsorbInputGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadAbsorbGolden(t).Parse {
		var input any
		if test.InputJSON != nil {
			if err := json.Unmarshal([]byte(*test.InputJSON), &input); err != nil {
				t.Fatalf("%s: decode input: %v", test.Name, err)
			}
		}
		var warns []string
		parsed := ParseAbsorbInput(input, test.CallID, func(message string) {
			warns = append(warns, message)
		})
		if !reflect.DeepEqual(parsed, test.Expected) {
			t.Fatalf("%s: parsed = %#v, want %#v", test.Name, parsed, test.Expected)
		}
		if len(warns) != len(test.Warns) {
			t.Fatalf("%s: warns = %#v, want %#v", test.Name, warns, test.Warns)
		}
		for i := range warns {
			if warns[i] != test.Warns[i] {
				t.Fatalf("%s: warns = %#v, want %#v", test.Name, warns, test.Warns)
			}
		}
	}
}
