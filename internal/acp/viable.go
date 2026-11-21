package acp

// ViableRangeMinTokens is kernel/src/viable.ts VIABLE_RANGE_MIN_TOKENS: the
// minimum token size for a compressible range to be worth recommending.
const ViableRangeMinTokens = 200

// ViableRanges is the Go form of viableRanges<T extends { tokens: number }>:
// it drops ranges below ViableRangeMinTokens. Callers pass ranges with a
// Tokens field; the generic filter is expressed by the callback.
func ViableRanges[T any](ranges []T, tokens func(T) int) []T {
	out := make([]T, 0, len(ranges))
	for _, r := range ranges {
		if tokens(r) >= ViableRangeMinTokens {
			out = append(out, r)
		}
	}
	return out
}
