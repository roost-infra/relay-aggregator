package pricing

import (
	"errors"
	"math"
	"testing"
	"time"
)

// shanghai is the fixed zone used by the peak-window tests. A fixed zone keeps
// the tests independent of the host tzdata, while still exercising the
// conversion from UTC instants to local weekday/time.
var shanghai = time.FixedZone("CST", 8*60*60)

func testCard() RateCard {
	return RateCard{
		Base: Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000, CacheRead: 100_000, CacheWrite: 200_000},
		Tiers: []Tier{
			{MaxInputTokens: 272_000, Price: Price{Input: 1_000_000, Output: 2_000_000, CacheRead: 100_000, CacheWrite: 200_000}},
			{MaxInputTokens: 0, Price: Price{Input: 3_000_000, Output: 6_000_000, CacheRead: 300_000, CacheWrite: 600_000}},
		},
		Peak: []PeakWindow{{
			Weekdays:      []int{1, 2, 3, 4, 5},
			StartMinute:   9 * 60,
			EndMinute:     12 * 60,
			Location:      shanghai,
			MultiplierBPS: 15_000,
		}},
	}
}

func TestRateCardTierBoundaries(t *testing.T) {
	t.Parallel()
	card := testCard()
	cases := []struct {
		name   string
		tokens int64
		want   int64
	}{
		{"zero", 0, 1_000_000},
		{"below boundary", 271_999, 1_000_000},
		{"exactly at boundary", 272_000, 1_000_000},
		{"one above boundary", 272_001, 3_000_000},
		{"large prompt", 2_000_000, 3_000_000},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := card.PriceFor(tc.tokens, time.Time{})
			if err != nil {
				t.Fatalf("PriceFor(%d) error: %v", tc.tokens, err)
			}
			if got.Input != tc.want {
				t.Fatalf("PriceFor(%d).Input = %d, want %d", tc.tokens, got.Input, tc.want)
			}
			if got.Currency != "CREDIT" {
				t.Fatalf("PriceFor(%d).Currency = %q, want CREDIT", tc.tokens, got.Currency)
			}
		})
	}
}

func TestRateCardUnboundedTier(t *testing.T) {
	t.Parallel()
	card := RateCard{
		Base: Price{Currency: "CREDIT", Input: 1_000_000},
		Tiers: []Tier{
			{MaxInputTokens: 100, Price: Price{Input: 2_000_000}},
			{MaxInputTokens: 0, Price: Price{Input: 4_000_000}},
		},
	}
	got, err := card.PriceFor(1_000_000_000, time.Time{})
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got.Input != 4_000_000 {
		t.Fatalf("unbounded tier input = %d, want 4000000", got.Input)
	}
}

func TestRateCardFallsBackToLastTierWithoutUnbounded(t *testing.T) {
	t.Parallel()
	// The documented rule is "first covering tier, else the last tier".
	card := RateCard{
		Base:  Price{Currency: "CREDIT", Input: 1_000_000},
		Tiers: []Tier{{MaxInputTokens: 100, Price: Price{Input: 2_000_000}}},
	}
	got, err := card.PriceFor(500, time.Time{})
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got.Input != 2_000_000 {
		t.Fatalf("fallback input = %d, want 2000000", got.Input)
	}
}

func TestRateCardEmptyTiersUsesBase(t *testing.T) {
	t.Parallel()
	card := RateCard{Base: Price{Currency: "CREDIT", Input: 7, Output: 8, CacheRead: 9, CacheWrite: 10}}
	got, err := card.PriceFor(999_999, time.Time{})
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got != card.Base {
		t.Fatalf("PriceFor = %+v, want base %+v", got, card.Base)
	}
}

func TestRateCardPeakMatch(t *testing.T) {
	t.Parallel()
	card := testCard()
	weekdayPeak := time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC) // Monday 09:30 Asia/Shanghai
	got, err := card.PriceFor(100, weekdayPeak)
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	// 1.5x on every component; tier 1 applies.
	want := Price{Currency: "CREDIT", Input: 1_500_000, Output: 3_000_000, CacheRead: 150_000, CacheWrite: 300_000}
	if got != want {
		t.Fatalf("peak price = %+v, want %+v", got, want)
	}
}

func TestRateCardPeakOutsideWindow(t *testing.T) {
	t.Parallel()
	card := testCard()
	cases := []struct {
		name string
		at   time.Time
	}{
		{"before start", time.Date(2026, time.January, 5, 0, 30, 0, 0, time.UTC)},       // 08:30 CST
		{"at exclusive end", time.Date(2026, time.January, 5, 4, 0, 0, 0, time.UTC)},    // 12:00 CST
		{"weekend", time.Date(2026, time.January, 3, 1, 30, 0, 0, time.UTC)},            // Saturday
		{"weekday other hours", time.Date(2026, time.January, 6, 8, 0, 0, 0, time.UTC)}, // Tuesday 16:00 CST
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := card.PriceFor(100, tc.at)
			if err != nil {
				t.Fatalf("PriceFor error: %v", err)
			}
			if got != card.Base {
				t.Fatalf("outside peak price = %+v, want base %+v", got, card.Base)
			}
		})
	}
}

func TestRateCardPeakUsesTimezone(t *testing.T) {
	t.Parallel()
	// 12:30 UTC is 20:30 in Shanghai: the same instant is outside the window.
	card := testCard()
	at := time.Date(2026, time.January, 5, 12, 30, 0, 0, time.UTC)
	got, err := card.PriceFor(100, at)
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got != card.Base {
		t.Fatalf("UTC instant mapped into the wrong local window: got %+v", got)
	}

	// 01:30 UTC on the same day is 09:30 in Shanghai, inside the window. The
	// only difference between the two instants is the timezone conversion.
	inside := time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC)
	got, err = card.PriceFor(100, inside)
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got.Input != 1_500_000 {
		t.Fatalf("local peak input = %d, want 1500000", got.Input)
	}
}

func TestRateCardPeakAndTierCombined(t *testing.T) {
	t.Parallel()
	card := testCard()
	at := time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC) // Monday 09:30 CST
	got, err := card.PriceFor(300_000, at)
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	want := Price{Currency: "CREDIT", Input: 4_500_000, Output: 9_000_000, CacheRead: 450_000, CacheWrite: 900_000}
	if got != want {
		t.Fatalf("tier+peak price = %+v, want %+v", got, want)
	}
}

func TestRateCardZeroTimeSkipsPeak(t *testing.T) {
	t.Parallel()
	got, err := testCard().PriceFor(100, time.Time{})
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got != testCard().Base {
		t.Fatalf("zero time price = %+v, want base", got)
	}
}

func TestRateCardNegativePromptTokens(t *testing.T) {
	t.Parallel()
	_, err := testCard().PriceFor(-1, time.Time{})
	if err == nil {
		t.Fatal("PriceFor(-1) = nil error, want rejection")
	}
}

func TestRateCardValidateRejects(t *testing.T) {
	t.Parallel()
	base := Price{Currency: "CREDIT", Input: 1_000_000}
	cases := []struct {
		name string
		card RateCard
	}{
		{"unsorted tiers", RateCard{Base: base, Tiers: []Tier{{MaxInputTokens: 200}, {MaxInputTokens: 100}}}},
		{"duplicate tier boundary", RateCard{Base: base, Tiers: []Tier{{MaxInputTokens: 100}, {MaxInputTokens: 100}}}},
		{"unbounded tier not last", RateCard{Base: base, Tiers: []Tier{{MaxInputTokens: 0}, {MaxInputTokens: 100}}}},
		{"negative tier boundary", RateCard{Base: base, Tiers: []Tier{{MaxInputTokens: -1}}}},
		{"negative tier price", RateCard{Base: base, Tiers: []Tier{{MaxInputTokens: 100, Price: Price{Output: -1}}}}},
		{"negative base price", RateCard{Base: Price{Input: -1}}},
		{"no weekdays", RateCard{Base: base, Peak: []PeakWindow{{StartMinute: 0, EndMinute: 60, Location: shanghai, MultiplierBPS: 1}}}},
		{"weekday zero", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{0}, StartMinute: 0, EndMinute: 60, Location: shanghai, MultiplierBPS: 1}}}},
		{"weekday eight", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{8}, StartMinute: 0, EndMinute: 60, Location: shanghai, MultiplierBPS: 1}}}},
		{"duplicate weekday", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{1, 1}, StartMinute: 0, EndMinute: 60, Location: shanghai, MultiplierBPS: 1}}}},
		{"zero multiplier", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{1}, StartMinute: 0, EndMinute: 60, Location: shanghai, MultiplierBPS: 0}}}},
		{"nil location", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{1}, StartMinute: 0, EndMinute: 60, MultiplierBPS: 1}}}},
		{"start equals end", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{1}, StartMinute: 60, EndMinute: 60, Location: shanghai, MultiplierBPS: 1}}}},
		{"end past midnight", RateCard{Base: base, Peak: []PeakWindow{{Weekdays: []int{1}, StartMinute: 23 * 60, EndMinute: 25 * 60, Location: shanghai, MultiplierBPS: 1}}}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.card.Validate(); err == nil {
				t.Fatalf("Validate() = nil, want an error for %s", tc.name)
			}
		})
	}
	// Windows may overlap: PriceFor resolves them by declaration order, so a
	// valid card is accepted.
	overlap := RateCard{Base: base, Peak: []PeakWindow{
		{Weekdays: []int{1, 2}, StartMinute: 9 * 60, EndMinute: 12 * 60, Location: shanghai, MultiplierBPS: 15_000},
		{Weekdays: []int{2, 3}, StartMinute: 11 * 60, EndMinute: 14 * 60, Location: shanghai, MultiplierBPS: 20_000},
	}}
	if err := overlap.Validate(); err != nil {
		t.Fatalf("Validate(overlapping windows) error: %v", err)
	}
	// A non-overlapping second window in the same zone is accepted.
	ok := RateCard{Base: base, Peak: []PeakWindow{
		{Weekdays: []int{1, 2, 3, 4, 5}, StartMinute: 9 * 60, EndMinute: 12 * 60, Location: shanghai, MultiplierBPS: 20_000},
		{Weekdays: []int{1, 2, 3, 4, 5}, StartMinute: 14 * 60, EndMinute: 18 * 60, Location: shanghai, MultiplierBPS: 20_000},
	}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("Validate(valid windows) error: %v", err)
	}
}

func TestRateCardPeakFirstMatchWins(t *testing.T) {
	t.Parallel()
	card := RateCard{
		Base: Price{Currency: "CREDIT", Input: 1_000_000},
		Peak: []PeakWindow{
			{Weekdays: []int{1}, StartMinute: 9 * 60, EndMinute: 12 * 60, Location: shanghai, MultiplierBPS: 15_000},
			{Weekdays: []int{1}, StartMinute: 10 * 60, EndMinute: 11 * 60, Location: shanghai, MultiplierBPS: 20_000},
		},
	}
	// Monday 10:30 Asia/Shanghai matches both windows; the first one wins.
	at := time.Date(2026, time.January, 5, 2, 30, 0, 0, time.UTC)
	got, err := card.PriceFor(100, at)
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got.Input != 1_500_000 {
		t.Fatalf("first-match input price = %d, want 1500000 from the first window", got.Input)
	}
}

func TestRateCardPeakSundayISODay(t *testing.T) {
	t.Parallel()
	card := RateCard{
		Base: Price{Currency: "CREDIT", Input: 1_000_000},
		Peak: []PeakWindow{{Weekdays: []int{7}, StartMinute: 9 * 60, EndMinute: 12 * 60, Location: shanghai, MultiplierBPS: 15_000}},
	}
	// Sunday 09:30 Asia/Shanghai (ISO 7).
	at := time.Date(2026, time.January, 4, 1, 30, 0, 0, time.UTC)
	got, err := card.PriceFor(100, at)
	if err != nil {
		t.Fatalf("PriceFor error: %v", err)
	}
	if got.Input != 1_500_000 {
		t.Fatalf("Sunday input price = %d, want 1500000", got.Input)
	}
}

func TestParseTimeOfDay(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"00:00", 0, true},
		{"09:00", 540, true},
		{"14:30", 870, true},
		{"23:59", 1439, true},
		{"24:00", 1440, true},
		{"9:00", 0, false},
		{"09:0", 0, false},
		{"09-00", 0, false},
		{"aa:bb", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		got, err := ParseTimeOfDay(tc.in)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Fatalf("ParseTimeOfDay(%q) = %d, %v; want %d, nil", tc.in, got, err, tc.want)
			}
			continue
		}
		if err == nil {
			t.Fatalf("ParseTimeOfDay(%q) = %d, nil; want an error", tc.in, got)
		}
	}
}

func TestRateCardPeakMultiplierOverflow(t *testing.T) {
	t.Parallel()
	card := RateCard{
		Base: Price{Input: math.MaxInt64},
		Peak: []PeakWindow{{Weekdays: []int{1}, StartMinute: 0, EndMinute: 1440, Location: shanghai, MultiplierBPS: 20_000}},
	}
	_, err := card.PriceFor(0, time.Date(2026, time.January, 5, 0, 30, 0, 0, time.UTC))
	if !errors.Is(err, ErrOverflow) {
		t.Fatalf("PriceFor overflow error = %v, want ErrOverflow", err)
	}
}
