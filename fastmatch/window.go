package fastmatch

// The plan that runs an expression only around the places it needs: conditions
// every match satisfies, and the windows around them.

import (
	"slices"
)

// --- windows -----------------------------------------------------------------

func isSpace(b byte) bool { return b == ' ' || b == '\n' || b == '\t' || b == '\r' || b == '\f' }

// windows returns the parts of s a match can lie in, or whole when searching
// all of s is as cheap. A match holds at most maxRuns whitespace runs and one of
// the anchors, so it cannot reach past the (maxRuns+1)th run on either side of
// that anchor. Each window keeps that whole run, so nothing a match can see
// differs from the full input. A window that lacks something a match needs is
// dropped.
func (r *Regexp) windows(s string) (windows [][2]int, whole bool) {
	best, ok := r.rarest(s)
	if !ok {
		return nil, true
	}
	runs := r.maxRuns + 1
	for i := 0; i < len(best); {
		// Anchors this close to each other share a window. Only the first is
		// walked back from and only the last end forward from, which keeps the
		// work to a pass over the input however many anchors there are.
		lo, hi := best[i][0], best[i][1]
		for i++; i < len(best) && !apart(s, hi, best[i][0], 2*runs); i++ {
			hi = max(hi, best[i][1])
		}
		for seen := 0; lo > 0 && seen < runs; {
			lo--
			if isSpace(s[lo]) {
				for lo > 0 && isSpace(s[lo-1]) {
					lo--
				}
				seen++
			}
		}
		for seen := 0; hi < len(s) && seen < runs; {
			if isSpace(s[hi]) {
				for hi+1 < len(s) && isSpace(s[hi+1]) {
					hi++
				}
				seen++
			}
			hi++
		}
		if n := len(windows); n > 0 && lo <= windows[n-1][1] {
			windows[n-1][0] = min(windows[n-1][0], lo)
			windows[n-1][1] = max(windows[n-1][1], hi)
		} else {
			windows = append(windows, [2]int{lo, hi})
		}
	}
	kept, covered := windows[:0], 0
	for _, w := range windows {
		if r.possible(s[w[0]:w[1]]) {
			kept = append(kept, w)
			covered += w[1] - w[0]
		}
	}
	if covered > len(s)/4*3 {
		return nil, true
	}
	return kept, false
}

// apart reports whether s[from:to] holds more than runs whitespace runs.
func apart(s string, from, to, runs int) bool {
	for i, seen := from, 0; i < to; i++ {
		if isSpace(s[i]) && (i == from || !isSpace(s[i-1])) {
			if seen++; seen > runs {
				return true
			}
		}
	}
	return false
}

// rarest returns where the least frequent requirement stands in s, in order.
// An empty result with ok means no match is possible.
func (r *Regexp) rarest(s string) (spans [][2]int, ok bool) {
	limit := len(s)/16 + 16 // more anchors than this cover the page anyway
	for i := range r.conds {
		found, complete := r.conds[i].find(s, limit)
		if !complete {
			continue
		}
		if len(found) == 0 {
			return nil, true
		}
		if !ok || len(found) < len(spans) {
			spans, ok = found, true
			limit = len(found)
		}
		if len(spans) <= 4 {
			break
		}
	}
	return spans, ok
}

// condition holds when one of the literals stands in the input, or, if digits
// is above zero, a run of at least that many ASCII digits does.
type condition struct {
	lits   *litset
	digits int
}

// same reports whether two conditions hold on the same inputs by being equal.
func (c condition) same(d condition) bool {
	if c.digits != d.digits || (c.lits == nil) != (d.lits == nil) {
		return false
	}
	return c.lits == nil || slices.EqualFunc(c.lits.lits, d.lits.lits, func(a, b *literal) bool {
		return a.fold == b.fold && a.wordStart == b.wordStart && a.wordEnd == b.wordEnd && slices.Equal(a.runes, b.runes)
	})
}

// implied reports whether finding any of the literals of a scan already shows
// that the condition holds, so that looking for it first is wasted work.
func (c condition) implied(scan *litset) bool {
	if c.lits == nil || c.digits > 0 {
		return false
	}
	return !slices.ContainsFunc(scan.lits, func(found *literal) bool {
		return !slices.ContainsFunc(c.lits.lits, found.holds)
	})
}

func (c *condition) in(s string) bool {
	if c.digits > 0 && digitRun(s, 0, c.digits) >= 0 {
		return true
	}
	if c.lits == nil {
		return false
	}
	cur := c.lits.cursor(s)
	_, _, ok := cur.from(0)
	return ok
}

// find lists the places the condition holds, sorted; complete is false when
// there are more than limit.
func (c *condition) find(s string, limit int) (spans [][2]int, complete bool) {
	if c.digits > 0 {
		for at := 0; ; {
			i := digitRun(s, at, c.digits)
			if i < 0 {
				break
			}
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if spans = append(spans, [2]int{i, j}); len(spans) > limit {
				return nil, false
			}
			at = j
		}
	}
	if c.lits != nil {
		digits := len(spans)
		cur := c.lits.cursor(s)
		for at := 0; ; {
			start, end, ok := cur.from(at)
			if !ok {
				break
			}
			if spans = append(spans, [2]int{start, end}); len(spans) > limit {
				return nil, false
			}
			at = start + 1
		}
		if digits > 0 && len(spans) > digits {
			slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
		}
	}
	return spans, true
}

// digitRun is the start of the first run of at least n ASCII digits at or after
// from, or -1. from must not point into the middle of a run.
func digitRun(s string, from, n int) int {
	run := 0
	for i := from; i < len(s); i++ {
		if c := s[i]; c >= '0' && c <= '9' {
			if run++; run >= n {
				return i - n + 1
			}
		} else {
			run = 0
		}
	}
	return -1
}
