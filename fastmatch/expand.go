package fastmatch

// The short list of texts a piece of an expression matches, or starts with.

import (
	"regexp/syntax"
	"slices"
	"unicode"
)

// text is literal text, matched with or without regard to case.
type text struct {
	runes []rune
	fold  bool
}

// caseless reports whether case folding leaves every rune as it is, so that it
// does not matter whether the text is matched with or without it.
func caseless(runes []rune) bool {
	for _, c := range runes {
		if unicode.SimpleFold(c) != c {
			return false
		}
	}
	return true
}

// cross lists every text of a followed by every text of b. It fails when the
// list gets long, or when one text would need folding for half of it only.
func cross(a, b []text) ([]text, bool) {
	if len(a)*len(b) > maxSetSize {
		return nil, false
	}
	out := make([]text, 0, len(a)*len(b))
	for _, x := range a {
		for _, y := range b {
			if x.fold != y.fold && (!x.fold && !caseless(x.runes) || !y.fold && !caseless(y.runes)) {
				return nil, false
			}
			if len(x.runes)+len(y.runes) > maxLiteralLen {
				return nil, false
			}
			out = append(out, text{append(slices.Clone(x.runes), y.runes...), x.fold || y.fold})
		}
	}
	return out, true
}

// classTexts is a small class as texts. Under (?i) the parser writes "hr" next
// to "h1" as "h[1-6Rr]": a class that holds both cases of a letter is that
// letter without regard to case.
func classTexts(runes []rune) []text {
	closed := true
	for _, c := range runes {
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			closed = closed && slices.Contains(runes, f)
		}
	}
	var out []text
	for _, c := range runes {
		first := true // of the cases of c that the class holds
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			first = first && c < f
		}
		switch {
		case !closed || caseless([]rune{c}):
			out = append(out, text{runes: []rune{c}})
		case first:
			out = append(out, text{runes: []rune{c}, fold: true})
		}
	}
	return out
}

// language lists every text re matches; ok is false when there is no short list.
func language(re *syntax.Regexp) ([]text, bool) {
	switch re.Op {
	case syntax.OpEmptyMatch:
		return []text{{}}, true
	case syntax.OpLiteral:
		if len(re.Rune) > maxLiteralLen || slices.Contains(re.Rune, unicode.ReplacementChar) {
			return nil, false
		}
		return []text{{re.Rune, re.Flags&syntax.FoldCase != 0}}, true
	case syntax.OpCharClass:
		runes, ok := classRunes(re, 8)
		if !ok || slices.Contains(runes, unicode.ReplacementChar) {
			return nil, false
		}
		return classTexts(runes), true
	case syntax.OpCapture:
		return language(re.Sub[0])
	case syntax.OpQuest:
		out, ok := language(re.Sub[0])
		if !ok || len(out) >= maxSetSize {
			return nil, false
		}
		return append(slices.Clip(out), text{}), true
	case syntax.OpAlternate:
		var out []text
		for _, sub := range re.Sub {
			l, ok := language(sub)
			if !ok || len(out)+len(l) > maxSetSize {
				return nil, false
			}
			out = append(out, l...)
		}
		return out, true
	case syntax.OpConcat:
		out := []text{{}}
		for _, sub := range re.Sub {
			l, ok := language(sub)
			if !ok {
				return nil, false
			}
			if out, ok = cross(out, l); !ok {
				return nil, false
			}
		}
		return out, true
	}
	return nil, false
}

func assertion(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpBeginLine, syntax.OpBeginText, syntax.OpEndLine, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary, syntax.OpEmptyMatch:
		return true
	}
	return false
}

// begin extends each text of set with how seq can start, as far as that is a
// short list. whole reports that all of seq was taken in, so that what follows
// seq may extend the set further.
func begin(set []text, seq []*syntax.Regexp, depth int) (out []text, whole bool) {
	if depth > 8 {
		return set, false
	}
	for _, sub := range seq {
		if assertion(sub) {
			continue
		}
		if l, ok := language(sub); ok {
			if next, ok := cross(set, l); ok {
				set = next
				continue
			}
		}
		switch sub.Op {
		case syntax.OpCapture:
			next, whole := begin(set, sub.Sub, depth+1)
			if !whole {
				return next, false
			}
			set = next
		case syntax.OpConcat:
			next, whole := begin(set, sub.Sub, depth+1)
			if !whole {
				return next, false
			}
			set = next
		case syntax.OpPlus:
			next, _ := begin(set, sub.Sub, depth+1)
			return next, false
		case syntax.OpRepeat:
			if sub.Min == 0 {
				return set, false
			}
			next, _ := begin(set, sub.Sub, depth+1)
			return next, false
		case syntax.OpAlternate:
			var union []text
			for _, alt := range sub.Sub {
				next, _ := begin(set, []*syntax.Regexp{alt}, depth+1)
				if len(union)+len(next) > maxSetSize {
					return set, false
				}
				union = append(union, next...)
			}
			return union, false
		default:
			return set, false
		}
	}
	return set, true
}

// opening is a set of literals one of which starts every match of seq, when
// there is one that tells pages apart. wordStart says a \b stands before seq.
func opening(seq []*syntax.Regexp, wordStart bool) ([]*literal, bool) {
	set, _ := begin([]text{{}}, seq, 0)
	out := make([]*literal, 0, len(set))
	for _, t := range set {
		if len(t.runes) == 0 ||
			(len(t.runes) == 1 && !wordStart && t.runes[0] < 0x80 && unicode.IsLetter(t.runes[0])) {
			return nil, false
		}
		l, ok := literalOf(t.runes, foldFlag(t.fold))
		if !ok {
			return nil, false
		}
		l.wordStart = wordStart
		out = append(out, l)
	}
	return out, len(out) > 0
}

func foldFlag(fold bool) syntax.Flags {
	if fold {
		return syntax.FoldCase
	}
	return 0
}
