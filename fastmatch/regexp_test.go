package fastmatch

import (
	"math/rand"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// patterns cover every plan and the shapes that are easy to get wrong.
var patterns = []string{
	// start literals
	`(?is)<script[^>]*>.*?</\s*script\s*>`,
	`(?is)<(?:script|style)[^>]*>.*?</(?:script|style)>`,
	`(?s)<!--.*?-->`,
	`(?i)<meta[^>]+(?:property|name)\s*=\s*["'](?:product:price:currency|og:price:currency)["'][^>]+content\s*=\s*["']([A-Z]{3})["']`,
	`(?i)\\*["']?priceCurrency\\*["']?\s*[:=]\s*\\*["']([A-Z]{3})\\*["']`,
	`(?i)['"]?currency['"]?\s*:\s*['"]([a-z]{3})['"]`,
	`(?i)Shopify\.currency\s*=\s*(\{[^}]*\})`,
	`(?i)\bwe\s+(?:currently\s+|also\s+)?(?:ship|deliver|dispatch)\b`,
	`(?i)\badd[\s_-]?to[\s_-]?(?:cart|bag|basket|trolley)\b|\baddtocart\b|add_to_cart|ajax_add_to_cart|data-add-to-cart|\bbtn[-_]add[-_]cart\b`,
	`(?i)(?:worldwide|international|global)\s+(?:shipping|delivery)|(?:ship|shipping|delivery)\s+(?:worldwide|internationally)`,
	`(?i)versandkosten|versandart|versandzeit|lieferzeit|wir\s+liefern|kostenlose[rn]?\s+(?:versand|lieferung)`,
	`(?i)koszt(?:y)?\s+dostawy|szállítási\s+(?:díj|költség)|стоимость\s+доставки`,
	`送料|配送料|运费|運費|배송비`,
	`\bCAD\b|\bCA\$|\bC\$|\bCDN\$|(?i:\bCanadian\s+dollars?\b|\bdollars?\s+canadiens?\b)`,
	`(?i)kilo\b|\bſtore\b`,
	`\Bing\b|foo\B`,
	`(?m)^abc|xyz$`,
	`\b\$ab`,
	`(?i)abab`,
	`aa(?:a|b)`,
	// windows
	`(?i)(?P<road>[A-Za-zÄÖÜäöüß'.\-]+(?:[ -][A-Za-zÄÖÜäöüß'.\-]+){0,4})\s+(?P<house_number>\d{1,4}[a-z]?),?\s+(?P<postcode>\d{5})\s+(?P<city>[A-Za-zÄÖÜäöüß'.\-]+(?:[ -][A-Za-zÄÖÜäöüß'.\-]+){0,3})`,
	`(?i)(?P<house_number>\d{1,6})\s+(?P<road>[A-Za-z0-9'.\-#]+(?:\s+[A-Za-z0-9'.\-#]+){0,8}),?\s+(?P<city>[A-Za-z][A-Za-z'.\- ]{1,40})\s*,\s*(?P<state>CA|NY|New\s+York)\s*,?\s+(?P<postcode>\d{5}(?:-\d{4})?)`,
	`(?i)(?P<pobox>P\.?\s*O\.?\s*Box\s*#?\s*\d{1,6})\s*,?\s+(?P<city>[A-Za-z][A-Za-z'.\- ]{1,40})\s*,\s*(?P<state>CA|NY)\s*,?\s+(?P<postcode>\d{5})`,
	`〒(?P<postcode>\d{3}-\d{4})\s*(?P<city>[一-龯ぁ-んァ-ヶ]{1,8}[市区町村郡])`,
	`(?i)(?P<postcode>\d{6})\s*[,;]?\s*(?:г\.?\s*)?(?P<city>Москва|Казань)\s*[,;]?\s*(?P<house_number>\d{1,5})(?:$|[\s,;.)])`,
	`(?i)(?P<road>[a-z]+(?:\s+[a-z]+){0,3}\s+(?:road|rd\.?|marg|street))(?:,\s*[a-z]+){0,3},\s*(?P<state>Goa|Delhi|Kerala)\s+(?P<pin>\d{3}\s?\d{3})`,
	`(?i)([1-9]\d{3}\s?(?-i:[A-Z]{2}))\s+([a-z]+)`,
	`(\+\d{1,3})[\s\-]?\d{2,4}`,
	// gate
	`(?is)<input\b[^>]*>x`,
	`(?i)[^>]*itemprop\s*=\s*["']priceCurrency["']`,
	`[^\r\n]{0,200}CEP\s*\d{5}-?\d{3}`,
	// shapes, and near misses of them
	`\s+`,
	`[ \t\n]+`,
	`\d+`,
	`\s+?`,
	`[^a]+`,
	`(?i)[a-z]+`,
	`<[^>]+>`,
	`(?s)<[^>]*>`,
	`<[^>]+?>`,
	`<[^<]+>`,
	`(?is)<style\b[^>]*>.*?</style\s*>`,
	`(?is)<(?:script|style|template|noscript)[^>]*>.*?</(?:script|style|template|noscript)>`,
	`(?is)<!--.*?-->|<(?:script|style)[^>]*>.*?</(?:script|style)>`,
	`(?is)<script(?:\s[^>]*)?>.*?</script\s*>`,
	`(?is)<script[^>]+type\s*=\s*["']application/ld\+json["'][^>]*>(.*?)</script>`,
	`(?is)<(style)[^>]*>(.*?)</(style)>`,
	`(?i)<style[^>]*>.*?</style>`,
	`(?is)<style[^>]*>.*</style>`,
	`(?is)<style.*?>.*?</style>`,
	`(?is)<li[^>]*>.*?</li>|<p>.*?</p>`,
	`(?is)abc.*?c`,
	`(?is)ab.*?ab`,
	`^abc`,
	`\Aabc|xyz`,
	// tags
	`(?is)</?(?:p|div|li|ul|br|hr|h[1-6]|section|strong)\b[^>]*>`,
	`(?is)</?(?:address|a|br|p|section|script)(?:\s[^>]*)?>`,
	`(?i)<h[1-6]\b[^>]*>`,
	`</?(?:li|link)[^>]*>`,
	`<(?:a|ab)>`,
	`(?i)<(?:k|s)[^>]*>`,
	// spans whose head ends in an optional attribute list
	`(?is)<(?:style|template)(?:\s[^>]*)?>.*?</(?:style|template)\s*>`,
	// a literal inside the tag a match starts in
	`(?is)<([a-z]+)[^>]*itemtype\s*=\s*["']https?://schema\.org/(?:Postal)?Address["'][^>]*>`,
	`(?i)<([a-z]+)[^>]*data-test=([^>]*)>(.*?)</`,
	`<[^>]{0,40}href="[^"]*"`,
	// literals that must stand at a word edge
	`(?is)<([a-z]+)[^>]*class\s*=\s*["'][^"']*\badr\b[^"']*["'][^>]*>`,
	`(?i)\b(?:rua|r\.?|avenida|av\.?|al)\s+[a-z .]{1,30}?,?\s*\d{1,5}[^\r\n]{0,40}?(?:\bCEP\s*:?\s*)?\d{5}-?\d{3}\b`,
	`(?i)\b(?:rua|r\.?|avenida)\s+[a-z]+(?:\s+[a-z]+){0,3},?\s+\d{1,5}\b`,
	`(?i)([0-9]+)\s?\bkg\b`,
	`(?i)\bstra(?:ss|ß)e\b[^<]*<`,
}

var fragments = []string{
	"<script>", "</script >", "<SCRIPT type=x>", "<style>", "</style>", "<!--", "-->", "<", ">", "<meta ", "property=", "content=",
	`"og:price:currency"`, `"EUR"`, `'usd'`, "priceCurrency", "PRICECURRENCY", `\`, `"`, `'`, ":", "=", "currency", "Shopify.currency",
	"{", "}", "we", "We", "ship", "shipping", "deliver", " ", " ", " ", "  ", "\n", "\t", "add", "to", "cart", "-", "_", "data-", "btn",
	"worldwide", "international", "versand", "kosten", "lieferzeit", "wir", "liefern", "kostenloser", "koszt", "dostawy", "стоимость",
	"ДОСТАВКИ", "доставки", "送料", "运费", "CAD", "C$", "CA$", "Canadian", "dollars", "kilo", "\u212a", "store", "\u017ftore",
	"ing", "foo", "abc", "xyz", "ab", "a", "b", "aa", "$", "Straße", "Hauptstr.", "12", "12345", "1234", "123456", "123", "456", "7",
	"Berlin", "Main", "Street", "St", "road", "Road", ",", ",", ".", ";", ")", "CA", "NY", "New", "York", "P.O.", "Box", "PO", "〒",
	"100-0001", "千代田区", "г.", "Москва", "москва", "Казань", "Goa", "Delhi", "XY", "xy", "+49", "<input", "x", "itemprop",
	"CEP", "01234-567", "é", "ö", "\xff", "\xc3", "\u00a0",
	"<style>", "</style>", "<li>", "</li>", "<p>", "</p>", "<style", "</style", "<li", ">", ">", "<>", "< >",
	`<script type="application/ld+json">`, `<script type='application/ld+json' >`, "</template>", "<noscript>",
	"<div", "</div>", "<p", "<br/>", "<br />", "<h1", "<H2 ", "<hr>", "<ul>", "</ul>", "<section\n", "<sectionx>", "<\u017fection>",
	"<\u017ftrong>", "</P>", "<pre>", "<a>", "<ab>", "<abbr>", "<address>", "<link ", "<k>", "<\u212a>", "<s>", "/>", "/", " class=", "class",
	`<div itemtype="https://schema.org/`, "Address\"", `PostalAddress">`, "itemtype=", "data-test=", "DATA-TEST=", `href="`,
	`"adr"`, "adr", "Madrid", "rua ", "Rua", "R.", "r ", "av. ", "AL ", "al", "avenida ", "CEP:", "cep ", "kg", "KG", " kg", "stra\u00dfe",
}

// samples each hold a match of one pattern or more.
var samples = []string{
	`<script>a</script>`, `<!--x-->`, `<meta property="og:price:currency" content="EUR">`, `\"priceCurrency\":\"EUR\"`,
	`'currency':'usd'`, `Shopify.currency = {"a":1}`, "we also ship", "add to cart", "addtocart", "worldwide shipping",
	"kostenlose lieferung", "стоимость  доставки", "送料", "C$ 5", "CAD", "Canadian dollars", "\u212aILO ", "Hauptstr. 12, 12345 Berlin",
	"12 Main Street, Albany, New  York 12345-6789", "PO Box 12, Albany, NY 12345", "〒100-0001 千代田区", "123456, г. Москва, 7",
	"mg road, panaji, Goa 403 001", "1234 XY amsterdam", "+49 30", "abc\nxyz", "a$ab", "ababab", "aaaab",
	`<script type="application/ld+json">{"a":"<b>"}</script>`, "<style media=x>p{}</STYLE >", "<li><p>a</p></li>",
	"<input type=a>x", `<b itemprop="priceCurrency">`, "Rua A, 10 CEP 01234-567",
	`<div class="a adr b">`, "<div\nclass='adr'>", "</div >", "<br/>", "<h1 x>t</h1>", "r. Um 5 CEP 01234567", "av Brasil, 10 01234-567",
	"12 kg", "Strasse 1<", "stra\u00dfe<",
	`<div itemtype="http://schema.org/PostalAddress">`, `<a x itemtype='https://schema.org/Address' <b >`,
	"<b data-test=1>x</", `<a class="x>y" href="z">`,
}

func randomInput(rng *rand.Rand) string {
	var b strings.Builder
	for n := rng.Intn(60); n > 0; n-- {
		if rng.Intn(25) == 0 {
			// A long stretch of nothing, so that windows are narrower than the input.
			b.WriteString(strings.Repeat(" lorem", rng.Intn(60)))
		}
		if rng.Intn(8) == 0 {
			b.WriteString(samples[rng.Intn(len(samples))])
		}
		b.WriteString(fragments[rng.Intn(len(fragments))])
		if rng.Intn(3) == 0 {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func check(t testing.TB, std *regexp.Regexp, r *Regexp, s string) {
	eq := func(name string, want, got any) {
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("%s %q (plan %d) on %q:\n want %v\n got  %v", name, std.String(), r.mode, s, want, got)
		}
	}
	eq("FindAllStringSubmatchIndex", std.FindAllStringSubmatchIndex(s, -1), r.FindAllStringSubmatchIndex(s, -1))
	eq("FindAllStringSubmatchIndex/2", std.FindAllStringSubmatchIndex(s, 2), r.FindAllStringSubmatchIndex(s, 2))
	eq("FindAllStringSubmatch", std.FindAllStringSubmatch(s, -1), r.FindAllStringSubmatch(s, -1))
	eq("FindAllStringIndex", std.FindAllStringIndex(s, -1), r.FindAllStringIndex(s, -1))
	eq("FindAllString", std.FindAllString(s, -1), r.FindAllString(s, -1))
	eq("FindStringSubmatchIndex", std.FindStringSubmatchIndex(s), r.FindStringSubmatchIndex(s))
	eq("FindStringSubmatch", std.FindStringSubmatch(s), r.FindStringSubmatch(s))
	eq("FindStringIndex", std.FindStringIndex(s), r.FindStringIndex(s))
	eq("FindString", std.FindString(s), r.FindString(s))
	eq("MatchString", std.MatchString(s), r.MatchString(s))
	eq("ReplaceAllString", std.ReplaceAllString(s, " "), r.ReplaceAllString(s, " "))
	eq("ReplaceAllString$", std.ReplaceAllString(s, "<$1>"), r.ReplaceAllString(s, "<$1>"))
	wrap := func(m string) string { return "[" + m + "]" }
	eq("Split", std.Split(s, -1), r.Split(s, -1))
	eq("Split/3", std.Split(s, 3), r.Split(s, 3))
	eq("ReplaceAllStringFunc", std.ReplaceAllStringFunc(s, wrap), r.ReplaceAllStringFunc(s, wrap))
}

func TestAgainstStandardLibrary(t *testing.T) {
	rounds := 120 / scale
	if testing.Short() {
		rounds = 30
	}
	rng := rand.New(rand.NewSource(1))
	compiled := make([]*Regexp, len(patterns))
	plans := map[mode]int{}
	matched := make([]int, len(patterns))
	for i, p := range patterns {
		compiled[i] = MustCompile(p)
		plans[compiled[i].mode]++
	}
	for range rounds {
		s := randomInput(rng)
		for i, p := range patterns {
			std := compiled[i].std
			_ = p
			if std.MatchString(s) {
				matched[i]++
			}
			check(t, std, compiled[i], s)
		}
	}
	t.Logf("plans: %v of %v", plans, modeNames)
	for i, p := range patterns {
		t.Logf("plan %d, %5d inputs matched: %.70s", compiled[i].mode, matched[i], p)
	}
}

// One Regexp serves many requests at once.
func TestConcurrentUse(t *testing.T) {
	compiled := make([]*Regexp, len(patterns))
	for i, p := range patterns {
		compiled[i] = MustCompile(p)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for range 5 {
				s := randomInput(rng)
				for _, r := range compiled {
					if want, got := r.std.FindAllStringSubmatchIndex(s, -1), r.FindAllStringSubmatchIndex(s, -1); !reflect.DeepEqual(want, got) {
						t.Errorf("%q on %q: want %v, got %v", r, s, want, got)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

// The hand-back to the standard library must give the same answers as the
// search it abandons, so run everything once with no time to spare.
func TestOutOfBudget(t *testing.T) {
	old := budget
	budget = func(int) time.Duration { return -1 }
	defer func() { budget = old }()
	rng := rand.New(rand.NewSource(2))
	for range 60 / scale {
		s := randomInput(rng)
		for _, p := range patterns {
			r := MustCompile(p)
			check(t, r.std, r, s)
		}
	}
}

// A page of unclosed tags costs an attempt at one position the whole page; the
// budget keeps the total to a few single passes.
func TestHostileInputStaysLinear(t *testing.T) {
	r := MustCompile(`(?is)<script\b[^>]*>.*?</script>`)
	s := strings.Repeat("<script ", 20_000/scale) + "></script>"
	start := time.Now()
	check(t, r.std, r, s)
	t.Logf("12 methods of both on %d bytes: %v", len(s), time.Since(start))
	if time.Since(start) > 20*time.Second {
		t.Fatal("attempts did not stop")
	}
}

// Inputs that hold a match of each pattern, at the edges and repeated, padded so
// that the plans do not fall back to searching the whole input.
func TestMatchesAtEdges(t *testing.T) {
	filler := strings.Repeat("lorem ipsum ", 40)
	for i, p := range patterns {
		r := MustCompile(p)
		// A few samples the pattern matches, and two it need not.
		picked := []string{samples[i%len(samples)], samples[(i+7)%len(samples)]}
		for _, m := range samples {
			if len(picked) < 6 && r.std.MatchString(m) {
				picked = append(picked, m)
			}
		}
		if scale > 1 {
			picked = picked[len(picked)-1:]
		}
		for _, m := range picked {
			for _, in := range []string{m, m + filler, filler + m, filler + m + " " + filler + m, m + m + filler + m, "x" + m + filler, filler + "é" + m + "é" + filler} {
				check(t, r.std, r, in)
			}
		}
	}
}

func FuzzAgainstStandardLibrary(f *testing.F) {
	f.Add(uint8(0), "<script></script>")
	f.Add(uint8(20), "Hauptstr. 12, 12345 Berlin")
	f.Add(uint8(3), `<meta name="og:price:currency" content="EUR">`)
	compiled := make([]*Regexp, len(patterns))
	for i, p := range patterns {
		compiled[i] = MustCompile(p)
		f.Add(uint8(i), samples[i%len(samples)]+" "+fragments[i%len(fragments)])
	}
	f.Fuzz(func(t *testing.T, which uint8, s string) {
		r := compiled[int(which)%len(compiled)]
		check(t, r.std, r, s)
		check(t, r.std, r, strings.Repeat("lorem ", 300)+s+strings.Repeat(" ipsum", 300))
	})
}
