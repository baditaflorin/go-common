package fastmatch

import (
	"math/rand"
	"strings"
	"testing"
)

func TestIndexContains(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	alphabet := []string{"a", "b", "c", "d", " ", "/", "\"", "é", "<", "\x00", "\xff"}
	random := func(n int) string {
		var b strings.Builder
		for range n {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	for range 400 {
		text := random(rng.Intn(3000))
		x := NewIndex(text)
		if x.Text() != text {
			t.Fatal("text")
		}
		for range 300 {
			sub := random(rng.Intn(12))
			if len(text) > 20 && rng.Intn(3) == 0 {
				from := rng.Intn(len(text) - 16)
				sub = text[from : from+rng.Intn(16)]
			}
			if got, want := x.Contains(sub), strings.Contains(text, sub); got != want {
				t.Fatalf("Contains(%q) of %q: %v, want %v", sub, text, got, want)
			}
		}
	}
}

func FuzzIndex(f *testing.F) {
	f.Add("<script src=//js.stripe.com/v3>", "js.stripe.com")
	f.Add("abc", "abc")
	f.Add("", "")
	f.Fuzz(func(t *testing.T, text, sub string) {
		if got, want := NewIndex(text).Contains(sub), strings.Contains(text, sub); got != want {
			t.Fatalf("Contains(%q) of %q: %v, want %v", sub, text, got, want)
		}
	})
}

func BenchmarkIndex(b *testing.B) {
	text := strings.Repeat(`<div class="product-card"><a href="/p/1">lorem ipsum dolor</a></div>`, 3000)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for range b.N {
		NewIndex(text)
	}
}
