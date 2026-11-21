package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// RateCard resolves this downstream model's optional long-context tiers and
// peak windows against an upstream configured base price.
//
// The base price always comes from the upstream entry
// (upstreams[].models[].*_minor_per_million). Tiers, when present, replace the
// per-component base price for the selected input length; peak windows then
// multiply every component of that effective price. A model with neither key
// produces a card with only Base set, which preserves the flat-price behavior.
//
// The returned error is suitable for configuration validation: it names the
// offending tiers[i] or peak_windows[i] field.
func (m ModelConfig) RateCard(base pricing.Price) (pricing.RateCard, error) {
	card := pricing.RateCard{Base: base}
	for _, tier := range m.Tiers {
		card.Tiers = append(card.Tiers, pricing.Tier{
			MaxInputTokens: tier.MaxInputTokens,
			Price: pricing.Price{
				Currency:   base.Currency,
				Input:      tier.InputMinorPerMillion,
				Output:     tier.OutputMinorPerMillion,
				CacheRead:  tier.CacheReadMinorPerMillion,
				CacheWrite: tier.CacheWriteMinorPerMillion,
			},
		})
	}
	for i, window := range m.PeakWindows {
		start, err := pricing.ParseTimeOfDay(window.Start)
		if err != nil {
			return pricing.RateCard{}, fmt.Errorf("peak_windows[%d].start: %w", i, err)
		}
		end, err := pricing.ParseTimeOfDay(window.End)
		if err != nil {
			return pricing.RateCard{}, fmt.Errorf("peak_windows[%d].end: %w", i, err)
		}
		if strings.TrimSpace(window.Timezone) == "" {
			return pricing.RateCard{}, fmt.Errorf("peak_windows[%d].timezone: must not be empty", i)
		}
		location, err := time.LoadLocation(window.Timezone)
		if err != nil {
			return pricing.RateCard{}, fmt.Errorf("peak_windows[%d].timezone: %q is not a known IANA timezone: %w", i, window.Timezone, err)
		}
		card.Peak = append(card.Peak, pricing.PeakWindow{
			Weekdays:      append([]int(nil), window.Weekdays...),
			StartMinute:   start,
			EndMinute:     end,
			Location:      location,
			MultiplierBPS: window.MultiplierBPS,
		})
	}
	if err := card.Validate(); err != nil {
		return pricing.RateCard{}, err
	}
	return card, nil
}
