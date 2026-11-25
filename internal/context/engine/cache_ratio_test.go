package engine

import "testing"

// The exclusive (Anthropic) meter reports input, cache read and cache write as
// separate components: the cache-hit denominator is their sum. The inclusive
// (OpenAI-compatible) meter already carries cache reads inside Input, so they
// must not be counted twice.
func TestCacheReadRatioDenominators(t *testing.T) {
	cases := []struct {
		name  string
		usage Usage
		want  float64
	}{
		{
			name:  "exclusive anthropic with cache write",
			usage: Usage{Input: 1000, CacheRead: 9000, CacheWrite: 10000},
			want:  9000.0 / 20000.0,
		},
		{
			name:  "exclusive anthropic without cache write",
			usage: Usage{Input: 1000, CacheRead: 9000},
			want:  9000.0 / 10000.0,
		},
		{
			name:  "inclusive openai",
			usage: Usage{Input: 10000, CacheRead: 9000},
			want:  0.9,
		},
		{
			name:  "no cache read",
			usage: Usage{Input: 1000},
			want:  0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cacheReadRatio(tc.usage); got != tc.want {
				t.Fatalf("cacheReadRatio(%+v) = %v, want %v", tc.usage, got, tc.want)
			}
		})
	}
}
