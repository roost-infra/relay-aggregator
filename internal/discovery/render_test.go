package discovery

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestLoadSeeds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "seeds.yaml")
	content := `stations:
  - id: relay-a
    base_url: https://relay-a.example.invalid/v1
    key_env: RELAY_A_KEY
  - id: relay-b
    base_url: https://relay-b.example.invalid
    key_env: RELAY_B_KEY
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	seeds, err := LoadSeeds(path)
	if err != nil {
		t.Fatalf("LoadSeeds: %v", err)
	}
	if len(seeds) != 2 || seeds[0].ID != "relay-a" || seeds[1].KeyEnv != "RELAY_B_KEY" {
		t.Fatalf("seeds = %+v", seeds)
	}
}

func TestLoadSeedsRejectsBadInput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
	}{
		{"duplicate id", `stations:
  - {id: a, base_url: "https://a.example.invalid", key_env: A}
  - {id: a, base_url: "https://b.example.invalid", key_env: B}
`},
		{"missing key env", `stations:
  - {id: a, base_url: "https://a.example.invalid"}
`},
		{"unknown field", `stations:
  - {id: a, base_url: "https://a.example.invalid", key_env: A, token: x}
`},
		{"empty stations", `stations: []
`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "seeds.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadSeeds(path); err == nil {
				t.Fatalf("LoadSeeds(%s) = nil error, want error", tc.name)
			}
		})
	}
}

func TestLoadPriceTable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "prices.yaml")
	content := `defaults:
  gpt-4o-mini:
    input_minor_per_million: 150000
    output_minor_per_million: 600000
stations:
  relay-a:
    gpt-4o-mini:
      input_minor_per_million: 120000
      output_minor_per_million: 500000
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	table, err := LoadPriceTable(path)
	if err != nil {
		t.Fatalf("LoadPriceTable: %v", err)
	}
	if price, ok := table.Lookup("relay-a", "gpt-4o-mini"); !ok || price.Input != 120000 {
		t.Fatalf("station override = %+v ok=%v", price, ok)
	}
	if price, ok := table.Lookup("relay-b", "gpt-4o-mini"); !ok || price.Input != 150000 {
		t.Fatalf("default fallback = %+v ok=%v", price, ok)
	}
	if _, ok := table.Lookup("relay-a", "unknown"); ok {
		t.Fatal("unknown model returned a price")
	}
}

func TestLoadPriceTableRejectsNegativePrices(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "prices.yaml")
	content := `defaults:
  m:
    input_minor_per_million: -1
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPriceTable(path); err == nil {
		t.Fatal("negative price accepted")
	}
}

func sampleReports() []Report {
	return []Report{
		{
			Seed:   Seed{ID: "relay-a", BaseURL: "https://relay-a.example.invalid/v1", KeyEnv: "RELAY_A_KEY"},
			Models: []string{"gpt-4o-mini", "claude-3-5-sonnet", "unpriced-model"},
		},
		{
			Seed:   Seed{ID: "relay-b", BaseURL: "https://relay-b.example.invalid/v1", KeyEnv: "RELAY_B_KEY"},
			Models: []string{"gpt-4o-mini"},
		},
	}
}

func TestRenderConfigProducesValidFragment(t *testing.T) {
	t.Parallel()
	prices := &PriceTable{
		Defaults: map[string]Prices{
			"gpt-4o-mini":       {Input: 150000, Output: 600000},
			"claude-3-5-sonnet": {Input: 3000000, Output: 15000000},
		},
	}
	result, err := RenderConfig(sampleReports(), prices, RenderOptions{Currency: "CREDIT"})
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	if result.Upstreams != 2 || result.Models != 2 {
		t.Fatalf("rendered %d upstreams / %d models, want 2/2", result.Upstreams, result.Models)
	}
	if !strings.Contains(result.YAML, "unpriced-model") {
		t.Fatalf("warnings should mention unpriced model:\n%s", result.YAML)
	}

	var fragment struct {
		Upstreams []config.UpstreamConfig `yaml:"upstreams"`
		Models    []config.ModelConfig    `yaml:"models"`
	}
	if err := yaml.Unmarshal([]byte(result.YAML), &fragment); err != nil {
		t.Fatalf("generated YAML does not parse: %v\n%s", err, result.YAML)
	}
	if len(fragment.Upstreams) != 2 || len(fragment.Models) != 2 {
		t.Fatalf("fragment = %+v", fragment)
	}
	if fragment.Upstreams[0].SecretRef != "secret://env/RELAY_A_KEY" {
		t.Fatalf("secret ref = %q", fragment.Upstreams[0].SecretRef)
	}
	if fragment.Upstreams[0].Models[0].InputMinorPerMillion != 150000 {
		t.Fatalf("price = %+v", fragment.Upstreams[0].Models[0])
	}
}

// TestRenderedFragmentMergesIntoExampleConfig proves the generated fragment is
// accepted by the same strict validator as a hand-written configuration.
func TestRenderedFragmentMergesIntoExampleConfig(t *testing.T) {
	t.Parallel()
	cfg, err := config.LoadFile(filepath.Join("..", "..", "configs", "aggregator.example.yaml"))
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	prices := &PriceTable{Defaults: map[string]Prices{
		"gpt-4o-mini":       {Input: 150000, Output: 600000},
		"claude-3-5-sonnet": {Input: 3000000, Output: 15000000},
	}}
	result, err := RenderConfig(sampleReports(), prices, RenderOptions{Currency: "CREDIT"})
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	var fragment struct {
		Upstreams []config.UpstreamConfig `yaml:"upstreams"`
		Models    []config.ModelConfig    `yaml:"models"`
	}
	if err := yaml.Unmarshal([]byte(result.YAML), &fragment); err != nil {
		t.Fatalf("parse fragment: %v", err)
	}
	cfg.Upstreams = append(cfg.Upstreams, fragment.Upstreams...)
	cfg.Models = append(cfg.Models, fragment.Models...)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("merged configuration rejected by validator: %v", err)
	}
}

func TestRenderConfigRequiresPrices(t *testing.T) {
	t.Parallel()
	if _, err := RenderConfig(sampleReports(), nil, RenderOptions{Currency: "CREDIT"}); err == nil {
		t.Fatal("RenderConfig without prices = nil error")
	}
	if _, err := RenderConfig(sampleReports(), &PriceTable{}, RenderOptions{Currency: "CREDIT"}); err == nil {
		t.Fatal("RenderConfig without any priced model = nil error")
	}
}

func TestExampleDiscoveryFiles(t *testing.T) {
	t.Parallel()
	seeds, err := LoadSeeds(filepath.Join("..", "..", "configs", "seeds.example.yaml"))
	if err != nil {
		t.Fatalf("LoadSeeds example: %v", err)
	}
	if len(seeds) != 2 {
		t.Fatalf("example seeds = %d, want 2", len(seeds))
	}
	table, err := LoadPriceTable(filepath.Join("..", "..", "configs", "prices.example.yaml"))
	if err != nil {
		t.Fatalf("LoadPriceTable example: %v", err)
	}
	if _, ok := table.Lookup("relay-a", "placeholder-chat"); !ok {
		t.Fatal("example price table missing default model")
	}
}

func TestFYTDiscoveryExamples(t *testing.T) {
	t.Parallel()
	seeds, err := LoadSeeds(filepath.Join("..", "..", "configs", "seeds.fyt.example.yaml"))
	if err != nil {
		t.Fatalf("LoadSeeds fyt: %v", err)
	}
	if len(seeds) != 1 || seeds[0].ID != "fyt" || seeds[0].KeyEnv != "FYT_API_KEY" {
		t.Fatalf("fyt seeds = %+v", seeds)
	}
	table, err := LoadPriceTable(filepath.Join("..", "..", "configs", "prices.fyt.example.yaml"))
	if err != nil {
		t.Fatalf("LoadPriceTable fyt: %v", err)
	}
	if price, ok := table.Lookup("fyt", "qwen3.8-flash"); !ok || price.Input != 75000 {
		t.Fatalf("fyt price = %+v ok=%v", price, ok)
	}
}
