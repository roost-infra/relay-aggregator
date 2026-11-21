package gateway

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// newQuoteHandler builds the minimal handler surface used by the reservation
// quote: configuration plus the catalog built from it. No network or store is
// needed because reservationQuote only prices candidates.
func newQuoteHandler(t *testing.T) (*Handler, config.ModelConfig) {
	t.Helper()
	return newQuoteHandlerWith(t, nil)
}

// newQuoteHandlerWith is newQuoteHandler with a hook that runs before the
// catalog is built, so a test can remove the tier policy entirely.
func newQuoteHandlerWith(t *testing.T, mutate func(*config.Config)) (*Handler, config.ModelConfig) {
	t.Helper()
	cfg, err := config.LoadFile(filepath.Join("..", "..", "configs", "aggregator.example.yaml"))
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	cfg.Models[0].Tiers = []config.PriceTierConfig{
		{
			MaxInputTokens:            1000,
			InputMinorPerMillion:      2_000_000,
			OutputMinorPerMillion:     2_000_000,
			CacheReadMinorPerMillion:  200_000,
			CacheWriteMinorPerMillion: 400_000,
		},
		{
			MaxInputTokens:            0,
			InputMinorPerMillion:      4_000_000,
			OutputMinorPerMillion:     4_000_000,
			CacheReadMinorPerMillion:  400_000,
			CacheWriteMinorPerMillion: 800_000,
		},
	}
	cfg.Models[0].PeakWindows = []config.PeakWindowConfig{{
		Weekdays:      []int{1, 2, 3, 4, 5},
		Start:         "09:00",
		End:           "12:00",
		Timezone:      "Asia/Shanghai",
		MultiplierBPS: 20_000,
	}}
	if mutate != nil {
		mutate(cfg)
	}
	catalog, err := upstream.NewCatalog(cfg)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	return &Handler{deps: Deps{Config: cfg, Catalog: catalog}}, cfg.Models[0]
}

// TestReservationQuoteUsesTierAndPeakAtRequestStart covers the reserve side of
// the rule: the estimate is priced with the tier selected from the estimated
// prompt tokens and the peak state at the request start instant.
func TestReservationQuoteUsesTierAndPeakAtRequestStart(t *testing.T) {
	t.Parallel()
	handler, model := newQuoteHandler(t)

	peakStart := time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC)   // Monday 09:30 Asia/Shanghai
	offPeakStart := time.Date(2026, time.January, 5, 5, 0, 0, 0, time.UTC) // Monday 13:00 Asia/Shanghai

	cases := []struct {
		name   string
		at     time.Time
		tokens int64
		want   int64
	}{
		// Tier 1 (<=1000): 1000*2.0 + 500*2.0 = 3000 upstream, x1.2 = 3600,
		// +500 bps headroom = 3780. At peak the 2x multiplier doubles it.
		{name: "tier 1 at peak", at: peakStart, tokens: 1000, want: 7560},
		{name: "tier 1 off peak", at: offPeakStart, tokens: 1000, want: 3780},
		// Tier 2 (>1000): 1001*4.0 + 500*4.0 = 6004 upstream, x1.2 = 7204.8
		// -> 7205, +500 bps headroom -> 7565.25 -> 7565.
		{name: "tier 2 off peak", at: offPeakStart, tokens: 1001, want: 7565},
		{name: "tier 2 at peak", at: peakStart, tokens: 1001, want: 15131},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, amount, apiErr := handler.reservationQuote(model, "CREDIT", tc.tokens, 500, tc.at)
			if apiErr != nil {
				t.Fatalf("reservationQuote error: %+v", apiErr)
			}
			if amount != tc.want {
				t.Fatalf("reservation amount = %d, want %d", amount, tc.want)
			}
		})
	}
}

// TestReservationQuoteFlatModelUnchanged guards the compatibility rule: a
// model without tiers or peak windows keeps the old flat-price reservation.
func TestReservationQuoteFlatModelUnchanged(t *testing.T) {
	t.Parallel()
	handler, model := newQuoteHandlerWith(t, func(cfg *config.Config) {
		cfg.Models[0].Tiers = nil
		cfg.Models[0].PeakWindows = nil
	})

	// 1000*1.0 + 500*2.0 = 2000 at the higher upstream price in the example
	// config (1.5M/2.5M would be 2750; the max is 2750) -> x1.2 -> 3300,
	// +500 bps -> 3465.
	_, amount, apiErr := handler.reservationQuote(model, "CREDIT", 1000, 500, time.Date(2026, time.January, 5, 1, 30, 0, 0, time.UTC))
	if apiErr != nil {
		t.Fatalf("reservationQuote error: %+v", apiErr)
	}
	if amount != 3465 {
		t.Fatalf("flat reservation amount = %d, want 3465", amount)
	}
}
