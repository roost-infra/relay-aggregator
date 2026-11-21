package acp

// TokenCountFn counts tokens in a string. Callers may pass a different
// implementation to CountMessageTokens; nil means DefaultCountTokens.
type TokenCountFn func(text string) int

// DefaultCountTokens mirrors defaultCountTokens() in kernel/src/tokenize.ts:
// CJK characters count 1 each, and the remaining UTF-16 code units count
// chars/4 rounded up. Counting CJK directly avoids the chars/4 underestimate
// while still charging digits, punctuation and symbols in code/JSON.
func DefaultCountTokens(text string) int {
	if text == "" {
		return 0
	}
	cjk := 0
	for _, r := range text {
		if isCJK(r) {
			cjk++
		}
	}
	units := utf16Units(text)
	return cjk + (units-cjk+3)/4
}

// EstimateMessageTokens mirrors estimateMessageTokens(). Upstream coalesces
// undefined to "" before counting; both yield 0, so a plain string parameter is
// equivalent.
func EstimateMessageTokens(text string) int {
	return DefaultCountTokens(text)
}

// ThinkingTokenValue is the guarded contribution of a host-projected thinking
// payload. Upstream treats non-finite and non-positive values as absent (0);
// Go's *int cannot carry NaN/Inf, so only nil/non-positive need guarding.
func ThinkingTokenValue(thinking *int) int {
	if thinking == nil || *thinking <= 0 {
		return 0
	}
	return *thinking
}

// CountMessageTokens is the metered size of one core message: visible text plus
// any host-projected thinking payload. A nil countTokens uses
// DefaultCountTokens.
func CountMessageTokens(message CoreMessage, countTokens TokenCountFn) int {
	if countTokens == nil {
		countTokens = DefaultCountTokens
	}
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	return countTokens(text) + ThinkingTokenValue(message.ThinkingTokens)
}

// EstimateTokensFast mirrors estimateTokensFast(): UTF-16 code units / 4
// rounded up.
func EstimateTokensFast(text string) int {
	if text == "" {
		return 0
	}
	return (utf16Units(text) + 3) / 4
}

// CreateBPETokenizer mirrors createBpeTokenizer().
//
// Upstream lazily requires @anthropic-ai/tokenizer and falls back to
// defaultCountTokens when that module is unavailable or throws. The kernel
// package declares zero runtime dependencies, so the BPE module is never
// installed and the fallback is the only reachable branch; returning
// DefaultCountTokens is therefore exact parity. If a BPE counter is ever wired
// in, it must keep upstream's BPE_SIZE_GUARD (100,000 UTF-16 code units) and
// fall back on error.
func CreateBPETokenizer() TokenCountFn {
	return DefaultCountTokens
}

// utf16Units counts UTF-16 code units, i.e. JavaScript's String.length. Astral
// code points (emoji, rare CJK) count 2, everything else 1.
func utf16Units(text string) int {
	units := 0
	for _, r := range text {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

// isCJK is the exact character class used by upstream:
// /[\u4e00-\u9fff\u3040-\u30ff\uac00-\ud7af]/.
func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0xAC00 && r <= 0xD7AF)
}
