package acp

import (
	"encoding/json"
	"os"
	"testing"
)

// The fixture is generated from kernel/src/ccr.ts (acp-kernel v0.0.200) with
// node --import tsx, so this test compares the Go port against upstream bytes
// rather than against hand-transcribed expectations.
type ccrGoldenFixture struct {
	Built []struct {
		Input struct {
			Ref              string  `json:"ref"`
			Kind             string  `json:"kind"`
			Tokens           int     `json:"tokens"`
			Head             string  `json:"head"`
			Command          *string `json:"command"`
			RetrieveToolName string  `json:"retrieveToolName"`
		} `json:"input"`
		Placeholder string           `json:"placeholder"`
		Parsed      *ccrGoldenParsed `json:"parsed"`
		Stripped    string           `json:"stripped"`
	} `json:"built"`
	ParseTexts []struct {
		Label  string           `json:"label"`
		Text   string           `json:"text"`
		Parsed *ccrGoldenParsed `json:"parsed"`
	} `json:"parseTexts"`
	Normalized []struct {
		Text     string `json:"text"`
		MaxChars int    `json:"maxChars"`
		Result   string `json:"result"`
	} `json:"normalized"`
	Commands []struct {
		Text     *string `json:"text"`
		MaxChars int     `json:"maxChars"`
		Result   *string `json:"result"`
	} `json:"commands"`
}

type ccrGoldenParsed struct {
	Ref              string  `json:"ref"`
	Kind             string  `json:"kind"`
	Tokens           int     `json:"tokens"`
	RetrieveToolName string  `json:"retrieveToolName"`
	Title            *string `json:"title"`
}

func TestCcrTextGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/ccr_placeholders.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture ccrGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Built) == 0 || len(fixture.ParseTexts) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.Built {
		placeholder := BuildStoredPlaceholder(StoredPlaceholderInput{
			Ref:              test.Input.Ref,
			Kind:             test.Input.Kind,
			Tokens:           test.Input.Tokens,
			Head:             test.Input.Head,
			Command:          test.Input.Command,
			RetrieveToolName: test.Input.RetrieveToolName,
		})
		if placeholder != test.Placeholder {
			t.Fatalf("placeholder for %s = %q, want %q", test.Input.Ref, placeholder, test.Placeholder)
		}
		if stripped := StripLeadingTag(placeholder); stripped != test.Stripped {
			t.Fatalf("stripLeadingTag for %s = %q, want %q", test.Input.Ref, stripped, test.Stripped)
		}
		assertGoldenParsed(t, "built "+test.Input.Ref, ParseStoredPlaceholder(placeholder), test.Parsed)
	}
	for _, test := range fixture.ParseTexts {
		label := test.Label
		if label == "" {
			label = "canonical"
		}
		assertGoldenParsed(t, label, ParseStoredPlaceholder(test.Text), test.Parsed)
	}
	for _, test := range fixture.Normalized {
		if got := NormalizeHead(test.Text, test.MaxChars); got != test.Result {
			t.Fatalf("normalizeHead(%q, %d) = %q, want %q", test.Text, test.MaxChars, got, test.Result)
		}
	}
	for _, test := range fixture.Commands {
		got := ExtractCommand(test.Text, test.MaxChars)
		if test.Result == nil {
			if got != nil {
				t.Fatalf("extractCommand(%v, %d) = %q, want null", test.Text, test.MaxChars, *got)
			}
			continue
		}
		if got == nil || *got != *test.Result {
			t.Fatalf("extractCommand(%v, %d) = %v, want %q", test.Text, test.MaxChars, got, *test.Result)
		}
	}
}

func assertGoldenParsed(t *testing.T, label string, got *ParsedStoredPlaceholder, want *ccrGoldenParsed) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s parsed = %+v, want nil", label, got)
		}
		return
	}
	if got == nil {
		t.Fatalf("%s parsed = nil, want %+v", label, want)
	}
	if got.Ref != want.Ref || got.Kind != want.Kind || got.Tokens != want.Tokens ||
		got.RetrieveToolName != want.RetrieveToolName {
		t.Fatalf("%s parsed = %+v, want %+v", label, got, want)
	}
	if (got.Title == nil) != (want.Title == nil) {
		t.Fatalf("%s title presence = %v, want %v", label, got.Title, want.Title)
	}
	if got.Title != nil && *got.Title != *want.Title {
		t.Fatalf("%s title = %q, want %q", label, *got.Title, *want.Title)
	}
}
