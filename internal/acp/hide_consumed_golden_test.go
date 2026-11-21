package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/hide-consumed.ts with node --import tsx. A case that
// carries compressToolNames mirrors a host-injected isCompressTool predicate
// (e.g. the MCP-prefixed name); otherwise Go's nil predicate is the upstream
// bare-name default.
type hideConsumedGoldenFixture struct {
	Cases []struct {
		Name              string             `json:"name"`
		State             CompressionState   `json:"state"`
		Messages          []CoreMessage      `json:"messages"`
		CompressToolNames []string           `json:"compressToolNames"`
		Expected          HideConsumedResult `json:"expected"`
	} `json:"cases"`
}

func TestHideConsumedCompressCallsGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/hide_consumed.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture hideConsumedGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.Cases {
		var predicate func(string) bool
		if test.CompressToolNames != nil {
			names := test.CompressToolNames
			predicate = func(toolName string) bool {
				for _, name := range names {
					if name == toolName {
						return true
					}
				}
				return false
			}
		}
		state := test.State
		got := HideConsumedCompressCalls(&state, test.Messages, predicate)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s:\n got: %#v\nwant: %#v", test.Name, got, test.Expected)
		}
	}
}
