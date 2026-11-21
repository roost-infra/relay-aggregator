package tools

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

func pricedRegistry(t *testing.T, pricing map[string]Price) *Registry {
	t.Helper()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("search"), def("fetch")}}
	registry, err := New(Options{Providers: []Provider{provider}, Pricing: pricing})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return registry
}

func TestPriceChargeUsesMicroUnits(t *testing.T) {
	t.Parallel()
	price := Price{Unit: UnitCall, UnitPriceMicro: 7000, ProviderCostMicro: 750}
	charge, ok := price.Charge("search", Usage{Calls: 1})
	if !ok {
		t.Fatal("charge not produced")
	}
	if charge.Tool != "search" || charge.Unit != UnitCall || charge.Quantity != 1 {
		t.Fatalf("charge = %+v", charge)
	}
	if charge.UnitPriceMicro != 7000 || charge.AmountMinor != 7 {
		t.Fatalf("price/amount = %d/%d, want 7000/7", charge.UnitPriceMicro, charge.AmountMinor)
	}
	if charge.ProviderCostMicro != 750 || charge.Status != ToolChargeStatusSucceeded {
		t.Fatalf("cost/status = %d/%q", charge.ProviderCostMicro, charge.Status)
	}

	// Two calls accumulate as quantity 2: 14 minor and 1500 micro cost.
	charge, ok = price.Charge("search", Usage{Calls: 2})
	if !ok || charge.Quantity != 2 || charge.AmountMinor != 14 || charge.ProviderCostMicro != 1500 {
		t.Fatalf("two-call charge = %+v ok=%v", charge, ok)
	}
}

func TestPriceChargeSubMinorRounding(t *testing.T) {
	t.Parallel()
	// 0.5 minor per call rounds half away from zero to 1 minor.
	price := Price{Unit: UnitCall, UnitPriceMicro: 500}
	charge, ok := price.Charge("ocr", Usage{Calls: 1})
	if !ok || charge.AmountMinor != 1 {
		t.Fatalf("half-minor charge = %+v ok=%v, want 1", charge, ok)
	}
	// 0.2 minor rounds down to zero, but the micro price is preserved for
	// aggregation/margin reporting.
	price = Price{Unit: UnitPage, UnitPriceMicro: 200, ProviderCostMicro: 100}
	charge, ok = price.Charge("ocr", Usage{Pages: 1})
	if !ok || charge.AmountMinor != 0 || charge.UnitPriceMicro != 200 {
		t.Fatalf("sub-minor charge = %+v ok=%v", charge, ok)
	}
	// Three pages at 0.2 minor each = 0.6 minor -> 1 minor.
	charge, ok = price.Charge("ocr", Usage{Pages: 3})
	if !ok || charge.AmountMinor != 1 || charge.ProviderCostMicro != 300 {
		t.Fatalf("three-page charge = %+v ok=%v", charge, ok)
	}
}

func TestPriceChargeRequiresMeteredUnit(t *testing.T) {
	t.Parallel()
	price := Price{Unit: UnitCall, UnitPriceMicro: 7000}
	if _, ok := price.Charge("search", Usage{}); ok {
		t.Fatal("usage without a call produced a charge")
	}
	if _, ok := price.Charge("search", Usage{Pages: 1}); ok {
		t.Fatal("usage in another unit produced a call charge")
	}
}

func TestRegistryPricedAllowlistExcludesUnpricedTool(t *testing.T) {
	t.Parallel()
	registry := pricedRegistry(t, map[string]Price{
		"search": {Unit: UnitCall, UnitPriceMicro: 7000, ProviderCostMicro: 750},
	})
	if !registry.Priced() {
		t.Fatal("registry is not in priced mode")
	}
	if got := registry.ToolNames(); len(got) != 1 || got[0] != "search" {
		t.Fatalf("tool names = %v, want only search", got)
	}
	if _, ok := registry.PriceFor("fetch"); ok {
		t.Fatal("unpriced fetch has a price")
	}
	if _, ok := registry.ChargeFor("fetch", Usage{Calls: 1}); ok {
		t.Fatal("unpriced fetch produced a charge")
	}
	charge, ok := registry.ChargeFor("search", Usage{Calls: 1})
	if !ok || charge.AmountMinor != 7 {
		t.Fatalf("search charge = %+v ok=%v", charge, ok)
	}
	if registry.MaxUnitPriceMicro() != 7000 {
		t.Fatalf("max unit price = %d", registry.MaxUnitPriceMicro())
	}
	if minor, ok := registry.ReservationMinor(); !ok || minor != 56 {
		t.Fatalf("reservation = %d ok=%v, want 56", minor, ok)
	}
}

func TestRegistryFreeModeKeepsPhaseOneBehavior(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("search"), def("fetch")}}
	registry, err := New(Options{Providers: []Provider{provider}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if registry.Priced() {
		t.Fatal("registry with no pricing is priced")
	}
	if got := registry.ToolNames(); len(got) != 2 {
		t.Fatalf("tool names = %v, want both tools in free mode", got)
	}
	if _, ok := registry.ChargeFor("search", Usage{Calls: 1}); ok {
		t.Fatal("free mode produced a billable charge")
	}
	if minor, ok := registry.ReservationMinor(); !ok || minor != 0 {
		t.Fatalf("free-mode reservation = %d ok=%v, want 0", minor, ok)
	}
	if len(registry.Warnings()) == 0 {
		t.Fatal("free mode did not warn")
	}
}

func TestRegistryAllZeroPricesDisablesSurface(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("search")}}
	registry, err := New(Options{
		Providers: []Provider{provider},
		Pricing:   map[string]Price{"search": {Unit: UnitCall, UnitPriceMicro: 0}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if registry.Enabled() {
		t.Fatal("zero-priced tool surface is enabled")
	}
	if len(registry.Definitions()) != 0 {
		t.Fatalf("definitions = %v", registry.Definitions())
	}
	if len(registry.Warnings()) == 0 {
		t.Fatal("zero-priced tool did not warn")
	}
}

func TestRegistryPricingValidatesUnit(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("search")}}
	if _, err := New(Options{
		Providers: []Provider{provider},
		Pricing:   map[string]Price{"search": {Unit: "token", UnitPriceMicro: 1}},
	}); err == nil {
		t.Fatal("unknown unit accepted")
	}
}

func TestRegistryExecuteUsesPriceOnlyForBillableResults(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("search")}}
	registry, err := New(Options{
		Providers: []Provider{provider},
		Pricing:   map[string]Price{"search": {Unit: UnitCall, UnitPriceMicro: 7000}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := registry.Execute(context.Background(), Call{Name: "search"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !result.Billable || result.Usage.Calls != 1 {
		t.Fatalf("result = %+v", result)
	}
	// The gateway turns this into a charge only after checking Result.Billable.
	charge, ok := registry.ChargeFor("search", result.Usage)
	if !ok || charge.AmountMinor != 7 {
		t.Fatalf("charge = %+v ok=%v", charge, ok)
	}
}

func TestRegistryExplicitEmptyPricingMapDisablesSurface(t *testing.T) {
	t.Parallel()
	provider := &fakeProvider{name: "fake", defs: []wire.ToolDef{def("search")}}
	registry, err := New(Options{
		Providers: []Provider{provider},
		Pricing:   map[string]Price{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if registry.Enabled() || registry.Priced() {
		t.Fatalf("empty priced map enabled surface: enabled=%v priced=%v", registry.Enabled(), registry.Priced())
	}
	if len(registry.Definitions()) != 0 {
		t.Fatalf("definitions = %v", registry.Definitions())
	}
}
