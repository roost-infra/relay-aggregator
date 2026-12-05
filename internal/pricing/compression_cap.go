package pricing

import (
	"errors"
	"fmt"
)

// CapUserShareTokens caps *shareTokens in place so that the retail value of the
// credited share never exceeds the money the fold actually avoided upstream, net
// of the summary cost and the cache-invalidation premium.
//
// Background: the savings-share policy (billing V2 contract §6.2) credits the
// user a fraction of the tokens a fold removed, and that fraction is priced at
// the *retail input* rate. On a warm prefix cache the removed tokens were being
// served at the cache-read rate, which is roughly an order of magnitude cheaper,
// so the money actually avoided (`savedCostMinor`) can be much smaller than
// `shareTokens × retailInput`. Paying the full retail value of the share then
// costs the platform more than the fold saved, and compression becomes
// loss-making — precisely in the warm-cache case where it is supposed to pay
// off.
//
// The invariant enforced here is
//
//	retail(shareTokens) ≤ savedCostMinor − summaryCostMinor − cacheLossMinor
//
// which makes the measured net gain non-negative by construction. When the
// budget cannot buy a single whole token the share is zeroed rather than
// credited at a value the saving cannot cover.
//
// retailInputMinorPerMillion is the retail input price in minor units per
// million tokens (Price.Input). A non-positive price yields a zero share, since
// the share would be worth nothing anyway.
func CapUserShareTokens(shareTokens *int64, savedCostMinor, summaryCostMinor, cacheLossMinor, retailInputMinorPerMillion int64) error {
	if shareTokens == nil {
		return errors.New("pricing: user share tokens must not be nil")
	}
	if *shareTokens <= 0 {
		return nil
	}
	if retailInputMinorPerMillion < 0 {
		return fmt.Errorf("pricing: retail input price must be non-negative, got %d", retailInputMinorPerMillion)
	}
	if summaryCostMinor < 0 || cacheLossMinor < 0 || savedCostMinor < 0 {
		return fmt.Errorf("pricing: share cap inputs must be non-negative (saved=%d summary=%d cache_loss=%d)",
			savedCostMinor, summaryCostMinor, cacheLossMinor)
	}

	budget := savedCostMinor
	for _, subtrahend := range []int64{summaryCostMinor, cacheLossMinor} {
		next, err := Add(budget, -subtrahend)
		if err != nil {
			return fmt.Errorf("pricing: share cap budget: %w", err)
		}
		budget = next
	}
	if budget < 0 {
		budget = 0
	}

	if retailInputMinorPerMillion == 0 {
		*shareTokens = 0
		return nil
	}

	// Cheap path: the share already fits inside the budget.
	value, err := ComponentCost(*shareTokens, retailInputMinorPerMillion)
	if err != nil {
		return fmt.Errorf("pricing: share cap retail value: %w", err)
	}
	if value <= budget {
		return nil
	}

	// ComponentCost rounds half away from zero, so converting the budget back to
	// tokens can overshoot by one rounding step. Step down until the priced
	// value fits; the loop runs at most twice.
	tokens, err := MulDiv(budget, MinorPerMillion, retailInputMinorPerMillion)
	if err != nil {
		return fmt.Errorf("pricing: share cap tokens: %w", err)
	}
	if tokens > *shareTokens {
		tokens = *shareTokens
	}
	for tokens > 0 {
		priced, err := ComponentCost(tokens, retailInputMinorPerMillion)
		if err != nil {
			return fmt.Errorf("pricing: share cap repricing: %w", err)
		}
		if priced <= budget {
			*shareTokens = tokens
			return nil
		}
		tokens--
	}
	*shareTokens = 0
	return nil
}
