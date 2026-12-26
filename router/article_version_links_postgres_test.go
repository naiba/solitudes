//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresArticleVersionNotificationLinks(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	if code, _, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", url.Values{"id": {s.post.ID}, "generation": {"0"}, "action": {"announce"}}); code != 303 {
		t.Fatalf("announce: %d", code)
	}
	s.pages.Use(registeredRedirect)
	s.pages.Get("/:slug/:version?", article)
	original := articlePathOf(&s.post)
	cm := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Version: 1, Content: "Older comment", CreatedAt: time.Now().Add(-time.Hour)}
	// Keep the notification target on page two even after a new edition is published.
	for i := range 20 {
		earlier := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Version: 1, Content: "Earlier discussion", CreatedAt: cm.CreatedAt.Add(-time.Duration(i+1) * time.Minute)}
		if err := s.db.Create(&earlier).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	like := model.ArticleLike{AccountID: s.reader.ID, ArticleID: s.post.ID}
	if _, err := saveArticleLike(s.db, like, 0, "like"); err != nil {
		t.Fatal(err)
	}
	thread := "?thread=" + cm.ID
	get := func(path string, want int, location string) *goquery.Document {
		t.Helper()
		w := httptest.NewRecorder()
		s.pages.ServeHTTP(w, httptest.NewRequest("GET", "https://example.test"+path, nil))
		if w.Code != want || w.Header().Get("Location") != location {
			t.Fatalf("%s: %d %q, want %d %q", path, w.Code, w.Header().Get("Location"), want, location)
		}
		if want == 301 && !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("cacheable current-version redirect: %v", w.Header())
		}
		if want == 200 && !strings.Contains(w.Header().Get("Link"), `rel="webmention"`) {
			t.Fatalf("no Webmention endpoint: %v", w.Header())
		}
		doc, err := goquery.NewDocumentFromReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	get(original+"/v1"+thread, 301, original+thread)
	get(original+"/v01", 404, "")
	form := articleForm(s.post, model.VisibilityPublic, "")
	form.Set("slug", "revised-story")
	form.Set("new_version", "1")
	form.Set("content", "New edition only")
	if code := save(form); code != 200 {
		t.Fatalf("publish new version: %d", code)
	}
	if _, err := saveArticleLike(s.db, like, 0, "like"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := s.db.Create(&model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Version: 2, Content: "More discussion"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	notices, err := readerNotifications(s.db, &s.author)
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{}
	for _, n := range notices {
		links[n.Kind] = n.Link
	}
	const oldEdition = "/revised-story/v1"
	if links["comment"] != oldEdition+thread+"#comment-"+cm.ID || links["like"] != oldEdition+"#article-like" || links["repost"] != oldEdition+"#article-like" {
		t.Fatalf("delayed notices: %+v", notices)
	}
	get(original+"/v1"+thread, 301, oldEdition+thread)
	get("/revised-story/v2"+thread, 301, "/revised-story"+thread)
	get(original+"/v3", 404, "")
	if doc := get(oldEdition, 200, ""); doc.Find("#comment-"+cm.ID).Length() != 0 || !strings.Contains(doc.Text(), "Earlier discussion") {
		t.Fatal("expected the first page to contain only comments before the notification target")
	}
	doc := get(oldEdition+thread, 200, "")
	if !strings.Contains(doc.Find("#article-body").Text(), s.post.Content) || strings.Contains(doc.Text(), "New edition only") ||
		doc.Find("#comment-"+cm.ID).Length() != 1 || doc.Find(`meta[name=robots][content=noindex]`).Length() != 1 ||
		doc.Find(`link[rel=canonical]`).AttrOr("href", "") != "https://example.test/revised-story" ||
		doc.Find(`link[rel=webmention]`).AttrOr("href", "") != webmentionEndpointURL() {
		t.Fatalf("wrong historical body, metadata or comment page: %.500s", doc.Text())
	}
	if err := s.db.Model(&s.post).UpdateColumn("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{oldEdition, original + "/v1", "/revised-story/v2"} {
		get(path+thread, 404, "")
	}
}

func TestPostgresWebmentionVersionedTargets(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := body.Load().(string)
		if strings.HasPrefix(page, "<") {
			w.Header().Set("Content-Type", "text/html")
		} else {
			w.Header().Set("Content-Type", "text/plain")
		}
		fmt.Fprint(w, page)
	}))
	defer server.Close()
	const base = "https://example.test/story"
	const moved = "https://example.test/new-story"
	notify := func(target string, want int) {
		t.Helper()
		if status, msg := postWebmention(t, app, server.URL+"/reply", target); status != want {
			t.Fatalf("notify %s: %d %s, want %d", target, status, msg, want)
		}
	}
	check := func(page string, want map[string]uint) {
		t.Helper()
		body.Store(page)
		verifyDueWebmentions(server.Client())
		var rows []model.Webmention
		if err := db.Where("article_id=?", a.ID).Find(&rows).Error; err != nil || len(rows) != len(want) {
			t.Fatalf("%q: rows %+v want %v: %v", page, rows, want, err)
		}
		for _, row := range rows {
			if v, ok := want[row.Target]; !ok || row.ArticleVersion != v || row.Status != model.WebmentionVerified || row.NeedsCheck {
				t.Fatalf("unexpected verified target: %+v, want %v", row, want)
			}
		}
	}
	notify(base, 202)
	check(replyEntryHTML(base, "first"), map[string]uint{base: 1})
	if err := db.Create(&model.ArticleHistory{ArticleID: a.ID, Version: 1, Title: a.Title, Content: a.Content}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&a).Update("version", 3).Error; err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"/v0", "/v01", "/v2", "/v4", "/v1/", "/v1?x=1", "/v1/extra"} {
		notify(base+suffix, 400)
	}
	notify(base, 202)
	notify(base+"/v1", 202)
	check(replyEntryHTML(base, "not a version link"), map[string]uint{base: 1})
	notify(base+"/v1", 202)
	check(replyEntryHTML(base+"/v3", "wrong version"), map[string]uint{base: 1})
	notify(base+"/v1", 202)
	notify(base+"/v3", 202)
	check("First "+base+"/v1. Current "+base+"/v3.", map[string]uint{base: 1, base + "/v1": 1, base + "/v3": 3})
	before := a
	if err := db.Model(&a).Update("slug", "new-story").Error; err != nil {
		t.Fatal(err)
	}
	if err := syncArticleRedirects(db, &before, &a); err != nil {
		t.Fatal(err)
	}
	notify(base+"/v1", 202)
	check(replyEntryHTML(moved+"/v1", "moved"), map[string]uint{base: 1, base + "/v1": 1, base + "/v3": 3})
	notify(moved+"/v1", 202)
	check(replyEntryHTML(base+"/v1", "old alias"), map[string]uint{base: 1, moved + "/v1": 1, base + "/v3": 3})
	if err := db.Model(&a).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	notify(base+"/v1", 400)
	notify(moved+"/v3", 400)
}

func TestPostgresActivityPubArticleVersionURLs(t *testing.T) {
	s := newFediverseTestSite(t)
	a := s.post
	a.Author = s.author
	a.FederationGeneration = 2
	for _, kind := range []string{model.ObjectArticle, model.ObjectNote, model.ObjectQuestion} {
		a.ObjectType = kind
		for _, version := range []uint{1, 2} {
			a.Version = version
			obj := articleObject(&a)
			if obj["type"] != kind || obj["url"] != fmt.Sprintf("https://example.test/hello-fediverse/v%d", version) ||
				obj["id"] != articleObjectID(s.post.ID)+"/g2" || obj["replies"] != articleObjectID(s.post.ID)+"/g2/replies" {
				t.Fatalf("%s v%d: %+v", kind, version, obj)
			}
		}
	}
}
