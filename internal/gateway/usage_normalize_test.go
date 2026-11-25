package gateway

import (
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

func TestNormalizeInclusiveUsage(t *testing.T) {
	cases := []struct {
		name string
		in   upstream.TokenUsage
		want upstream.TokenUsage
	}{
		{name: "partial cache", in: upstream.TokenUsage{Input: 100_000, Output: 10, CacheRead: 90_000}, want: upstream.TokenUsage{Input: 10_000, Output: 10, CacheRead: 90_000}},
		{name: "fully cached", in: upstream.TokenUsage{Input: 50_000, Output: 3, CacheRead: 50_000}, want: upstream.TokenUsage{Input: 0, Output: 3, CacheRead: 50_000}},
		{name: "cache over input clamps", in: upstream.TokenUsage{Input: 100, Output: 1, CacheRead: 500}, want: upstream.TokenUsage{Input: 0, Output: 1, CacheRead: 500}},
		{name: "no cache", in: upstream.TokenUsage{Input: 123, Output: 4}, want: upstream.TokenUsage{Input: 123, Output: 4}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeInclusiveUsage(tc.in); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
