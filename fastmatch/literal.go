package fastmatch

// Literal text, and looking for it: one literal by its rarest rune, many in one
// pass.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// --- literals ----------------------------------------------------------------

type literal struct {
	runes    []rune
	fold     bool
	anchor   int      // the rune that is searched for
	variants []string // its encodings

	// A \b stands before or after the literal in the expression, so it only
	// counts where the input has one too.
	wordStart, wordEnd bool
}

func wordByte(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return false
	}
	c := s[i]
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// bounded reports whether the word edges the literal needs are around
// s[start:end].
func (l *literal) bounded(s string, start, end int) bool {
	return (!l.wordStart || wordByte(s, start-1) != wordByte(s, start)) &&
		(!l.wordEnd || wordByte(s, end-1) != wordByte(s, end))
}

func newLiteral(runes []rune, fold bool) *literal {
	l := &literal{runes: runes, fold: fold}
	best := 1 << 30
	for i, c := range runes {
		if score := commonness(c, fold); score < best {
			best, l.anchor = score, i
		}
	}
	c := runes[l.anchor]
	l.variants = []string{string(c)}
	if fold {
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			l.variants = append(l.variants, string(f))
		}
	}
	return l
}

// holds reports whether every occurrence of l holds one of want.
func (l *literal) holds(want *literal) bool {
	if want.wordStart || want.wordEnd || (l.fold && !want.fold && !caseless(want.runes)) {
		return false
	}
	for i := 0; i+len(want.runes) <= len(l.runes); i++ {
		if slices.EqualFunc(want.runes, l.runes[i:i+len(want.runes)], want.eq) {
			return true
		}
	}
	return false
}

// commonness ranks how often a rune turns up in web pages: the rarest rune of a
// literal is the one worth searching for.
func commonness(c rune, fold bool) int {
	score := 0
	switch {
	case c >= utf8.RuneSelf:
		score = 3
	case c == ' ':
		score = 100
	case strings.ContainsRune(`<>"=/`, c):
		score = 85
	case strings.ContainsRune(`etaoinsr`, unicode.ToLower(c)):
		score = 60
	case strings.ContainsRune(`lcd-`, unicode.ToLower(c)):
		score = 50
	case c >= '0' && c <= '9':
		score = 45
	case strings.ContainsRune(`umhpgbf.`, unicode.ToLower(c)):
		score = 30
	case strings.ContainsRune(`ywvk_`, unicode.ToLower(c)):
		score = 15
	case strings.ContainsRune(`xjqz!`, unicode.ToLower(c)):
		score = 5
	default:
		score = 40
	}
	if fold && unicode.SimpleFold(c) != c {
		score += score / 2 // two or three searches instead of one
	}
	return score
}

func (l *literal) eq(want, got rune) bool {
	if want == got {
		return true
	}
	if !l.fold {
		return false
	}
	for f := unicode.SimpleFold(want); f != want; f = unicode.SimpleFold(f) {
		if f == got {
			return true
		}
	}
	return false
}

// at checks the literal around its anchor variant found at p.
func (l *literal) at(s string, p, width int) (start, end int, ok bool) {
	end = p + width
	for _, want := range l.runes[l.anchor+1:] {
		if end >= len(s) {
			return 0, 0, false
		}
		c, n := rune(s[end]), 1
		if c >= utf8.RuneSelf {
			c, n = utf8.DecodeRuneInString(s[end:])
		}
		if !l.eq(want, c) {
			return 0, 0, false
		}
		end += n
	}
	start = p
	for i := l.anchor - 1; i >= 0; i-- {
		if start <= 0 {
			return 0, 0, false
		}
		c, n := rune(s[start-1]), 1
		if c >= utf8.RuneSelf {
			c, n = utf8.DecodeLastRuneInString(s[:start])
		}
		if !l.eq(l.runes[i], c) {
			return 0, 0, false
		}
		start -= n
	}
	return start, end, true
}

// finder walks the occurrences of one literal. from must be called with
// positions that do not decrease.
type finder struct {
	l    *literal
	s    string
	next [4]int // per variant: the next place it stands; -1 none left, 0 unknown (stored +1)
}

func newFinder(l *literal, s string) finder { return finder{l: l, s: s} }

// from returns the first occurrence starting at or after at.
func (f *finder) from(at int) (start, end int, ok bool) {
	scan := at
	for {
		p, width := -1, 0
		for i, v := range f.l.variants {
			n := f.next[i]
			if n < 0 {
				continue
			}
			if n == 0 || n-1 < scan {
				var rel int
				if scan >= len(f.s) {
					rel = -1
				} else if len(v) == 1 {
					rel = strings.IndexByte(f.s[scan:], v[0])
				} else {
					rel = strings.Index(f.s[scan:], v)
				}
				if rel < 0 {
					f.next[i] = -1
					continue
				}
				n = scan + rel + 1
				f.next[i] = n
			}
			if p < 0 || n-1 < p {
				p, width = n-1, len(v)
			}
		}
		if p < 0 {
			return 0, 0, false
		}
		if start, end, ok = f.l.at(f.s, p, width); ok && start >= at && f.l.bounded(f.s, start, end) {
			return start, end, true
		}
		scan = p + 1
	}
}

// --- several literals at once ------------------------------------------------

// maxFinders is the number of byte searches beyond which one pass over the
// input, testing every position, is cheaper.
const maxFinders = 6

// litset is a set of literals that are looked for together.
type litset struct {
	lits  []*literal
	pairs *[1024]uint64         // bit b0<<8|b1: some literal can begin with these bytes
	byKey map[uint16][]*literal // those literals
}

func newLitset(lits []*literal) *litset {
	ls := &litset{lits: lits}
	searches := 0
	for _, l := range lits {
		searches += len(l.variants)
	}
	if searches <= maxFinders {
		return ls
	}
	ls.pairs, ls.byKey = new([1024]uint64), map[uint16][]*literal{}
	for _, l := range lits {
		for _, first := range l.orbit(l.runes[0]) {
			a := string(first)
			switch {
			case len(a) > 1:
				ls.add(a[0], a[1], l)
			case len(l.runes) == 1:
				for b := range 256 {
					ls.add(a[0], byte(b), l)
				}
			default:
				for _, second := range l.orbit(l.runes[1]) {
					ls.add(a[0], string(second)[0], l)
				}
			}
		}
	}
	return ls
}

func (ls *litset) add(a, b byte, l *literal) {
	k := uint16(a)<<8 | uint16(b)
	if !slices.Contains(ls.byKey[k], l) {
		ls.byKey[k] = append(ls.byKey[k], l)
		ls.pairs[k>>6] |= 1 << (k & 63)
	}
}

// cursor walks the occurrences of a set in one input. from must be called with
// positions that do not decrease.
type cursor struct {
	ls      *litset
	s       string
	finders []finder
}

func (ls *litset) cursor(s string) cursor {
	c := cursor{ls: ls, s: s}
	if ls.pairs == nil {
		c.finders = make([]finder, len(ls.lits))
		for i, l := range ls.lits {
			c.finders[i] = newFinder(l, s)
		}
	}
	return c
}

// from returns the first occurrence of any of the literals starting at or after
// at.
func (c *cursor) from(at int) (start, end int, ok bool) {
	if c.ls.pairs == nil {
		for i := range c.finders {
			if a, b, found := c.finders[i].from(at); found && (!ok || a < start) {
				start, end, ok = a, b, true
			}
		}
		return start, end, ok
	}
	s, pairs := c.s, c.ls.pairs
	for p := at; p < len(s); p++ {
		var b byte
		if p+1 < len(s) {
			b = s[p+1]
		}
		k := uint16(s[p])<<8 | uint16(b)
		if pairs[k>>6]&(1<<(k&63)) == 0 {
			continue
		}
		for _, l := range c.ls.byKey[k] {
			if end, ok := l.prefixAt(s, p); ok && l.bounded(s, p, end) {
				return p, end, true
			}
		}
	}
	return 0, 0, false
}

func (l *literal) orbit(c rune) []rune {
	out := []rune{c}
	if l.fold {
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			out = append(out, f)
		}
	}
	return out
}

// prefixAt reports whether the literal stands at p.
func (l *literal) prefixAt(s string, p int) (end int, ok bool) {
	for _, want := range l.runes {
		if p >= len(s) {
			return 0, false
		}
		c, n := rune(s[p]), 1
		if c >= utf8.RuneSelf {
			c, n = utf8.DecodeRuneInString(s[p:])
		}
		if !l.eq(want, c) {
			return 0, false
		}
		p += n
	}
	return p, true
}
