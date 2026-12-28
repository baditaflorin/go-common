package browserheaders

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// chromiumClientHints rebuilds Sec-Ch-Ua the way Chromium does for a major version: the made-up brand, its version and
// the order of the three entries are all derived from that number, so a hand-edited string that does not follow is a tell.
func chromiumClientHints(major int, brand string) string {
	chars := []string{" ", "(", ":", "-", ".", "/", ")", ";", "=", "?", "_"}
	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	entry := func(name, version string) string { return fmt.Sprintf(`"%s";v="%s"`, name, version) }
	order := orders[major%len(orders)]
	out := make([]string, 3)
	out[order[0]] = entry("Not"+chars[major%len(chars)]+"A"+chars[(major+1)%len(chars)]+"Brand", []string{"8", "99", "24"}[major%3])
	out[order[1]] = entry("Chromium", strconv.Itoa(major))
	out[order[2]] = entry(brand, strconv.Itoa(major))
	return strings.Join(out, ", ")
}

func TestChromiumPersonasMatchTheirClientHints(t *testing.T) {
	major := regexp.MustCompile(`Chrome/(\d+)\.`)
	seen := 0
	for _, p := range Personas() {
		if p.Family != FamilyChrome {
			continue
		}
		seen++
		m := major.FindStringSubmatch(p.UserAgent)
		if m == nil {
			t.Fatalf("no Chrome version in %q", p.UserAgent)
		}
		n, _ := strconv.Atoi(m[1])
		brand := "Google Chrome"
		if strings.Contains(p.UserAgent, "Edg/") {
			brand = "Microsoft Edge"
			if !strings.Contains(p.UserAgent, "Edg/"+m[1]+".") {
				t.Errorf("Edge and Chromium versions differ in %q", p.UserAgent)
			}
		}
		if want := chromiumClientHints(n, brand); p.SecChUa != want {
			t.Errorf("Sec-Ch-Ua for Chrome %d\n got %s\nwant %s", n, p.SecChUa, want)
		}
	}
	if seen == 0 {
		t.Fatal("no Chromium persona was checked")
	}
}

func TestFirefoxPersonasStateOneVersion(t *testing.T) {
	re := regexp.MustCompile(`rv:(\d+\.\d+)\).* Firefox/(\d+\.\d+)$`)
	for _, p := range Personas() {
		if p.Family != FamilyFirefox {
			continue
		}
		if m := re.FindStringSubmatch(p.UserAgent); m == nil || m[1] != m[2] {
			t.Errorf("rv and Firefox versions differ in %q", p.UserAgent)
		}
	}
}
