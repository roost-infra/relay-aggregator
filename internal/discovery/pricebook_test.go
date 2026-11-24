package discovery

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

// internalBookJSON is the console internal price book shape (billing V2
// contract §2.2 as agreed with console-billing): every component is an object
// with the retail and CNY cost columns.
const internalBookJSON = `{
  "version": "2026-11-25.1",
  "hash": "sha256:abc",
  "settings_version": "2026-11-25.1",
  "fx": {"usd_to_credits": 720, "credit_yuan": 0.01},
  "models": [
    {
      "model": "gpt-4o-mini",
      "currency": "CREDIT",
      "tiers": [{
        "max_input": 0,
        "prices": {
          "input":      {"retail_minor_per_million": 150000, "cost_minor_per_million": 60000,  "cost_currency": "CNY"},
          "output":     {"retail_minor_per_million": 600000, "cost_minor_per_million": 240000, "cost_currency": "CNY"},
          "cache_read": {"retail_minor_per_million": 15000,  "cost_minor_per_million": 6000,   "cost_currency": "CNY"},
          "cache_write":{"retail_minor_per_million": 0,      "cost_minor_per_million": 0,      "cost_currency": "CNY"}
        }
      }]
    },
    {
      "model": "claude-3-5-sonnet",
      "currency": "CREDIT",
      "peak": [{"weekdays": [1,2,3,4,5], "start_minute": 540, "end_minute": 1080, "timezone": "Asia/Shanghai", "multiplier_bps": 12000}],
      "tiers": [
        {
          "max_input": 200000,
          "prices": {
            "input":      {"retail_minor_per_million": 3000000, "cost_minor_per_million": 1500000},
            "output":     {"retail_minor_per_million": 15000000, "cost_minor_per_million": 7500000},
            "cache_read": {"retail_minor_per_million": 300000, "cost_minor_per_million": 150000},
            "cache_write":{"retail_minor_per_million": 0, "cost_minor_per_million": 0}
          }
        },
        {
          "max_input": 0,
          "prices": {
            "input":      {"retail_minor_per_million": 6000000, "cost_minor_per_million": 3000000},
            "output":     {"retail_minor_per_million": 30000000, "cost_minor_per_million": 15000000},
            "cache_read": {"retail_minor_per_million": 600000, "cost_minor_per_million": 300000},
            "cache_write":{"retail_minor_per_million": 0, "cost_minor_per_million": 0}
          }
        }
      ]
    }
  ]
}`

// publicBookJSON is the public projection: components are bare retail numbers
// and no cost column is present.
const publicBookJSON = `{
  "version": "2026-11-25.1",
  "hash": "sha256:abc",
  "models": [{
    "model": "gpt-4o-mini",
    "currency": "CREDIT",
    "tiers": [{"max_input": 0, "prices": {"input": 150000, "output": 600000, "cache_read": 15000, "cache_write": 0}}],
    "peak": []
  }]
}`

func TestParseInternalPriceBookObjectComponents(t *testing.T) {
	t.Parallel()
	book, err := ParsePriceBook([]byte(internalBookJSON), "internal")
	if err != nil {
		t.Fatalf("ParsePriceBook: %v", err)
	}
	if book.Version != "2026-11-25.1" || book.SettingsVersion != "2026-11-25.1" || len(book.Models) != 2 {
		t.Fatalf("book = version %q settings %q models %d", book.Version, book.SettingsVersion, len(book.Models))
	}
	model, ok := book.Lookup("claude-3-5-sonnet")
	if !ok {
		t.Fatal("claude-3-5-sonnet not found")
	}
	if model.Retail.Input != 3_000_000 || model.Retail.Output != 15_000_000 {
		t.Fatalf("retail = %+v, want the first (lowest max_input) tier", model.Retail)
	}
	if model.Cost == nil || model.Cost.Input == nil || *model.Cost.Input != 1_500_000 {
		t.Fatalf("cost = %+v, want input 1500000", model.Cost)
	}
	if len(model.Tiers) != 2 || model.Tiers[1].MaxInput != 0 {
		t.Fatalf("tiers = %+v, want the unbounded tier last", model.Tiers)
	}
	if len(model.Peak) != 1 || model.Peak[0].MultiplierBPS != 12_000 || model.Peak[0].Timezone != "Asia/Shanghai" {
		t.Fatalf("peak = %+v", model.Peak)
	}
}

func TestParsePriceBookAcceptsPublicScalarComponents(t *testing.T) {
	t.Parallel()
	book, err := ParsePriceBook([]byte(publicBookJSON), "public")
	if err != nil {
		t.Fatalf("ParsePriceBook: %v", err)
	}
	model, ok := book.Lookup("gpt-4o-mini")
	if !ok {
		t.Fatal("gpt-4o-mini not found")
	}
	if model.Retail.Input != 150_000 || model.Retail.Output != 600_000 {
		t.Fatalf("retail = %+v", model.Retail)
	}
	if model.Cost != nil {
		t.Fatalf("cost = %+v, want none on the public projection", model.Cost)
	}
}

func TestLoadPriceBookFromURLSendsServiceAuth(t *testing.T) {
	t.Parallel()
	var gotAuth, gotService string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotService = r.Header.Get("X-Roost-Service")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(internalBookJSON))
	}))
	defer server.Close()

	book, err := LoadPriceBook(server.URL+"/internal/v1/pricing/book", "svc-token")
	if err != nil {
		t.Fatalf("LoadPriceBook: %v", err)
	}
	if book.Version != "2026-11-25.1" {
		t.Fatalf("version = %q", book.Version)
	}
	if gotAuth != "Bearer svc-token" || gotService != "relay" {
		t.Fatalf("auth headers = %q/%q", gotAuth, gotService)
	}
}

func TestRenderConfigFromBookGeneratesRetailAndCost(t *testing.T) {
	t.Parallel()
	book, err := ParsePriceBook([]byte(internalBookJSON), "internal")
	if err != nil {
		t.Fatalf("ParsePriceBook: %v", err)
	}
	result, err := RenderConfigFromBook(sampleReports(), book, RenderOptions{Currency: "CREDIT"})
	if err != nil {
		t.Fatalf("RenderConfigFromBook: %v", err)
	}
	if result.PriceVersion != "2026-11-25.1" {
		t.Fatalf("price version = %q", result.PriceVersion)
	}
	if strings.Contains(result.YAML, "downstream_multiplier_bps:") {
		t.Fatalf("generated fragment must not carry downstream_multiplier_bps:\n%s", result.YAML)
	}
	if !strings.Contains(result.YAML, "pricing_mode: retail") {
		t.Fatalf("generated models must use pricing_mode: retail:\n%s", result.YAML)
	}
	if !strings.Contains(result.YAML, "cost_input_minor_per_million") {
		t.Fatalf("generated fragment lacks the cost column:\n%s", result.YAML)
	}
	if !strings.Contains(result.YAML, "peak_windows") {
		t.Fatalf("generated fragment lacks the model peak windows:\n%s", result.YAML)
	}
	if !strings.Contains(result.YAML, "billing:\n  price_version:") {
		t.Fatalf("generated fragment lacks billing.price_version:\n%s", result.YAML)
	}

	var fragment struct {
		Upstreams []config.UpstreamConfig `yaml:"upstreams"`
		Models    []config.ModelConfig    `yaml:"models"`
		Billing   config.BillingConfig    `yaml:"billing"`
	}
	if err := yaml.Unmarshal([]byte(result.YAML), &fragment); err != nil {
		t.Fatalf("parse fragment: %v\n%s", err, result.YAML)
	}
	if len(fragment.Upstreams) != 2 {
		t.Fatalf("upstreams = %d", len(fragment.Upstreams))
	}
	if fragment.Billing.PriceVersion != "2026-11-25.1" {
		t.Fatalf("billing.price_version = %q, want the price book version", fragment.Billing.PriceVersion)
	}
	if !strings.Contains(result.YAML, "sha256:abc") {
		t.Fatalf("generated fragment lacks the price book hash comment:\n%s", result.YAML)
	}
	var mini *config.UpstreamModelConfig
	for i := range fragment.Upstreams[0].Models {
		if fragment.Upstreams[0].Models[i].PublicName == "gpt-4o-mini" {
			mini = &fragment.Upstreams[0].Models[i]
		}
	}
	if mini == nil {
		t.Fatalf("gpt-4o-mini missing from the first upstream: %+v", fragment.Upstreams[0])
	}
	if mini.InputMinorPerMillion != 150_000 || mini.OutputMinorPerMillion != 600_000 {
		t.Fatalf("retail price = %+v, want 150000/600000", mini)
	}
	if mini.CostInputMinorPerMillion == nil || *mini.CostInputMinorPerMillion != 60_000 {
		t.Fatalf("cost input = %v, want 60000", mini.CostInputMinorPerMillion)
	}
	if mini.CostOutputMinorPerMillion == nil || *mini.CostOutputMinorPerMillion != 240_000 {
		t.Fatalf("cost output = %v, want 240000", mini.CostOutputMinorPerMillion)
	}

	// The generated fragment must pass the same strict validator as a
	// hand-written configuration.
	cfg, err := config.LoadFile(filepath.Join("..", "..", "configs", "aggregator.example.yaml"))
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	cfg.Upstreams = append(cfg.Upstreams, fragment.Upstreams...)
	cfg.Models = append(cfg.Models, fragment.Models...)
	cfg.Billing.PriceVersion = fragment.Billing.PriceVersion
	if err := cfg.Validate(); err != nil {
		t.Fatalf("merged configuration rejected by validator: %v", err)
	}
}

func TestPriceBookRejectsNegativeCost(t *testing.T) {
	t.Parallel()
	body := strings.Replace(internalBookJSON, `"cost_minor_per_million": 60000`, `"cost_minor_per_million": -1`, 1)
	if _, err := ParsePriceBook([]byte(body), "bad"); err == nil {
		t.Fatal("negative cost accepted")
	}
}
