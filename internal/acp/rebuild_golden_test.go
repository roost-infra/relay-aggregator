package acp

import (
	"encoding/json"
	"os"
	"testing"
)

// Generated from kernel/src/rebuild.ts (testdata/gen/rebuild.mts). Date.now is
// pinned to fixture.nowMillis through the Go-only RebuildPorts.Now; the
// fixture's countTokens is Math.ceil(length/4).
type rebuildGoldenFixture struct {
	NowMillis int64 `json:"nowMillis"`
	Cases     []struct {
		Name     string           `json:"name"`
		Messages []CoreMessage    `json:"messages"`
		State    CompressionState `json:"state"`
		Config   fixtureConfig    `json:"config"`
		Expected RebuildResult    `json:"expected"`
	} `json:"cases"`
}

func loadRebuildGolden(t *testing.T) rebuildGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/rebuild.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture rebuildGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func TestRebuildCompressionStateGoldenFromTypeScript(t *testing.T) {
	fixture := loadRebuildGolden(t)
	for _, test := range fixture.Cases {
		state := test.State
		now := fixture.NowMillis
		got := RebuildCompressionState(&state, test.Messages, test.Config.toConfig(), RebuildPorts{
			CountTokens: ceilQuarterTokens,
			Now:         func() int64 { return now },
		})
		requireJSONValueEqual(t, test.Name, jsonOf(t, got), jsonOf(t, test.Expected))
	}
}
