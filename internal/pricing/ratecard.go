package pricing

import (
	"fmt"
	"time"
	_ "time/tzdata" // IANA zones (for example Asia/Shanghai) must load on hosts without tzdata.
)

// Tier is one long-context price band. It applies when the prompt token count
// is less than or equal to MaxInputTokens. MaxInputTokens <= 0 marks the
// unbounded band and must be the last tier.
type Tier struct {
	MaxInputTokens int64
	Price          Price
}

// PeakWindow is a weekday/time-of-day window whose multiplier is applied to
// every price component. Weekdays are ISO values (Monday = 1 ... Sunday = 7).
// StartMinute is inclusive and EndMinute is exclusive, both as minutes since
// midnight in Location. A window never spans midnight.
type PeakWindow struct {
	Weekdays      []int
	StartMinute   int
	EndMinute     int
	Location      *time.Location
	MultiplierBPS int64
}

// RateCard is a base configured price plus optional long-context tiers and
// peak-window multipliers.
//
// Base is the flat per-component price used when Tiers is empty. When a tier
// matches, its per-component prices replace Base (the currency and the peak
// multiplier still come from the card). Peak windows are evaluated in order and
// only the first match applies; the multiplier is applied to every component
// with the same half-away-from-zero rounding as the rest of this package.
type RateCard struct {
	Base  Price
	Tiers []Tier
	Peak  []PeakWindow
}

// Validate reports whether the card is internally consistent: tiers sorted by
// strictly increasing max_input_tokens with any unbounded tier last, and peak
// windows with valid ISO weekdays, a positive multiplier and a loaded timezone.
// Peak windows may overlap; PriceFor resolves them by declaration order.
func (c RateCard) Validate() error {
	if err := validatePrice("base price", c.Base); err != nil {
		return err
	}
	var previous int64
	for i, tier := range c.Tiers {
		if tier.MaxInputTokens < 0 {
			return fmt.Errorf("pricing: tiers[%d].max_input_tokens must be >= 0, got %d", i, tier.MaxInputTokens)
		}
		if tier.MaxInputTokens == 0 {
			// Zero means unbounded: it must be the last tier and has no upper
			// bound to compare with the previous one.
			if i != len(c.Tiers)-1 {
				return fmt.Errorf("pricing: tiers[%d] is unbounded, so it must be the last tier", i)
			}
		} else {
			if i > 0 && tier.MaxInputTokens <= previous {
				return fmt.Errorf("pricing: tiers[%d].max_input_tokens %d must be greater than the previous tier's %d (tiers must be sorted, non-overlapping and strictly increasing)",
					i, tier.MaxInputTokens, previous)
			}
			previous = tier.MaxInputTokens
		}
		if err := validatePrice(fmt.Sprintf("tiers[%d]", i), tier.Price); err != nil {
			return err
		}
	}
	for i, window := range c.Peak {
		if err := validatePeakWindow(fmt.Sprintf("peak_windows[%d]", i), window); err != nil {
			return err
		}
	}
	return nil
}

func validatePrice(field string, p Price) error {
	for _, component := range []struct {
		name  string
		value int64
	}{
		{"input", p.Input},
		{"output", p.Output},
		{"cache_read", p.CacheRead},
		{"cache_write", p.CacheWrite},
	} {
		if component.value < 0 {
			return fmt.Errorf("pricing: %s.%s must be >= 0, got %d", field, component.name, component.value)
		}
	}
	return nil
}

func validatePeakWindow(field string, window PeakWindow) error {
	if len(window.Weekdays) == 0 {
		return fmt.Errorf("pricing: %s.weekdays must list at least one ISO weekday", field)
	}
	seen := make(map[int]bool, len(window.Weekdays))
	for _, day := range window.Weekdays {
		if day < 1 || day > 7 {
			return fmt.Errorf("pricing: %s.weekdays contains %d; ISO weekdays are 1 (Monday) through 7 (Sunday)", field, day)
		}
		if seen[day] {
			return fmt.Errorf("pricing: %s.weekdays lists %d more than once", field, day)
		}
		seen[day] = true
	}
	if window.StartMinute < 0 || window.StartMinute >= 24*60 {
		return fmt.Errorf("pricing: %s.start must be within [00:00, 24:00), got minute %d", field, window.StartMinute)
	}
	if window.EndMinute <= window.StartMinute || window.EndMinute > 24*60 {
		return fmt.Errorf("pricing: %s.end must be after start and at most 24:00, got minute %d", field, window.EndMinute)
	}
	if window.Location == nil {
		return fmt.Errorf("pricing: %s.timezone is not loaded", field)
	}
	if window.MultiplierBPS <= 0 {
		return fmt.Errorf("pricing: %s.multiplier_bps must be > 0, got %d", field, window.MultiplierBPS)
	}
	return nil
}

// PriceFor selects the effective price for promptTokens at instant at: the
// first tier whose MaxInputTokens covers the prompt count (falling back to the
// last tier), then the first matching peak window's multiplier.
//
// An unbounded last tier (MaxInputTokens == 0) always matches. A zero at skips
// peak matching: callers that do not carry a request start time keep the flat
// or tier price instead of accidentally matching a weekday from year 1.
func (c RateCard) PriceFor(promptTokens int64, at time.Time) (Price, error) {
	if promptTokens < 0 {
		return Price{}, fmt.Errorf("pricing: prompt token count must be non-negative, got %d", promptTokens)
	}
	if err := c.Validate(); err != nil {
		return Price{}, err
	}

	price := c.Base
	if len(c.Tiers) > 0 {
		chosen := c.Tiers[len(c.Tiers)-1]
		for _, tier := range c.Tiers {
			if tier.MaxInputTokens <= 0 || promptTokens <= tier.MaxInputTokens {
				chosen = tier
				break
			}
		}
		price = chosen.Price
		if c.Base.Currency != "" {
			price.Currency = c.Base.Currency
		}
	}
	if at.IsZero() || len(c.Peak) == 0 {
		return price, nil
	}

	for _, window := range c.Peak {
		// Each window is evaluated in its own zone: the same UTC instant can
		// be inside one window and outside another.
		local := at.In(window.Location)
		weekday, minute := isoWeekdayAndMinute(local)
		if !containsDay(window.Weekdays, weekday) {
			continue
		}
		if minute < window.StartMinute || minute >= window.EndMinute {
			continue
		}
		return applyMultiplier(price, window.MultiplierBPS)
	}
	return price, nil
}

func isoWeekdayAndMinute(at time.Time) (int, int) {
	// time.Weekday is Sunday=0..Saturday=6; the config uses ISO Monday=1..Sunday=7.
	weekday := int(at.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	return weekday, at.Hour()*60 + at.Minute()
}

func containsDay(days []int, want int) bool {
	for _, day := range days {
		if day == want {
			return true
		}
	}
	return false
}

func applyMultiplier(price Price, bps int64) (Price, error) {
	if bps == BPSDenominator {
		return price, nil
	}
	scaled := Price{Currency: price.Currency}
	for _, component := range []struct {
		name string
		in   int64
		out  *int64
	}{
		{"input", price.Input, &scaled.Input},
		{"output", price.Output, &scaled.Output},
		{"cache_read", price.CacheRead, &scaled.CacheRead},
		{"cache_write", price.CacheWrite, &scaled.CacheWrite},
	} {
		value, err := MulDiv(component.in, bps, BPSDenominator)
		if err != nil {
			return Price{}, fmt.Errorf("pricing: peak multiplier on %s: %w", component.name, err)
		}
		*component.out = value
	}
	return scaled, nil
}

// ParseTimeOfDay parses a strict 24-hour "HH:MM" clock value into minutes since
// midnight. Both the hour and the minute must be two digits. "24:00" is
// accepted as the exclusive end of a window; callers that require a start time
// reject it because a start must be within [00:00, 24:00).
func ParseTimeOfDay(value string) (int, error) {
	if len(value) != 5 || value[2] != ':' {
		return 0, fmt.Errorf("time %q must have the form HH:MM", value)
	}
	hour, ok := twoDigits(value[0:2])
	if !ok {
		return 0, fmt.Errorf("time %q has an invalid hour", value)
	}
	minute, ok := twoDigits(value[3:5])
	if !ok {
		return 0, fmt.Errorf("time %q has an invalid minute", value)
	}
	if hour > 24 || (hour == 24 && minute != 0) {
		return 0, fmt.Errorf("time %q has an invalid hour", value)
	}
	if minute > 59 {
		return 0, fmt.Errorf("time %q has an invalid minute", value)
	}
	return hour*60 + minute, nil
}

func twoDigits(value string) (int, bool) {
	if len(value) != 2 {
		return 0, false
	}
	first := int(value[0] - '0')
	second := int(value[1] - '0')
	if first < 0 || first > 9 || second < 0 || second > 9 {
		return 0, false
	}
	return first*10 + second, true
}
