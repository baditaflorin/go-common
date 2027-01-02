// Package legalform is the fleet's one table of company legal forms ("Ltd", "GmbH", "s.r.o.", "d.o.o."), the words that tell a
// company's name from a person's.
//
// Services used to keep a list each, and the lists drifted: one saw "d.d." as a company and the next did not. A form is added here,
// once, and a service gets it with its next go-common bump. Do not copy the table into a service.
//
// Two questions are answered from it: Has (does this name carry a legal form?) and Strip (the name without the forms it ends in).
// Lookup and Forms give the table itself to a caller whose rule is its own: a person-name check that must not reject a surname, a
// page reader that wants a form's countries.
//
// What is not here, on purpose: forms written in other scripts than Latin (but for the sole-trader ones), finding a name inside
// page text, and the rules of one register, whose words would be surnames elsewhere.
package legalform

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Marks says when a form, found in a name, marks that name as a company's.
type Marks int

const (
	// Never: the form does not mark a company by itself ("co", "Verein"), or names a person in business ("PFA"). Has ignores it.
	Never Marks = iota
	// AtEnd: only as the last word of a name of two words or more, because it is also initials, a surname or a word ("AS", "SA").
	AtEnd
	// Anywhere: wherever it stands in the name ("Ltd", "GmbH").
	Anywhere
)

// Form is one legal form.
type Form struct {
	// Word is the form folded: lower case, no accents, dots, slashes or spaces ("s.r.o." is "sro", "A/S" is "as", "OÜ" is "ou").
	Word string
	// Marks says when Has takes the form for a company's.
	Marks Marks
	// InPersonNames says the word also occurs in the names of persons (a surname, a given name, initials): "Sas", "Doo", "Sia". A
	// check that holds nothing but the name, and wants to keep persons, must not reject a name on such a form.
	InPersonNames bool
	// SoleTraderIn are the countries (ISO 3166-1 alpha-2) where the form is a natural person trading under their own name.
	SoleTraderIn []string
	// Countries are the countries (ISO 3166-1 alpha-2) whose companies are known to write the form. A hint, not a closed list, and
	// empty when no country is recorded.
	Countries []string
}

// company reports whether the form is one of a company or another body, which Strip removes. A form whose only meaning is a sole
// trader is part of how a person writes their business and stays.
func (f Form) company() bool { return f.Marks != Never || len(f.SoleTraderIn) == 0 }

func (f Form) clone() Form {
	f.SoleTraderIn = slices.Clone(f.SoleTraderIn)
	f.Countries = slices.Clone(f.Countries)
	return f
}

// letterFolds are the Latin letters that have no decomposition to a plain letter and an accent, spelled the way a person who types
// the name without them would.
var letterFolds = map[rune]string{
	'ø': "o", 'æ': "ae", 'œ': "oe", 'ß': "ss", 'ł': "l", 'đ': "d", 'ð': "d", 'þ': "th", 'ı': "i",
}

// fold lower-cases s and removes its accents.
func fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		if unicode.Is(unicode.Mn, r) {
			continue // a combining accent
		}
		if f, ok := letterFolds[r]; ok {
			b.WriteString(f)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// slashForms are written with a slash and fold to a pair of words that would never match one by one.
var slashForms = regexp.MustCompile(`\b([aikp])/s\b`)

// dottedAbbreviation matches a full stop between or after letters: "s.r.o.", "S.A.", "Ltd.".
var dottedAbbreviation = regexp.MustCompile(`(\p{L})\.`)

// screenWords splits a name into the folded words Has reads: accents folded, full stops inside an abbreviation dropped ("S.R.O."
// is "sro"), a slash form joined ("A/S" is "as"), every other mark a separator.
func screenWords(name string) []string {
	s := fold(name)
	s = slashForms.ReplaceAllString(s, "${1}s")
	s = dottedAbbreviation.ReplaceAllString(s, "$1")
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Has reports whether name carries a legal form: an Anywhere form wherever it stands, or an AtEnd form as the last word of a name
// of two words or more.
//
// A name with a comma is written the way a register writes a natural person, "SURNAME, Forenames", in capitals as often as not, so
// only an Anywhere form that ends the whole name makes such a name a company's ("ALFA, BETA LIMITED"); "SAS, Zsolt" and
// "KIM, DOO RI" are people.
//
// A true answer says how the name is written, not what the holder is: a person can be called "Sas". A caller that has a fact of a
// natural person (a birth year, a register's own type) should believe the fact.
func Has(name string) bool {
	words := screenWords(name)
	if len(words) == 0 {
		return false
	}
	if strings.Contains(name, ",") {
		return table[words[len(words)-1]].Marks == Anywhere
	}
	for _, w := range words {
		if table[w].Marks == Anywhere {
			return true
		}
	}
	return len(words) >= 2 && table[words[len(words)-1]].Marks == AtEnd
}

// Lookup returns the form one word is, whatever its case, accents, dots or slash ("S.R.O.", "d.o.o.", "A/S").
func Lookup(word string) (Form, bool) {
	key := strings.Map(func(r rune) rune {
		if r == '.' || r == '/' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, fold(word))
	f, ok := table[key]
	if !ok {
		return Form{}, false
	}
	return f.clone(), true
}

// Forms returns the whole table, ordered by Word. The caller owns the copy.
func Forms() []Form {
	out := make([]Form, 0, len(table))
	for _, f := range table {
		out = append(out, f.clone())
	}
	slices.SortFunc(out, func(a, b Form) int { return strings.Compare(a.Word, b.Word) })
	return out
}

// token is one run of letters and digits of a name: where it starts and ends in it, and its folded spelling.
type token struct {
	start, end int
	word       string
}

func tokens(name string) []token {
	var out []token
	start := -1
	add := func(end int) {
		if start < 0 {
			return
		}
		if w := fold(name[start:end]); w != "" {
			out = append(out, token{start: start, end: end, word: w})
		}
		start = -1
	}
	for i, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		add(i)
	}
	add(len(name))
	return out
}

// spelledOut reports whether the tokens can be one abbreviation written in pieces ("s. r. o.", "Sp. z o.o.", "A/S", "sp. zoo"):
// short pieces with nothing but dots, slashes and spaces between them.
func spelledOut(name string, tail []token) bool {
	for i, t := range tail {
		if i > 0 && strings.TrimFunc(name[tail[i-1].end:t.start], func(r rune) bool { return r == '.' || r == '/' || unicode.IsSpace(r) }) != "" {
			return false
		}
		if utf8.RuneCountInString(t.word) > 2 && !(i > 0 && t.word == "zoo" && tail[i-1].word == "sp") {
			return false
		}
	}
	return true
}

// trailingForm returns how many of the last tokens are one company form, the longest reading first; 0 when none. One token at
// least is always left for the name.
func trailingForm(name string, toks []token) int {
	for n := min(4, len(toks)-1); n >= 1; n-- {
		tail := toks[len(toks)-n:]
		if n > 1 && !spelledOut(name, tail) {
			continue
		}
		var joined strings.Builder
		for _, t := range tail {
			joined.WriteString(t.word)
		}
		if f, ok := table[joined.String()]; ok && f.company() {
			return n
		}
	}
	return 0
}

// Strip returns name without the legal forms it ends in ("Zorvex Holding GmbH & Co. KG" is "Zorvex Holding"), the rest spelled as
// it was, and whether any was removed. The name is never emptied: "GmbH" stays "GmbH".
//
// It is for a name already taken to be a company's. It does not ask whether the last word could be a person's ("Zorvex AS" and a
// person's "Mira Sas" are both cut), and it does not remove a form written before the name ("SARL Zorvex") or a sole trader's
// ("PFA").
func Strip(name string) (string, bool) {
	toks := tokens(name)
	kept := len(toks)
	for {
		n := trailingForm(name, toks[:kept])
		if n == 0 {
			break
		}
		kept -= n
	}
	if kept == len(toks) {
		return name, false
	}
	rest := strings.TrimRightFunc(name[:toks[kept].start], func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(",;&+-–—(/|", r)
	})
	return strings.TrimSpace(rest), true
}
