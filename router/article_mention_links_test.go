package router

import (
	"strings"
	"sync"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func TestMentionProfileURL(t *testing.T) {
	const actor = "https://social.example/users/lin"
	const profile = "https://social.example/@lin"
	for _, tc := range []struct{ url, want string }{
		{profile, profile},
		{"https://social.example:443/@lin", "https://social.example:443/@lin"},
		{"", actor},
		{"/@lin", actor},
		{"https://other.example/@lin", actor},
		{"https://social.example:444/@lin", actor},
		{"http://social.example/@lin", actor},
		{"https://anyone@social.example/@lin", actor},
		{"javascript:void(0)", actor},
	} {
		if got := actorProfileURL(actor, tc.url); got != tc.want {
			t.Errorf("profile %q got %q, want %q", tc.url, got, tc.want)
		}
	}
}

func TestMentionLinks(t *testing.T) {
	const handle = "@lin@social.example"
	const profile = `https://social.example/@lin?name="Lin"&view=posts`
	profiles := map[string]string{handle: profile}
	for _, body := range []string{
		"", "<p>Text</p>", "<p>@linn@social.example</p>",
		"prefix" + handle + " https://example.org/" + handle + " " + handle + "/notes",
		"<code>" + handle + "</code><pre>" + handle + "</pre><span hidden>" + handle + "</span>",
		`<a href="https://social.example/">` + handle + "</a><figcaption>" + handle + "</figcaption>",
	} {
		if got := mentionLinks(profiles, body); got != body {
			t.Errorf("expected unchanged %q, got %q", body, got)
		}
	}
	const body = "<p>你好@Lin@social.example！ " + handle + "。</p>"
	if got := mentionLinks(nil, body); got != body {
		t.Fatalf("unexpected lookup with no bindings: %s", got)
	}
	rendered := mentionLinks(profiles, body)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rendered))
	if err != nil {
		t.Fatal(err)
	}
	links := doc.Find("a.mention")
	if links.Length() != 2 || doc.Find("p").Text() != "你好@Lin@social.example！ "+handle+"。" || mentionLinks(profiles, rendered) != rendered {
		t.Fatalf("lost punctuation, changed case or nested links: %s", rendered)
	}
	links.Each(func(_ int, a *goquery.Selection) {
		if a.AttrOr("href", "") != profile || a.AttrOr("target", "") != "_blank" {
			t.Errorf("bad profile escaping: %s", rendered)
		}
	})
	// Concurrent readers can render the same verified revision with different
	// audiences. A private fragment in one view must not enter another.
	var readers sync.WaitGroup
	for i := range 8 {
		readers.Go(func() {
			extra := ""
			if i%2 != 0 {
				extra = "<p>author only</p>"
			}
			if got := mentionLinks(profiles, body+extra); got != rendered+extra {
				t.Errorf("mixed reader content: %s", got)
			}
		})
	}
	readers.Wait()
}
