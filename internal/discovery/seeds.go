// Package discovery probes candidate OpenAI-compatible relay stations and
// produces configuration fragments for relay-aggregator.
//
// It only performs read-only discovery: list models, optionally read the
// station's proposed /api/pricing metadata, and optionally send one small chat
// completion to verify the station is real. Prices are not trusted from the
// network: the generated configuration takes prices from an operator-supplied
// price table, and every station still needs a human decision before it is
// enabled for real traffic.
package discovery

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Seed is one candidate relay station.
type Seed struct {
	// ID is the local upstream id; it must be unique and is used in logs and
	// the generated configuration.
	ID string `yaml:"id" json:"id"`
	// BaseURL is the OpenAI-compatible base URL. It must be https and public;
	// the same address policy as the upstream client applies.
	BaseURL string `yaml:"base_url" json:"base_url"`
	// KeyEnv names the environment variable holding the station API key. The
	// key itself is never read from the seed file.
	KeyEnv string `yaml:"key_env" json:"key_env"`
}

// SeedFile is the discovery input document.
type SeedFile struct {
	Stations []Seed `yaml:"stations"`
}

// LoadSeeds reads and validates a seed file.
func LoadSeeds(path string) ([]Seed, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("discovery: read seeds %s: %w", path, err)
	}
	var file SeedFile
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("discovery: parse seeds %s: %w", path, err)
	}
	if len(file.Stations) == 0 {
		return nil, fmt.Errorf("discovery: seeds %s: at least one station is required", path)
	}
	seen := make(map[string]bool, len(file.Stations))
	for i, seed := range file.Stations {
		if strings.TrimSpace(seed.ID) == "" {
			return nil, fmt.Errorf("discovery: seeds %s: stations[%d].id must not be empty", path, i)
		}
		if seen[seed.ID] {
			return nil, fmt.Errorf("discovery: seeds %s: duplicate station id %q", path, seed.ID)
		}
		seen[seed.ID] = true
		if strings.TrimSpace(seed.BaseURL) == "" {
			return nil, fmt.Errorf("discovery: seeds %s: stations[%d].base_url must not be empty", path, i)
		}
		if strings.TrimSpace(seed.KeyEnv) == "" {
			return nil, fmt.Errorf("discovery: seeds %s: stations[%d].key_env must not be empty", path, i)
		}
	}
	return file.Stations, nil
}

// Prices is one model price in minor units per million tokens per component.
type Prices struct {
	Input      int64 `yaml:"input_minor_per_million" json:"input_minor_per_million"`
	Output     int64 `yaml:"output_minor_per_million" json:"output_minor_per_million"`
	CacheRead  int64 `yaml:"cache_read_minor_per_million" json:"cache_read_minor_per_million"`
	CacheWrite int64 `yaml:"cache_write_minor_per_million" json:"cache_write_minor_per_million"`
}

// PriceTable is the operator-supplied price source for generated
// configuration. Station overrides take precedence over defaults.
type PriceTable struct {
	Defaults map[string]Prices            `yaml:"defaults"`
	Stations map[string]map[string]Prices `yaml:"stations"`
}

// LoadPriceTable reads and validates a price table.
func LoadPriceTable(path string) (*PriceTable, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("discovery: read prices %s: %w", path, err)
	}
	var table PriceTable
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&table); err != nil {
		return nil, fmt.Errorf("discovery: parse prices %s: %w", path, err)
	}
	for model, price := range table.Defaults {
		if err := price.validate(); err != nil {
			return nil, fmt.Errorf("discovery: prices %s: default model %q: %w", path, model, err)
		}
	}
	for station, models := range table.Stations {
		for model, price := range models {
			if err := price.validate(); err != nil {
				return nil, fmt.Errorf("discovery: prices %s: station %q model %q: %w", path, station, model, err)
			}
		}
	}
	return &table, nil
}

func (p Prices) validate() error {
	for name, value := range map[string]int64{
		"input_minor_per_million":       p.Input,
		"output_minor_per_million":      p.Output,
		"cache_read_minor_per_million":  p.CacheRead,
		"cache_write_minor_per_million": p.CacheWrite,
	} {
		if value < 0 {
			return fmt.Errorf("%s must not be negative, got %d", name, value)
		}
	}
	return nil
}

// Lookup returns the price for a station model, preferring the station
// override and falling back to the default table.
func (t *PriceTable) Lookup(stationID, model string) (Prices, bool) {
	if t == nil {
		return Prices{}, false
	}
	if models, ok := t.Stations[stationID]; ok {
		if price, ok := models[model]; ok {
			return price, true
		}
	}
	if price, ok := t.Defaults[model]; ok {
		return price, true
	}
	return Prices{}, false
}
