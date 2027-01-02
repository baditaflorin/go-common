package legalform

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Every name here is made up.
func TestHas(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{
		// an Anywhere form, wherever it stands
		{"ZORVEX HOLDINGS LIMITED", true},
		{"Zorvex Ltd", true},
		{"ZORVEX LTD.", true},
		{"Zorvex Gmbh", true},
		{"ZORVEX GMBH & CO. KG", true},
		{"Zorvex S.A.R.L.", true},
		{"SCI Zorvex", true},
		{"Zorvex S.R.O.", true},
		{"Zorvex A/S", true},
		{"Zorvex B.V.", true},
		{"Zorvex N.V.", true},
		{"Zorvex PLC", true},
		{"Zorvex Pty Ltd", true},
		{"Zorvex Sp. z o.o.", true},
		{"Zorvex Aktiebolag", true},
		{"Zorvex Kft", true},
		{"Zorvex Kft.", true},
		{"Zorvex Société", true},
		{"The Zorvex Company", true},
		{"Zorvex d.o.o.", true},
		{"Zorvex doo", true},
		{"Zorvex Sdn Bhd", true},
		{"Zorvex UAB", true},
		// an AtEnd form as the last word
		{"Zorvex OÜ", true},
		{"Zorvex SIA", true},
		{"Zorvex AS", true},
		{"Zorvex Oy", true},
		{"Zorvex d.d.", true},
		{"Mira Sia", true}, // Has reads how the name is written; a caller with a fact of a person believes the fact
		{"Sia", false},
		{"AS", false},
		{"Asa Quill", false},
		// a person's name
		{"Mira Quill", false},
		{"QUILL, Mira", false},
		{"QUILL, Mira Tova", false},
		{"Mira Tova Quill", false},
		{"Jiří Zorvek", false},
		{"", false},
		{"87", false},
		{"Zorvex PFA", false}, // a sole trader
		// the shape of an officer is never a company's, whatever the surname says
		{"SAS, Mira", false},
		{"ZAO, Mira", false},
		{"QUILL, DOO RI", false},
		{"QUILL, ASA", false},
		{"QUILL, Sia", false},
		{"Quill, Mira Ltd", true}, // a legal form that ends the whole name
		{"ZORVEX, QUILL LIMITED", true},
		{"QUILL, MIRA & CO LTD", true},
	} {
		if got := Has(c.in); got != c.want {
			t.Errorf("Has(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestStrip(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"Zorvex Ltd", "Zorvex"},
		{"Zorvex Ltd.", "Zorvex"},
		{"Zorvex, Inc.", "Zorvex"},
		{"Zorvex Holding GmbH & Co. KG", "Zorvex Holding"},
		{"Zorvex Pty Ltd", "Zorvex"},
		{"Zorvex (Pty) Ltd", "Zorvex"},
		{"Zorvex Sdn. Bhd.", "Zorvex"},
		{"Zorvex d.o.o.", "Zorvex"},
		{"Zorvex d. o. o.", "Zorvex"},
		{"Zorvex d.d.", "Zorvex"},
		{"Zorvex s.r.o.", "Zorvex"},
		{"Zorvex, s. r. o.", "Zorvex"},
		{"Zorvex spol. s r.o.", "Zorvex"},
		{"Zorvex Sp. z o.o.", "Zorvex"},
		{"Zorvex Sp.z o.o.", "Zorvex"},
		{"Zorvex sp. zoo", "Zorvex"},
		{"Zorvex S.A.", "Zorvex"},
		{"Zorvex A/S", "Zorvex"},
		{"Zorvex e.V.", "Zorvex"},
		{"Zorvex OÜ", "Zorvex"},
		{"Zorvex Stiftung", "Zorvex"},
		{"Zorvex Co., Ltd.", "Zorvex"},
		{"Žorvëx d.o.o.", "Žorvëx"}, // the rest keeps its spelling
		{"Zorvex U.S. Inc", "Zorvex U.S."},
	} {
		got, ok := Strip(c.in)
		if got != c.want || !ok {
			t.Errorf("Strip(%q) = %q, %v; want %q, true", c.in, got, ok, c.want)
		}
	}
	for _, in := range []string{"", "GmbH", "Zorvex", "Zorvex PFA", "SARL Zorvex", "Zorvex Zoo", "Mira Quill", "Zorvex S & A", "  Zorvex  "} {
		if got, ok := Strip(in); ok || got != in {
			t.Errorf("Strip(%q) = %q, %v; want it unchanged", in, got, ok)
		}
	}
}

func TestLookup(t *testing.T) {
	for _, in := range []string{"s.r.o.", "S.R.O.", "sro", "s. r. o."} {
		if f, ok := Lookup(in); !ok || f.Word != "sro" || f.Marks != Anywhere || !slices.Equal(f.Countries, []string{"CZ", "SK"}) {
			t.Errorf("Lookup(%q) = %+v, %v", in, f, ok)
		}
	}
	for in, want := range map[string]string{"OÜ": "ou", "A/S": "as", "IĮ": "ii", "ИП": "ип"} {
		if f, ok := Lookup(in); !ok || f.Word != want {
			t.Errorf("Lookup(%q) = %+v, %v; want %q", in, f, ok, want)
		}
	}
	if f, ok := Lookup("PFA"); !ok || f.Marks != Never || !slices.Equal(f.SoleTraderIn, []string{"RO"}) {
		t.Errorf("Lookup(PFA) = %+v, %v", f, ok)
	}
	for _, in := range []string{"Sas", "Doo", "Sia", "Oy"} {
		if f, _ := Lookup(in); !f.InPersonNames {
			t.Errorf("Lookup(%q).InPersonNames = false", in)
		}
	}
	if f, _ := Lookup("GmbH"); f.InPersonNames {
		t.Error("Lookup(GmbH).InPersonNames = true")
	}
	if _, ok := Lookup("Quill"); ok {
		t.Error("Lookup(Quill) found a form")
	}
}

func TestTable(t *testing.T) {
	listed := 0
	for _, list := range [][]string{anywhere, atEnd, neverAlone} {
		listed += len(list)
	}
	marked := map[Marks]int{}
	all := Forms()
	for i, f := range all {
		marked[f.Marks]++
		if f.Word == "" || f.Word != fold(f.Word) || strings.ContainsAny(f.Word, " ./") {
			t.Errorf("word %q is not folded", f.Word)
		}
		if i > 0 && all[i-1].Word >= f.Word {
			t.Errorf("Forms() is not ordered at %q", f.Word)
		}
		if f.Marks == AtEnd && !f.InPersonNames {
			t.Errorf("%q: an AtEnd form is one that persons' names hold", f.Word)
		}
		for _, cc := range append(slices.Clone(f.Countries), f.SoleTraderIn...) {
			if len(cc) != 2 || cc != strings.ToUpper(cc) {
				t.Errorf("%q: country %q", f.Word, cc)
			}
		}
	}
	// A word listed in two classes would silently keep the later one.
	if got := marked[Anywhere] + marked[AtEnd]; got != len(anywhere)+len(atEnd) {
		t.Errorf("%d marking forms in the table, %d listed: a word is listed twice", got, len(anywhere)+len(atEnd))
	}
	if len(all) < listed {
		t.Errorf("%d forms in the table, %d listed: a word is listed twice", len(all), listed)
	}
}

func TestCallerOwnsTheCopy(t *testing.T) {
	f, _ := Lookup("gmbh")
	f.Countries[0] = "XX"
	Forms()[0].Word = "changed"
	if again, _ := Lookup("gmbh"); again.Countries[0] == "XX" {
		t.Error("Lookup hands out the table's own slice")
	}
}

func FuzzStrip(f *testing.F) {
	for _, s := range []string{"Zorvex Ltd", "Zorvex GmbH & Co. KG", "Zorvex d. o. o.", "QUILL, DOO RI", "s.r.o.", "İ d.d.", "Zorvex\u0301 oy", "\xff as"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		Has(name)
		rest, ok := Strip(name)
		if !ok {
			if rest != name {
				t.Fatalf("Strip(%q) = %q without removing anything", name, rest)
			}
			return
		}
		if len(rest) >= len(name) || !strings.Contains(name, rest) {
			t.Fatalf("Strip(%q) = %q, not a shorter part of it", name, rest)
		}
		if utf8.ValidString(name) && !utf8.ValidString(rest) {
			t.Fatalf("Strip(%q) cut a rune: %q", name, rest)
		}
	})
}
