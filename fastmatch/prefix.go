package fastmatch

// The plan that tries an expression only where a match can begin.

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"unicode/utf8"
)

func (r *Regexp) planPrefix(tree *syntax.Regexp) bool {
	lits, lead, ok := startLiterals(tree)
	if !ok || !selective(lits) || !sharper(lits, r.std) {
		return false
	}
	at0, err0 := regexp.Compile(`\A(?:` + r.std.String() + `)`)
	at1, err1 := regexp.Compile(`\A(?s:.)(?:` + r.std.String() + `)`)
	if err0 != nil || err1 != nil {
		return false
	}
	r.mode, r.prefix, r.lead, r.at0, r.at1 = modePrefix, newLitset(lits), lead, at0, at1
	r.dropImplied(r.prefix)
	return true
}

// dropImplied forgets the conditions that the search for scan proves anyway.
func (r *Regexp) dropImplied(scan *litset) {
	r.conds = slices.DeleteFunc(r.conds, func(c condition) bool { return c.implied(scan) })
}

func (r *Regexp) scanPrefix(s string, yield func([]int) bool) bool {
	starts := r.prefix.cursor(s)
	var spent clock
	next := 0 // the first position not yet ruled out
	for {
		j, _, ok := starts.from(next)
		if !ok {
			return true
		}
		i := j
		for i > next && len(r.lead) > 0 {
			c, size := utf8.DecodeLastRuneInString(s[:i])
			if !slices.Contains(r.lead, c) {
				break
			}
			i -= size
		}
		i = max(i, next)
		for i <= j {
			spent.start(len(s))
			m := r.matchAt(s, i)
			if m != nil && !yield(m) {
				return true
			}
			if spent.spent() {
				return false
			}
			if m != nil {
				next = m[1]
				break
			}
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
			next = i
		}
	}
}

// matchAt is the match the expression has starting exactly at i, or nil. One
// rune before i is given to the engine so that \b and ^ see what they would see
// in the whole input.
func (r *Regexp) matchAt(s string, i int) []int {
	if i == 0 {
		return r.at0.FindStringSubmatchIndex(s)
	}
	_, size := utf8.DecodeLastRuneInString(s[:i])
	m := r.at1.FindStringSubmatchIndex(s[i-size:])
	if m == nil {
		return nil
	}
	shift(m, i-size)
	m[0] = i
	return m
}
