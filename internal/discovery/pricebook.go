package discovery

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// PriceBook is the console billing.price_book projection used to generate relay
// configuration (billing V2 contract §2.2 / §7). Unlike the operator price
// table it carries both the retail (user-paid) price and the CNY cost columns,
// plus the model-level long-context tiers and peak windows.
//
// The loader accepts the internal book document as JSON or YAML, from a file or
// an http(s) URL. It never contains secrets: the optional service token is read
// from a flag or the environment and only ever sent as a bearer header.
type PriceBook struct {
	Version         string           `yaml:"version" json:"version"`
	SettingsVersion string           `yaml:"settings_version" json:"settings_version"`
	Hash            string           `yaml:"hash" json:"hash"`
	Models          []PriceBookModel `yaml:"models" json:"models"`
	// Source records where the book was loaded from (file path or URL) for the
	// generated comment header.
	Source string `yaml:"-" json:"-"`
}

// PriceBookModel is one model entry of the internal price book.
type PriceBookModel struct {
	Model    string            `yaml:"model" json:"model"`
	Currency string            `yaml:"currency" json:"currency"`
	Cost     *CostPrices       `yaml:"cost" json:"cost"`
	Tiers    []PriceBookTier   `yaml:"tiers" json:"tiers"`
	Peak     []PriceBookWindow `yaml:"peak" json:"peak"`
}

// BookComponent is one component of the price-book "prices" map. The public
// projection carries a bare number:
//
//	"input": 1122500
//
// while the internal projection carries an object with the retail and CNY cost
// columns (console billing V2, agreed 2026-11-24):
//
//	"input": {"retail_minor_per_million": 1122500, "cost_minor_per_million": 544000, "cost_currency": "CNY"}
//
// Both shapes are accepted so the same generator reads the public and internal
// books.
type BookComponent struct {
	Retail       int64
	Cost         *int64
	CostCurrency string
}

// UnmarshalYAML accepts either the scalar (retail only) or the object (retail +
// cost) projection of one component. JSON documents are decoded through the same
// path because JSON is valid YAML.
func (c *BookComponent) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var retail int64
		if err := value.Decode(&retail); err != nil {
			return fmt.Errorf("component price: %w", err)
		}
		c.Retail = retail
		return nil
	case yaml.MappingNode:
		var raw struct {
			Retail       *int64 `yaml:"retail_minor_per_million"`
			Cost         *int64 `yaml:"cost_minor_per_million"`
			CostCurrency string `yaml:"cost_currency"`
		}
		if err := value.Decode(&raw); err != nil {
			return fmt.Errorf("component price object: %w", err)
		}
		if raw.Retail == nil {
			return fmt.Errorf("component price object is missing retail_minor_per_million")
		}
		c.Retail = *raw.Retail
		c.Cost = raw.Cost
		c.CostCurrency = raw.CostCurrency
		return nil
	default:
		return fmt.Errorf("component price must be a number or an object")
	}
}

// BookPrices is the wire shape of the price-book component map.
type BookPrices struct {
	Input      BookComponent `yaml:"input" json:"input"`
	Output     BookComponent `yaml:"output" json:"output"`
	CacheRead  BookComponent `yaml:"cache_read" json:"cache_read"`
	CacheWrite BookComponent `yaml:"cache_write" json:"cache_write"`
	// Cost is the tolerated nested-cost spelling ("prices": {..., "cost": {...}}).
	Cost *CostPrices `yaml:"cost" json:"cost"`
}

// Prices converts the wire shape into the operator price-table shape used by
// the configuration renderer.
func (p BookPrices) Prices() Prices {
	return Prices{Input: p.Input.Retail, Output: p.Output.Retail, CacheRead: p.CacheRead.Retail, CacheWrite: p.CacheWrite.Retail}
}

// CostPrices returns the per-component CNY cost columns of this tier, or nil
// when none was configured.
func (p BookPrices) CostPrices() *CostPrices {
	out := &CostPrices{Input: p.Input.Cost, Output: p.Output.Cost, CacheRead: p.CacheRead.Cost, CacheWrite: p.CacheWrite.Cost}
	if out.Input == nil && out.Output == nil && out.CacheRead == nil && out.CacheWrite == nil {
		return nil
	}
	return out
}

// PriceBookTier is one long-context band. Prices are the retail column; Cost is
// the optional CNY cost column for the same band.
type PriceBookTier struct {
	MaxInput int64       `yaml:"max_input" json:"max_input"`
	Prices   BookPrices  `yaml:"prices" json:"prices"`
	Cost     *CostPrices `yaml:"cost" json:"cost"`
}

// CostPrices is the optional CNY cost column, in minor units per million
// tokens. Nil components fall back to the retail component.
type CostPrices struct {
	Input      *int64 `yaml:"input" json:"input"`
	Output     *int64 `yaml:"output" json:"output"`
	CacheRead  *int64 `yaml:"cache_read" json:"cache_read"`
	CacheWrite *int64 `yaml:"cache_write" json:"cache_write"`
}

// PriceBookWindow is one peak multiplier window (contract §2.1 peak[]).
type PriceBookWindow struct {
	Weekdays      []int  `yaml:"weekdays" json:"weekdays"`
	StartMinute   int    `yaml:"start_minute" json:"start_minute"`
	EndMinute     int    `yaml:"end_minute" json:"end_minute"`
	Timezone      string `yaml:"timezone" json:"timezone"`
	MultiplierBPS int64  `yaml:"multiplier_bps" json:"multiplier_bps"`
}

// PricedModel is one model's resolved configuration prices.
type PricedModel struct {
	Currency string
	// Retail is the flat base price used on every generated upstream entry.
	Retail Prices
	// Cost is the optional CNY cost column; nil means "cost = retail".
	Cost *CostPrices
	// Tiers are the model-level long-context bands (retail only).
	Tiers []PriceBookTier
	// Peak are the model-level peak windows.
	Peak []PriceBookWindow
}

// PriceBookTokenEnv names the environment variable holding the optional service
// token for the internal price book endpoint.
const PriceBookTokenEnv = "ROOST_PRICE_BOOK_TOKEN"

// LoadPriceBook loads the internal price book from a file path or an http(s)
// URL. A non-empty token is sent as a bearer token and as the relay service
// headers used by the console internal API.
func LoadPriceBook(ref, token string) (*PriceBook, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("discovery: price book reference is empty")
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv(PriceBookTokenEnv))
	}
	var data []byte
	var err error
	if isURL(ref) {
		data, err = fetchPriceBook(ref, token)
	} else {
		data, err = os.ReadFile(ref)
	}
	if err != nil {
		return nil, fmt.Errorf("discovery: read price book %s: %w", ref, err)
	}
	return ParsePriceBook(data, ref)
}

// ParsePriceBook decodes and validates one price book document. JSON is valid
// YAML, so a single decoder handles both wire shapes.
func ParsePriceBook(data []byte, source string) (*PriceBook, error) {
	var book PriceBook
	if err := yaml.Unmarshal(data, &book); err != nil {
		return nil, fmt.Errorf("discovery: parse price book %s: %w", source, err)
	}
	if len(book.Models) == 0 {
		return nil, fmt.Errorf("discovery: price book %s: at least one model is required", source)
	}
	seen := make(map[string]bool, len(book.Models))
	for i := range book.Models {
		model := &book.Models[i]
		model.Model = strings.TrimSpace(model.Model)
		if model.Model == "" {
			return nil, fmt.Errorf("discovery: price book %s: models[%d].model must not be empty", source, i)
		}
		if seen[model.Model] {
			return nil, fmt.Errorf("discovery: price book %s: duplicate model %q", source, model.Model)
		}
		seen[model.Model] = true
		if strings.TrimSpace(model.Currency) == "" {
			model.Currency = "CREDIT"
		}
		if err := model.validate(); err != nil {
			return nil, fmt.Errorf("discovery: price book %s: model %q: %w", source, model.Model, err)
		}
		sort.SliceStable(model.Tiers, func(a, b int) bool {
			return tierLess(model.Tiers[a], model.Tiers[b])
		})
	}
	book.Source = source
	return &book, nil
}

func (m *PriceBookModel) validate() error {
	if m.Cost != nil {
		if err := m.Cost.validate("cost"); err != nil {
			return err
		}
	}
	for i := range m.Tiers {
		tier := &m.Tiers[i]
		if tier.MaxInput < 0 {
			return fmt.Errorf("tiers[%d].max_input must be >= 0, got %d", i, tier.MaxInput)
		}
		if err := tier.Prices.Prices().validate(); err != nil {
			return fmt.Errorf("tiers[%d].prices: %w", i, err)
		}
		if err := tier.Prices.CostPrices().validate(fmt.Sprintf("tiers[%d].prices.cost", i)); err != nil {
			return err
		}
		if tier.Prices.Cost != nil {
			if err := tier.Prices.Cost.validate(fmt.Sprintf("tiers[%d].prices.cost", i)); err != nil {
				return err
			}
		}
		if tier.Cost != nil {
			if err := tier.Cost.validate(fmt.Sprintf("tiers[%d].cost", i)); err != nil {
				return err
			}
		}
	}
	for i := range m.Peak {
		window := &m.Peak[i]
		if len(window.Weekdays) == 0 {
			return fmt.Errorf("peak[%d].weekdays must list at least one ISO weekday", i)
		}
		for _, day := range window.Weekdays {
			if day < 1 || day > 7 {
				return fmt.Errorf("peak[%d].weekdays contains %d; ISO weekdays are 1..7", i, day)
			}
		}
		if window.StartMinute < 0 || window.StartMinute >= 24*60 {
			return fmt.Errorf("peak[%d].start_minute must be within [0, 1440), got %d", i, window.StartMinute)
		}
		if window.EndMinute <= window.StartMinute || window.EndMinute > 24*60 {
			return fmt.Errorf("peak[%d].end_minute must be after start and at most 1440, got %d", i, window.EndMinute)
		}
		if strings.TrimSpace(window.Timezone) == "" {
			return fmt.Errorf("peak[%d].timezone must not be empty", i)
		}
		if _, err := time.LoadLocation(window.Timezone); err != nil {
			return fmt.Errorf("peak[%d].timezone %q is not a known IANA timezone", i, window.Timezone)
		}
		if window.MultiplierBPS <= 0 {
			return fmt.Errorf("peak[%d].multiplier_bps must be > 0, got %d", i, window.MultiplierBPS)
		}
	}
	return nil
}

func (c *CostPrices) validate(field string) error {
	if c == nil {
		return nil
	}
	for name, value := range map[string]*int64{
		field + ".input":       c.Input,
		field + ".output":      c.Output,
		field + ".cache_read":  c.CacheRead,
		field + ".cache_write": c.CacheWrite,
	} {
		if value != nil && *value < 0 {
			return fmt.Errorf("%s must be >= 0, got %d", name, *value)
		}
	}
	return nil
}

// tierLess orders tiers by ascending max_input, with the unbounded band
// (max_input == 0) last.
func tierLess(a, b PriceBookTier) bool {
	if a.MaxInput == 0 {
		return false
	}
	if b.MaxInput == 0 {
		return true
	}
	return a.MaxInput < b.MaxInput
}

// Lookup returns the resolved prices for one public model.
func (b *PriceBook) Lookup(model string) (PricedModel, bool) {
	if b == nil {
		return PricedModel{}, false
	}
	for i := range b.Models {
		entry := &b.Models[i]
		if entry.Model != model {
			continue
		}
		if len(entry.Tiers) == 0 {
			return PricedModel{}, false
		}
		base := entry.Tiers[0]
		cost := base.Cost
		if cost == nil {
			cost = base.Prices.CostPrices()
		}
		if cost == nil {
			cost = base.Prices.Cost
		}
		if cost == nil {
			cost = entry.Cost
		}
		return PricedModel{
			Currency: entry.Currency,
			Retail:   base.Prices.Prices(),
			Cost:     cost,
			Tiers:    entry.Tiers,
			Peak:     entry.Peak,
		}, true
	}
	return PricedModel{}, false
}

func isURL(ref string) bool {
	parsed, err := url.Parse(ref)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		return parsed.Host != ""
	default:
		return false
	}
}

func fetchPriceBook(ref, token string) ([]byte, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	request, err := http.NewRequest(http.MethodGet, ref, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Roost-Service", "relay")
		request.Header.Set("X-Service-Token", token)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("price book endpoint returned HTTP %d", response.StatusCode)
	}
	return body, nil
}
