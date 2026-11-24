package upstream

import (
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

// TestCatalogCostDefaultsToRetail verifies billing V2 item 2 at the catalog
// boundary: a model without cost columns reports cost == retail, and an
// explicit cost column is used for CostPrice/CostFor without changing PriceFor.
func TestCatalogCostDefaultsToRetail(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{{
			ID: "up", BaseURL: "https://up.example.invalid/v1", SecretRef: "secret://env/UP_KEY",
			Models: []config.UpstreamModelConfig{{
				PublicName: "m", Currency: "CREDIT",
				InputMinorPerMillion: 1_000_000, OutputMinorPerMillion: 2_000_000,
			}},
		}},
	}
	catalog, err := NewCatalog(cfg, WithCatalogVersion("test-config"))
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	up, ok := catalog.Upstream("up")
	if !ok {
		t.Fatal("upstream missing")
	}
	mp := up.Models["m"]
	if mp.CostConfigured {
		t.Fatal("cost must default to retail when the operator configured no cost column")
	}
	if got := mp.CostPrice(); got.Input != 1_000_000 || got.Output != 2_000_000 {
		t.Fatalf("default cost price = %+v, want retail", got)
	}

	costIn := int64(400_000)
	cfg.Upstreams[0].Models[0].CostInputMinorPerMillion = &costIn
	catalog, err = NewCatalog(cfg, WithCatalogVersion("test-config"))
	if err != nil {
		t.Fatalf("NewCatalog with cost: %v", err)
	}
	up, _ = catalog.Upstream("up")
	mp = up.Models["m"]
	if !mp.CostConfigured || mp.CostPrice().Input != costIn {
		t.Fatalf("cost price = %+v, want input %d", mp.CostPrice(), costIn)
	}
	// Retail is unchanged; a missing cost component falls back to retail.
	at := time.Now()
	price, err := mp.PriceFor(1000, at)
	if err != nil {
		t.Fatalf("PriceFor: %v", err)
	}
	if price.Input != 1_000_000 || price.Output != 2_000_000 {
		t.Fatalf("retail price = %+v", price)
	}
	cost, err := mp.CostFor(1000, at)
	if err != nil {
		t.Fatalf("CostFor: %v", err)
	}
	if cost.Input != costIn || cost.Output != 2_000_000 {
		t.Fatalf("cost price = %+v, want input %d and output retail", cost, costIn)
	}
}
