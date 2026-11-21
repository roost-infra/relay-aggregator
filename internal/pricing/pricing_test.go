package pricing

import (
	"errors"
	"testing"
)

func TestRoundRatioHalfAwayFromZero(t *testing.T) {
	t.Parallel()
	cases := []struct {
		num, den, want int64
	}{
		{0, 100, 0},
		{1, 2, 1},
		{-1, 2, -1},
		{1, 3, 0},
		{-1, 3, 0},
		{2, 3, 1},
		{-2, 3, -1},
		{3, 2, 2},
		{-3, 2, -2},
		{7, 10, 1},
		{-7, 10, -1},
		{15, 10, 2},
		{-15, 10, -2},
	}
	for _, tc := range cases {
		got, err := RoundRatio(tc.num, tc.den)
		if err != nil {
			t.Fatalf("RoundRatio(%d, %d) error: %v", tc.num, tc.den, err)
		}
		if got != tc.want {
			t.Fatalf("RoundRatio(%d, %d) = %d, want %d", tc.num, tc.den, got, tc.want)
		}
	}
}

func TestComponentCostDocumentedExamples(t *testing.T) {
	t.Parallel()
	// 1 token at 1_500_000 minor / million tokens is exactly 1.5 minor,
	// which rounds half away from zero to 2.
	got, err := ComponentCost(1, 1_500_000)
	if err != nil {
		t.Fatalf("ComponentCost error: %v", err)
	}
	if got != 2 {
		t.Fatalf("ComponentCost(1, 1_500_000) = %d, want 2", got)
	}
	got, err = ComponentCost(1, 1_000_000)
	if err != nil {
		t.Fatalf("ComponentCost error: %v", err)
	}
	if got != 1 {
		t.Fatalf("ComponentCost(1, 1_000_000) = %d, want 1", got)
	}
}

func TestChargeMultiplierDocumentedExample(t *testing.T) {
	t.Parallel()
	price := Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000}
	usage := Usage{Input: 1000, Output: 500}
	mode := Mode{Kind: ModeMultiplier, MultiplierBPS: 12_000}

	upstream, err := UpstreamCost(usage, price)
	if err != nil {
		t.Fatalf("UpstreamCost error: %v", err)
	}
	total, err := upstream.Total()
	if err != nil {
		t.Fatalf("Total error: %v", err)
	}
	if total != 2000 {
		t.Fatalf("upstream cost = %d, want 2000", total)
	}
	charge, err := Charge(usage, price, mode)
	if err != nil {
		t.Fatalf("Charge error: %v", err)
	}
	if charge != 2400 {
		t.Fatalf("charge = %d, want 2400", charge)
	}
}

func TestChargeSpreadDocumentedExample(t *testing.T) {
	t.Parallel()
	price := Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000}
	usage := Usage{Input: 1000, Output: 500}
	mode := Mode{Kind: ModeSpread, Spread: ComponentAmounts{Output: 100}}

	charge, err := Charge(usage, price, mode)
	if err != nil {
		t.Fatalf("Charge error: %v", err)
	}
	// input: 1000 * 1_000_000 / 1_000_000 = 1000
	// output: 500 * (2_000_000 + 100) / 1_000_000 = 1000.05 -> 1000
	if charge != 2000 {
		t.Fatalf("charge = %d, want 2000", charge)
	}
}

func TestChargeCommission(t *testing.T) {
	t.Parallel()
	price := Price{Currency: "CREDIT", Input: 1_000_000, Output: 2_000_000}
	usage := Usage{Input: 1000, Output: 500}
	mode := Mode{Kind: ModeCommission, CommissionBPS: 1000}
	charge, err := Charge(usage, price, mode)
	if err != nil {
		t.Fatalf("Charge error: %v", err)
	}
	// upstream 2000, +10% = 2200
	if charge != 2200 {
		t.Fatalf("charge = %d, want 2200", charge)
	}
}

func TestAddHeadroom(t *testing.T) {
	t.Parallel()
	got, err := AddHeadroom(2000, 500)
	if err != nil {
		t.Fatalf("AddHeadroom error: %v", err)
	}
	if got != 2100 {
		t.Fatalf("AddHeadroom(2000, 500) = %d, want 2100", got)
	}
	got, err = AddHeadroom(1, 500)
	if err != nil {
		t.Fatalf("AddHeadroom error: %v", err)
	}
	if got != 1 {
		t.Fatalf("AddHeadroom(1, 500) = %d, want 1", got)
	}
}

func TestOverflowIsRejected(t *testing.T) {
	t.Parallel()
	// 1e18 * 1e18 / 1e6 is far beyond int64.
	if _, err := MulDiv(1_000_000_000_000_000_000, 1_000_000_000_000_000_000, MinorPerMillion); !errors.Is(err, ErrOverflow) {
		t.Fatalf("MulDiv overflow error = %v, want ErrOverflow", err)
	}
	if _, err := ComponentCost(1<<62, 1<<62); !errors.Is(err, ErrOverflow) {
		t.Fatalf("ComponentCost overflow error = %v, want ErrOverflow", err)
	}
}

func TestModeValidate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode Mode
		ok   bool
	}{
		{Mode{Kind: ModeMultiplier, MultiplierBPS: 12_000}, true},
		{Mode{Kind: ModeMultiplier}, false},
		{Mode{Kind: ModeCommission}, true},
		{Mode{Kind: ModeCommission, CommissionBPS: 500}, true},
		{Mode{Kind: ModeSpread}, false},
		{Mode{Kind: ModeSpread, Spread: ComponentAmounts{Output: 100}}, true},
		{Mode{Kind: "unknown"}, false},
	}
	for _, tc := range cases {
		err := tc.mode.Validate()
		if tc.ok && err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", tc.mode, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("Validate(%+v) = nil, want error", tc.mode)
		}
	}
}
