//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresPublicProfileConnections(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			get := func(path string, status int) *goquery.Document {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "https://example.test/@morgan"+path, nil)
				r.Header.Set("Accept-Language", "en")
				w := httptest.NewRecorder()
				s.pages.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("GET %s got %d want %d", path, w.Code, status)
				}
				if path != "" && status == 200 && (!strings.Contains(w.Header().Get("Cache-Control"), "no-store") || !strings.Contains(w.Header().Get("X-Robots-Tag"), "noindex")) {
					t.Fatalf("list may be cached or indexed: %s", path)
				}
				doc, err := goquery.NewDocumentFromReader(w.Body)
				if err != nil {
					t.Fatal(err)
				}
				if status != http.StatusOK {
					return doc
				}
				name := doc.Find(".public-profile-identity .p-name a")
				if path == "" && name.Length() != 0 || path != "" && (name.Length() != 1 || name.AttrOr("href", "") != "/@morgan" || strings.TrimSpace(name.Text()) == "") {
					t.Errorf("%s unexpected profile name link", path)
				}
				nav := doc.Find("nav.profile-connections")
				if path != "" || nav.Length() > 0 {
					current := "/@morgan"
					if tab := r.URL.Query().Get("tab"); tab != "" {
						current += "?tab=" + tab
					}
					selected := nav.Find("a[aria-current=page]")
					if nav.Length() != 1 || nav.AttrOr("aria-label", "") == "" || selected.Length() != 1 || selected.AttrOr("href", "") != current {
						t.Errorf("%s expected one current profile link to %s", path, current)
					}
					if first := nav.Find("a").First(); first.AttrOr("href", "") != "/@morgan" || first.Text() != "Profile" {
						t.Errorf("%s missing first link back to profile", path)
					}
				}
				return doc
			}
			for _, tab := range []string{"followers", "following"} {
				empty := get("?tab="+tab, 200)
				if empty.Find(".public-profile-empty").Length() != 1 || empty.Find("nav.profile-connections a[aria-current] span").Text() != "0" {
					t.Errorf("missing empty state or zero count for %s", tab)
				}
				get("?tab="+tab+"&page=2", 200)
				get("?tab="+tab+"&page=0", 400)
			}
			const actor = "https://social.example/users/lin"
			const feed = "https://rss.example/private-token.xml?key=secret"
			const icon = "https://rss.example/private-token.png"
			const site = "https://garden.example/private-token?key=secret"
			for _, row := range []any{
				&model.RemoteActor{ID: actor, PreferredUsername: "lin", Name: "Lin", URL: "https://social.example/@lin", Icon: "https://social.example/avatar.png", Inbox: actor + "/inbox"},
				&model.FediverseFollower{AccountID: s.reader.ID, ActorID: actor, Inbox: actor + "/inbox"},
				&model.FediverseFollower{AccountID: s.reader.ID, ActorID: "https://nocache.example/account", Inbox: "https://nocache.example/inbox"},
				&model.FediverseFollower{AccountID: s.reader.ID, ActorID: "https://pending.example/person", Pending: true},
				&model.FediverseFollower{AccountID: s.author.ID, ActorID: "https://another.example/person"},
				&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: actor, Name: "Lin", Handle: "@lin@social.example", URL: "https://social.example/@lin", State: model.FollowStateActive},
				&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: feed, URL: site, Icon: icon, Name: "Garden Notes", State: model.FollowStateActive},
				&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: "https://stale.example/private-token", Name: "https://stale.example/private-token", LastError: "private-token", State: model.FollowStateFailing},
				&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: "https://pending.example/person", State: model.FollowStatePending},
				&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: "https://refused.example/person", State: model.FollowStateRefused},
				&model.FollowedSource{AccountID: s.author.ID, Kind: model.FollowKindFeed, Target: "https://another.example/feed", State: model.FollowStateActive},
			} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			home := get("", 200)
			for tab, total := range map[string]string{"followers": "Followers 2", "following": "Following 3"} {
				link := home.Find("nav.profile-connections a[href='/@morgan?tab=" + tab + "']")
				if link.Length() != 1 || link.Text() != total {
					t.Errorf("wrong %s link: %q", tab, link.Text())
				}
			}
			followers := get("?tab=followers", 200)
			following := get("?tab=following", 200)
			for _, doc := range []*goquery.Document{followers, following} {
				body, err := doc.Html()
				if err != nil {
					t.Fatal(err)
				}
				for _, hidden := range []string{"private-token", "pending.example", "refused.example", "another.example", "/inbox", externalLink(feed), externalLink(site), proxiedImageURL(icon)} {
					if strings.Contains(body, hidden) {
						t.Errorf("exposed %q", hidden)
					}
				}
				link := doc.Find(".connection-list a[href='" + externalLink("https://social.example/@lin") + "']")
				if !strings.Contains(link.Text(), "@lin@social.example") || !strings.Contains(link.Text(), "Lin") || doc.Find("#profile-articles, #profile-comments").Length() != 0 {
					t.Fatal("list missing the linked actor or mixed with posts")
				}
			}
			if followers.Find(".connection-list li").Length() != 2 ||
				followers.Find(".connection-list img").AttrOr("src", "") != proxiedImageURL("https://social.example/avatar.png") ||
				followers.Find(".connection-list a[href='"+externalLink("https://nocache.example/account")+"']").Text() == "" ||
				!strings.Contains(followers.Find(".connection-note").Text(), "RSS") {
				t.Fatal("followers missing actor avatar, fallback or RSS explanation")
			}
			if following.Find(".connection-list li").Length() != 3 ||
				following.Find(".connection-list a[href='"+externalLink("https://garden.example/")+"'] strong").Text() != "Garden Notes" ||
				!strings.Contains(following.Text(), "stale.example") ||
				following.Find(".connection-kind").FilterFunction(func(_ int, s *goquery.Selection) bool { return s.Text() == "RSS" }).Length() != 2 {
				t.Fatal("following does not show active and failing feeds with safe home links")
			}
			t.Run("following count unavailable", func(t *testing.T) {
				failReads(t, s.db, "followed_sources")
				home := get("", 200)
				if home.Find("[data-testid=profile-following-count]").Length() != 0 || home.Find("[data-testid=profile-follower-count]").Length() != 1 {
					t.Fatal("lost the independent follower count or displayed a false zero")
				}
				get("?tab=following", 500)
				get("?tab=followers", 200)
			})
			if err := s.db.Model(&s.reader).Update("public_follows", false).Error; err != nil {
				t.Fatal(err)
			}
			private := get("", 200)
			if private.Find("nav.profile-connections, .profile-connections a").Length() != 0 || private.Find(".profile-connections span").Length() != 2 {
				t.Fatal("hidden lists must keep only the counts")
			}
			for _, tab := range []string{"following", "followers"} {
				get("?tab="+tab, 404)
			}
			if err := s.db.Model(&s.reader).Update("public_follows", true).Error; err != nil {
				t.Fatal(err)
			}
			solitudes.System.Config().Federation.ActivityPubDisabled = true
			get("?tab=following", 404)
			get("?tab=followers", 404)
		})
	}
}

func TestPostgresPersonalFollowers(t *testing.T) {
	s, get := dashboardSite(t)
	const path = "/account/followers"
	get("", path, 302)
	get("reader-session", path, 403)
	get("author-session", path+"?page=1001", 400)
	if get("author-session", path, 200).Find(".connection-list li").Length() != 0 {
		t.Fatal("new account has followers")
	}
	if err := s.db.Model(&s.author).Update("public_follows", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: "https://other.example/actor"}).Error; err != nil {
		t.Fatal(err)
	}
	when := time.Now().UTC().Truncate(time.Second)
	for i := 0; i <= connectionPageSize+1; i++ {
		f := model.FediverseFollower{AccountID: s.author.ID, ActorID: fmt.Sprintf("https://example.org/person/%02d", i), CreatedAt: when, Pending: i > connectionPageSize}
		if err := s.db.Create(&f).Error; err != nil {
			t.Fatal(err)
		}
	}
	overview := get("author-session", "/account", 200)
	if overview.Find("a[href='/account/followers'] [data-stat=followers]").Text() != "21" {
		t.Fatal("dashboard missing accepted follower link")
	}
	first := get("author-session", path+"?author="+s.reader.ID, 200)
	if first.Find("[data-testid=personal-navigation] [aria-current=page]").AttrOr("href", "") != path ||
		first.Find(".connection-list li").Length() != connectionPageSize || first.Find(".connection-list time").Length() != connectionPageSize ||
		strings.Contains(first.Text(), "other.example") || !strings.Contains(first.Text(), "person/00") || strings.Contains(first.Text(), "person/20") {
		t.Fatal("workspace list not scoped to signed-in author or incorrectly ordered")
	}
	next := first.Find("[rel=next]").AttrOr("href", "")
	if !strings.HasPrefix(next, path+"?") {
		t.Fatalf("missing next page %q", next)
	}
	second := get("author-session", next, 200)
	if second.Find(".connection-list li").Length() != 1 || !strings.Contains(second.Text(), "person/20") || second.Find("[rel=next]").Length() != 0 || second.Find("[rel=prev]").Length() != 1 {
		t.Fatal("missing last accepted follower or unexpected pending request")
	}
	form := url.Values{"action": {"remove_follower"}, "list": {"followers"}, "page": {"2"}, "actor": {"https://example.org/person/20"}}
	status, _, destination := s.page(t, "POST", "/account/connections", "author-session", form)
	if status != 303 || destination != path+"?notice=follower_removed" {
		t.Fatalf("removal on last page returned %d %q", status, destination)
	}
	remaining := get("author-session", destination, 200)
	if remaining.Find("[rel=next]").Length() != 0 || remaining.Find(".connection-list li").Length() != connectionPageSize {
		t.Fatal("removing last entry left an empty page")
	}
	solitudes.System.Config().Federation.ActivityPubDisabled = true
	get("author-session", path, 403)
}

func TestPostgresFollowingPaginationKeepsTheSelectedList(t *testing.T) {
	s := newFollowingTestSite(t, "cactus")
	when := time.Now().UTC().Truncate(time.Second)
	for i := 0; i <= connectionPageSize; i++ {
		source := model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: fmt.Sprintf("https://blog.example/rss/%d", i), Name: fmt.Sprintf("Journal %d", i), State: model.FollowStateActive, CreatedAt: when}
		if err := s.db.Create(&source).Error; err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) *goquery.Document {
		t.Helper()
		code, body, _ := s.page(t, "GET", path, "", nil)
		if code != 200 {
			t.Fatalf("GET %s: %d", path, code)
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	first := get("/@morgan?tab=following")
	next := first.Find("[rel=next]").AttrOr("href", "")
	if next != "/@morgan?page=2&tab=following" || first.Find("input[name=tab]").AttrOr("value", "") != "following" || first.Find(".connection-list li").Length() != connectionPageSize {
		t.Fatalf("following list pagination lost filters or page size: %q", next)
	}
	second := get(next)
	if second.Find(".connection-list li").Length() != 1 || second.Find("[rel=next]").Length() != 0 || second.Find("[rel=prev]").AttrOr("href", "") != "/@morgan?page=1&tab=following" {
		t.Fatal("incorrect final page")
	}
	seen := map[string]bool{}
	for _, doc := range []*goquery.Document{first, second} {
		doc.Find(".connection-list strong").Each(func(_ int, item *goquery.Selection) { seen[item.Text()] = true })
	}
	for i := 0; i <= connectionPageSize; i++ {
		if !seen[fmt.Sprintf("Journal %d", i)] {
			t.Errorf("missing feed %d across pages with identical timestamps", i)
		}
	}
}
