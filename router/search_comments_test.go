package router

import (
	"regexp"
	"strings"
	"testing"
)

func TestCommentSearchExcerptWindow(t *testing.T) {
	s := commentSearch{highlight: regexp.MustCompile("(?i)rose")}
	left, right := strings.Repeat("花", 50), strings.Repeat("🌿", 106)
	for _, c := range []struct{ input, want string }{
		{"", ""},
		{"ros", ""},
		{"<rOsE>&rose", "&lt;<mark>rOsE</mark>&gt;&amp;<mark>rose</mark>"},
		{left + "rose" + right, left + "<mark>rose</mark>" + right},
		{"甲" + left + "rose" + right + "乙", "…" + left + "<mark>rose</mark>" + right + "…"},
		{"rose" + right + left + "🌿", "<mark>rose</mark>" + right + left + "…"},
	} {
		if got := string(s.excerpt(c.input)); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func BenchmarkCommentSearchExcerpt(b *testing.B) {
	s := commentSearch{highlight: regexp.MustCompile("(?i)rose")}
	text := strings.Repeat("花", 9800) + "rose" + strings.Repeat("🌿", 9800)
	b.ReportAllocs()
	for b.Loop() {
		if !strings.Contains(string(s.excerpt(text)), "<mark>rose</mark>") {
			b.Fatal("missing match")
		}
	}
}
