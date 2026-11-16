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
	Currency      string
	Timeout       time.Duration
	MaxInFlight   int
	PriorityStep  int
	MultiplierBPS int64
}

// RenderResult is the generated configuration fragment plus review notes.
type RenderResult struct {
	YAML      string
	Upstreams int
	Models    int
	Warnings  []string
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

type renderedModelIn struct {
	PublicName                string   `yaml:"public_name"`
	Capabilities              []string `yaml:"capabilities"`
	Currency                  string   `yaml:"currency"`
	InputMinorPerMillion      int64    `yaml:"input_minor_per_million"`
	OutputMinorPerMillion     int64    `yaml:"output_minor_per_million"`
	CacheReadMinorPerMillion  int64    `yaml:"cache_read_minor_per_million"`
	CacheWriteMinorPerMillion int64    `yaml:"cache_write_minor_per_million"`
}

type renderedModelOut struct {
	PublicName              string   `yaml:"public_name"`
	Capabilities            []string `yaml:"capabilities"`
	PricingMode             string   `yaml:"pricing_mode"`
	DownstreamMultiplierBPS int64    `yaml:"downstream_multiplier_bps"`
}

type renderedConfig struct {
	Upstreams []renderedUpstream `yaml:"upstreams"`
	Models    []renderedModelOut `yaml:"models"`
}

// RenderConfig turns discovery reports plus an operator price table into a
// configuration fragment that can be merged into configs/aggregator.yaml.
//
// Models without a price are skipped: a zero price would route as free, so it
// is not a safe default for discovered data. Ordering is deterministic.
func RenderConfig(reports []Report, prices *PriceTable, opts RenderOptions) (RenderResult, error) {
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
	if opts.MultiplierBPS <= 0 {
		opts.MultiplierBPS = 12_000
	}
	if prices == nil {
		return result, fmt.Errorf("discovery: render: a price table is required")
	}

	var cfg renderedConfig
	modelSet := make(map[string]bool)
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
			price, ok := prices.Lookup(report.Seed.ID, model)
			if !ok {
				result.Warnings = append(result.Warnings, fmt.Sprintf("model %s from station %s skipped: no price configured", model, report.Seed.ID))
				continue
			}
			models = append(models, renderedModelIn{
				PublicName:                model,
				Capabilities:              []string{"chat"},
				Currency:                  opts.Currency,
				InputMinorPerMillion:      price.Input,
				OutputMinorPerMillion:     price.Output,
				CacheReadMinorPerMillion:  price.CacheRead,
				CacheWriteMinorPerMillion: price.CacheWrite,
			})
			modelSet[model] = true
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
		cfg.Models = append(cfg.Models, renderedModelOut{
			PublicName:              name,
			Capabilities:            []string{"chat"},
			PricingMode:             "multiplier",
			DownstreamMultiplierBPS: opts.MultiplierBPS,
		})
	}
	result.Upstreams = len(cfg.Upstreams)
	result.Models = len(cfg.Models)

	var buf bytes.Buffer
	buf.WriteString("# Generated by relay-discover. Review before enabling real traffic.\n")
	buf.WriteString("# - Prices come from the operator-supplied price table, not from the station.\n")
	buf.WriteString("# - secret_ref values use secret://env/<KEY_ENV>; set those environment variables.\n")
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
