package fastmatch

// Shapes that nearly every program that reads HTML has, found with byte
// searches.

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
)

// --- one repeated class: `\s+` ----------------------------------------------

func (r *Regexp) planClass(tree *syntax.Regexp) bool {
	if tree.Op != syntax.OpPlus || tree.Flags&syntax.NonGreedy != 0 {
		return false
	}
	class := tree.Sub[0]
	if class.Op != syntax.OpCharClass || len(class.Rune) == 0 || class.Rune[len(class.Rune)-1] > unicode.MaxASCII {
		return false
	}
	var set [256]bool
	for i := 0; i+1 < len(class.Rune); i += 2 {
		for c := class.Rune[i]; c <= class.Rune[i+1]; c++ {
			set[c] = true
		}
	}
	r.mode, r.class, r.conds = modeClass, &set, nil
	return true
}

func (r *Regexp) scanClass(s string, yield func([]int) bool) {
	var m [2]int
	for i := 0; i < len(s); i++ {
		if !r.class[s[i]] {
			continue
		}
		j := i + 1
		for j < len(s) && r.class[s[j]] {
			j++
		}
		m[0], m[1] = i, j
		if !yield(m[:]) {
			return
		}
		i = j - 1
	}
}

// --- `<[^>]+>` --------------------------------------------------------------

// allBut reports whether the class is every rune except c.
func allBut(re *syntax.Regexp, c rune) bool {
	return re.Op == syntax.OpCharClass && len(re.Rune) == 4 &&
		re.Rune[0] == 0 && re.Rune[1] == c-1 && re.Rune[2] == c+1 && re.Rune[3] == unicode.MaxRune
}

func oneByte(re *syntax.Regexp) (byte, bool) {
	if re.Op != syntax.OpLiteral || len(re.Rune) != 1 || re.Rune[0] > unicode.MaxASCII || unicode.IsLetter(re.Rune[0]) {
		return 0, false
	}
	return byte(re.Rune[0]), true
}

func (r *Regexp) planBetween(tree *syntax.Regexp) bool {
	if tree.Op != syntax.OpConcat || len(tree.Sub) != 3 {
		return false
	}
	open, ok1 := oneByte(tree.Sub[0])
	shut, ok2 := oneByte(tree.Sub[2])
	mid := tree.Sub[1]
	if !ok1 || !ok2 || (mid.Op != syntax.OpPlus && mid.Op != syntax.OpStar) ||
		mid.Flags&syntax.NonGreedy != 0 || !allBut(mid.Sub[0], rune(shut)) {
		return false
	}
	r.mode, r.open, r.shut, r.needOne, r.conds = modeBetween, open, shut, mid.Op == syntax.OpPlus, nil
	return true
}

func (r *Regexp) scanBetween(s string, yield func([]int) bool) {
	var m [2]int
	for pos := 0; ; {
		i := strings.IndexByte(s[pos:], r.open)
		if i < 0 {
			return
		}
		i += pos
		g := strings.IndexByte(s[i+1:], r.shut)
		if g < 0 {
			return
		}
		g += i + 1
		if r.needOne && g == i+1 {
			pos = i + 1
			continue
		}
		m[0], m[1] = i, g+1
		if !yield(m[:]) {
			return
		}
		pos = g + 1
	}
}

// --- `<script[^>]*>.*?</script>` --------------------------------------------

// A span is a head that can only end in one place, then anything up to the first
// place where the tail stands. "<!--.*?-->" is one, and so is a tag with its
// content.
type span struct {
	head, tail     *regexp.Regexp // both anchored
	starts, closes *litset        // what head and tail begin with
	captured       bool           // the content is a submatch
}

// planSpan recognises a span, or a choice of spans.
func (r *Regexp) planSpan(tree *syntax.Regexp) bool {
	var spans []span
	for _, b := range branches(tree) {
		sp, ok := newSpan(b)
		if !ok {
			return false
		}
		spans = append(spans, sp)
	}
	if len(spans) == 0 || (len(spans) > 1 && tree.MaxCap() > 0) {
		return false
	}
	r.mode, r.spans = modeSpan, spans
	// A span is not there without both its ends, and the search for them stops
	// as soon as one is missing.
	if len(spans) == 1 {
		r.dropImplied(spans[0].starts)
		r.dropImplied(spans[0].closes)
	}
	return true
}

// branches lists the alternatives of an expression, each as a sequence. The
// parser writes "<!--x|<y" as "<" followed by a choice, so a leading literal is
// handed back to each branch.
func branches(re *syntax.Regexp) [][]*syntax.Regexp {
	switch re.Op {
	case syntax.OpAlternate:
		var out [][]*syntax.Regexp
		for _, sub := range re.Sub {
			out = append(out, branches(sub)...)
		}
		return out
	case syntax.OpConcat:
		if len(re.Sub) == 2 && re.Sub[0].Op == syntax.OpLiteral && re.Sub[1].Op == syntax.OpAlternate {
			var out [][]*syntax.Regexp
			for _, b := range branches(re.Sub[1]) {
				out = append(out, append([]*syntax.Regexp{re.Sub[0]}, b...))
			}
			return out
		}
		return [][]*syntax.Regexp{re.Sub}
	}
	return [][]*syntax.Regexp{{re}}
}

// lazyAnything reports whether re is ".*?" with newlines, bare or captured.
func lazyAnything(re *syntax.Regexp) (captured, ok bool) {
	if re.Op == syntax.OpCapture {
		captured, re = true, re.Sub[0]
	}
	ok = re.Op == syntax.OpStar && re.Flags&syntax.NonGreedy != 0 && re.Sub[0].Op == syntax.OpAnyChar
	return captured, ok
}

// without reports whether no match of re contains c.
func without(re *syntax.Regexp, c rune) bool {
	switch re.Op {
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if r == c {
				return false
			}
		}
		return true
	case syntax.OpCharClass:
		for i := 0; i+1 < len(re.Rune); i += 2 {
			if re.Rune[i] <= c && c <= re.Rune[i+1] {
				return false
			}
		}
		return true
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return false
	}
	for _, sub := range re.Sub {
		if !without(sub, c) {
			return false
		}
	}
	return true
}

// oneEnd reports whether every match of head from one start ends at one place:
// the head is literal text, or it is free of some byte up to a final "[^x]*x".
func oneEnd(head []*syntax.Regexp) bool {
	if !slices.ContainsFunc(head, func(re *syntax.Regexp) bool { return re.Op != syntax.OpLiteral }) {
		return true
	}
	if len(head) == 1 {
		return false
	}
	last, ok := oneByte(head[len(head)-1])
	if !ok {
		return false
	}
	star := head[len(head)-2]
	if star.Op == syntax.OpQuest && star.Flags&syntax.NonGreedy == 0 {
		// `(?:\s[^>]*)?>`: the group cannot start with the last byte, so the
		// next byte alone says whether it is taken.
		group := star.Sub[0]
		if group.Op == syntax.OpCapture {
			group = group.Sub[0]
		}
		if group.Op != syntax.OpConcat || len(group.Sub) != 2 ||
			group.Sub[0].Op != syntax.OpCharClass || !without(group.Sub[0], rune(last)) {
			return false
		}
		star = group.Sub[1]
	}
	if star.Op != syntax.OpStar || star.Flags&syntax.NonGreedy != 0 || !allBut(star.Sub[0], rune(last)) {
		return false
	}
	for _, sub := range head[:len(head)-2] {
		if !without(sub, rune(last)) {
			return false
		}
	}
	return true
}

func newSpan(seq []*syntax.Regexp) (span, bool) {
	at, captured := -1, false
	for i, sub := range seq {
		if c, ok := lazyAnything(sub); ok {
			if at >= 0 {
				return span{}, false
			}
			at, captured = i, c
		}
	}
	if at < 1 || at == len(seq)-1 {
		return span{}, false
	}
	head, tail := seq[:at], seq[at+1:]
	// Both parts are matched on a substring that begins with them, so neither may
	// open with something that looks to its left.
	if head[0].Op != syntax.OpLiteral || tail[0].Op != syntax.OpLiteral || !oneEnd(head) {
		return span{}, false
	}
	sp := span{captured: captured}
	for _, part := range []struct {
		seq  []*syntax.Regexp
		re   **regexp.Regexp
		lits **litset
	}{{head, &sp.head, &sp.starts}, {tail, &sp.tail, &sp.closes}} {
		tree := &syntax.Regexp{Op: syntax.OpConcat, Sub: part.seq}
		if len(part.seq) == 1 {
			tree = part.seq[0]
		}
		lits, lead, ok := startLiterals(tree)
		if !ok || len(lead) > 0 {
			return span{}, false
		}
		re, err := regexp.Compile(`\A(?:` + tree.String() + `)`)
		if err != nil {
			return span{}, false
		}
		*part.re, *part.lits = re, newLitset(lits)
	}
	return sp, true
}

func (r *Regexp) scanSpans(s string, yield func([]int) bool) bool {
	type state struct {
		starts, closes cursor
		at             int // the next place a head may stand; -1 none left
	}
	states := make([]state, len(r.spans))
	for i := range r.spans {
		states[i] = state{starts: r.spans[i].starts.cursor(s), closes: r.spans[i].closes.cursor(s), at: -2}
	}
	var spent clock
	for next := 0; ; {
		i := -1
		for k := range states {
			st := &states[k]
			if st.at != -1 && st.at < next {
				if j, _, ok := st.starts.from(next); ok {
					st.at = j
				} else {
					st.at = -1
				}
			}
			if st.at >= 0 && (i < 0 || st.at < i) {
				i = st.at
			}
		}
		if i < 0 {
			return true
		}
		next = i + 1 // a literal begins with a whole rune, and no rune of a literal is a continuation byte
		for k := range states {
			st := &states[k]
			if st.at != i {
				continue
			}
			spent.start(len(s))
			sp := &r.spans[k]
			head := sp.head.FindStringSubmatchIndex(s[i:])
			if head == nil {
				if spent.spent() {
					return false
				}
				continue
			}
			from := i + head[1]
			var m, tail []int
			for c := from; ; {
				j, _, ok := st.closes.from(c)
				if !ok {
					// No tail after here, so none after any later head either.
					st.at = -1
					break
				}
				if tail = sp.tail.FindStringSubmatchIndex(s[j:]); tail != nil {
					m = append(m, i, j+tail[1])
					m = append(m, shift(head[2:], i)...)
					if sp.captured {
						m = append(m, from, j)
					}
					m = append(m, shift(tail[2:], j)...)
					break
				}
				if spent.spent() {
					return false
				}
				c = j + 1
			}
			if m == nil {
				continue
			}
			if !yield(m) {
				return true
			}
			if spent.spent() {
				return false
			}
			next = m[1]
			break
		}
	}
}

// --- `</?(?:p|div)\b[^>]*>` --------------------------------------------------

// A tag is '<', perhaps '/', one of a few names, and everything up to the next
// '>'.
type tag struct {
	slash bool            // an optional '/' stands before the name
	names [256][]*literal // the names, by the first byte they can have
	edge  bool            // a \b stands after the name
	after *[256]bool      // if set, what may follow the name besides '>'
}

// greedyRest reports whether re is "[^>]*".
func greedyRest(re *syntax.Regexp) bool {
	return re.Op == syntax.OpStar && re.Flags&syntax.NonGreedy == 0 && allBut(re.Sub[0], '>')
}

// attributes reads "(?:\s[^>]*)?" and lists what may stand after the name.
func attributes(re *syntax.Regexp) (*[256]bool, bool) {
	if re.Op != syntax.OpQuest || re.Flags&syntax.NonGreedy != 0 {
		return nil, false
	}
	group := re.Sub[0]
	if group.Op == syntax.OpCapture {
		group = group.Sub[0]
	}
	if group.Op != syntax.OpConcat || len(group.Sub) != 2 || !greedyRest(group.Sub[1]) {
		return nil, false
	}
	class := group.Sub[0]
	if class.Op != syntax.OpCharClass || len(class.Rune) == 0 ||
		class.Rune[len(class.Rune)-1] > unicode.MaxASCII || !without(class, '>') {
		return nil, false
	}
	var set [256]bool
	for i := 0; i+1 < len(class.Rune); i += 2 {
		for c := class.Rune[i]; c <= class.Rune[i+1]; c++ {
			set[c] = true
		}
	}
	return &set, true
}

func (r *Regexp) planTag(tree *syntax.Regexp) bool {
	if tree.Op != syntax.OpConcat || tree.MaxCap() > 0 || len(tree.Sub) < 3 {
		return false
	}
	seq := tree.Sub
	first := seq[0]
	if first.Op != syntax.OpLiteral || first.Rune[0] != '<' {
		return false
	}
	if shut, ok := oneByte(seq[len(seq)-1]); !ok || shut != '>' {
		return false
	}
	t := &tag{}
	from, to := 1, len(seq)-2 // the names are seq[from:to]
	if q := seq[1]; len(first.Rune) == 1 && q.Op == syntax.OpQuest && q.Flags&syntax.NonGreedy == 0 {
		if slash, ok := oneByte(q.Sub[0]); ok && slash == '/' {
			t.slash, from = true, 2
		}
	}
	if set, ok := attributes(seq[to]); ok {
		t.after = set
	} else if !greedyRest(seq[to]) {
		return false
	} else if to > from && seq[to-1].Op == syntax.OpWordBoundary {
		t.edge, to = true, to-1
	}
	if from > to {
		return false
	}
	names := []text{{first.Rune[1:], first.Flags&syntax.FoldCase != 0}}
	for _, sub := range seq[from:to] {
		l, ok := language(sub)
		if !ok {
			return false
		}
		if names, ok = cross(names, l); !ok {
			return false
		}
	}
	for _, n := range names {
		if len(n.runes) == 0 || slices.Contains(n.runes, '<') || slices.Contains(n.runes, '>') || n.runes[0] == '/' {
			return false
		}
		l := newLiteral(n.runes, n.fold)
		for _, c := range l.orbit(n.runes[0]) {
			b := string(c)[0]
			if !slices.Contains(t.names[b], l) {
				t.names[b] = append(t.names[b], l)
			}
		}
	}
	r.mode, r.tag, r.conds = modeTag, t, nil
	return true
}

// follows reports whether what stands at e may come after a name that ends
// there.
func (t *tag) follows(s string, e int) bool {
	switch {
	case t.after != nil:
		return e < len(s) && (s[e] == '>' || t.after[s[e]])
	case t.edge:
		return wordByte(s, e-1) != wordByte(s, e)
	}
	return true
}

func (r *Regexp) scanTags(s string, yield func([]int) bool) {
	t := r.tag
	var m [2]int
	for i := 0; ; {
		j := strings.IndexByte(s[i:], '<')
		if j < 0 {
			return
		}
		i += j
		p := i + 1
		if t.slash && p < len(s) && s[p] == '/' {
			p++
		}
		if p >= len(s) {
			return
		}
		end := -1
		for _, name := range t.names[s[p]] {
			if e, ok := name.prefixAt(s, p); ok && t.follows(s, e) {
				end = e
				break
			}
		}
		if end < 0 {
			i++
			continue
		}
		// Every name that fits ends the match at the same '>': no name holds one.
		k := strings.IndexByte(s[end:], '>')
		if k < 0 {
			return
		}
		m[0], m[1] = i, end+k+1
		if !yield(m[:]) {
			return
		}
		i = m[1]
	}
}

// --- `<([a-z]+)[^>]*itemtype=…` ------------------------------------------------

// A match that opens with '<' and reaches a literal without passing a '>' can
// only start in the tag that literal stands in (or in the text right before it,
// back to the last '>').
func (r *Regexp) planInTag(tree *syntax.Regexp) bool {
	if tree.Op != syntax.OpConcat || tree.Sub[0].Op != syntax.OpLiteral || tree.Sub[0].Rune[0] != '<' {
		return false
	}
	var best *literal
	for i, sub := range tree.Sub {
		if i > 0 && sub.Op == syntax.OpLiteral && len(sub.Rune) >= 4 {
			if l, ok := literalOf(sub.Rune, sub.Flags); ok && (best == nil || len(l.runes) > len(best.runes)) {
				best = l
			}
		}
		if !without(sub, '>') {
			break
		}
	}
	if best == nil {
		return false
	}
	at0, err0 := regexp.Compile(`\A(?:` + r.std.String() + `)`)
	at1, err1 := regexp.Compile(`\A(?s:.)(?:` + r.std.String() + `)`)
	if err0 != nil || err1 != nil {
		return false
	}
	r.mode, r.prefix, r.at0, r.at1 = modeInTag, newLitset([]*literal{best}), at0, at1
	r.dropImplied(r.prefix)
	return true
}

func (r *Regexp) scanInTags(s string, yield func([]int) bool) bool {
	found := r.prefix.cursor(s)
	var spent clock
	next := 0           // the first position not yet ruled out
	shut, seen := -1, 0 // the last '>' before seen
	for at := 0; ; {
		p, _, ok := found.from(at)
		if !ok {
			return true
		}
		at = p + 1
		if k := strings.LastIndexByte(s[seen:p], '>'); k >= 0 {
			shut = seen + k
		}
		seen = p
		for i := max(next, shut+1); i < p; {
			j := strings.IndexByte(s[i:p], '<')
			if j < 0 {
				break
			}
			i += j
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
			i++
		}
		next = max(next, p)
	}
}
