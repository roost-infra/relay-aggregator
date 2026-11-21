package core

import (
	"math"
	"strings"
	"unicode/utf8"
)

// EstimateTokens is a dependency-free token estimator. CJK characters are
// charged roughly one token each (they are badly underestimated by len/4);
// every other rune is charged a quarter token. It is intentionally the same
// caliber everywhere in the core so range stats, composition, and truncation
// agree with each other.
func EstimateTokens(text string) int64 {
	if text == "" {
		return 0
	}
	var cjk, other int64
	for _, r := range text {
		if isCJK(r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + int64(math.Ceil(float64(other)/4.0))
}

func isCJK(r rune) bool {
	switch {
	case r >= 0x3400 && r <= 0x4DBF: // CJK Extension A
		return true
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK Compatibility Ideographs
		return true
	case r >= 0x3040 && r <= 0x30FF: // Hiragana + Katakana
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul syllables
		return true
	case r >= 0x20000 && r <= 0x2FA1F: // CJK Extension B-F
		return true
	}
	return false
}

// CountMessageTokens is the metered size of one message.
func CountMessageTokens(m Message) int64 { return EstimateTokens(m.Text) }

// CountMessagesTokens is the metered size of a message list.
func CountMessagesTokens(messages []Message) int64 {
	var total int64
	for _, m := range messages {
		total += CountMessageTokens(m)
	}
	return total
}

// clampTextRunes truncates text to at most max runes, never cutting a UTF-8
// sequence apart.
func clampTextRunes(text string, max int) string {
	if max <= 0 || utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[:max])
}

// tailRunes returns the last max runes of text.
func tailRunes(text string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[len(runes)-max:])
}

// snippetAround returns a window of at most limit runes centered on the first
// occurrence of any term. It is rune-safe and always bounded.
func snippetAround(text string, terms []string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	lower := []rune(strings.ToLower(text))
	hit := -1
	for _, term := range terms {
		if term == "" {
			continue
		}
		needle := []rune(strings.ToLower(term))
		if idx := runeIndex(lower, needle); idx >= 0 && (hit < 0 || idx < hit) {
			hit = idx
		}
	}
	if hit < 0 {
		return clampTextRunes(text, limit)
	}
	start := hit - limit/3
	if start < 0 {
		start = 0
	}
	end := start + limit
	if end > len(runes) {
		end = len(runes)
		start = end - limit
		if start < 0 {
			start = 0
		}
	}
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + string(runes[start:end]) + suffix
}

func runeIndex(haystack, needle []rune) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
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
