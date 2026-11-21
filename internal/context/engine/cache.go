package engine

import (
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// computeAnthropicMessageMarks is the engine's thin adapter over the canonical
// wire implementation (wire.ComputeAnthropicMessageMarks). The cache_control
// policy itself — cumulative marks, the AnthropicMessageMarkCap budget, stable
// vs ephemeral-tail selection and client-managed suppression — lives in
// internal/context/wire/cache_control.go and is tested there.
//
// The adapter exists only because the engine persists the plan on core.State:
// wire returns both the marks to stamp and the ordered ledger to carry into the
// next turn, while the kernel state holds just the ledger. Keeping this in one
// place means the engine can never drift from the wire's cache semantics again
// (the duplicate implementation this replaced had already started to).
func computeAnthropicMessageMarks(processed []core.Message, ephemeralTailCount int, state *core.State) map[string]bool {
	if state == nil {
		return nil
	}
	if len(processed) == 0 || len(processed) <= ephemeralTailCount {
		// An empty (or entirely ephemeral) view folds every previously marked
		// message away; retire the ledger so a later turn cannot stamp a key
		// that no longer exists.
		state.CacheMarks = nil
		return nil
	}
	plan := wire.ComputeAnthropicMessageMarks(processed, ephemeralTailCount, state.CacheMarks)
	if len(plan.MessageIDs) == 0 {
		state.CacheMarks = nil
	} else {
		state.CacheMarks = append([]string(nil), plan.MessageIDs...)
	}
	if len(plan.Marks) == 0 {
		return nil
	}
	return plan.Marks
}
