package billing

import "testing"

func TestIdempotencyKeyFormats(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"reserve", IdempotencyKeyReserve("req-1"), "reserve:req-1"},
		{"settle", IdempotencyKeySettle("req-1"), "settle:req-1"},
		{"release", IdempotencyKeyRelease("req-1"), "release:req-1"},
		{"adjust first", IdempotencyKeyAdjust("req-1", 1), "adjust:req-1:1"},
		{"adjust ninth", IdempotencyKeyAdjust("req-1", 9), "adjust:req-1:9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}
