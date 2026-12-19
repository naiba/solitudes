package model

import (
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func TestSubscriptionLinksAcrossRedirects(t *testing.T) {
	const source = "https://feeds.example/rss?channel=books"
	const final = "https://cdn.example/books/feed"
	const other = "https://feeds.example/rss?channel=science"
	const original = "https://FEEDS.example:443/rss?channel=books#latest"
	const redirected = final + "#media"
	video := RemoteAttachment{URL: other, Name: "Lecture", Video: true}
	post := RemotePost{URL: original, AuthorURL: other, AuthorIcon: redirected,
		Content:     `<p><a href="` + original + `">Books</a><a href="` + other + `">Science</a><img src="` + redirected + `"><img src="` + other + `"></p>`,
		Attachments: EncodeAttachments([]RemoteAttachment{{URL: original}, video, {URL: redirected}})}
	changes := post.SubscriptionRedactions(source, final)
	if len(changes) != 4 || changes["url"] != "" || changes["author_icon"] != "" || changes["attachments"] != EncodeAttachments([]RemoteAttachment{video}) {
		t.Fatalf("subscription or unrelated addresses mishandled: %v", changes)
	}
	post.Content, _ = changes["content"].(string)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(post.Content))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Find("a").First().Text() != "Books" || doc.Find("a[href]").Length() != 1 || doc.Find("a[href]").AttrOr("href", "") != other || doc.Find("img").Length() != 1 || doc.Find("img").AttrOr("src", "") != other {
		t.Fatalf("cleaned body %s", post.Content)
	}
	post.URL, post.AuthorIcon, post.Attachments = "", "", changes["attachments"].(string)
	if again := post.SubscriptionRedactions(source, final); len(again) != 0 {
		t.Errorf("second poll rewrote fields %v", again)
	}
	if empty := (RemotePost{}).SubscriptionRedactions(source, final); len(empty) != 0 {
		t.Errorf("empty entry: %v", empty)
	}
	base, err := url.Parse(final)
	if err != nil {
		t.Fatal(err)
	}
	got := ResolveHTMLLinks(`<a href="feed#more">Index</a><img src="cover.png"><a href="article">Read</a>`, func(raw string) string {
		link, err := base.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return link.String()
	}, source, final)
	if strings.Contains(got, "feed#more") || !strings.Contains(got, ">Index</a>") || !strings.Contains(got, `src="https://cdn.example/books/cover.png"`) || !strings.Contains(got, `href="https://cdn.example/books/article"`) {
		t.Errorf("resolved: %s", got)
	}
}
