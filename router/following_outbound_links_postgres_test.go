//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
)

// Every link to another site on the following pages (posts, their authors,
// the followed accounts) goes through /r/go, as every outbound link
// outside rendered Markdown does (AGENTS.md): a direct link let the other
// site see where its readers came from, and skipped the warning page.
func TestPostgresTheFollowingPagesLeaveThroughTheRedirectPage(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) { followingPagesLeaveThroughTheRedirectPage(t, theme) })
	}
}

func followingPagesLeaveThroughTheRedirectPage(t *testing.T, theme string) {
	site := newFollowingTestSite(t, theme)
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	note := remote.note("bob", "linked", `<p>Read <a href="https://elsewhere.example/story">this story</a> and https://plain.example/page</p>`, true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/linked", "type": "Create", "actor": remote.actor("bob"), "object": note})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/following", "/following/sources?group=all", "/following/posts/" + post.ID} {
		status, body, _ := site.page(t, http.MethodGet, path, "reader-session", nil)
		if status != http.StatusOK {
			t.Fatalf("%s: %d", path, status)
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		outbound := 0
		// The page's own content; the site's footer is the theme's.
		if doc.Find("main").Length() != 1 {
			t.Fatalf("%s: no main content", path)
		}
		doc.Find("main a[href]").Each(func(_ int, link *goquery.Selection) {
			href, _ := link.Attr("href")
			if strings.HasPrefix(href, "/r/go?url=") {
				outbound++
				return
			}
			parsed, err := url.Parse(href)
			if err != nil {
				t.Errorf("%s: unreadable link %q", path, href)
				return
			}
			if parsed.Host != "" && parsed.Hostname() != "example.test" {
				t.Errorf("%s: a direct link to another site: %s (%s)", path, href, strings.TrimSpace(link.Text()))
			}
		})
		if outbound == 0 {
			t.Errorf("%s: no link to another site through /r/go: the page did not show what it should", path)
		}
	}
}
