// Package fastmatch searches large documents, such as whole web pages, many
// times over without paying for a full read each time. Both of its tools return
// exactly what the standard library returns.
//
// Regexp is a drop-in for *regexp.Regexp. Go's engine walks the whole input, one
// rune at a time, for any pattern that does not begin with a case-sensitive
// literal; over a few hundred kilobytes of HTML that is milliseconds per
// pattern, and a parser with forty patterns spends its time there. Regexp reads
// each pattern's syntax tree once and picks a plan:
//
//   - a few very common shapes (`\s+`, `<[^>]+>`, `</?(?:p|div)[^>]*>`,
//     `<script[^>]*>.*?</script>`) are found with byte searches;
//   - when every match begins with one of a few literals, the pattern is tried
//     only where one of them stands;
//   - when every match opens with '<' and reaches a literal before any '>', it is
//     tried only in the tags that hold the literal;
//   - when every match contains a literal or a run of digits, and can hold only a
//     bounded number of whitespace runs, the pattern is run only on the parts of
//     the input around those places;
//   - when every match contains a literal, an input without it is not searched.
//
// A pattern that offers none of these runs unchanged. All plans stay linear in
// the length of the input: a search whose attempts add up to more than a pass of
// the standard engine is handed back to it. Use it for patterns that are run
// over documents; for short strings the standard library is as fast or faster.
//
// Index answers strings.Contains for many needles against one text.
package fastmatch

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"time"
)

type mode uint8

const (
	modeStd     mode = iota // nothing known: the standard library
	modeGate                // skip inputs that lack a required literal
	modeWindow              // run only around a required literal or digit run
	modePrefix              // try only where a match can start
	modeClass               // one repeated byte class: `\s+`
	modeBetween             // one byte, anything but another, that one: `<[^>]+>`
	modeSpan                // opening tag, anything, closing tag
	modeTag                 // a tag with one of a few names: `</?(?:p|div)[^>]*>`
	modeInTag               // try only at '<' in the tags that hold a required literal
)

var modeNames = [...]string{"std", "gate", "window", "prefix", "class", "between", "span", "tag", "intag"}

// Regexp is a compiled expression. It is safe for concurrent use.
type Regexp struct {
	std  *regexp.Regexp
	mode mode

	conds   []condition // every match satisfies all of these
	maxRuns int         // whitespace runs one match can hold, at most

	// modePrefix
	at0, at1 *regexp.Regexp // the expression anchored at the start, without and with one rune of left context
	prefix   *litset        // every match begins with lead* and then one of these
	lead     []rune         // runes that may stand before the prefix

	// modeClass
	class *[256]bool
	// modeBetween
	open, shut byte
	needOne    bool
	// modeSpan
	spans []span
	// modeTag
	tag *tag
}

// MustCompile is regexp.MustCompile.
func MustCompile(expr string) *Regexp { return Wrap(regexp.MustCompile(expr)) }

// Compile is regexp.Compile.
func Compile(expr string) (*Regexp, error) {
	std, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	return Wrap(std), nil
}

// Wrap plans the search for an expression that is already compiled with the
// default (Perl) syntax. An expression from regexp.CompilePOSIX, or one that was
// switched with Longest, must not be wrapped: the standard library does not let
// a program ask, and the plans assume leftmost-first matching.
func Wrap(std *regexp.Regexp) *Regexp {
	r := &Regexp{std: std}
	tree, err := syntax.Parse(std.String(), syntax.Perl)
	if err != nil || nullable(tree) || anchored(tree) {
		return r // an anchored expression is looked for in one place already
	}
	r.conds = required(tree, false, false)
	r.maxRuns = spaceRuns(tree)

	if r.planClass(tree) || r.planBetween(tree) || r.planTag(tree) || r.planSpan(tree) || r.planPrefix(tree) || r.planInTag(tree) {
		return r
	}
	switch {
	case len(r.conds) == 0:
	case r.maxRuns <= maxSpaceRuns:
		r.mode = modeWindow
	default:
		r.mode = modeGate
	}
	return r
}

// Std is the wrapped expression.
func (r *Regexp) Std() *regexp.Regexp { return r.std }

// Plan names how the expression is searched, for tests and measurements.
func (r *Regexp) Plan() string { return modeNames[r.mode] }

// String returns the source text of the expression.
func (r *Regexp) String() string { return r.std.String() }

// SubexpNames is (*regexp.Regexp).SubexpNames.
func (r *Regexp) SubexpNames() []string { return r.std.SubexpNames() }

// NumSubexp is (*regexp.Regexp).NumSubexp.
func (r *Regexp) NumSubexp() int { return r.std.NumSubexp() }

// scans says whether the plan yields matches one by one.
func (r *Regexp) scans() bool { return r.mode >= modePrefix }

// scan yields the successive non-overlapping leftmost matches. The slice it
// yields is only good during the call. It returns false when it gave up, and
// what it yielded then must be thrown away.
func (r *Regexp) scan(s string, yield func([]int) bool) bool {
	if !r.possible(s) {
		return true
	}
	switch r.mode {
	case modeClass:
		r.scanClass(s, yield)
	case modeBetween:
		r.scanBetween(s, yield)
	case modeSpan:
		return r.scanSpans(s, yield)
	case modeTag:
		r.scanTags(s, yield)
	case modeInTag:
		return r.scanInTags(s, yield)
	default:
		return r.scanPrefix(s, yield)
	}
	return true
}

// FindStringSubmatchIndex is (*regexp.Regexp).FindStringSubmatchIndex.
func (r *Regexp) FindStringSubmatchIndex(s string) []int {
	switch {
	case r.scans():
		var out []int
		if r.scan(s, func(m []int) bool { out = slices.Clone(m); return false }) {
			return out
		}
	case r.mode == modeWindow:
		windows, whole := r.windows(s)
		if whole {
			break
		}
		for _, w := range windows {
			if m := r.std.FindStringSubmatchIndex(s[w[0]:w[1]]); m != nil {
				return shift(m, w[0])
			}
		}
		return nil
	case r.mode == modeGate:
		if !r.possible(s) {
			return nil
		}
	}
	return r.std.FindStringSubmatchIndex(s)
}

// FindAllStringSubmatchIndex is (*regexp.Regexp).FindAllStringSubmatchIndex.
func (r *Regexp) FindAllStringSubmatchIndex(s string, n int) [][]int {
	if n == 0 {
		return nil
	}
	switch {
	case r.scans():
		var out [][]int
		if r.scan(s, func(m []int) bool {
			out = append(out, slices.Clone(m))
			return n < 0 || len(out) < n
		}) {
			return out
		}
	case r.mode == modeWindow:
		windows, whole := r.windows(s)
		if whole {
			break
		}
		var out [][]int
		for _, w := range windows {
			left := -1
			if n > 0 {
				if left = n - len(out); left == 0 {
					break
				}
			}
			for _, m := range r.std.FindAllStringSubmatchIndex(s[w[0]:w[1]], left) {
				out = append(out, shift(m, w[0]))
			}
		}
		return out
	case r.mode == modeGate:
		if !r.possible(s) {
			return nil
		}
	}
	return r.std.FindAllStringSubmatchIndex(s, n)
}

// MatchString is (*regexp.Regexp).MatchString.
func (r *Regexp) MatchString(s string) bool {
	switch r.mode {
	case modeStd:
		return r.std.MatchString(s)
	case modeGate:
		return r.possible(s) && r.std.MatchString(s)
	}
	return r.FindStringSubmatchIndex(s) != nil
}

// FindStringIndex is (*regexp.Regexp).FindStringIndex.
func (r *Regexp) FindStringIndex(s string) []int {
	if r.mode == modeStd {
		return r.std.FindStringIndex(s)
	}
	m := r.FindStringSubmatchIndex(s)
	if m == nil {
		return nil
	}
	return m[:2:2]
}

// FindString is (*regexp.Regexp).FindString.
func (r *Regexp) FindString(s string) string {
	m := r.FindStringIndex(s)
	if m == nil {
		return ""
	}
	return s[m[0]:m[1]]
}

// FindStringSubmatch is (*regexp.Regexp).FindStringSubmatch.
func (r *Regexp) FindStringSubmatch(s string) []string {
	if r.mode == modeStd {
		return r.std.FindStringSubmatch(s)
	}
	m := r.FindStringSubmatchIndex(s)
	if m == nil {
		return nil
	}
	return r.submatches(s, m)
}

// FindAllStringIndex is (*regexp.Regexp).FindAllStringIndex.
func (r *Regexp) FindAllStringIndex(s string, n int) [][]int {
	if r.mode == modeStd {
		return r.std.FindAllStringIndex(s, n)
	}
	var out [][]int
	for _, m := range r.FindAllStringSubmatchIndex(s, n) {
		out = append(out, m[:2:2])
	}
	return out
}

// FindAllString is (*regexp.Regexp).FindAllString.
func (r *Regexp) FindAllString(s string, n int) []string {
	if r.mode == modeStd {
		return r.std.FindAllString(s, n)
	}
	var out []string
	for _, m := range r.FindAllStringSubmatchIndex(s, n) {
		out = append(out, s[m[0]:m[1]])
	}
	return out
}

// FindAllStringSubmatch is (*regexp.Regexp).FindAllStringSubmatch.
func (r *Regexp) FindAllStringSubmatch(s string, n int) [][]string {
	if r.mode == modeStd {
		return r.std.FindAllStringSubmatch(s, n)
	}
	var out [][]string
	for _, m := range r.FindAllStringSubmatchIndex(s, n) {
		out = append(out, r.submatches(s, m))
	}
	return out
}

// ReplaceAllString is (*regexp.Regexp).ReplaceAllString.
func (r *Regexp) ReplaceAllString(src, repl string) string {
	switch r.mode {
	case modeStd:
		return r.std.ReplaceAllString(src, repl)
	case modeGate:
		if !r.possible(src) {
			return src
		}
		return r.std.ReplaceAllString(src, repl)
	}
	var out []byte
	last := 0
	expand := strings.IndexByte(repl, '$') >= 0
	replace := func(m []int) bool {
		if out == nil {
			out = make([]byte, 0, len(src))
		}
		out = append(out, src[last:m[0]]...)
		if expand {
			out = r.std.ExpandString(out, repl, src, m)
		} else {
			out = append(out, repl...)
		}
		last = m[1]
		return true
	}
	if r.scans() {
		if !r.scan(src, replace) {
			return r.std.ReplaceAllString(src, repl)
		}
	} else {
		for _, m := range r.FindAllStringSubmatchIndex(src, -1) {
			replace(m)
		}
	}
	if out == nil {
		return src
	}
	out = append(out, src[last:]...)
	return string(out)
}

// ReplaceAllStringFunc is (*regexp.Regexp).ReplaceAllStringFunc.
func (r *Regexp) ReplaceAllStringFunc(src string, repl func(string) string) string {
	switch r.mode {
	case modeStd:
		return r.std.ReplaceAllStringFunc(src, repl)
	case modeGate:
		if !r.possible(src) {
			return src
		}
		return r.std.ReplaceAllStringFunc(src, repl)
	}
	// All matches are found first, so repl is never called for a search that is
	// thrown away.
	matches := r.FindAllStringSubmatchIndex(src, -1)
	if len(matches) == 0 {
		return src
	}
	var out []byte
	last := 0
	for _, m := range matches {
		out = append(out, src[last:m[0]]...)
		out = append(out, repl(src[m[0]:m[1]])...)
		last = m[1]
	}
	return string(append(out, src[last:]...))
}

// Split is (*regexp.Regexp).Split.
func (r *Regexp) Split(s string, n int) []string {
	if r.mode == modeStd || n == 0 || len(s) == 0 {
		return r.std.Split(s, n)
	}
	matches := r.FindAllStringIndex(s, n)
	out := make([]string, 0, len(matches))
	beg, end := 0, 0
	for _, m := range matches {
		if n > 0 && len(out) == n-1 {
			break
		}
		end = m[0]
		if m[1] != 0 {
			out = append(out, s[beg:end])
		}
		beg = m[1]
	}
	if end != len(s) {
		out = append(out, s[beg:])
	}
	return out
}

func (r *Regexp) submatches(s string, m []int) []string {
	out := make([]string, 1+r.std.NumSubexp())
	for i := range out {
		if 2*i < len(m) && m[2*i] >= 0 {
			out[i] = s[m[2*i]:m[2*i+1]]
		}
	}
	return out
}

func shift(m []int, by int) []int {
	for i := range m {
		if m[i] >= 0 {
			m[i] += by
		}
	}
	return m
}

// possible says whether s has everything a match needs.
func (r *Regexp) possible(s string) bool {
	for i := range r.conds {
		if !r.conds[i].in(s) {
			return false
		}
	}
	return true
}

// budget is how long attempts at single positions may take before the whole
// search is handed back to the standard library. An attempt can read far past
// its start, so a hostile page could otherwise make the attempts add up to the
// square of its length. The standard library reads an input once, at several
// nanoseconds a byte. Which way a search went never shows in its result.
var budget = func(n int) time.Duration { return 200*time.Microsecond + time.Duration(n)*8 }

// clock meters the attempts of one search.
type clock struct {
	began   time.Time
	allowed time.Duration
}

// start is called before an attempt.
func (c *clock) start(n int) {
	if c.began.IsZero() {
		c.began, c.allowed = time.Now(), budget(n)
	}
}

// spent is called after an attempt.
func (c *clock) spent() bool { return time.Since(c.began) > c.allowed }
