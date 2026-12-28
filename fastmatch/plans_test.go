package fastmatch

import "testing"

// The plans are what makes the package fast; a change that loses one passes
// every equivalence test, so they are pinned here.
func TestPlans(t *testing.T) {
	for expr, want := range map[string]string{
		`\s+`:                                  "class",
		`<[^>]+>`:                              "between",
		`(?s)<[^>]*>`:                          "between",
		`(?s)<!--.*?-->`:                       "span",
		`(?is)<script[^>]*>.*?</\s*script\s*>`: "span",
		`(?is)<(?:script|style)[^>]*>.*?</(?:script|style)>`:                              "span",
		`(?is)<!--.*?-->|<(?:script|style|template|noscript)[^>]*>.*?</(?:script|style)>`: "span",
		`(?is)<script[^>]+type\s*=\s*["']application/ld\+json["'][^>]*>(.*?)</script>`:    "span",
		`(?i)\\*["']?priceCurrency\\*["']?\s*[:=]\s*\\*["']([A-Z]{3})\\*["']`:             "prefix",
		`(?i)\badd[\s_-]?to[\s_-]?cart\b|\baddtocart\b|add_to_cart|ajax_add_to_cart`:      "prefix",
		`(?i)(?P<postcode>\d{5})\s+(?P<city>[a-z]+)`:                                      "window",
		`(?i)([a-z'.\-]+(?:\s+[a-z'.\-]+){0,4})\s+(?:street|road)\s+(\d{1,4})`:            "window",
		`(?i)[^>]*itemprop\s*=\s*["']priceCurrency["']`:                                   "gate",
		`(?is)</?(?:p|div|li|h[1-6])\b[^>]*>`:                                             "tag",
		`(?is)</?(?:address|br|hr)(?:\s[^>]*)?>`:                                          "tag",
		`(?is)<script(?:\s[^>]*)?>.*?</script\s*>`:                                        "span",
		`(?is)<(?:style|template)(?:\s[^>]*)?>.*?</(?:style|template)\s*>`:                "span",
		`^abc`:         "std",
		`[a-z]*`:       "std",
		`(?i)[0-9a-z]`: "std",
	} {
		if got := MustCompile(expr).Plan(); got != want {
			t.Errorf("%s: plan %s, want %s", expr, got, want)
		}
	}
}
