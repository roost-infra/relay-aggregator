package discovery

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// RenderOptions controls the generated configuration fragment.
type RenderOptions struct {
	Currency     string
	Timeout      time.Duration
	MaxInFlight  int
	PriorityStep int
}

// RenderResult is the generated configuration fragment plus review notes.
type RenderResult struct {
	YAML      string
	Upstreams int
	Models    int
	// PriceVersion is the billing.price_book version the fragment was generated
	// from (empty for the operator price table). It is printed by the CLI and
	// recorded in the generated comment header; the fragment itself carries the
	// per-model prices, not a version key.
	PriceVersion string
	Warnings     []string
}

type renderedUpstream struct {
	ID          string            `yaml:"id"`
	BaseURL     string            `yaml:"base_url"`
	SecretRef   string            `yaml:"secret_ref"`
	Priority    int               `yaml:"priority"`
	Weight      int               `yaml:"weight"`
	Timeout     string            `yaml:"timeout"`
	MaxInFlight int               `yaml:"max_in_flight"`
	Models      []renderedModelIn `yaml:"models"`
}

// renderedModelIn is one upstream model entry. The plain fields are the retail
// (user-paid) price; the optional cost columns are the CNY cost used only for
// upstream_cost_minor and the compression net gain (billing V2 contract §7).
type renderedModelIn struct {
	PublicName                    string   `yaml:"public_name"`
	Capabilities                  []string `yaml:"capabilities"`
	Currency                      string   `yaml:"currency"`
	InputMinorPerMillion          int64    `yaml:"input_minor_per_million"`
	OutputMinorPerMillion         int64    `yaml:"output_minor_per_million"`
	CacheReadMinorPerMillion      int64    `yaml:"cache_read_minor_per_million"`
	CacheWriteMinorPerMillion     int64    `yaml:"cache_write_minor_per_million"`
	CostInputMinorPerMillion      *int64   `yaml:"cost_input_minor_per_million,omitempty"`
	CostOutputMinorPerMillion     *int64   `yaml:"cost_output_minor_per_million,omitempty"`
	CostCacheReadMinorPerMillion  *int64   `yaml:"cost_cache_read_minor_per_million,omitempty"`
	CostCacheWriteMinorPerMillion *int64   `yaml:"cost_cache_write_minor_per_million,omitempty"`
}

type renderedTier struct {
	MaxInputTokens            int64 `yaml:"max_input_tokens"`
	InputMinorPerMillion      int64 `yaml:"input_minor_per_million"`
	OutputMinorPerMillion     int64 `yaml:"output_minor_per_million"`
	CacheReadMinorPerMillion  int64 `yaml:"cache_read_minor_per_million"`
	CacheWriteMinorPerMillion int64 `yaml:"cache_write_minor_per_million"`
}

type renderedPeak struct {
	Weekdays      []int  `yaml:"weekdays"`
	Start         string `yaml:"start"`
	End           string `yaml:"end"`
	Timezone      string `yaml:"timezone"`
	MultiplierBPS int64  `yaml:"multiplier_bps"`
}

// renderedModelOut is one downstream model entry. Billing V2 generates
// pricing_mode: retail and deliberately omits downstream_multiplier_bps: the
// configured upstream price already is the user-paid retail price.
type renderedModelOut struct {
	PublicName   string         `yaml:"public_name"`
	Capabilities []string       `yaml:"capabilities"`
	PricingMode  string         `yaml:"pricing_mode"`
	Tiers        []renderedTier `yaml:"tiers,omitempty"`
	PeakWindows  []renderedPeak `yaml:"peak_windows,omitempty"`
}

type renderedConfig struct {
	Upstreams []renderedUpstream `yaml:"upstreams"`
	Models    []renderedModelOut `yaml:"models"`
}

// pricedModel is the renderer's source-neutral view of one model's prices.
type pricedModel struct {
	Retail Prices
	Cost   *CostPrices
	Tiers  []PriceBookTier
	Peak   []PriceBookWindow
}

// priceSource resolves one station's model prices.
type priceSource interface {
	priced(stationID, model string) (pricedModel, bool)
}

type priceTableSource struct{ table *PriceTable }

func (s priceTableSource) priced(stationID, model string) (pricedModel, bool) {
	price, ok := s.table.Lookup(stationID, model)
	if !ok {
		return pricedModel{}, false
	}
	return pricedModel{Retail: price}, true
}

type priceBookSource struct{ book *PriceBook }

func (s priceBookSource) priced(_ string, model string) (pricedModel, bool) {
	resolved, ok := s.book.Lookup(model)
	if !ok {
		return pricedModel{}, false
	}
	return pricedModel{Retail: resolved.Retail, Cost: resolved.Cost, Tiers: resolved.Tiers, Peak: resolved.Peak}, true
}

// RenderConfig turns discovery reports plus an operator price table into a
// configuration fragment that can be merged into configs/aggregator.yaml.
//
// Models without a price are skipped: a zero price would route as free, so it
// is not a safe default for discovered data. Ordering is deterministic.
func RenderConfig(reports []Report, prices *PriceTable, opts RenderOptions) (RenderResult, error) {
	if prices == nil {
		return RenderResult{}, fmt.Errorf("discovery: render: a price table is required")
	}
	return renderReports(reports, priceTableSource{table: prices}, opts)
}

// RenderConfigFromBook turns discovery reports plus the console internal price
// book into a configuration fragment. It is the billing V2 path: every generated
// upstream model carries the retail price plus the optional CNY cost columns,
// and the generated downstream models use pricing_mode: retail with the book's
// long-context tiers and peak windows.
func RenderConfigFromBook(reports []Report, book *PriceBook, opts RenderOptions) (RenderResult, error) {
	if book == nil {
		return RenderResult{}, fmt.Errorf("discovery: render: a price book is required")
	}
	result, err := renderReports(reports, priceBookSource{book: book}, opts)
	if err != nil {
		return result, err
	}
	result.PriceVersion = book.Version
	return result, nil
}

func renderReports(reports []Report, prices priceSource, opts RenderOptions) (RenderResult, error) {
	result := RenderResult{}
	if strings.TrimSpace(opts.Currency) == "" {
		return result, fmt.Errorf("discovery: render: currency is required")
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.MaxInFlight <= 0 {
		opts.MaxInFlight = 16
	}
	if opts.PriorityStep <= 0 {
		opts.PriorityStep = 10
	}

	var cfg renderedConfig
	modelSet := make(map[string]bool)
	modelPolicy := make(map[string]pricedModel)
	seenIDs := make(map[string]bool)
	priority := opts.PriorityStep
	for _, report := range reports {
		if report.Err != "" {
			result.Warnings = append(result.Warnings, fmt.Sprintf("station %s skipped: %s", report.Seed.ID, report.Err))
			continue
		}
		if seenIDs[report.Seed.ID] {
			result.Warnings = append(result.Warnings, fmt.Sprintf("station %s skipped: duplicate id", report.Seed.ID))
			continue
		}
		var models []renderedModelIn
		for _, model := range report.Models {
			price, ok := prices.priced(report.Seed.ID, model)
			if !ok {
				result.Warnings = append(result.Warnings, fmt.Sprintf("model %s from station %s skipped: no price configured", model, report.Seed.ID))
				continue
			}
			entry := renderedModelIn{
				PublicName:                model,
				Capabilities:              []string{"chat"},
				Currency:                  opts.Currency,
				InputMinorPerMillion:      price.Retail.Input,
				OutputMinorPerMillion:     price.Retail.Output,
				CacheReadMinorPerMillion:  price.Retail.CacheRead,
				CacheWriteMinorPerMillion: price.Retail.CacheWrite,
			}
			if cost := price.Cost; cost != nil {
				// Optional columns: only a configured component is emitted, so a
				// partial cost table keeps the "missing = retail" default.
				entry.CostInputMinorPerMillion = cost.Input
				entry.CostOutputMinorPerMillion = cost.Output
				entry.CostCacheReadMinorPerMillion = cost.CacheRead
				entry.CostCacheWriteMinorPerMillion = cost.CacheWrite
			}
			models = append(models, entry)
			modelSet[model] = true
			modelPolicy[model] = price
		}
		if len(models) == 0 {
			result.Warnings = append(result.Warnings, fmt.Sprintf("station %s skipped: no discovered model has a configured price", report.Seed.ID))
			continue
		}
		seenIDs[report.Seed.ID] = true
		cfg.Upstreams = append(cfg.Upstreams, renderedUpstream{
			ID:          report.Seed.ID,
			BaseURL:     report.Seed.BaseURL,
			SecretRef:   "secret://env/" + report.Seed.KeyEnv,
			Priority:    priority,
			Weight:      100,
			Timeout:     opts.Timeout.String(),
			MaxInFlight: opts.MaxInFlight,
			Models:      models,
		})
		priority += opts.PriorityStep
	}
	if len(cfg.Upstreams) == 0 {
		return result, fmt.Errorf("discovery: render: no station has any priced discovered model")
	}

	publicNames := make([]string, 0, len(modelSet))
	for name := range modelSet {
		publicNames = append(publicNames, name)
	}
	sort.Strings(publicNames)
	for _, name := range publicNames {
		policy := modelPolicy[name]
		out := renderedModelOut{
			PublicName:   name,
			Capabilities: []string{"chat"},
			PricingMode:  "retail",
		}
		// The flat base price on the upstream entry already equals the first
		// tier; only emit tiers when the book actually has more than one band.
		if len(policy.Tiers) > 1 {
			for _, tier := range policy.Tiers {
				out.Tiers = append(out.Tiers, renderedTier{
					MaxInputTokens:            tier.MaxInput,
					InputMinorPerMillion:      tier.Prices.Input.Retail,
					OutputMinorPerMillion:     tier.Prices.Output.Retail,
					CacheReadMinorPerMillion:  tier.Prices.CacheRead.Retail,
					CacheWriteMinorPerMillion: tier.Prices.CacheWrite.Retail,
				})
			}
		}
		for _, window := range policy.Peak {
			out.PeakWindows = append(out.PeakWindows, renderedPeak{
				Weekdays:      append([]int(nil), window.Weekdays...),
				Start:         formatMinute(window.StartMinute),
				End:           formatMinute(window.EndMinute),
				Timezone:      window.Timezone,
				MultiplierBPS: window.MultiplierBPS,
			})
		}
		cfg.Models = append(cfg.Models, out)
	}
	result.Upstreams = len(cfg.Upstreams)
	result.Models = len(cfg.Models)

	var buf bytes.Buffer
	buf.WriteString("# Generated by relay-discover. Review before enabling real traffic.\n")
	buf.WriteString("# - Prices come from the console price book (retail) plus the operator-supplied table.\n")
	buf.WriteString("# - *_minor_per_million fields are retail (what the user pays); cost_*_minor_per_million\n")
	buf.WriteString("#   are CNY cost and are reported only (upstream_cost_minor, compression net gain).\n")
	buf.WriteString("# - pricing_mode is retail: downstream_multiplier_bps is intentionally not generated.\n")
	buf.WriteString("# - secret_ref values use secret://env/<KEY_ENV>; set those environment variables.\n")
	if result.PriceVersion != "" {
		buf.WriteString("# - price book version: " + result.PriceVersion + "\n")
		buf.WriteString("#   set billing.price_version: \"" + result.PriceVersion + "\" in configs/aggregator.yaml so\n")
		buf.WriteString("#   reserve pins the lease to this version.\n")
	}
	buf.WriteString("# - Merge these upstreams/models into configs/aggregator.yaml.\n")
	for _, warning := range result.Warnings {
		buf.WriteString("# " + warning + "\n")
	}
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(cfg); err != nil {
		return result, fmt.Errorf("discovery: render: encode YAML: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return result, fmt.Errorf("discovery: render: close YAML encoder: %w", err)
	}
	result.YAML = buf.String()
	return result, nil
}

// formatMinute renders "minutes since midnight" as the strict HH:MM the
// configuration parser expects. 24:00 is accepted as an exclusive window end.
func formatMinute(minute int) string {
	if minute < 0 {
		minute = 0
	}
	if minute > 24*60 {
		minute = 24 * 60
	}
	return fmt.Sprintf("%02d:%02d", minute/60, minute%60)
}
