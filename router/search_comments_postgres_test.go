//go:build postgres_test

package router

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/blevesearch/bleve/v2"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresSearchPublicComments(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			s.pages.Get("/search/", search)
			index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
			if err != nil {
				t.Fatal(err)
			}
			defer index.Close()
			solitudes.System.Search = index
			now := time.Now().UTC().Truncate(time.Second)
			post := model.Article{Slug: "garden-day", Title: "Orchard morning", Content: "A walk", CreatedAt: now}
			if err := s.db.Create(&post).Error; err != nil {
				t.Fatal(err)
			}
			if err := solitudes.IndexArticle(&post); err != nil {
				t.Fatal(err)
			}
			add := func(c model.Comment) model.Comment {
				t.Helper()
				if c.ArticleID == nil && c.DirectTo == "" {
					c.ArticleID = &post.ID
				}
				if err := s.db.Create(&c).Error; err != nil {
					t.Fatal(err)
				}
				return c
			}
			guest := add(model.Comment{Content: "orchard <img src=x onerror=alert(1)>", Nickname: "Guest", Email: "hidden@example.test", CreatedAt: now.Add(-time.Hour)})
			member := add(model.Comment{Content: "**ORCHARD** [花园](https://example.test/secretpath) 100%", Nickname: "Old name", Markdown: true, AccountID: &s.reader.ID, ReplyTo: &guest.ID, CreatedAt: now.Add(time.Hour)})
			remote := add(model.Comment{Content: "Orchard 1000", Source: "activitypub", Nickname: "Visitor", CreatedAt: now.Add(-2 * time.Hour)})
			add(model.Comment{Content: "Orchard", DirectTo: "https://example.test/user", Private: true})
			link := func(c model.Comment) string { return "/" + post.Slug + "?thread=" + c.ID + "#comment-" + c.ID }
			find := func(query, token string, want ...string) *goquery.Document {
				t.Helper()
				status, body, _ := s.page(t, "GET", "/search/?"+query, token, nil)
				if status != 200 {
					t.Fatalf("%s status %d", query, status)
				}
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				doc.Find(".search-result-title").Each(func(_ int, a *goquery.Selection) {
					got = append(got, a.AttrOr("href", ""))
				})
				if strings.Join(got, ",") != strings.Join(want, ",") {
					t.Errorf("%s links %q, want %q", query, got, want)
				}
				return doc
			}
			find("w=orchard", "", "/garden-day", link(member), link(guest), link(remote))
			find("w=orchard&sort=newest", "", link(member), "/garden-day", link(guest), link(remote))
			find("w=orchard&type=article", "", "/garden-day")
			filter := "type=comment&w="
			doc := find(filter+"orchard", "", link(member), link(guest), link(remote))
			list := doc.Find(".search-result-list")
			if doc.Find("[name=type] [selected]").AttrOr("value", "") != "comment" || list.Find("img,script").Length() != 0 ||
				list.Find(".search-result-excerpt mark").Text() != "ORCHARDorchardOrchard" || list.Find(".search-comment-author").Text() != s.reader.Nickname+"GuestVisitor" ||
				strings.Contains(list.Text(), "hidden@example.test") || strings.Contains(list.Text(), "**") || strings.Contains(list.Text(), "secretpath") {
				t.Errorf("comment presentation %q", list.Text())
			}
			find(filter+url.QueryEscape("花园 orchard"), "", link(member))
			find(filter+"secretpath", "")
			find(filter+"100%25", "", link(member))
			find(filter+"orchard+absent", "")
			find(filter+"%25+%3F", "")
			update := func(row any, column string, value any) {
				t.Helper()
				if err := s.db.Model(row).UpdateColumn(column, value).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, column := range []string{"private", "is_spam", "held_while_closed"} {
				update(&guest, column, true)
				find(filter+"orchard", "author-session", link(remote))
				update(&guest, column, false)
			}
			update(&s.reader, "directory_hidden", true)
			find(filter+"orchard", "", link(guest), link(remote))
			update(&s.reader, "directory_hidden", false)
			update(&post, "visibility", "private")
			find(filter+"orchard", "author-session")
			update(&post, "visibility", "public")
			update(&member, "content", "New blossom")
			find(filter+"orchard", "", link(guest), link(remote))
			find("w=blossom", "", link(member))
			if err := s.db.Delete(&member).Error; err != nil {
				t.Fatal(err)
			}
			find("w=blossom", "")
			if theme != "indie" {
				return
			}
			// Equal timestamps must not reshuffle comments across page boundaries.
			var expected []string
			for i := 0; i < 11; i++ {
				c := add(model.Comment{ID: fmt.Sprintf("40000000-0000-4000-8000-%012d", i), Content: "orchard", CreatedAt: now.Add(2 * time.Hour)})
				expected = append([]string{link(c)}, expected...)
			}
			find("w=orchard&sort=newest", "", expected[:10]...)
			find("w=orchard&sort=newest&page=2", "", expected[10], "/garden-day", link(guest), link(remote))
			find("w=orchard&page=2", "", expected[9], expected[10], link(guest), link(remote))
			find(filter+"orchard&page=2", "", expected[10], link(guest), link(remote))
			find(filter+"orchard&page=3", "")

			// A page of matching link destinations must not mask older visible prose.
			older := add(model.Comment{Content: strings.Repeat("雪", 180) + "<rose>" + strings.Repeat("雪", 180), CreatedAt: now.Add(-time.Hour)})
			for range 24 {
				add(model.Comment{Content: "[label](https://example.test/rose)", Markdown: true, CreatedAt: now})
			}
			excerpt := find(filter+"rose", "", link(older)).Find(".search-result-excerpt p.search-result")
			if !strings.HasPrefix(excerpt.Text(), "…") || !strings.HasSuffix(excerpt.Text(), "…") ||
				excerpt.Find("rose").Length() != 0 || excerpt.Find("mark").Text() != "rose" ||
				!strings.Contains(excerpt.Text(), "<rose>") || strings.Contains(excerpt.Text(), "�") {
				t.Errorf("unsafe or incomplete comment excerpt %q", excerpt.Text())
			}
			find(filter+url.QueryEscape("<rose>"), "", link(older))
			find(filter+url.QueryEscape("r.se"), "")
			find(filter+url.QueryEscape("r_se"), "")
			find(filter+url.QueryEscape("r%se"), "")
		})
	}
}

// A moderator can hide a parent while the search is reading another
// batch. Recheck the thread when its match reaches the page.
func TestPostgresSearchCommentModerationBetweenBatches(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	other := otherTestConnection(t, s.db)
	now := time.Now().UTC()
	parent := model.Comment{ArticleID: &s.post.ID, Content: "A question", CreatedAt: now.Add(-2 * time.Hour)}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	child := model.Comment{ArticleID: &s.post.ID, ReplyTo: &parent.ID, Content: "needle", CreatedAt: now.Add(-time.Hour)}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	for range maxSearchResults + 1 {
		c := model.Comment{ArticleID: &s.post.ID, Content: "[link](https://example.test/needle)", Markdown: true, CreatedAt: now}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
	}
	run := func() []searchResp {
		t.Helper()
		page := searchPage{}
		if err := newCommentSearch(t.Context(), []string{"needle"}).appendNewer(&page, time.Time{}); err != nil {
			t.Fatal(err)
		}
		return page.items
	}
	if rows := run(); len(rows) != 1 || rows[0].CommentID != child.ID {
		t.Fatalf("visible child before moderation: %+v", rows)
	}
	const hook = "search:moderate"
	batches := 0
	if err := s.db.Callback().Row().Before("gorm:row").Register(hook, func(tx *gorm.DB) {
		batches++
		if batches == 2 {
			if err := other.Model(&parent).UpdateColumn("is_spam", true).Error; err != nil {
				tx.AddError(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer s.db.Callback().Row().Remove(hook)
	if rows := run(); batches != 2 || len(rows) != 0 {
		t.Fatalf("moderation after %d queries: %+v", batches, rows)
	}
}
