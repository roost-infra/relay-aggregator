package acp

import (
	"encoding/json"
	"os"
	"testing"
)

// Generated from kernel/src/report.ts (testdata/gen/report.mts) with
// defaultCountTokens.
type reportGoldenFixture struct {
	Status []struct {
		Name     string           `json:"name"`
		State    CompressionState `json:"state"`
		Messages []CoreMessage    `json:"messages"`
		Options  struct {
			Scope      string            `json:"scope"`
			View       string            `json:"view"`
			Tool       *string           `json:"tool"`
			Sort       string            `json:"sort"`
			Limit      *int              `json:"limit"`
			Meta       *StatusReportMeta `json:"meta"`
			WithConfig bool              `json:"withConfig"`
		} `json:"options"`
		Config           *fixtureConfig `json:"config"`
		OriginalMessages []CoreMessage  `json:"originalMessages"`
		Expected         string         `json:"expected"`
	} `json:"status"`
	Recap []struct {
		Name     string           `json:"name"`
		State    CompressionState `json:"state"`
		BlockID  *string          `json:"blockId"`
		Expected string           `json:"expected"`
	} `json:"recap"`
}

func loadReportGolden(t *testing.T) reportGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/report.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture reportGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Status) == 0 || len(fixture.Recap) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestBuildStatusReportGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadReportGolden(t).Status {
		state := test.State
		options := StatusReportOptions{
			Scope: test.Options.Scope,
			View:  test.Options.View,
			Tool:  test.Options.Tool,
			Sort:  test.Options.Sort,
			Limit: test.Options.Limit,
			Meta:  test.Options.Meta,
		}
		if test.Config != nil && len(test.OriginalMessages) > 0 {
			config := test.Config.toConfig()
			options.Config = &config
			options.OriginalMessages = test.OriginalMessages
		}
		got := BuildStatusReport(&state, test.Messages, DefaultCountTokens, options)
		if got != test.Expected {
			t.Fatalf("%s:\n got %q\nwant %q", test.Name, got, test.Expected)
		}
	}
}

func TestBuildRecapGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadReportGolden(t).Recap {
		state := test.State
		got := BuildRecap(&state, test.BlockID)
		if got != test.Expected {
			t.Fatalf("%s:\n got %q\nwant %q", test.Name, got, test.Expected)
		}
	}
}
