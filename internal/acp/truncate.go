package acp

import "unicode/utf16"

// This file ports the two UTF-16-safe helpers of kernel/src/truncate.ts that the
// decompress/search/hide-consumed slice imports (clampPrefix, clampWindow).
// scrubLoneSurrogates has no consumer in the ported slice and is omitted.
//
// JavaScript strings are UTF-16 code-unit sequences, so every offset upstream
// computes is a code-unit offset. Go strings are valid UTF-8 and cannot carry a
// lone surrogate; both helpers therefore operate on []uint16 and re-encode.
// Where upstream would return a lone surrogate half (input that already
// contains one), the Go result carries U+FFFD instead.

func isHighSurrogate(unit uint16) bool {
	return unit >= 0xD800 && unit <= 0xDBFF
}

func isLowSurrogate(unit uint16) bool {
	return unit >= 0xDC00 && unit <= 0xDFFF
}

// ClampPrefix mirrors clampPrefix(): at most maxUnits UTF-16 code units, never
// ending on a high surrogate. JavaScript's negative maxUnits slice-from-end
// quirk is preserved.
func ClampPrefix(text string, maxUnits int) string {
	units := utf16.Encode([]rune(text))
	cut := maxUnits
	if cut > len(units) {
		cut = len(units)
	}
	if cut > 0 && isHighSurrogate(units[cut-1]) {
		cut--
	}
	if cut < 0 {
		cut += len(units)
		if cut < 0 {
			cut = 0
		}
	}
	if cut <= 0 {
		return ""
	}
	return string(utf16.Decode(units[:cut]))
}

// ClampWindow mirrors clampWindow(): the [start, end) UTF-16 window with both
// edges snapped off surrogate pairs.
func ClampWindow(text string, start int, end int) string {
	units := utf16.Encode([]rune(text))
	s := clampWindowStart(len(units), start)
	e := clampWindowEnd(len(units), s, end)
	if s > 0 && s < len(units) && isLowSurrogate(units[s]) {
		s++
	}
	if e > s && isHighSurrogate(units[e-1]) {
		e--
	}
	if e <= s {
		return ""
	}
	return string(utf16.Decode(units[s:e]))
}

func clampWindowStart(length int, start int) int {
	s := start
	if s < 0 {
		s = 0
	}
	if s > length {
		s = length
	}
	return s
}

func clampWindowEnd(length int, start int, end int) int {
	e := end
	if e > length {
		e = length
	}
	if e < start {
		e = start
	}
	return e
}

// clampWindowUnits applies the same snapping rules to an already-encoded
// UTF-16 buffer, for callers that hold the buffer (search previews).
func clampWindowUnits(units []uint16, start int, end int) string {
	s := clampWindowStart(len(units), start)
	e := clampWindowEnd(len(units), s, end)
	if s > 0 && s < len(units) && isLowSurrogate(units[s]) {
		s++
	}
	if e > s && isHighSurrogate(units[e-1]) {
		e--
	}
	if e <= s {
		return ""
	}
	return string(utf16.Decode(units[s:e]))
}
