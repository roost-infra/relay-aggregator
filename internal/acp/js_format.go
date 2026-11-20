package acp

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf16"
)

// JavaScript number/string formatting primitives the report, cache-report and
// crush ports need. The kernel's user-visible output is decimal text produced
// by Number.prototype.toFixed, Math.round, String(n).padStart and
// String.prototype.length, so the Go port must reproduce V8's exact choices
// (not Go's shortest-round-trip, which is already carried by jsNumberString).

// jsStringLength mirrors String.prototype.length: UTF-16 code units, not
// bytes and not runes.
func jsStringLength(text string) int {
	return len(utf16.Encode([]rune(text)))
}

// jsLines mirrors text.split(/\r?\n/): only CRLF pairs are a line break, a
// lone CR stays inside the line.
func jsLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

// jsMathRound mirrors Math.round for the finite, non-negative-heavy values the
// kernel formats: again ties go toward +Infinity, which is floor(x+0.5) for
// every representable value in the ranges token counts occupy.
func jsMathRound(value float64) float64 {
	return math.Floor(value + 0.5)
}

// jsRoundToInt mirrors Math.round() narrowed to the integer domain.
func jsRoundToInt(value float64) int {
	return int(jsMathRound(value))
}

// jsToFixed mirrors Number.prototype.toFixed(digits). V8 converts the exact
// binary value (not the rounded decimal) and rounds exact halves away from
// zero, so (-1.25).toFixed(1) === "-1.3" and (0.15).toFixed(1) === "0.1".
// math/big reproduces that decision without floating-point shortcuts.
func jsToFixed(value float64, digits int) string {
	if math.IsNaN(value) {
		return "NaN"
	}
	if math.IsInf(value, 0) || math.Abs(value) >= 1e21 {
		return jsNumberString(value)
	}
	negative := value < 0
	scaled := new(big.Rat)
	scaled.SetFloat64(math.Abs(value))
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil)
	scaled.Mul(scaled, new(big.Rat).SetInt(scale))
	// Round half away from zero: floor(|x|*10^d + 1/2).
	scaled.Add(scaled, big.NewRat(1, 2))
	n := new(big.Int).Div(scaled.Num(), scaled.Denom())
	text := n.String()
	if digits > 0 {
		for len(text) <= digits {
			text = "0" + text
		}
		text = text[:len(text)-digits] + "." + text[len(text)-digits:]
	}
	if negative {
		return "-" + text
	}
	return text
}

// The fp* helpers pin individual IEEE-754 operations. Go's spec permits an
// implementation to fuse a multiply and an add into one FMA (and gc does on
// arm64), which changes the low bit versus V8's separately-rounded operations.
// A noinline function boundary forces each operation's result to be rounded.
//
//go:noinline
func fpMul(a, b float64) float64 { return a * b }

//go:noinline
func fpAdd(a, b float64) float64 { return a + b }

//go:noinline
func fpSub(a, b float64) float64 { return a - b }

//go:noinline
func fpDiv(a, b float64) float64 { return a / b }

// jsPadStartSpaces mirrors String(n).padStart(width).
func jsPadStartSpaces(text string, width int) string {
	if len(text) >= width {
		return text
	}
	return strings.Repeat(" ", width-len(text)) + text
}

// jsIntString mirrors String(n) for the integer values the reports render.
func jsIntString(value int) string {
	return strconv.Itoa(value)
}
