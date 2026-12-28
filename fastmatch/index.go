package fastmatch

// Many substring questions about one text.

import (
	"math/bits"
	"strings"
)

// Index answers "does this text contain that?" for many different needles
// without reading the text again for most of them. It records which runs of four
// bytes occur; a needle with a run that does not is not there. Contains always
// returns what strings.Contains returns.
//
// Building one reads the text once, so it pays from a handful of questions. An
// Index is safe for concurrent use.
type Index struct {
	text  string
	seen  []uint64
	shift uint
}

const (
	gram         = 4
	minIndexBits = 12
	maxIndexBits = 20 // 128 KiB
)

// NewIndex indexes text.
func NewIndex(text string) *Index {
	n := min(max(bits.Len(uint(len(text)))+3, minIndexBits), maxIndexBits)
	x := &Index{text: text, seen: make([]uint64, 1<<(n-6)), shift: uint(32 - n)}
	if len(text) < gram {
		return x
	}
	w := uint32(text[0])<<16 | uint32(text[1])<<8 | uint32(text[2])
	for i := gram - 1; i < len(text); i++ {
		w = w<<8 | uint32(text[i])
		h := (w * 0x9E3779B1) >> x.shift
		x.seen[h>>6] |= 1 << (h & 63)
	}
	return x
}

// Text is the indexed text.
func (x *Index) Text() string { return x.text }

// Contains is strings.Contains(x.Text(), sub).
func (x *Index) Contains(sub string) bool {
	return x.MayContain(sub) && strings.Contains(x.text, sub)
}

// MayContain is false only when the text certainly lacks sub.
func (x *Index) MayContain(sub string) bool {
	if len(sub) < gram {
		return true
	}
	w := uint32(sub[0])<<16 | uint32(sub[1])<<8 | uint32(sub[2])
	for i := gram - 1; i < len(sub); i++ {
		w = w<<8 | uint32(sub[i])
		h := (w * 0x9E3779B1) >> x.shift
		if x.seen[h>>6]&(1<<(h&63)) == 0 {
			return false
		}
	}
	return true
}
