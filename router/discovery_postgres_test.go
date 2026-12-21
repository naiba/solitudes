//go:build postgres_test

package router

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/blevesearch/bleve/v2"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresSearchAndReaderDiscovery(t *testing.T) {
	for _, theme := range []string{"indie", "folio", "cactus"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			s.pages.Get("/search/", search)
			s.pages.Get("/readers/", readerCircle)
			index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
			if err != nil {
				t.Fatal(err)
			}
			defer index.Close()
			solitudes.System.Search = index
			page := func(path, token string) *goquery.Document {
				t.Helper()
				status, body, _ := s.page(t, "GET", path, token, nil)
				if status != 200 {
					t.Fatalf("%s returned %d", path, status)
				}
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				return doc
			}
			now := time.Now().UTC()
			posts := []model.Article{
				{Slug: "orchard", Title: "Garden journal", RawTags: "botany", Content: "Fresh **apples**\n\n```access:members\nsealedtext\n```", CreatedAt: now.Add(-time.Hour)},
				{Slug: "flowers", Title: "Spring", ObjectType: model.ObjectNote, Content: "Garden flowers", CreatedAt: now},
				{Slug: "sealedpath", Title: "Sealedtitle", Content: "sealedbody", RawTags: "sealedtag", Visibility: model.VisibilityPrivate},
				{Slug: "map", Title: "Guide", Content: "Garden trails", TemplateID: solitudes.PageTemplateID, CreatedAt: now.Add(-time.Minute)},
			}
			for i := range posts {
				post := &posts[i]
				post.AuthorID = &s.author.ID
				if post.TemplateID == 0 {
					post.TemplateID = solitudes.ArticleTemplateID
				}
				if err := s.db.Create(post).Error; err != nil {
					t.Fatal(err)
				}
				if err := solitudes.IndexArticle(post); err != nil {
					t.Fatal(err)
				}
			}
			check := func(query, token, want string) *goquery.Selection {
				t.Helper()
				doc := page("/search/?"+query, token)
				list := doc.Find(".search-result-list")
				var links []string
				list.Find(".search-result-title").Each(func(_ int, link *goquery.Selection) { links = append(links, link.AttrOr("href", "")) })
				if got := strings.Join(links, ","); got != want {
					t.Errorf("query %s got %q want %q", query, got, want)
				}
				if strings.Contains(list.Text(), "sealed") {
					t.Errorf("restricted text in %s", query)
				}
				return list
			}
			tags := check("w=botany", "", "/orchard")
			if !strings.Contains(tags.Text(), "Fresh apples") || tags.Find("a[href='/tags/botany/']").Length() != 1 || tags.Find("time[datetime]").Length() != 1 {
				t.Error("missing safe excerpt, tag link or publication time")
			}
			check("w=orchard", "", "/orchard")
			if got := page("/search/?w=garden", "").Find(".search-result-title").First().AttrOr("href", ""); got != "/orchard" {
				t.Errorf("title should outrank a body match, got %q", got)
			}
			check("w=garden+botany", "", "/orchard")
			check("w=garden+missing", "", "")
			check("w=garden&sort=newest", "", "/flowers,/map,/orchard")
			for kind, slug := range map[string]string{"article": "/orchard", "page": "/map", "note": "/flowers", "question": ""} {
				check("w=garden&type="+kind, "", slug)
			}
			for _, term := range []string{"sealedpath", "sealedtag", "sealedtext", "sealedbody"} {
				check("w="+term, "author-session", "")
			}
			check("w=sealedtitle", "", "")
			check("w=sealedtitle", "author-session", "/sealedpath")
			q := "\"><script>alert(1)</script>"
			empty := page("/search/?type=note&sort=newest&w="+url.QueryEscape(q), "")
			if empty.Find("#search-input").AttrOr("value", "") != q || empty.Find(".search-no-result").Length() != 1 || empty.Find("[name=type] option[selected]").AttrOr("value", "") != "note" || empty.Find("[name=sort] option[selected]").AttrOr("value", "") != "newest" || empty.Find(".search-reset").Length() != 1 || strings.Contains(empty.Find("script").Text(), "alert(1)") {
				t.Error("empty results lost escaped query, filters or reset")
			}
			if start := page("/search/", ""); start.Find("#search-input[autofocus]").Length() != 1 || start.Find(".search-no-result").Length() != 0 {
				t.Error("initial search state")
			}
			if err := s.db.Model(&s.author).Update("directory_hidden", false).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Model(&s.reader).Update("directory_hidden", true).Error; err != nil {
				t.Fatal(err)
			}
			held := model.Comment{ArticleID: &posts[0].ID, AccountID: &s.author.ID, Content: "heldreply", HeldWhileClosed: true}
			if err := s.db.Create(&held).Error; err != nil {
				t.Fatal(err)
			}
			for _, cm := range []model.Comment{
				{AccountID: &s.author.ID, Content: "visiblecomment"},
				{AccountID: &s.author.ID, Content: "heldchild", ReplyTo: &held.ID},
				{AccountID: &s.author.ID, Content: "spamreply", IsSpam: true},
				{AccountID: &s.author.ID, Content: "directmessage", Private: true},
				{AccountID: &s.reader.ID, Content: "hiddenreader"},
			} {
				cm.ArticleID = &posts[0].ID
				if err := s.db.Create(&cm).Error; err != nil {
					t.Fatal(err)
				}
			}
			circle := page("/readers/", "author-session").Find(".reader-circle")
			for _, secret := range []string{"sealedtext", "Sealedtitle", "heldreply", "heldchild", "spamreply", "directmessage", "hiddenreader"} {
				if strings.Contains(circle.Text(), secret) {
					t.Errorf("reader circle leaked %s", secret)
				}
			}
			if !strings.Contains(circle.Find(".circle-feed-excerpt").Text(), "Fresh apples") || !strings.Contains(circle.Text(), "visiblecomment") || circle.Find(".circle-feed-item a[href='/tags/botany/']").Length() != 1 {
				t.Error("missing public activity details")
			}
			for _, sel := range []string{".circle-totals", ".reader-card .reader-contributions"} {
				stats := circle.Find(sel)
				want := "Posts 4 · Comments 1"
				if sel == ".circle-totals" {
					want = "Public posts 4 · Comments 1"
				}
				if stats.Length() != 1 || strings.TrimSpace(stats.Text()) != want {
					t.Errorf("%s expected 4 public posts and one comment, got %q", sel, stats.Text())
				}
			}
			poll := model.Article{Slug: "drinks", Title: "Weekend plans", Content: "What to drink?", ObjectType: model.ObjectQuestion, NotePoll: &model.Poll{Choices: []string{"Espresso", "Lemon tea"}, Voters: 8765}, TemplateID: solitudes.ArticleTemplateID}
			if err := s.db.Create(&poll).Error; err != nil {
				t.Fatal(err)
			}
			if err := solitudes.IndexArticle(&poll); err != nil {
				t.Fatal(err)
			}
			pollResults := check("type=question&w=weekend+espresso", "", "/drinks")
			if pollResults.Find(".search-poll-options mark").Text() != "Espresso" || !strings.Contains(pollResults.Find(".search-poll-options").Text(), "Espresso · Lemon tea") || strings.Contains(pollResults.Text(), "8765") || !strings.Contains(pollResults.Text(), "What to drink?") {
				t.Errorf("poll options missing context or mixed with tallies: %q", pollResults.Text())
			}
			// A policy change can commit between the durable index write and a search.
			if err := s.db.Model(&poll).UpdateColumn("visibility", "private").Error; err != nil {
				t.Fatal(err)
			}
			check("type=question&w=espresso", "author-session", "")
			for _, invalid := range []string{"sort=oldest", "type=unknown", "w=term%00", "w=term%FF", "w=" + strings.Repeat("x", 301)} {
				if status, _, _ := s.page(t, "GET", "/search/?"+invalid, "", nil); status != 400 {
					t.Errorf("invalid filter/length returned %d", status)
				}
			}
			check("w="+strings.Repeat("x", 300), "", "")
			check("w=+%3F+%21", "", "")
			check("w=botany+%3F+botany", "", "/orchard")
			unsafePost := model.Article{Slug: "literal", Title: "Literal <img src=x onerror=alert(1)>", Content: "Literal <script>alert(1)</script>", RawTags: "literal,<img src=x>"}
			if err := s.db.Create(&unsafePost).Error; err != nil {
				t.Fatal(err)
			}
			if err := solitudes.IndexArticle(&unsafePost); err != nil {
				t.Fatal(err)
			}
			literal := check("w=literal", "", "/literal")
			if literal.Find("script,img").Length() != 0 || literal.Find(".search-result-title").Text() != unsafePost.Title || literal.Find(".search-result-title mark").Text() != "Literal" {
				t.Error("title highlight changed the title or rendered source markup")
			}
			// The database wins while an older tag and type are still indexed.
			if err := s.db.Model(&unsafePost).UpdateColumns(map[string]any{"tags": nil, "object_type": model.ObjectNote}).Error; err != nil {
				t.Fatal(err)
			}
			check("w=literal&type=article", "", "")
			if err := retag("botany", "horticulture"); err != nil {
				t.Fatal(err)
			}
			check("w=botany", "", "")
			check("w=horticulture", "", "/orchard")
			if err := retag("horticulture", ""); err != nil {
				t.Fatal(err)
			}
			check("w=horticulture", "", "")
		})
	}
}
