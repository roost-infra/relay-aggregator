package upstream

import (
	"errors"
	"fmt"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// CatalogOption configures NewCatalog. Options exist for tests and for the
// simulation mode; production code uses NewCatalog(cfg) with no options.
type CatalogOption func(*catalogOptions)

type catalogOptions struct {
	version string
	asOf    time.Time
	clk     clock.Clock
}

// WithCatalogVersion overrides the config checksum used as the snapshot
// version. It exists for tests and the in-process simulation, where the config
// was built programmatically and did not go through Parse/Checksum.
func WithCatalogVersion(version string) CatalogOption {
	return func(o *catalogOptions) { o.version = version }
}

// WithCatalogAsOf stamps the snapshot with an explicit as_of time instead of
// the clock reading.
func WithCatalogAsOf(t time.Time) CatalogOption {
	return func(o *catalogOptions) { o.asOf = t }
}

// WithCatalogClock sets the clock used for as_of.
func WithCatalogClock(clk clock.Clock) CatalogOption {
	return func(o *catalogOptions) { o.clk = clk }
}

// catalog is the immutable implementation of Catalog. The snapshot, its slice
// and the per-upstream model maps are built once and only read afterwards.
type catalog struct {
	snapshot Snapshot
	byID     map[string]Upstream
}

// NewCatalog builds the immutable catalog snapshot from a validated
// configuration. Everything the router needs (public model name to price and
// currency) is copied out of the config: no config lookup, JSON parse or disk
// read happens on the routing path.
//
// The snapshot version is the configuration checksum (config.Checksum), so a
// request can be bound to the exact price set it was routed with. The as_of
// time is taken from the clock at construction.
func NewCatalog(cfg *config.Config, opts ...CatalogOption) (Catalog, error) {
	if cfg == nil {
		return nil, errors.New("upstream: NewCatalog: nil config")
	}
	o := catalogOptions{clk: clock.Real{}}
	for _, opt := range opts {
		opt(&o)
	}
	if o.version == "" {
		version, err := cfg.Checksum()
		if err != nil {
			return nil, fmt.Errorf("upstream: NewCatalog: config checksum: %w", err)
		}
		o.version = version
	}
	asOf := o.asOf
	if asOf.IsZero() {
		if o.clk == nil {
			o.clk = clock.Real{}
		}
		asOf = o.clk.Now()
	}

	// Downstream models may carry a long-context/peak pricing policy. The
	// catalog resolves it against each upstream's flat configured price, so a
	// request never parses YAML or timezones on the routing path.
	policies := make(map[string]*PricingPolicy, len(cfg.Models))
	for _, model := range cfg.Models {
		card, err := model.RateCard(pricing.Price{})
		if err != nil {
			return nil, fmt.Errorf("upstream: NewCatalog: model %q pricing: %w", model.PublicName, err)
		}
		if len(card.Tiers) == 0 && len(card.Peak) == 0 {
			continue
		}
		policies[model.PublicName] = &PricingPolicy{Tiers: card.Tiers, PeakWindows: card.Peak}
	}

	ups := make([]Upstream, 0, len(cfg.Upstreams))
	byID := make(map[string]Upstream, len(cfg.Upstreams))
	for _, uc := range cfg.Upstreams {
		if uc.ID == "" {
			return nil, fmt.Errorf("upstream: NewCatalog: upstream with empty id")
		}
		if _, dup := byID[uc.ID]; dup {
			return nil, fmt.Errorf("upstream: NewCatalog: duplicate upstream id %q", uc.ID)
		}
		models := make(map[string]ModelPrice, len(uc.Models))
		for _, mc := range uc.Models {
			if mc.PublicName == "" {
				return nil, fmt.Errorf("upstream: NewCatalog: upstream %q has a model with empty public name", uc.ID)
			}
			if _, dup := models[mc.PublicName]; dup {
				return nil, fmt.Errorf("upstream: NewCatalog: upstream %q lists model %q twice", uc.ID, mc.PublicName)
			}
			models[mc.PublicName] = modelPriceFromConfig(mc, policies[mc.PublicName])
		}
		u := Upstream{
			ID:                 uc.ID,
			ProviderID:         uc.ProviderID,
			ProviderPlanID:     uc.ProviderPlanID,
			BaseURL:            uc.BaseURL,
			Priority:           uc.Priority,
			Weight:             uc.Weight,
			MaxInFlight:        uc.MaxInFlight,
			Timeout:            uc.Timeout,
			InputIncludesCache: uc.InputIncludesCache,
			Models:             models,
		}
		ups = append(ups, u)
		byID[u.ID] = u
	}

	return &catalog{
		snapshot: Snapshot{Version: o.version, AsOf: asOf, Upstreams: ups},
		byID:     byID,
	}, nil
}

// modelPriceFromConfig copies one configured upstream model into the immutable
// catalog value. The cost columns are optional: a nil pointer means "cost =
// retail", so a configuration that never splits cost from retail keeps the
// pre-V2 economics exactly.
func modelPriceFromConfig(mc config.UpstreamModelConfig, policy *PricingPolicy) ModelPrice {
	price := ModelPrice{
		PublicName:    mc.PublicName,
		UpstreamModel: mc.UpstreamModel,
		Currency:      mc.Currency,
		Input:         mc.InputMinorPerMillion,
		Output:        mc.OutputMinorPerMillion,
		CacheRead:     mc.CacheReadMinorPerMillion,
		CacheWrite:    mc.CacheWriteMinorPerMillion,
		Policy:        policy,
	}
	if mc.CostInputMinorPerMillion != nil || mc.CostOutputMinorPerMillion != nil ||
		mc.CostCacheReadMinorPerMillion != nil || mc.CostCacheWriteMinorPerMillion != nil {
		price.CostConfigured = true
		price.CostInput = optionalPrice(mc.CostInputMinorPerMillion, mc.InputMinorPerMillion)
		price.CostOutput = optionalPrice(mc.CostOutputMinorPerMillion, mc.OutputMinorPerMillion)
		price.CostCacheRead = optionalPrice(mc.CostCacheReadMinorPerMillion, mc.CacheReadMinorPerMillion)
		price.CostCacheWrite = optionalPrice(mc.CostCacheWriteMinorPerMillion, mc.CacheWriteMinorPerMillion)
	}
	return price
}

// optionalPrice resolves one optional cost component: an explicit value wins,
// a missing one falls back to the retail price of the same component.
func optionalPrice(cost *int64, retail int64) int64 {
	if cost == nil {
		return retail
	}
	return *cost
}

// Snapshot returns the immutable catalog snapshot. Callers must treat the
// returned value and its maps as read-only; the router only reads them.
func (c *catalog) Snapshot() Snapshot { return c.snapshot }

// Upstream returns the upstream with the given id.
func (c *catalog) Upstream(id string) (Upstream, bool) {
	u, ok := c.byID[id]
	return u, ok
}
