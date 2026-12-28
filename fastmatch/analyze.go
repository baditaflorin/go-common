package fastmatch

// What the syntax tree of an expression guarantees about its matches.

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"unicode"
)

const (
	maxSetSize     = 160 // literals in one alternative set
	maxLiteralLen  = 24  // runes of one literal that are looked for
	maxSpaceRuns   = 160 // more than this and a window is the whole page
	unbounded      = 1 << 30
	maxLeadClasses = 4 // runes of the optional items allowed before a start literal
)

// nullable reports whether the expression can match the empty string. Such an
// expression is left to the standard library.
func nullable(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpNoMatch, syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return false
	case syntax.OpLiteral:
		return len(re.Rune) == 0
	case syntax.OpCapture, syntax.OpPlus:
		return nullable(re.Sub[0])
	case syntax.OpRepeat:
		return re.Min == 0 || nullable(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if !nullable(sub) {
				return false
			}
		}
		return true
	case syntax.OpAlternate:
		return slices.ContainsFunc(re.Sub, nullable)
	}
	return true // empty match, assertions, star, quest
}

// anchored reports whether every match starts at the start of the text.
func anchored(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpBeginText:
		return true
	case syntax.OpCapture:
		return anchored(re.Sub[0])
	case syntax.OpConcat:
		return len(re.Sub) > 0 && anchored(re.Sub[0])
	}
	return false
}

// classRunes lists a character class of at most limit runes.
func classRunes(re *syntax.Regexp, limit int) ([]rune, bool) {
	var out []rune
	for i := 0; i+1 < len(re.Rune); i += 2 {
		lo, hi := re.Rune[i], re.Rune[i+1]
		if int(hi-lo)+1 > limit-len(out) {
			return nil, false
		}
		for c := lo; c <= hi; c++ {
			out = append(out, c)
		}
	}
	return out, len(out) > 0
}

func digitClass(re *syntax.Regexp) bool {
	if re.Op == syntax.OpCapture {
		return digitClass(re.Sub[0])
	}
	if re.Op == syntax.OpLiteral {
		return len(re.Rune) == 1 && re.Rune[0] >= '0' && re.Rune[0] <= '9'
	}
	if re.Op != syntax.OpCharClass || len(re.Rune) == 0 {
		return false
	}
	for i := 0; i+1 < len(re.Rune); i += 2 {
		if re.Rune[i] < '0' || re.Rune[i+1] > '9' {
			return false
		}
	}
	return true
}

// digitsOnly is how many digits in a row an element is sure to match, when all
// it can ever match is digits; exact says the element can match nothing else
// around them, so that a neighbour's digits join the run.
func digitsOnly(re *syntax.Regexp) (int, bool) {
	switch re.Op {
	case syntax.OpCharClass, syntax.OpLiteral:
		if digitClass(re) {
			return 1, true
		}
	case syntax.OpCapture:
		return digitsOnly(re.Sub[0])
	case syntax.OpPlus:
		if digitClass(re.Sub[0]) {
			return 1, true
		}
	case syntax.OpRepeat:
		if digitClass(re.Sub[0]) && re.Min > 0 {
			return re.Min, true
		}
	}
	return 0, false
}

func literalOf(runes []rune, flags syntax.Flags) (*literal, bool) {
	if len(runes) == 0 || slices.Contains(runes, unicode.ReplacementChar) {
		return nil, false
	}
	if len(runes) > maxLiteralLen {
		runes = runes[:maxLiteralLen]
	}
	return newLiteral(slices.Clone(runes), flags&syntax.FoldCase != 0), true
}

// required lists conditions every match satisfies. wordStart and wordEnd say
// that a \b stands before and after re.
func required(re *syntax.Regexp, wordStart, wordEnd bool) []condition {
	switch re.Op {
	case syntax.OpLiteral:
		l, ok := literalOf(re.Rune, re.Flags)
		if !ok {
			return nil
		}
		l.wordStart, l.wordEnd = wordStart, wordEnd && len(re.Rune) <= maxLiteralLen
		if len(l.runes) == 1 && l.runes[0] < 0x80 && unicode.IsLetter(l.runes[0]) && !(l.wordStart && l.wordEnd) {
			return nil // one letter says nothing about a page
		}
		return []condition{{lits: newLitset([]*literal{l})}}
	case syntax.OpCharClass:
		if digitClass(re) {
			return []condition{{digits: 1}}
		}
		return nil
	case syntax.OpCapture:
		return required(re.Sub[0], wordStart, wordEnd)
	case syntax.OpPlus:
		return required(re.Sub[0], false, false)
	case syntax.OpRepeat:
		if re.Min == 0 {
			return nil
		}
		if digitClass(re.Sub[0]) {
			return []condition{{digits: re.Min}}
		}
		return required(re.Sub[0], false, false)
	case syntax.OpConcat:
		var out []condition
		run := 0
		flush := func() {
			if run > 0 {
				out = append(out, condition{digits: run})
				run = 0
			}
		}
		for i, sub := range re.Sub {
			if n, ok := digitsOnly(sub); ok {
				run += n
				continue
			}
			flush()
			before, after := wordStart, wordEnd
			if i > 0 {
				before = re.Sub[i-1].Op == syntax.OpWordBoundary
			}
			if i < len(re.Sub)-1 {
				after = re.Sub[i+1].Op == syntax.OpWordBoundary
			}
			out = append(out, required(sub, before, after)...)
			switch sub.Op {
			case syntax.OpLiteral, syntax.OpCapture, syntax.OpAlternate:
				if lits, ok := opening(re.Sub[i:], before); ok {
					out = append(out, condition{lits: newLitset(lits)})
				}
			}
		}
		flush()
		return keepBest(out, 4)
	case syntax.OpAlternate:
		var union condition
		var lits []*literal
		for _, sub := range re.Sub {
			conds := required(sub, wordStart, wordEnd)
			if len(conds) == 0 {
				return nil
			}
			best := keepBest(conds, 1)[0]
			if best.lits != nil {
				lits = append(lits, best.lits.lits...)
			}
			if best.digits > 0 && (union.digits == 0 || best.digits < union.digits) {
				union.digits = best.digits
			}
		}
		if len(lits) > maxSetSize {
			return nil
		}
		if len(lits) > 0 {
			union.lits = newLitset(lits)
		}
		return []condition{union}
	}
	return nil
}

// strength orders conditions: a long literal is met by fewer pages.
func strength(c condition) int {
	s := 1 << 20
	var lits []*literal
	if c.lits != nil {
		lits = c.lits.lits
	}
	for _, l := range lits {
		n := 0
		for _, r := range l.runes {
			if r >= 0x80 {
				n += 30
			} else {
				n += 10
			}
		}
		if l.wordStart {
			n += 15
		}
		if l.wordEnd {
			n += 15
		}
		s = min(s, n)
	}
	if c.digits > 0 {
		s = min(s, []int{0, 5, 8, 12, 25, 45, 55}[min(c.digits, 6)])
	}
	return s - min(len(lits), 64)/8
}

func keepBest(conds []condition, n int) []condition {
	slices.SortStableFunc(conds, func(a, b condition) int { return strength(b) - strength(a) })
	var out []condition
	for _, c := range conds {
		if len(out) < n && !slices.ContainsFunc(out, c.same) {
			out = append(out, c)
		}
	}
	return out
}

// startLiterals reports literals such that every match is a few optional runes
// of lead followed by one of them.
func startLiterals(re *syntax.Regexp) (lits []*literal, lead []rune, ok bool) {
	switch re.Op {
	case syntax.OpLiteral:
		l, ok := literalOf(re.Rune, re.Flags)
		if !ok {
			return nil, nil, false
		}
		return []*literal{l}, nil, true
	case syntax.OpCharClass:
		runes, ok := classRunes(re, 8)
		if !ok {
			return nil, nil, false
		}
		for _, c := range runes {
			lits = append(lits, newLiteral([]rune{c}, false))
		}
		return lits, nil, true
	case syntax.OpCapture, syntax.OpPlus:
		return startLiterals(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min == 0 {
			return nil, nil, false
		}
		return startLiterals(re.Sub[0])
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			l, ld, ok := startLiterals(sub)
			if !ok {
				return nil, nil, false
			}
			lits = append(lits, l...)
			for _, c := range ld {
				if !slices.Contains(lead, c) {
					lead = append(lead, c)
				}
			}
		}
		return lits, lead, len(lits) <= maxSetSize && len(lead) <= maxLeadClasses
	case syntax.OpConcat:
		for i, sub := range re.Sub {
			switch sub.Op {
			case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpBeginText,
				syntax.OpWordBoundary, syntax.OpNoWordBoundary:
				continue
			case syntax.OpStar, syntax.OpQuest:
				// An optional single rune of a tiny set, such as a quote.
				var runes []rune
				switch inner := sub.Sub[0]; {
				case inner.Op == syntax.OpCharClass:
					r, ok := classRunes(inner, maxLeadClasses)
					if !ok {
						return nil, nil, false
					}
					runes = r
				case inner.Op == syntax.OpLiteral && len(inner.Rune) == 1 &&
					(inner.Flags&syntax.FoldCase == 0 || unicode.SimpleFold(inner.Rune[0]) == inner.Rune[0]):
					runes = inner.Rune
				default:
					return nil, nil, false
				}
				for _, c := range runes {
					if !slices.Contains(lead, c) {
						lead = append(lead, c)
					}
				}
				continue
			}
			if joined, ok := joinHeads(sub, re.Sub[i+1:]); ok {
				return joined, lead, len(lead) <= maxLeadClasses
			}
			l, ld, ok := startLiterals(sub)
			if !ok {
				return nil, nil, false
			}
			for _, c := range ld {
				if !slices.Contains(lead, c) {
					lead = append(lead, c)
				}
			}
			return l, lead, len(lead) <= maxLeadClasses
		}
	}
	return nil, nil, false
}

// joinHeads lengthens a literal with what follows it. The parser writes
// "ship|send" as "s" followed by "hip|end"; on their own neither half says much.
func joinHeads(first *syntax.Regexp, rest []*syntax.Regexp) ([]*literal, bool) {
	if first.Op != syntax.OpLiteral || len(rest) == 0 || len(first.Rune) >= maxLiteralLen {
		return nil, false
	}
	next := &syntax.Regexp{Op: syntax.OpConcat, Sub: rest}
	if len(rest) == 1 {
		next = rest[0]
	}
	tails, lead, ok := startLiterals(next)
	if !ok || len(lead) > 0 || len(tails) > maxSetSize {
		return nil, false
	}
	fold := first.Flags&syntax.FoldCase != 0
	out := make([]*literal, 0, len(tails))
	for _, t := range tails {
		if t.fold != fold {
			return nil, false
		}
		l, ok := literalOf(append(slices.Clone(first.Rune), t.runes...), first.Flags)
		if !ok {
			return nil, false
		}
		out = append(out, l)
	}
	return out, true
}

// sharper says whether looking for these literals narrows the search more than
// the standard library's own jump to a literal prefix does.
func sharper(lits []*literal, std *regexp.Regexp) bool {
	prefix, _ := std.LiteralPrefix()
	for _, l := range lits {
		if len(string(l.runes)) <= len(prefix) {
			return false
		}
	}
	return true
}

// selective keeps the start-position search for literals that are worth it: a
// pattern that starts at any quote or digit is cheaper to run whole.
func selective(lits []*literal) bool {
	if len(lits) == 0 {
		return false
	}
	for _, l := range lits {
		if len(l.runes) >= 2 || l.runes[0] >= 0x80 || l.runes[0] == '<' {
			continue
		}
		return false
	}
	return true
}

// spaceRuns bounds how many separate runs of ASCII whitespace one match can
// hold.
func spaceRuns(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpLiteral:
		n := 0
		for _, r := range re.Rune {
			if r < 0x80 && isSpace(byte(r)) {
				n++
			}
		}
		return n
	case syntax.OpCharClass:
		if classHasSpace(re) {
			return 1
		}
		return 0
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return 1
	case syntax.OpCapture, syntax.OpQuest:
		return spaceRuns(re.Sub[0])
	case syntax.OpStar, syntax.OpPlus:
		switch {
		case spaceRuns(re.Sub[0]) == 0:
			return 0
		case onlySpace(re.Sub[0]):
			return 1
		}
		return unbounded
	case syntax.OpRepeat:
		n := spaceRuns(re.Sub[0])
		switch {
		case n == 0:
			return 0
		case onlySpace(re.Sub[0]):
			return 1
		case re.Max >= 0 && oneRune(re.Sub[0]):
			return (re.Max + 1) / 2 // two runs need another rune between them
		case re.Max < 0 || n >= unbounded || n*re.Max >= unbounded:
			return unbounded
		}
		return n * re.Max
	case syntax.OpConcat:
		total := 0
		for _, sub := range re.Sub {
			total = min(unbounded, total+spaceRuns(sub))
		}
		return total
	case syntax.OpAlternate:
		most := 0
		for _, sub := range re.Sub {
			most = max(most, spaceRuns(sub))
		}
		return most
	}
	return 0
}

// oneRune reports whether every match of re is a single rune.
func oneRune(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpLiteral:
		return len(re.Rune) == 1
	case syntax.OpCapture:
		return oneRune(re.Sub[0])
	}
	return false
}

func classHasSpace(re *syntax.Regexp) bool {
	for i := 0; i+1 < len(re.Rune); i += 2 {
		for _, c := range []rune{'\t', '\n', '\f', '\r', ' '} {
			if c >= re.Rune[i] && c <= re.Rune[i+1] {
				return true
			}
		}
	}
	return false
}

func onlySpace(re *syntax.Regexp) bool {
	if re.Op == syntax.OpCapture {
		return onlySpace(re.Sub[0])
	}
	if re.Op == syntax.OpLiteral {
		return len(re.Rune) == 1 && re.Rune[0] < 0x80 && isSpace(byte(re.Rune[0]))
	}
	runes, ok := []rune(nil), false
	if re.Op == syntax.OpCharClass {
		runes, ok = classRunes(re, 5)
	}
	if !ok {
		return false
	}
	for _, c := range runes {
		if c >= 0x80 || !isSpace(byte(c)) {
			return false
		}
	}
	return true
}
