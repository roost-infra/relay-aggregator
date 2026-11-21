package main

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

type fakeDefProvider struct{}

func (fakeDefProvider) Name() string { return "fake" }

func (fakeDefProvider) Definitions() []wire.ToolDef {
	return []wire.ToolDef{{Name: "search"}}
}

func (fakeDefProvider) Execute(context.Context, tools.Call) (tools.Result, error) {
	return tools.Result{Content: []byte(`{"ok":true}`), Usage: tools.Usage{Calls: 1}, Billable: true}, nil
}

func boolPtr(v bool) *bool { return &v }

func TestToolPriceBookFreeModeIsNil(t *testing.T) {
	t.Parallel()
	if book := toolPriceBook(nil); book != nil {
		t.Fatalf("empty config pricing -> %v, want nil free mode", book)
	}
	if book := toolPriceBook(map[string]config.ToolPricingConfig{}); book != nil {
		t.Fatalf("explicit empty pricing -> %v, want nil free mode", book)
	}
}

func TestToolPriceBookConvertsMicroAndSkipsDisabled(t *testing.T) {
	t.Parallel()
	book := toolPriceBook(map[string]config.ToolPricingConfig{
		"search": {
			Unit:              "call",
			UnitPriceMicro:    7000,
			ProviderCostMicro: 750,
			Enabled:           boolPtr(true),
		},
		"fetch": {
			Unit:       "call",
			PriceMinor: 7,
			CostUSD:    0.00075,
			Enabled:    boolPtr(false),
		},
	})
	if len(book) != 1 {
		t.Fatalf("book = %+v, want only search", book)
	}
	price, ok := book["search"]
	if !ok {
		t.Fatal("search price is missing")
	}
	if price.Unit != tools.UnitCall || price.UnitPriceMicro != 7000 || price.ProviderCostMicro != 750 {
		t.Fatalf("search price = %+v", price)
	}
}

func TestToolPriceBookAllDisabledStaysPricedAndEmpty(t *testing.T) {
	t.Parallel()
	// A non-empty config whose entries are all disabled must not turn into
	// free mode: the registry receives an empty but non-nil book and disables
	// the tool surface.
	book := toolPriceBook(map[string]config.ToolPricingConfig{
		"search": {Unit: "call", Enabled: boolPtr(false)},
	})
	if book == nil {
		t.Fatal("all-disabled pricing became nil, which would re-enable free-mode tools")
	}
	if len(book) != 0 {
		t.Fatalf("book = %+v, want empty", book)
	}
	provider := &fakeDefProvider{}
	registry, err := tools.New(tools.Options{
		Providers: []tools.Provider{provider},
		Pricing:   book,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if registry.Enabled() {
		t.Fatal("all-disabled pricing enabled the tool surface")
	}
}
