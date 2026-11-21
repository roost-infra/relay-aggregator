package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

// Generated from kernel/src/cache-report.ts (testdata/gen/cache_report.mts)
// with TZ=UTC and Date.now pinned; the Go test pins time.Local to UTC and
// passes the same clock value through CacheReportOptions.Now.
type cacheReportGoldenFixture struct {
	NowMillis int64 `json:"nowMillis"`
	Decompose []struct {
		Name     string              `json:"name"`
		Prev     *CacheSample        `json:"prev"`
		Cur      CacheSample         `json:"cur"`
		Folds    []FoldEvent         `json:"folds"`
		Expected SampleDecomposition `json:"expected"`
	} `json:"decompose"`
	FoldEconomics []struct {
		Name     string             `json:"name"`
		Input    FoldEconomicsInput `json:"input"`
		Price    *PriceProfile      `json:"price"`
		Expected FoldEconomics      `json:"expected"`
	} `json:"foldEconomics"`
	EconomicsSummary []struct {
		Name     string           `json:"name"`
		Folds    []FoldEconomics  `json:"folds"`
		Expected EconomicsSummary `json:"expected"`
	} `json:"economicsSummary"`
	Build []struct {
		Name    string        `json:"name"`
		Samples []CacheSample `json:"samples"`
		Folds   []FoldEvent   `json:"folds"`
		Opts    struct {
			PriceProfile *PriceProfile `json:"priceProfile"`
			MaxLines     *int          `json:"maxLines"`
		} `json:"opts"`
		ExpectedReport CacheReport `json:"expectedReport"`
		SummaryText    string      `json:"summaryText"`
		FullText       string      `json:"fullText"`
	} `json:"build"`
	Format []struct {
		Name         string      `json:"name"`
		Report       CacheReport `json:"report"`
		SessionLabel *string     `json:"sessionLabel"`
		Detail       string      `json:"detail"`
		Expected     string      `json:"expected"`
	} `json:"format"`
}

func loadCacheReportGolden(t *testing.T) cacheReportGoldenFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/cache_report.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture cacheReportGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Decompose) == 0 || len(fixture.Build) == 0 || len(fixture.Format) == 0 {
		t.Fatal("fixture is empty")
	}
	return fixture
}

func pinUTCLocal(t *testing.T) {
	t.Helper()
	previous := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = previous })
}

func TestDecomposeSampleGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCacheReportGolden(t).Decompose {
		got := DecomposeSample(test.Prev, test.Cur, test.Folds)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: got %#v, want %#v", test.Name, got, test.Expected)
		}
	}
}

func TestComputeFoldEconomicsGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCacheReportGolden(t).FoldEconomics {
		got := ComputeFoldEconomics(test.Input, test.Price)
		requireJSONValueEqual(t, test.Name, jsonOf(t, got), jsonOf(t, test.Expected))
	}
}

func TestSummarizeFoldEconomicsGoldenFromTypeScript(t *testing.T) {
	for _, test := range loadCacheReportGolden(t).EconomicsSummary {
		got := SummarizeFoldEconomics(test.Folds)
		if !reflect.DeepEqual(got, test.Expected) {
			t.Fatalf("%s: got %#v, want %#v", test.Name, got, test.Expected)
		}
	}
}

func TestBuildCacheReportGoldenFromTypeScript(t *testing.T) {
	fixture := loadCacheReportGolden(t)
	for _, test := range fixture.Build {
		now := fixture.NowMillis
		got := BuildCacheReport(test.Samples, test.Folds, CacheReportOptions{
			PriceProfile: test.Opts.PriceProfile,
			MaxLines:     test.Opts.MaxLines,
			Now:          func() int64 { return now },
		})
		requireJSONValueEqual(t, test.Name, jsonOf(t, got), jsonOf(t, test.ExpectedReport))
	}
}

func TestFormatCacheReportGoldenFromTypeScript(t *testing.T) {
	pinUTCLocal(t)
	for _, test := range loadCacheReportGolden(t).Format {
		opts := &FormatCacheReportOptions{Detail: test.Detail}
		got := FormatCacheReport(test.Report, test.SessionLabel, opts)
		if got != test.Expected {
			t.Fatalf("%s:\n got %q\nwant %q", test.Name, got, test.Expected)
		}
	}
}
