package acp

import "testing"

// Ports the UTF-16-safe truncation contract of kernel/src/truncate.ts. Go strings
// cannot carry a lone surrogate, so where upstream would return one the port
// drops the astral rune instead.

func TestClampPrefixNeverSplitsSurrogatePairs(t *testing.T) {
	cases := []struct {
		text  string
		units int
		want  string
	}{
		{"hello", 3, "hel"},
		{"hello", 99, "hello"},
		{"hello", 0, ""},
		{"hello", -2, "hel"},
		{"a😀b", 2, "a"},
		{"a😀b", 4, "a😀b"},
		{"a😀b", 3, "a😀"},
	}
	for _, test := range cases {
		if got := ClampPrefix(test.text, test.units); got != test.want {
			t.Fatalf("ClampPrefix(%q, %d) = %q, want %q", test.text, test.units, got, test.want)
		}
	}
}

func TestClampWindowSnapsBothEdges(t *testing.T) {
	cases := []struct {
		text       string
		start, end int
		want       string
	}{
		{"abcdef", 1, 4, "bcd"},
		{"abcdef", 0, 99, "abcdef"},
		{"abcdef", 4, 2, ""},
		{"a😀b", 0, 2, "a"},
		{"a😀b", 1, 4, "😀b"},
		{"a😀b", 2, 4, "b"},
		{"abcdef", 2, 2, ""},
	}
	for _, test := range cases {
		if got := ClampWindow(test.text, test.start, test.end); got != test.want {
			t.Fatalf("ClampWindow(%q, %d, %d) = %q, want %q", test.text, test.start, test.end, got, test.want)
		}
	}
}

func TestClampWindowCountsUTF16Units(t *testing.T) {
	if got := ClampWindow("😀😀", 2, 4); got != "😀" {
		t.Fatalf("ClampWindow(😀😀, 2, 4) = %q, want one emoji", got)
	}
}
