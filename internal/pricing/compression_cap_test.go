package pricing

import "testing"

// TestCapUserShareTokensWarmCacheIsLossMaking reproduces the economics bug the
// cap exists to prevent. A fold removes 70k tokens that were being served from a
// warm prefix cache, so upstream only saves 70k at the cache-read rate. The
// savings-share policy credits 25% of those tokens valued at the *input* rate,
// which is far more than the fold saved: without the cap the platform pays out
// more than it avoids on every request.
func TestCapUserShareTokensWarmCacheIsLossMaking(t *testing.T) {
	const (
		inputPrice        = int64(3_000_000) // 3 CNY per million input tokens (minor units)
		cacheReadPrice    = int64(300_000)   // 0.3 CNY per million: the 0.1x cache rate
		savedTokens       = int64(70_000)
		shareBPS          = int64(2_500) // 25% default
		perMillion        = MinorPerMillion
		summaryCostMinor  = int64(0)
		cacheLossMinor    = int64(0)
		expectedSavedCost = savedTokens * cacheReadPrice / perMillion // 21_000
	)

	savedCost := savedTokens * cacheReadPrice / perMillion
	if savedCost != expectedSavedCost {
		t.Fatalf("test arithmetic: got %d want %d", savedCost, expectedSavedCost)
	}

	// What the current policy wants to credit: 25% of the saved tokens, priced at
	// the retail input rate.
	shareTokens := CompressionUserShareTokens(savedTokens, shareBPS)
	unclamped, err := ComponentCost(shareTokens, inputPrice)
	if err != nil {
		t.Fatalf("unclamped share: %v", err)
	}
	if unclamped <= savedCost {
		t.Fatalf("scenario must be loss-making: unclamped %d must exceed saved cost %d", unclamped, savedCost)
	}

	if err := CapUserShareTokens(&shareTokens, savedCost, summaryCostMinor, cacheLossMinor, inputPrice); err != nil {
		t.Fatalf("cap: %v", err)
	}
	capped, err := ComponentCost(shareTokens, inputPrice)
	if err != nil {
		t.Fatalf("capped share: %v", err)
	}
	if capped > savedCost {
		t.Fatalf("capped share %d must not exceed the saved cost %d", capped, savedCost)
	}
	if shareTokens >= CompressionUserShareTokens(savedTokens, shareBPS) {
		t.Fatalf("share tokens should shrink, got %d", shareTokens)
	}
}

// TestCapUserShareTokensFitsInsideBudget leaves a share that the saving can
// afford untouched, so the normal path is not perturbed.
func TestCapUserShareTokensFitsInsideBudget(t *testing.T) {
	const inputPrice = int64(1_000_000)
	shareTokens := int64(1_000)
	savedCost := int64(10_000) // far more than the 1_000 minor the share is worth
	original := shareTokens

	if err := CapUserShareTokens(&shareTokens, savedCost, 0, 0, inputPrice); err != nil {
		t.Fatalf("cap: %v", err)
	}
	if shareTokens != original {
		t.Fatalf("an affordable share must be untouched: got %d want %d", shareTokens, original)
	}
}

// TestCapUserShareTokensBudgetExhausted zeroes the share when the summary and
// cache-invalidation costs consume the whole saving.
func TestCapUserShareTokensBudgetExhausted(t *testing.T) {
	shareTokens := int64(5_000)
	if err := CapUserShareTokens(&shareTokens, 1_000, 800, 400, 1_000_000); err != nil {
		t.Fatalf("cap: %v", err)
	}
	if shareTokens != 0 {
		t.Fatalf("exhausted budget must zero the share, got %d", shareTokens)
	}
}

// TestCapUserShareTokensZeroPrice keeps behaviour defined when the retail price
// is unknown: the share is worth nothing, so it is zeroed.
func TestCapUserShareTokensZeroPrice(t *testing.T) {
	shareTokens := int64(5_000)
	if err := CapUserShareTokens(&shareTokens, 1_000_000, 0, 0, 0); err != nil {
		t.Fatalf("cap: %v", err)
	}
	if shareTokens != 0 {
		t.Fatalf("zero retail price must zero the share, got %d", shareTokens)
	}
}

// TestCapUserShareTokensRounding does not overshoot when the budget does not map
// onto a whole token: ComponentCost rounds half away from zero, so the cap has to
// step down.
func TestCapUserShareTokensRounding(t *testing.T) {
	const (
		inputPrice = int64(3_000_000)
		budget     = int64(1) // 1 minor unit buys 0.33 token at this price
	)
	shareTokens := int64(1_000)
	if err := CapUserShareTokens(&shareTokens, budget, 0, 0, inputPrice); err != nil {
		t.Fatalf("cap: %v", err)
	}
	value, err := ComponentCost(shareTokens, inputPrice)
	if err != nil {
		t.Fatalf("value: %v", err)
	}
	if value > budget {
		t.Fatalf("capped share %d prices to %d, above budget %d", shareTokens, value, budget)
	}
}

func TestCapUserShareTokensRejectsBadInput(t *testing.T) {
	shareTokens := int64(10)
	if err := CapUserShareTokens(nil, 1, 0, 0, 1); err == nil {
		t.Fatal("nil share pointer must be rejected")
	}
	if err := CapUserShareTokens(&shareTokens, -1, 0, 0, 1); err == nil {
		t.Fatal("negative saved cost must be rejected")
	}
	if err := CapUserShareTokens(&shareTokens, 1, -1, 0, 1); err == nil {
		t.Fatal("negative summary cost must be rejected")
	}
	if err := CapUserShareTokens(&shareTokens, 1, 0, -1, 1); err == nil {
		t.Fatal("negative cache loss must be rejected")
	}
	if err := CapUserShareTokens(&shareTokens, 1, 0, 0, -1); err == nil {
		t.Fatal("negative retail price must be rejected")
	}
}
