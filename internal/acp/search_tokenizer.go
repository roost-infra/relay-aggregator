package acp

import (
	"strings"
	"unicode/utf16"
)

// Search tokenizer — kernel/src/search/tokenizer.ts and stemmer.ts.
//
// Handles mixed Latin + CJK content, the single biggest quality lever over plain
// substring search. Latin is split on non-word boundaries. CJK is word-segmented
// upstream via Intl.Segmenter's CLDR dictionary; a pure-stdlib Go port has no
// equivalent, so CJK runs use the all-OOV bigram + single-char fallback that
// upstream itself falls back to for out-of-vocabulary text (see doc.go's parity
// gaps).
//
// IsSearchCJK is the one shared definition of "non-Latin script that must be
// handled specially" (upstream tokenizer.ts CJK). Note it differs from isCJK in
// tokenize.go: the search class also covers CJK ext-A and compatibility blocks.
func IsSearchCJK(r rune) bool {
	return (r >= 0x3400 && r <= 0x9FFF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0xAC00 && r <= 0xD7AF)
}

func hasSearchCJK(text string) bool {
	for _, r := range text {
		if IsSearchCJK(r) {
			return true
		}
	}
	return false
}

// TokenizeOptions mirrors TokenizeOptions in kernel/src/search/tokenizer.ts.
type TokenizeOptions struct {
	Stem bool
}

// Tokenize mirrors tokenize(): Latin word tokens (optionally stemmed) followed by
// CJK run tokens.
func Tokenize(text string, options TokenizeOptions) []string {
	lower := strings.ToLower(text)
	tokens := make([]string, 0)
	tokens = appendLatinTokens(tokens, lower, options.Stem)
	// Guard: skip the CJK pass entirely when the text has no CJK at all.
	if !hasSearchCJK(lower) {
		return tokens
	}
	runes := []rune(lower)
	runStart := -1
	for index, r := range runes {
		if IsSearchCJK(r) {
			if runStart < 0 {
				runStart = index
			}
			continue
		}
		if runStart >= 0 {
			tokens = append(tokens, cjkFallbackTokens(runes[runStart:index])...)
			runStart = -1
		}
	}
	if runStart >= 0 {
		tokens = append(tokens, cjkFallbackTokens(runes[runStart:])...)
	}
	return tokens
}

// appendLatinTokens applies LATIN_WORD = /[a-z][a-z0-9_]*[a-z0-9]|[a-z0-9]/g and
// keeps tokens of 2+ UTF-16 units (upstream's w.length >= 2), stemming before
// pushing. Matching is ASCII-only, exactly like the upstream regex.
func appendLatinTokens(tokens []string, lower string, doStem bool) []string {
	index := 0
	for index < len(lower) {
		if !isLowerAlphaByte(lower[index]) {
			index++
			continue
		}
		lastAlnum := -1
		end := index
		for end < len(lower) {
			unit := lower[end]
			if isLowerAlphaByte(unit) || (unit >= '0' && unit <= '9') {
				lastAlnum = end
			} else if unit != '_' {
				break
			}
			end++
		}
		if lastAlnum >= 0 {
			word := lower[index : lastAlnum+1]
			if utf16Units(word) >= 2 {
				if doStem {
					word = Stem(word)
				}
				tokens = append(tokens, word)
			}
		}
		index = end
	}
	return tokens
}

func isLowerAlphaByte(unit byte) bool {
	return unit >= 'a' && unit <= 'z'
}

// cjkFallbackTokens is cjkRunTokens() for an all-OOV run: overlapping bigrams
// followed by single characters, so recall is preserved. Upstream reaches this
// branch when the dictionary finds no multi-char word at all.
func cjkFallbackTokens(run []rune) []string {
	out := make([]string, 0, len(run)*2)
	for index := 0; index+1 < len(run); index++ {
		out = append(out, string(run[index:index+2]))
	}
	for _, r := range run {
		out = append(out, string(r))
	}
	return out
}

// CharBigrams returns character bigrams over arbitrary text — used by fuzzy
// matching. JavaScript slices UTF-16 code units and keeps a pair only when
// trimming it does not shorten it (i.e. neither unit is JS whitespace); the port
// works on the same units. A pair that is one half of an astral character
// decodes to U+FFFD, since a Go string cannot carry a lone surrogate.
func CharBigrams(text string) []string {
	units := utf16.Encode([]rune(text))
	grams := make([]string, 0, len(units))
	for index := 0; index+1 < len(units); index++ {
		if isJSSpaceRune(rune(units[index])) || isJSSpaceRune(rune(units[index+1])) {
			continue
		}
		grams = append(grams, string(utf16.Decode([]uint16{units[index], units[index+1]})))
	}
	return grams
}

// TFMap returns the term-frequency map of text.
func TFMap(text string, stem bool) map[string]int {
	terms := make(map[string]int)
	for _, token := range Tokenize(text, TokenizeOptions{Stem: stem}) {
		terms[token]++
	}
	return terms
}

// Stem is the lightweight English stemmer (suffix stripping, Porter-inspired)
// from kernel/src/search/stemmer.ts. Suffix tests and length gates use UTF-16
// code units, matching JavaScript.
func Stem(word string) string {
	w := word
	if utf16Units(w) <= 3 {
		return w
	}
	switch {
	case strings.HasSuffix(w, "ies"):
		w = truncateTailUnits(w, 3) + "y"
	case strings.HasSuffix(w, "ses") || strings.HasSuffix(w, "xes") || strings.HasSuffix(w, "zes"):
		w = truncateTailUnits(w, 2)
	case strings.HasSuffix(w, "ches") || strings.HasSuffix(w, "shes"):
		w = truncateTailUnits(w, 2)
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		w = truncateTailUnits(w, 1)
	}
	if strings.HasSuffix(w, "ing") && utf16Units(w) > 5 {
		w = truncateTailUnits(w, 3)
	}
	if strings.HasSuffix(w, "ed") && utf16Units(w) > 4 {
		w = truncateTailUnits(w, 2)
	}
	if strings.HasSuffix(w, "ation") && utf16Units(w) > 6 {
		w = truncateTailUnits(w, 3)
	} else if strings.HasSuffix(w, "tion") && utf16Units(w) > 5 {
		w = truncateTailUnits(w, 4) + "t"
	} else if strings.HasSuffix(w, "ion") && utf16Units(w) > 4 {
		w = truncateTailUnits(w, 3)
	}
	if strings.HasSuffix(w, "ment") && utf16Units(w) > 6 {
		w = truncateTailUnits(w, 4)
	}
	if strings.HasSuffix(w, "ness") && utf16Units(w) > 6 {
		w = truncateTailUnits(w, 4)
	}
	if strings.HasSuffix(w, "ly") && utf16Units(w) > 4 {
		w = truncateTailUnits(w, 2)
	}
	return w
}

// truncateTailUnits mirrors w.slice(0, w.length - units).
func truncateTailUnits(text string, units int) string {
	return sliceUTF16(text, utf16Units(text)-units)
}
