package upstream

import (
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestNewCatalogBuildsImmutableSnapshot(t *testing.T) {
	cfg := testConfig(
		testUpstreamConfig("up-a", "https://a.example.invalid/v1", "secret://test/a"),
		testUpstreamConfig("up-b", "https://b.example.invalid/v1", "secret://test/b"),
	)
	catalog, err := NewCatalog(cfg, WithCatalogVersion("cfg-v7"), WithCatalogAsOf(testAsOf))
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}

	snap := catalog.Snapshot()
	if snap.Version != "cfg-v7" {
		t.Fatalf("snapshot version = %q, want cfg-v7", snap.Version)
	}
	if !snap.AsOf.Equal(testAsOf) {
		t.Fatalf("snapshot as_of = %v, want %v", snap.AsOf, testAsOf)
	}
	if len(snap.Upstreams) != 2 {
		t.Fatalf("snapshot has %d upstreams, want 2", len(snap.Upstreams))
	}
	upA, ok := catalog.Upstream("up-a")
	if !ok {
		t.Fatal("Upstream(up-a) not found")
	}
	if upA.BaseURL != "https://a.example.invalid/v1" {
		t.Fatalf("up-a base URL = %q", upA.BaseURL)
	}
	price, ok := upA.Models["test-model"]
	if !ok {
		t.Fatal("up-a missing test-model price")
	}
	want := ModelPrice{
		PublicName: "test-model",
		Currency:   "CREDIT",
		Input:      1_000_000,
		Output:     2_000_000,
		CacheRead:  100_000,
		CacheWrite: 200_000,
	}
	if price != want {
		t.Fatalf("price = %+v, want %+v", price, want)
	}
	if _, ok := catalog.Upstream("missing"); ok {
		t.Fatal("Upstream(missing) reported found")
	}
}

func TestNewCatalogDefaultVersionIsConfigChecksum(t *testing.T) {
	// The default constructor path uses config.Checksum, which only works on
	// a validated configuration. Load the checked-in example config for it.
	cfg, err := config.LoadFile("../../configs/aggregator.example.yaml")
	if err != nil {
		t.Skipf("example configuration is not loadable yet: %v", err)
	}
	wantVersion, err := cfg.Checksum()
	if err != nil {
		t.Fatalf("config.Checksum: %v", err)
	}
	catalog, err := NewCatalog(cfg)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	if got := catalog.Snapshot().Version; got != wantVersion {
		t.Fatalf("snapshot version = %q, want config checksum %q", got, wantVersion)
	}
	if got := catalog.Snapshot().AsOf; got.IsZero() {
		t.Fatal("snapshot as_of is zero")
	}
	if len(catalog.Snapshot().Upstreams) == 0 {
		t.Fatal("snapshot has no upstreams")
	}
}

func TestNewCatalogRejectsDuplicateIDs(t *testing.T) {
	cfg := testConfig(
		testUpstreamConfig("dup", "https://a.example.invalid/v1", ""),
		testUpstreamConfig("dup", "https://b.example.invalid/v1", ""),
	)
	_, err := NewCatalog(cfg, WithCatalogVersion("v"))
	if err == nil {
		t.Fatal("NewCatalog with duplicate ids = nil error")
	}
}

func TestNewCatalogRejectsEmptyID(t *testing.T) {
	cfg := testConfig(testUpstreamConfig("", "https://a.example.invalid/v1", ""))
	if _, err := NewCatalog(cfg, WithCatalogVersion("v")); err == nil {
		t.Fatal("NewCatalog with empty id = nil error")
	}
}

func TestNewCatalogNilConfig(t *testing.T) {
	if _, err := NewCatalog(nil); err == nil {
		t.Fatal("NewCatalog(nil) = nil error")
	}
}

func TestNewCatalogUsesClock(t *testing.T) {
	cfg := testConfig(testUpstreamConfig("up-a", "https://a.example.invalid/v1", ""))
	fake := fakeClock{now: testAsOf.Add(time.Minute)}
	catalog, err := NewCatalog(cfg, WithCatalogVersion("v"), WithCatalogClock(fake))
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	if got := catalog.Snapshot().AsOf; !got.Equal(fake.now) {
		t.Fatalf("as_of = %v, want %v", got, fake.now)
	}
}

type fakeClock struct{ now time.Time }

func (c fakeClock) Now() time.Time { return c.now }

func TestNewCatalogModelWithoutPriceIsAbsent(t *testing.T) {
	cfg := testConfig(testUpstreamConfig("up-a", "https://a.example.invalid/v1", ""))
	cfg.Upstreams[0].Models = nil
	catalog, err := NewCatalog(cfg, WithCatalogVersion("v"))
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	up, _ := catalog.Upstream("up-a")
	if len(up.Models) != 0 {
		t.Fatalf("up-a has %d models, want 0", len(up.Models))
	}
	if _, err := NewCatalog(&config.Config{}, WithCatalogVersion("v")); err != nil {
		t.Fatalf("NewCatalog of empty config: %v", err)
	}
}

func TestCatalogCarriesProviderIdentity(t *testing.T) {
	up := testUpstreamConfig("fyt", "https://fyt.example.invalid/v1", "secret://test/fyt")
	up.ProviderID = "fyt-codeplan"
	up.ProviderPlanID = "fyt-codeplan-starter"
	catalog, err := NewCatalog(testConfig(up), WithCatalogVersion("test-provider"), WithCatalogAsOf(testAsOf))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := catalog.Upstream("fyt")
	if !ok {
		t.Fatal("fyt upstream missing")
	}
	if got.ProviderID != "fyt-codeplan" || got.ProviderPlanID != "fyt-codeplan-starter" {
		t.Fatalf("provider identity = %q/%q", got.ProviderID, got.ProviderPlanID)
	}
}
