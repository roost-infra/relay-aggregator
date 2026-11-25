package gateway

import "github.com/JingxuanC/relay-aggregator/internal/upstream"

// normalizeInclusiveUsage turns an OpenAI-compatible prompt count into the
// exclusive shape the rest of the relay prices and reports: Input is the
// uncached remainder and CacheRead stays separate. Without this, cached tokens
// are counted in both components and billed twice.
func normalizeInclusiveUsage(u upstream.TokenUsage) upstream.TokenUsage {
	if u.CacheRead <= 0 {
		return u
	}
	if u.CacheRead >= u.Input {
		u.Input = 0
		return u
	}
	u.Input -= u.CacheRead
	return u
}
