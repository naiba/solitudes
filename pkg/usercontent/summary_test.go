package usercontent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Author cards, the reader circle and search engines get the first
// paragraph of the introduction as one line of text.
func TestIntroductionSummaryIsTheFirstParagraphAsText(t *testing.T) {
	for _, tc := range []struct{ name, markdown, want string }{
		{"plain", "Writes about **software** and [reading](https://example.com).\n\nMore below.", "Writes about software and reading."},
		{"heading first", "## About me\n\nI read slowly.\n\n- one", "I read slowly."},
		{"raw HTML stays text", "<img src=x onerror=alert(1)> hello", "<img src=x onerror=alert(1)> hello"},
		{"only a list", "- one\n- two", "one two"},
		{"empty", "  ", ""},
		{"line breaks join", "first line\nsecond line", "first line second line"},
	} {
		if got := IntroductionSummary(tc.markdown, 160); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	long := IntroductionSummary(strings.Repeat("词", 300), 160)
	if utf8.RuneCountInString(long) != 160 || !strings.HasSuffix(long, "…") {
		t.Fatalf("long summary %d runes: %q", utf8.RuneCountInString(long), long)
	}
}

// Other servers get the whole introduction as HTML (ActivityStreams defines
// the profile summary as HTML): never the Markdown source, never an image
// loaded from elsewhere, and no IDs or in-page links that mean nothing there.
func TestFediverseIntroductionIsSafeHTMLSentWhole(t *testing.T) {
	markdown := "## What I read\n\nPersonal sites with **RSS**: https://example.com/feed\n\n![a cat](https://example.com/cat.png)\n\nJump to [what I read](#what-i-read). <script>alert(1)</script>\n\n" + strings.Repeat("Long paragraph. ", 200)
	got := FediverseIntroductionHTML(markdown)
	body := parse(t, got)
	if body.Find("h2").Text() != "What I read" || body.Find("strong").Text() != "RSS" {
		t.Fatalf("Markdown was not rendered: %s", got[:200])
	}
	if strings.Contains(got, "**") || strings.Contains(got, "## ") {
		t.Fatal("Markdown source was sent")
	}
	if body.Find("img, script, [id]").Length() != 0 || body.Find("a[href^='#']").Length() != 0 {
		t.Fatalf("image, script, ID or in-page link kept: %s", got[:300])
	}
	if body.Find("a[href='https://example.com/feed']").Length() != 1 || body.Find("a[href='https://example.com/cat.png']").Text() != "a cat" {
		t.Fatal("links or the image link were lost")
	}
	if !strings.Contains(body.Text(), "Jump to what I read.") || !strings.Contains(body.Text(), "<script>alert(1)</script>") {
		t.Fatalf("text lost: %q", body.Text()[:200])
	}
	if strings.Count(body.Text(), "Long paragraph.") != 200 {
		t.Fatal("the introduction was shortened; it is sent whole")
	}
}

// A summary is not cut inside a web address: cut there, the summary showed
// (and linked) the first half of the address, "https://exa…".
func TestIntroductionSummaryDoesNotCutAnAddress(t *testing.T) {
	text := strings.Repeat("word ", 30) + "https://example.com/a/rather/long/path/to/my/page more words after it"
	got := IntroductionSummary(text, 160)
	if strings.Contains(got, "https://") || !strings.HasSuffix(got, "…") || !strings.HasPrefix(got, "word word") {
		t.Fatalf("summary %q", got)
	}
	// An address that fits stays whole.
	short := "See https://example.com/page and more " + strings.Repeat("words ", 40)
	if got := IntroductionSummary(short, 160); !strings.Contains(got, "https://example.com/page ") {
		t.Fatalf("summary %q", got)
	}
}
