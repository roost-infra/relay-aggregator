package pricing

import (
	"testing"
	"time"
)

// TestContractGoldenSonnetSettlement pins the billing V2 contract §9 golden
// values: Sonnet 5.5, 150k input / 2k output, no compression -> 179,595 minor
// -> 180 credits.
func TestContractGoldenSonnetSettlement(t *testing.T) {
	t.Parallel()
	price := Price{Currency: "CREDIT", Input: 1_122_500, Output: 5_610_000, CacheRead: 57_500}
	usage := Usage{Input: 150_000, Output: 2_000}
	charge, err := Charge(usage, price, Mode{Kind: ModeRetail})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if charge != 179_595 {
		t.Fatalf("charge = %d minor, want 179595", charge)
	}
	if credits := CreditsForMinor(charge, 1); credits != 180 {
		t.Fatalf("credits = %d, want 180", credits)
	}
}

// TestContractGoldenCompressedSettlement pins the §9 compressed golden values:
// before 150k / after 90k / share 25% -> charge input 137,250, amount 165,283
// minor = 166 credits, saved 63,000, share 15,750.
func TestContractGoldenCompressedSettlement(t *testing.T) {
	t.Parallel()
	price := Price{Currency: "CREDIT", Input: 1_122_500, Output: 5_610_000, CacheRead: 57_500}
	chargeInput, saved, share := CompressionChargeInput(150_000, 90_000, 2_500)
	if saved != 63_000 {
		t.Fatalf("saved = %d, want 63000 (buffered before 153000 - after 90000)", saved)
	}
	if share != 15_750 {
		t.Fatalf("share = %d, want 15750", share)
	}
	if chargeInput != 137_250 {
		t.Fatalf("charge input = %d, want 137250", chargeInput)
	}
	charge, err := Charge(Usage{Input: chargeInput, Output: 2_000}, price, Mode{Kind: ModeRetail})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if charge != 165_283 {
		t.Fatalf("charge = %d minor, want 165283", charge)
	}
	if credits := CreditsForMinor(charge, 1); credits != 166 {
		t.Fatalf("credits = %d, want 166", credits)
	}
}

// TestContractGoldenTierBoundary pins the §9 tier boundary rule: input=200,000
// hits the max_input=200000 tier; 200,001 hits the next tier.
func TestContractGoldenTierBoundary(t *testing.T) {
	t.Parallel()
	low := Price{Currency: "CREDIT", Input: 1_000_000}
	high := Price{Currency: "CREDIT", Input: 2_000_000}
	card := RateCard{
		Base:  low,
		Tiers: []Tier{{MaxInputTokens: 200_000, Price: low}, {MaxInputTokens: 0, Price: high}},
	}
	at := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		input int64
		want  int64
	}{
		{199_999, low.Input},
		{200_000, low.Input},
		{200_001, high.Input},
	} {
		got, err := card.PriceFor(tc.input, at)
		if err != nil {
			t.Fatalf("PriceFor(%d): %v", tc.input, err)
		}
		if got.Input != tc.want {
			t.Fatalf("PriceFor(%d).Input = %d, want %d", tc.input, got.Input, tc.want)
		}
	}
}

// TestContractGoldenPeakWindow pins the §9 peak example: Monday 10:00
// Asia/Shanghai is inside the 09:00-18:00 weekday window and multiplies every
// component by 1.2.
func TestContractGoldenPeakWindow(t *testing.T) {
	t.Parallel()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	card := RateCard{
		Base: Price{Currency: "CREDIT", Input: 1_122_500, Output: 5_610_000},
		Peak: []PeakWindow{{Weekdays: []int{1, 2, 3, 4, 5}, StartMinute: 9 * 60, EndMinute: 18 * 60,
			Location: shanghai, MultiplierBPS: 12_000}},
	}
	monday := time.Date(2026, 11, 23, 10, 0, 0, 0, shanghai)
	if monday.Weekday() != time.Monday {
		t.Fatalf("test instant is %s, want Monday", monday.Weekday())
	}
	price, err := card.PriceFor(150_000, monday)
	if err != nil {
		t.Fatalf("PriceFor: %v", err)
	}
	if price.Input != 1_347_000 || price.Output != 6_732_000 {
		t.Fatalf("peak price = %+v, want input 1347000 / output 6732000", price)
	}
	// Outside the window the base price applies.
	sunday := time.Date(2026, 11, 22, 10, 0, 0, 0, shanghai)
	price, err = card.PriceFor(150_000, sunday)
	if err != nil {
		t.Fatalf("PriceFor: %v", err)
	}
	if price.Input != 1_122_500 {
		t.Fatalf("off-peak price = %+v, want base input 1122500", price)
	}
}

// TestContractGoldenCreditRounding pins the §9 rounding examples.
func TestContractGoldenCreditRounding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		minor int64
		want  int64
	}{
		{1_400, 2},
		{1, 1},
		{0, 1},
		{1_000, 1},
		{1_001, 2},
	} {
		if got := CreditsForMinor(tc.minor, 1); got != tc.want {
			t.Fatalf("CreditsForMinor(%d) = %d, want %d", tc.minor, got, tc.want)
		}
	}
}

// TestContractNetGainFormula pins the counterfactual net gain:
// saved×cost − share×retail − summary − cache_loss, including a negative case
// for a model whose retail multiple is too low for the configured share.
func TestContractNetGainFormula(t *testing.T) {
	t.Parallel()
	gain, err := ComputeCompressionNetGain(63_000, 15_750, 1_122_500, 544_000, 20, 0)
	if err != nil {
		t.Fatalf("ComputeCompressionNetGain: %v", err)
	}
	// 63000×0.544 = 34272 minor; 15750×1.1225 = 17679.375 -> 17679.
	want := int64(34_272 - 17_679 - 20)
	if gain.NetGainMinor != want {
		t.Fatalf("net gain = %d, want %d", gain.NetGainMinor, want)
	}
	// A low retail multiple plus a high summary/cache loss makes the fold a
	// loss: the gate must be able to see a negative number.
	loss, err := ComputeCompressionNetGain(63_000, 15_750, 600_000, 544_000, 5_000, 40_000)
	if err != nil {
		t.Fatalf("ComputeCompressionNetGain: %v", err)
	}
	if loss.NetGainMinor >= 0 {
		t.Fatalf("net gain = %d, want a negative value", loss.NetGainMinor)
	}
}

func TestBufferedOriginalInputRoundsUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want int64
	}{
		{0, 0},
		{1, 2}, // ceil(1×200/10000) = 1
		{150_000, 153_000},
		{10_000, 10_200},
	} {
		if got := BufferedOriginalInput(tc.in); got != tc.want {
			t.Fatalf("BufferedOriginalInput(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
