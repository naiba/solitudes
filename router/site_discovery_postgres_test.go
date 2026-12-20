//go:build postgres_test

package router

import (
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresTagCloudAndReadCountsRespectVisibility(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/tags", tagsCloud)
	s.pages.Get("/admin/tags", requireAccount, requireAdmin, tagsManagePage)
	s.pages.Post("/api/count", count)
	private := model.Article{Title: "Private notes", Slug: "private-notes", RawTags: "web,unpublished", Visibility: model.VisibilityPrivate, AuthorID: &s.author.ID}
	if err := s.db.Create(&private).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, session string
		status        int
		private       bool
	}{
		{"/tags", "", 200, false}, {"/tags", "reader-session", 200, false}, {"/tags", "author-session", 200, true},
		{"/admin/tags", "reader-session", 403, false}, {"/admin/tags", "author-session", 200, true},
	} {
		rec := accountRequest(s, "GET", tc.path, tc.session, "", "")
		if rec.Code != tc.status || strings.Contains(rec.Body.String(), "unpublished") != tc.private {
			t.Fatalf("%s as %q: %d, incorrect tag visibility", tc.path, tc.session, rec.Code)
		}
		if tc.status != 200 {
			continue
		}
		doc, err := goquery.NewDocumentFromReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		entries := doc.Find(`[data-testid="tag-entry"]`)
		want, shared := 2, "1"
		if tc.private {
			want, shared = 3, "2"
		}
		if entries.Length() != want {
			t.Errorf("tags as %q: %d, want %d", tc.session, entries.Length(), want)
		}
		if tc.path == "/tags" && !strings.HasPrefix(entries.Filter(`[href="/tags/web/"]`).Find("small").Text(), shared+" ") {
			t.Errorf("web tag count should be %s as %q", shared, tc.session)
		}
	}
	check := func(privateReads, publicReads uint) {
		t.Helper()
		for id, want := range map[string]uint{private.ID: privateReads, s.post.ID: publicReads} {
			var article model.Article
			if err := s.db.Take(&article, "id=?", id).Error; err != nil || article.ReadNum != want {
				t.Fatalf("%s: reads %d, want %d (%v)", id, article.ReadNum, want, err)
			}
		}
	}
	for _, q := range []string{"", "?slug=missing", "?slug=" + private.Slug} {
		for _, token := range []string{"", "reader-session"} {
			if code, body, _ := s.page(t, "POST", "/api/count"+q, token, nil); code != 200 || body != "" {
				t.Errorf("%s: %d %q", q, code, body)
			}
		}
	}
	check(0, 0)
	if code, _, _ := s.page(t, "POST", "/api/count?slug="+private.Slug, "author-session", nil); code != 200 {
		t.Fatal(code)
	}
	check(1, 0)
	concurrentRequestDB(t, s.db)
	start := make(chan struct{})
	results := make(chan int, 2)
	for range 2 {
		go func() { <-start; results <- accountRequest(s, "POST", "/api/count?slug="+s.post.Slug, "", "", "").Code }()
	}
	close(start)
	for range 2 {
		if code := <-results; code != 200 {
			t.Errorf("count: %d", code)
		}
	}
	check(1, 2)
}

func TestPostgresCrawlerDiscovery(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/robots.txt", robotsHandler)
	s.pages.Get("/sitemap.xml", sitemapHandler)
	private := createWebmentionArticle(t, s.db, "unpublished", model.VisibilityPrivate, false)
	rec := accountRequest(s, "GET", "/robots.txt", "", "", "")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatal(rec.Code, rec.Header())
	}
	for _, line := range []string{"User-agent: *", "Allow: /", "Disallow: /admin/", "Disallow: /r/", "Disallow: /feed/", "Disallow: /api/", "Disallow: /captcha", "Sitemap: https://example.test/sitemap.xml"} {
		if !strings.Contains("\n"+rec.Body.String(), "\n"+line+"\n") {
			t.Errorf("missing directive %q", line)
		}
	}
	for _, token := range []string{"", "author-session"} {
		code, body, _ := s.page(t, "GET", "/sitemap.xml", token, nil)
		if code != 200 || strings.Contains(body, private.Slug) || strings.Count(body, "<loc>https://example.test/"+s.post.Slug+"</loc>") != 1 {
			t.Errorf("sitemap for %q: %d %s", token, code, body)
		}
	}
}

func TestPostgresAdminRebuildSearchIndex(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	const path = "/admin/rebuild-full-text-search"
	s.pages.Post(path, requireAdmin, rebuildFullTextSearch)
	// The maintenance operation removes data/bleve relative to the working
	// directory. Isolate both the old index and the rebuilt one from the site.
	t.Chdir(t.TempDir())
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	solitudes.System.Search = index
	t.Cleanup(func() { _ = solitudes.System.Search.Close() })
	if err := index.Index("orphan", map[string]string{"title": "gone"}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", path, "reader-session", nil); code != 403 {
		t.Fatal(code)
	}
	if doc, err := index.Document("orphan"); err != nil || doc == nil {
		t.Fatalf("editor changed the index: %v", err)
	}
	if err := s.db.Model(&s.post).UpdateColumn("version", 2).Error; err != nil {
		t.Fatal(err)
	}
	history := model.ArticleHistory{ArticleID: s.post.ID, Version: 1, Content: "Old body"}
	if err := s.db.Create(&history).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", path, "author-session", nil); code != 200 {
		t.Fatal(code)
	}
	replacement := solitudes.System.Search
	if total, err := replacement.DocCount(); err != nil || total != 2 {
		t.Errorf("rebuilt count %d %v", total, err)
	}
	for id, exists := range map[string]bool{"orphan": false, history.GetIndexID(): true, s.post.ID + ".2": true} {
		if doc, err := replacement.Document(id); err != nil || (doc != nil) != exists {
			t.Errorf("%s: expected indexed=%v (%v)", id, exists, err)
		}
	}
}
