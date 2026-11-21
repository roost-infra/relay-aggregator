package acp

import (
	"strings"
	"unicode/utf16"
)

// JavaScript string primitives the ported slice relies on: String.prototype
// trim, String.prototype.split(/\s+/) and /\s|,/+/. Upstream's \s and trim share
// one definition of whitespace (see isJSSpaceRune in ccr.go); Go's
// unicode.IsSpace differs for U+FEFF and the U+2000–U+200A block, so the port
// uses the JS definition throughout.

// trimJSSpace mirrors JavaScript String.prototype.trim().
func trimJSSpace(text string) string {
	runes := []rune(text)
	start := 0
	for start < len(runes) && isJSSpaceRune(runes[start]) {
		start++
	}
	end := len(runes)
	for end > start && isJSSpaceRune(runes[end-1]) {
		end--
	}
	return string(runes[start:end])
}

// splitJSWhitespace mirrors text.split(/\s+/): runs of JS whitespace separate
// items. Empty items only ever arise at the edges or from empty input and are
// filtered by every upstream caller, so dropping them here is equivalent.
func splitJSWhitespace(text string) []string {
	return strings.FieldsFunc(text, isJSSpaceRune)
}

// splitJSWhitespaceOrComma mirrors text.split(/[\s,]+/).
func splitJSWhitespaceOrComma(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool {
		return isJSSpaceRune(r) || r == ','
	})
}

// utf16IndexOf returns the UTF-16 code-unit index of the first occurrence of
// needle in haystack, or -1. JavaScript's indexOf offsets are code-unit
// offsets; for BMP text this equals the rune index.
func utf16IndexOf(haystack string, needle string) int {
	hay := utf16.Encode([]rune(haystack))
	needleUnits := utf16.Encode([]rune(needle))
	if len(needleUnits) == 0 {
		return 0
	}
	for i := 0; i+len(needleUnits) <= len(hay); i++ {
		match := true
		for j := range needleUnits {
			if hay[i+j] != needleUnits[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// jsSliceEnd mirrors Array.prototype.slice(0, end) bounds: a negative end counts
// from the tail, and both directions clamp to the array bounds.
func jsSliceEnd(length int, end int) int {
	if end < 0 {
		end += length
		if end < 0 {
			return 0
		}
		return end
	}
	if end > length {
		return length
	}
	return end
}

// floorDiv2 mirrors Math.floor(n / 2) for integer n (Go truncates toward zero).
func floorDiv2(n int) int {
	if n >= 0 {
		return n / 2
	}
	return -((-n + 1) / 2)
}
