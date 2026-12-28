package fastmatch

import (
	"math/rand"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Random expressions over a small alphabet, so that the planner meets shapes
// nobody thought to write down.

var atoms = []string{
	"a", "b", "ab", "ba", "abc", "k", "s", "sk", "é", "К", "1", "12", " ", "<", ">", "</", "<a", "-", `"`, `'`, `\\`, ",",
	`\s`, `\d`, `\w`, `\b`, `\B`, `[^>]`, `[^a]`, `[ab]`, `["']`, `[a-z]`, `[0-9]`, `[^\r\n]`, `.`,
}

func randomPattern(rng *rand.Rand, depth int) string {
	switch n := rng.Intn(12); {
	case depth > 2 || n < 4:
		return atoms[rng.Intn(len(atoms))]
	case n < 7:
		var b strings.Builder
		for k := 2 + rng.Intn(3); k > 0; k-- {
			b.WriteString(randomPattern(rng, depth+1))
		}
		return b.String()
	case n == 7:
		return "(?:" + randomPattern(rng, depth+1) + "|" + randomPattern(rng, depth+1) + ")"
	case n == 8:
		return "(" + randomPattern(rng, depth+1) + ")"
	case n == 9:
		q := []string{"*", "+", "?", "{1,3}", "{2}", "*?", "+?", "??"}
		return "(?:" + randomPattern(rng, depth+1) + ")" + q[rng.Intn(len(q))]
	case n == 10:
		return randomPattern(rng, depth+1) + `.*?` + randomPattern(rng, depth+1)
	default:
		e := []string{"^", "$", `\A`, `\z`}
		if rng.Intn(2) == 0 {
			return e[rng.Intn(len(e))] + randomPattern(rng, depth+1)
		}
		return randomPattern(rng, depth+1) + e[rng.Intn(len(e))]
	}
}

// tagPattern builds the forms the tag plan looks for, with noise.
func tagPattern(rng *rand.Rand) string {
	name := func() string {
		return []string{"a", "ab", "abc", "b", "k", "s", "sk", "h[12]", "[ab]", "é", "a-", "b1"}[rng.Intn(12)]
	}
	names := name()
	for range rng.Intn(3) {
		names += "|" + name()
	}
	if rng.Intn(3) > 0 {
		names = "(?:" + names + ")"
	}
	open := []string{"<", "</?", "</", "<a"}[rng.Intn(4)]
	follow := []string{`[^>]*>`, `\b[^>]*>`, `(?:\s[^>]*)?>`, `(?:[ /][^>]*)?>`, `(?:[^a][^>]*)?>`, `\s*>`, `>`, `\B[^>]*>`, `[^>]*?>`}[rng.Intn(9)]
	return open + names + follow
}

// inTagPattern builds tags that hold a literal, the form the intag plan looks
// for.
func inTagPattern(rng *rand.Rand) string {
	gap := func() string {
		return []string{"", `[^>]*`, `[^>]+`, `\s+`, `[a-z]*`, `[^>]*?`, `.*?`, `[^<]*`, `\s*`, `[^"']*`, `(?:a|b )?`, `\b`}[rng.Intn(12)]
	}
	lit := func() string {
		return []string{"abab", "kk-s", "sabc", "a>bc", "data", "<abc", "éabc", `="ab`}[rng.Intn(8)]
	}
	open := []string{"<", "<a", "<([a-z]+)", "</?", "<[ab]"}[rng.Intn(5)]
	p := open + gap() + lit() + gap()
	if rng.Intn(2) == 0 {
		p += lit() + gap()
	}
	return p + []string{">", "", `[^>]*>`, "<", `"`}[rng.Intn(5)]
}

// wordPattern puts literals next to \b, where they only count at a word's edge.
func wordPattern(rng *rand.Rand) string {
	word := func() string {
		return []string{"a", "ab", "abc", "k", "s", "sk", "é", "12", `a\.?`, "(?:ab|b)", "(?:a|sk)", "b(?:a)?"}[rng.Intn(12)]
	}
	gap := func() string {
		return []string{"", `\s+`, `\s*`, ` `, `[^>]*`, `.{0,9}?`, `[^\r\n]{0,7}`, `[a-z ]{1,5}`, `\d+`, `,?`}[rng.Intn(10)]
	}
	edge := func() string { return []string{`\b`, `\b`, "", `\B`}[rng.Intn(4)] }
	p := edge() + word() + edge() + gap() + edge() + word() + edge()
	if rng.Intn(2) == 0 {
		p += gap() + edge() + word() + edge()
	}
	if rng.Intn(5) == 0 {
		p += "|" + edge() + word() + gap() + word() + edge()
	}
	return p
}

// shapedPattern builds the tag-like forms the span plan looks for, with noise.
func shapedPattern(rng *rand.Rand) string {
	lit := func() string { return []string{"<a", "<ab", "<!-", "<k", "<s", "ab"}[rng.Intn(6)] }
	mid := func() string {
		return []string{"", `[^>]*>`, `\s*>`, `\b[^>]*>`, `[^>]+b[^>]*>`, `>[^>]*>`, `.>`, `[^<]*>`, `(?:\s[^>]*)?>`}[rng.Intn(9)]
	}
	end := func() string {
		return []string{"</a>", `</\s*ab\s*>`, "->", "</(?:a|b)>", "b", `</a\b`, "</s>"}[rng.Intn(7)]
	}
	lazy := []string{".*?", "(.*?)", ".*", ".+?"}[rng.Intn(4)]
	p := lit() + mid() + lazy + end()
	if rng.Intn(4) == 0 {
		p += "|" + lit() + mid() + ".*?" + end()
	}
	return p
}

var alphabet = []string{
	"a", "a", "b", "b", "c", "k", "\u212a", "s", "\u017f", "S", "K", "A", "é", "É", "К", "к", "1", "2", " ", " ", "\n", "\t",
	"abab", "kk-s", "sabc", "a>bc", "data", "<abc", "éabc", `="ab`, "ABAB", "\u212a\u212a-\u017f",
	"<", ">", "/", "-", "!", `"`, `'`, `\`, ",", "<a", "</a>", "<ab", "</ab >", "ab", "abc", "->", "<!-", "\xff", "\xc3", "\xa9",
}

func TestRandomPatterns(t *testing.T) {
	patterns, inputs := 1200/scale, 30
	if testing.Short() {
		patterns = 240
	}
	if n, err := strconv.Atoi(os.Getenv("FASTMATCH_PATTERNS")); err == nil {
		patterns = n // a long run: FASTMATCH_PATTERNS=200000
	}
	rng := rand.New(rand.NewSource(3))
	plans := map[string]int{}
	for n := 0; n < patterns; {
		var expr string
		switch n % 6 {
		case 3:
			expr = inTagPattern(rng)
		case 0:
			expr = shapedPattern(rng)
		case 1:
			expr = tagPattern(rng)
		case 2:
			expr = wordPattern(rng)
		default:
			expr = randomPattern(rng, 0)
		}
		expr = []string{"", "(?i)", "(?s)", "(?is)", "(?m)", "(?U)"}[rng.Intn(6)] + expr
		std, err := regexp.Compile(expr)
		if err != nil {
			continue
		}
		n++
		r := Wrap(std)
		plans[r.Plan()]++
		for range inputs {
			var b strings.Builder
			for k := rng.Intn(40); k > 0; k-- {
				if rng.Intn(40) == 0 {
					b.WriteString(strings.Repeat(" z", rng.Intn(300)))
				}
				b.WriteString(alphabet[rng.Intn(len(alphabet))])
			}
			check(t, std, r, b.String())
		}
	}
	t.Logf("plans: %v", plans)
}
