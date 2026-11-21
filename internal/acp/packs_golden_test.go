package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"testing"
)

// Generated from kernel/src/packs.ts (testdata/gen/packs.mts). The fixture
// pins set semantics for directory listings (sorted by name) because Node's
// readdirSync order is host-dependent while the Go port sorts names.
type packsGoldenFixture struct {
	Names []struct {
		Name  string `json:"name"`
		Valid bool   `json:"valid"`
	} `json:"names"`
	Sanitize []struct {
		Name     string          `json:"name"`
		Raw      json.RawMessage `json:"raw"`
		Expected json.RawMessage `json:"expected"`
	} `json:"sanitize"`
	Builtin struct {
		List           json.RawMessage `json:"list"`
		ResolveDefault json.RawMessage `json:"resolveDefault"`
		ResolveLean    json.RawMessage `json:"resolveLean"`
		ResolveMissing json.RawMessage `json:"resolveMissing"`
		DefaultPack    json.RawMessage `json:"defaultPack"`
		LeanPack       json.RawMessage `json:"leanPack"`
	} `json:"builtin"`
	Dir struct {
		SourceID string `json:"sourceId"`
		Resolve  []struct {
			Name string          `json:"name"`
			Pack json.RawMessage `json:"pack"`
		} `json:"resolve"`
		List json.RawMessage `json:"list"`
	} `json:"dir"`
	Resolver struct {
		ResolveTeam      json.RawMessage `json:"resolveTeam"`
		ResolveLean      json.RawMessage `json:"resolveLean"`
		ResolveDefault   json.RawMessage `json:"resolveDefault"`
		ResolveMissing   json.RawMessage `json:"resolveMissing"`
		ResolveBadName   json.RawMessage `json:"resolveBadName"`
		ResolveTraversal json.RawMessage `json:"resolveTraversal"`
		ListNamesSorted  []string        `json:"listNamesSorted"`
	} `json:"resolver"`
	Chain struct {
		IDs []string `json:"ids"`
	} `json:"chain"`
	LeanHowToCompress            string `json:"leanHowToCompress"`
	LeanHowToCompressLanguage    string `json:"leanHowToCompressLanguage"`
	TimelineRuleLine             string `json:"timelineRuleLine"`
	LeanHowToCompressTimestamped string `json:"leanHowToCompressTimestamped"`
}

func loadPacksGolden(t *testing.T) packsGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/packs.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture packsGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Sanitize) == 0 || len(fixture.Names) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func decodeJSON(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode fixture json: %v", err)
	}
	return value
}

func jsonOf(t *testing.T, value any) any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode marshaled: %v", err)
	}
	return decoded
}

func requireJSONValueEqual(t *testing.T, name string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("%s:\n got %s\nwant %s", name, gotJSON, wantJSON)
	}
}

func TestIsValidPackNameGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadPacksGolden(t).Names {
		if got := IsValidPackName(test.Name); got != test.Valid {
			t.Fatalf("%q: got %v, want %v", test.Name, got, test.Valid)
		}
	}
}

func TestSanitizePackSurfaceGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadPacksGolden(t).Sanitize {
		var raw *PromptPackFile
		if len(test.Raw) > 0 && string(test.Raw) != "null" {
			var file PromptPackFile
			if err := json.Unmarshal(test.Raw, &file); err != nil {
				t.Fatalf("%s: decode raw: %v", test.Name, err)
			}
			raw = &file
		}
		got := jsonOf(t, SanitizePackSurface(raw))
		requireJSONValueEqual(t, test.Name, got, decodeJSON(t, test.Expected))
	}
}

func TestBuiltinPacksGoldenFromTypeScript(t *testing.T) {
	fixture := loadPacksGolden(t).Builtin
	requireJSONValueEqual(t, "list", jsonOf(t, BuiltinSource.List()), decodeJSON(t, fixture.List))
	requireJSONValueEqual(t, "resolve default", jsonOf(t, BuiltinSource.Resolve("default")), decodeJSON(t, fixture.ResolveDefault))
	requireJSONValueEqual(t, "resolve lean", jsonOf(t, BuiltinSource.Resolve("lean")), decodeJSON(t, fixture.ResolveLean))
	requireJSONValueEqual(t, "resolve missing", jsonOf(t, BuiltinSource.Resolve("missing")), decodeJSON(t, fixture.ResolveMissing))
	requireJSONValueEqual(t, "defaultPack", jsonOf(t, DefaultPack), decodeJSON(t, fixture.DefaultPack))
	requireJSONValueEqual(t, "leanPack", jsonOf(t, LeanPack), decodeJSON(t, fixture.LeanPack))
}

func TestDirPackSourceGoldenFromTypeScript(t *testing.T) {
	fixture := loadPacksGolden(t)
	source := CreateDirPackSource(fixture.Dir.SourceID, "testdata/packs")
	for _, test := range fixture.Dir.Resolve {
		requireJSONValueEqual(t, "resolve "+test.Name, jsonOf(t, source.Resolve(test.Name)), decodeJSON(t, test.Pack))
	}
	requireJSONValueEqual(t, "list", jsonOf(t, source.List()), decodeJSON(t, fixture.Dir.List))
}

func TestPackResolverGoldenFromTypeScript(t *testing.T) {
	fixture := loadPacksGolden(t)
	source := CreateDirPackSource(fixture.Dir.SourceID, "testdata/packs")
	resolver := CreatePackResolver([]PackSource{source, BuiltinSource})
	requireJSONValueEqual(t, "resolve team", jsonOf(t, resolver.Resolve("team")), decodeJSON(t, fixture.Resolver.ResolveTeam))
	requireJSONValueEqual(t, "resolve lean", jsonOf(t, resolver.Resolve("lean")), decodeJSON(t, fixture.Resolver.ResolveLean))
	requireJSONValueEqual(t, "resolve default", jsonOf(t, resolver.Resolve("default")), decodeJSON(t, fixture.Resolver.ResolveDefault))
	requireJSONValueEqual(t, "resolve missing", jsonOf(t, resolver.Resolve("missing")), decodeJSON(t, fixture.Resolver.ResolveMissing))
	requireJSONValueEqual(t, "resolve bad name", jsonOf(t, resolver.Resolve("bad name")), decodeJSON(t, fixture.Resolver.ResolveBadName))
	requireJSONValueEqual(t, "resolve traversal", jsonOf(t, resolver.Resolve("../team")), decodeJSON(t, fixture.Resolver.ResolveTraversal))
	names := make([]string, 0)
	for _, pack := range resolver.ListPacks() {
		names = append(names, pack.Name)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, fixture.Resolver.ListNamesSorted) {
		t.Fatalf("listPacks names = %v, want %v", names, fixture.Resolver.ListNamesSorted)
	}
	ids := make([]string, 0)
	for _, source := range DefaultPackSources("testdata/packs", []string{"testdata/packs"}) {
		ids = append(ids, source.ID())
	}
	if !reflect.DeepEqual(ids, fixture.Chain.IDs) {
		t.Fatalf("chain ids = %v, want %v", ids, fixture.Chain.IDs)
	}
}

func TestLeanPackConstantsGoldenFromTypeScript(t *testing.T) {
	fixture := loadPacksGolden(t)
	if LeanHowToCompress != fixture.LeanHowToCompress {
		t.Fatal("LeanHowToCompress differs from upstream")
	}
	if LeanHowToCompressFor(true) != fixture.LeanHowToCompressLanguage {
		t.Fatal("LeanHowToCompressFor(true) differs from upstream")
	}
	if LeanHowToCompressFor(false) != fixture.LeanHowToCompress {
		t.Fatal("LeanHowToCompressFor(false) differs from upstream")
	}
	if TimelineRuleLine != fixture.TimelineRuleLine {
		t.Fatal("TimelineRuleLine differs from upstream")
	}
	if LeanHowToCompressTimestamped != fixture.LeanHowToCompressTimestamped {
		t.Fatal("LeanHowToCompressTimestamped differs from upstream")
	}
}
