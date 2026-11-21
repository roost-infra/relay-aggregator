package hf

// GPT-2/HuggingFace byte-level alphabet: every byte value maps to a printable
// Unicode code point so that arbitrary bytes can be used as BPE symbols. This is
// the mapping used by ByteLevel pre-tokenizers and is identical across
// DeepSeek, Qwen and GLM tokenizers.
var gpt2ByteEncoder = newByteEncoder()

// newByteEncoder builds the 256-entry byte -> rune table.
func newByteEncoder() [256]rune {
	const (
		firstPrintable = '!'
		lastPrintable  = '~'
	)
	var keep [256]bool
	bs := make([]int, 0, 256)
	cs := make([]int, 0, 256)
	for b := int(firstPrintable); b <= int(lastPrintable); b++ {
		keep[b] = true
		bs = append(bs, b)
		cs = append(cs, b)
	}
	for b := 0xA1; b <= 0xAC; b++ {
		keep[b] = true
		bs = append(bs, b)
		cs = append(cs, b)
	}
	for b := 0xAE; b <= 0xFF; b++ {
		keep[b] = true
		bs = append(bs, b)
		cs = append(cs, b)
	}
	n := 0
	for b := 0; b < 256; b++ {
		if keep[b] {
			continue
		}
		bs = append(bs, b)
		cs = append(cs, 256+n)
		n++
	}
	var table [256]rune
	for i, b := range bs {
		table[b] = rune(cs[i])
	}
	return table
}
