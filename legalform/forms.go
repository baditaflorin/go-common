package legalform

import "strings"

// The table. The Anywhere and AtEnd words started as DomainScope's screen of the legal-form words of the registers' languages
// (ADR 0301), which keeps to words that are not also a name or a common word: a form that is missing leaves a company unknown, a
// form that is too wide calls a person a company. Keep that bar when adding one. A word that is also initials or a surname is AtEnd
// with InPersonNames, never Anywhere.
//
// Each line is "word" or "word:CC,CC", the countries known to write it.

// anywhere are the forms that mark a company wherever they stand.
var anywhere = []string{
	// English, Irish and the Commonwealth
	"limited:GB,IE,CA,CY,MT", "ltd:GB,IE,CA,CY,MT,IL", "llp:GB,US,IN", "llc:US,UA", "plc:GB,IE", "inc:US,CA", "incorporated:US",
	"corp:US,CA", "corporation:US", "pllc:US", "company", "pty:AU", "pte:SG", "bhd:MY", "sdn:MY", "pvt:IN", "ulc:CA", "lllp:US",
	// German, Austrian, Swiss
	"gmbh:DE,AT,CH", "mbh:DE,AT", "kgaa:DE", "ohg:DE", "gesellschaft:DE,AT,CH", "aktiengesellschaft:DE,AT,CH",
	// French, Belgian, Luxembourg
	"sas:FR,IT", "sasu:FR", "sarl:FR,CH,LU", "eurl:FR", "sci:FR", "snc:FR,IT", "scop:FR", "selarl:FR", "selas:FR", "gaec:FR",
	"scm:FR", "sccv:FR", "societe:FR", "bvba:BE", "sprl:BE", "cvba:BE", "vzw:BE", "asbl:BE,LU",
	// Dutch
	"bv:NL,BE", "nv:NL,BE", "vof:NL",
	// Spanish, Portuguese, Italian
	"slu:ES", "ltda:BR", "limitada", "srl:IT,RO,BE,MD", "spa:IT", "sociedad:ES", "sociedade:PT,BR", "societa:IT",
	// Nordic
	"aps:DK", "oyj:FI", "aktiebolag:SE", "aksjeselskap:NO", "osakeyhtio:FI",
	// Central and Eastern European
	"sro:CZ,SK", "kft:HU", "zrt:HU", "nyrt:HU", "ood:BG", "eood:BG", "doo:HR,SI", "jsc", "ojsc", "pjsc", "uab:LT", "spzoo:PL",
	// Gulf and others
	"fze:AE", "fzco:AE", "dmcc:AE", "ooo:RU", "oao:RU", "zao:RU",
}

// atEnd are the forms that are also initials, a surname or a word of a name.
var atEnd = []string{
	"sa:CH,FR,ES,RO,BE,PL,LU,PT,GR", "as:NO,EE,CZ,SK", "ab:SE", "ag:DE,AT,CH", "da:NO", "ks:CZ", "ou:EE", "tu", "uu", "sl:ES",
	"oy:FI", "ad:BG", "dd:HR,SI", "kg:DE,AT", "ug:DE", "ik:LV", "zs:CZ", "mb:LT", "sp:PL", "sk", "bt:HU", "cv:NL", "lp:GB,US",
	"se", "cic:GB", "cio:GB", "lda:PT", "ans:NO", "hf:IS", "ehf:IS", "vos:CZ", "gie:FR", "eg:DE", "ev:DE", "kk:JP", "sia:LV",
	"asa:NO", "oo:PL",
}

// neverAlone are forms that do not mark a company by themselves, which Strip removes with the others.
var neverAlone = []string{
	"co", "gesmbh:AT", "scs:FR", "spol:CZ,SK", "stichting:NL", "vereniging:NL", "verein:DE,AT,CH", "stiftung:DE,AT,CH",
	"fondation:FR,CH", "fundacion:ES", "fundacao:PT,BR", "stiftelse:SE,NO", "aisbl:BE",
}

// soleTraders are the forms of a natural person trading under their own name, by country. A word may be a company's form elsewhere
// ("s.p." is Polish partnerships' "sp" too, "e.V." a German association); the entry above keeps its Marks.
var soleTraders = []string{
	"sp:SI", "pfa:RO", "ii:RO,MD", "ei:FR", "eirl:FR", "mei:BR", "tmi:FI", "enk:NO", "pr:RS", "ik:LV", "iį:LT", "pf:AL", "ev:HU",
	"eu:AT", "eenmanszaak:NL", "obrt:HR", "ет:BG", "ип:RU", "фоп:UA",
}

// strongInPersonNames are the Anywhere forms that are also found in persons' names: a Hungarian surname, a Korean given-name
// syllable, a Chinese surname. Every AtEnd form is taken to be in persons' names.
var strongInPersonNames = []string{"sas", "doo", "zao"}

// neverInPersonNames are the sole-trader forms that are also found in persons' names.
var neverInPersonNames = []string{"mei", "ii", "ei"}

// table is the forms by folded word.
var table = build()

func build() map[string]Form {
	t := map[string]Form{}
	split := func(entry string) (string, []string) {
		word, list, _ := strings.Cut(entry, ":")
		var countries []string
		if list != "" {
			countries = strings.Split(list, ",")
		}
		return fold(word), countries
	}
	for _, class := range []struct {
		marks   Marks
		entries []string
	}{{Anywhere, anywhere}, {AtEnd, atEnd}, {Never, neverAlone}} {
		for _, entry := range class.entries {
			word, countries := split(entry)
			t[word] = Form{Word: word, Marks: class.marks, InPersonNames: class.marks == AtEnd, Countries: countries}
		}
	}
	for _, entry := range soleTraders {
		word, countries := split(entry)
		// The zero Form (Marks Never) when the word is a sole trader's only. The countries are added to: two spellings can fold
		// to one word ("II", "IĮ").
		f := t[word]
		f.Word, f.SoleTraderIn = word, append(f.SoleTraderIn, countries...)
		t[word] = f
	}
	for _, word := range append(append([]string(nil), strongInPersonNames...), neverInPersonNames...) {
		f := t[word]
		f.InPersonNames = true
		t[word] = f
	}
	return t
}
