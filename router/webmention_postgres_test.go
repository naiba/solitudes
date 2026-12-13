//go:build postgres_test

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func newWebmentionTestSite(t *testing.T) *gorm.DB {
	t.Helper()
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Account{}, &model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}, &model.SentWebmention{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	conf := &model.Config{}
	conf.Site.Domain = "example.test"
	solitudes.System = &solitudes.SysVariable{Config: conf, DB: db}
	return db
}

func createWebmentionArticle(t *testing.T, db *gorm.DB, slug string, visibility model.ArticleVisibility, disableComment bool) model.Article {
	t.Helper()
	article := model.Article{Title: slug, Slug: slug, Content: "Body of " + slug, TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: visibility, DisableComment: disableComment}
	if err := db.Create(&article).Error; err != nil {
		t.Fatal(err)
	}
	return article
}

func postWebmention(t *testing.T, handler http.Handler, source, target string) (int, string) {
	t.Helper()
	form := url.Values{}
	if source != "" {
		form.Set("source", source)
	}
	if target != "" {
		form.Set("target", target)
	}
	request := httptest.NewRequest(http.MethodPost, "/webmention", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := testRequest(handler, request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func TestPostgresWebmentionEndpointAcceptsOnlyPublicArticlesThatTakeResponses(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "open-post", model.VisibilityPublic, false)
	createWebmentionArticle(t, db, "members-post", model.VisibilityMembers, false)
	createWebmentionArticle(t, db, "closed-post", model.VisibilityPublic, true)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := "https://alice.example/reply"
	for _, tc := range []struct{ name, source, target string }{
		{"missing source", "", "https://example.test/open-post"},
		{"missing target", source, ""},
		{"source is not http", "javascript:alert(1)", "https://example.test/open-post"},
		{"source equals target", "https://example.test/open-post", "https://example.test/open-post#x"},
		{"another site", source, "https://elsewhere.example/open-post"},
		{"unknown article", source, "https://example.test/no-such-post"},
		{"restricted article", source, "https://example.test/members-post"},
		{"comments disabled", source, "https://example.test/closed-post"},
		{"system page", source, "https://example.test/tags/open-post"},
	} {
		if status, body := postWebmention(t, app, tc.source, tc.target); status != http.StatusBadRequest {
			t.Errorf("%s: status %d (%s), want 400", tc.name, status, body)
		}
	}
	var count int64
	db.Model(&model.Webmention{}).Count(&count)
	if count != 0 {
		t.Fatalf("rejected requests queued %d mentions", count)
	}

	if status, body := postWebmention(t, app, source, "https://example.test/open-post"); status != http.StatusAccepted {
		t.Fatalf("valid request: status %d (%s)", status, body)
	}
	var queued model.Webmention
	if err := db.Take(&queued, "source = ?", source).Error; err != nil {
		t.Fatal(err)
	}
	if queued.Status != model.WebmentionPending || !queued.NeedsCheck {
		t.Fatalf("new mention not queued as pending: %+v", queued)
	}

	// A repeat notification re-checks the source but keeps showing the verified
	// version and keeps a moderator's decision.
	if err := db.Model(&queued).Updates(map[string]any{"status": model.WebmentionVerified, "needs_check": false, "attempts": 3, "is_spam": true}).Error; err != nil {
		t.Fatal(err)
	}
	if status, _ := postWebmention(t, app, source, "https://example.test/open-post"); status != http.StatusAccepted {
		t.Fatalf("repeat request: status %d", status)
	}
	var repeated model.Webmention
	db.Take(&repeated, "id = ?", queued.ID)
	if repeated.Status != model.WebmentionVerified || !repeated.NeedsCheck || repeated.Attempts != 0 || !repeated.IsSpam {
		t.Fatalf("repeat notification: %+v", repeated)
	}
	db.Model(&model.Webmention{}).Count(&count)
	if count != 1 {
		t.Fatalf("repeat notification added a row: %d", count)
	}
}

func TestPostgresWebmentionEndpointBoundsTheVerificationQueue(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "busy-post", model.VisibilityPublic, false)
	rows := make([]model.Webmention, maxQueuedWebmentions)
	for i := range rows {
		rows[i] = model.Webmention{ArticleID: article.ID, Source: "https://flood.example/" + strings.Repeat("x", i%7) + time.Duration(i).String(),
			Target: "https://example.test/busy-post", Status: model.WebmentionPending, NeedsCheck: true, NextCheckAt: time.Now()}
	}
	if err := db.CreateInBatches(rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	if status, _ := postWebmention(t, app, "https://alice.example/one-more", "https://example.test/busy-post"); status != http.StatusTooManyRequests {
		t.Fatalf("full queue: status %d, want 429", status)
	}
}

// webmentionSource serves a page per path; tests change the pages between
// verifications to model an edited or deleted response.
type webmentionSource struct {
	pages  map[string]string
	status map[string]int
}

func (s *webmentionSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if status := s.status[r.URL.Path]; status != 0 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, s.pages[r.URL.Path])
}

func queueWebmention(t *testing.T, db *gorm.DB, article model.Article, source string) model.Webmention {
	t.Helper()
	mention := model.Webmention{ArticleID: article.ID, Source: source, Target: "https://example.test/" + article.Slug,
		Status: model.WebmentionPending, NeedsCheck: true, NextCheckAt: time.Now()}
	if err := db.Create(&mention).Error; err != nil {
		t.Fatal(err)
	}
	return mention
}

func TestPostgresWebmentionVerificationStoresUpdatesAndRemovesResponses(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	site := &webmentionSource{pages: map[string]string{}, status: map[string]int{}}
	server := httptest.NewServer(site)
	defer server.Close()
	site.pages["/reply"] = `<article class="h-entry"><a class="p-author h-card" href="https://alice.example/">Alice</a>
		<a class="u-in-reply-to" href="https://example.test/story">in reply to</a><p class="e-content">Lovely piece.</p></article>`
	mention := queueWebmention(t, db, article, server.URL+"/reply")

	verifyDueWebmentions(server.Client())
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Status != model.WebmentionVerified || stored.NeedsCheck || stored.Type != "reply" || stored.AuthorName != "Alice" || stored.Content != "Lovely piece." {
		t.Fatalf("verified reply: %+v", stored)
	}

	// The author edits the reply and notifies again.
	site.pages["/reply"] = strings.Replace(site.pages["/reply"], "Lovely piece.", "Lovely piece, edited.", 1)
	db.Model(&stored).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()})
	verifyDueWebmentions(server.Client())
	db.Take(&stored, "id = ?", mention.ID)
	if stored.Content != "Lovely piece, edited." {
		t.Fatalf("edited reply not updated: %q", stored.Content)
	}

	// The reply no longer links here: the mention is removed.
	site.pages["/reply"] = `<article class="h-entry"><p class="e-content">Changed my mind.</p></article>`
	db.Model(&stored).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()})
	verifyDueWebmentions(server.Client())
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("unlinked reply kept: %v", err)
	}

	// A deleted source (410 Gone) removes the mention too.
	site.pages["/gone"] = `<a href="https://example.test/story">x</a>`
	gone := queueWebmention(t, db, article, server.URL+"/gone")
	verifyDueWebmentions(server.Client())
	site.status["/gone"] = http.StatusGone
	db.Model(&model.Webmention{}).Where("id = ?", gone.ID).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()})
	verifyDueWebmentions(server.Client())
	if err := db.Take(&stored, "id = ?", gone.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("deleted source kept: %v", err)
	}
}

func TestPostgresWebmentionVerificationRetriesUnavailableSources(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	site := &webmentionSource{pages: map[string]string{}, status: map[string]int{"/down": http.StatusServiceUnavailable, "/shown": http.StatusServiceUnavailable}}
	server := httptest.NewServer(site)
	defer server.Close()
	pending := queueWebmention(t, db, article, server.URL+"/down")
	shown := queueWebmention(t, db, article, server.URL+"/shown")
	db.Model(&shown).Update("status", model.WebmentionVerified)

	for attempt := 1; attempt < maxWebmentionAttempts; attempt++ {
		verifyDueWebmentions(server.Client())
		var row model.Webmention
		db.Take(&row, "id = ?", pending.ID)
		if row.Attempts != attempt || !row.NeedsCheck || !row.NextCheckAt.After(time.Now()) {
			t.Fatalf("attempt %d: %+v", attempt, row)
		}
		// Make the retry due now instead of waiting for the back-off.
		db.Model(&model.Webmention{}).Where("needs_check = ?", true).Update("next_check_at", time.Now())
	}
	verifyDueWebmentions(server.Client())
	var row model.Webmention
	if err := db.Take(&row, "id = ?", pending.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("an unverifiable pending mention was kept: %+v", row)
	}
	if err := db.Take(&row, "id = ?", shown.ID).Error; err != nil || row.NeedsCheck || row.Status != model.WebmentionVerified {
		t.Fatalf("a verified mention whose source is down was dropped or left queued: %+v %v", row, err)
	}
}

func TestPostgresWebmentionVerificationNeverFetchesPrivateAddresses(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	var contacted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacted.Store(true)
		io.WriteString(w, `<a href="https://example.test/story">x</a>`)
	}))
	defer server.Close()
	mention := queueWebmention(t, db, article, server.URL+"/internal")
	verifyDueWebmentions(publicFetchClient())
	if contacted.Load() {
		t.Fatal("the verifier fetched a loopback address")
	}
	if err := db.Take(&model.Webmention{}, "id = ?", mention.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("a mention from a private address was kept: %v", err)
	}
}

func TestPostgresWebmentionVerificationDropsMentionsOfArticlesThatClosed(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<a href="https://example.test/story">x</a>`)
	}))
	defer server.Close()
	mention := queueWebmention(t, db, article, server.URL+"/late")
	db.Model(&article).Update("visibility", model.VisibilityPrivate)
	verifyDueWebmentions(server.Client())
	if err := db.Take(&model.Webmention{}, "id = ?", mention.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("a mention of a now private article was kept: %v", err)
	}
}

func TestPostgresArticlePagesAdvertiseAndShowWebmentions(t *testing.T) {
	db := newWebmentionTestSite(t)
	open := createWebmentionArticle(t, db, "open-post", model.VisibilityPublic, false)
	createWebmentionArticle(t, db, "closed-post", model.VisibilityPublic, true)
	now := time.Now()
	for _, row := range []model.Webmention{
		{Source: "https://a.example/1", Type: "reply", AuthorName: "Shown Replier", Content: "A visible reply", Status: model.WebmentionVerified},
		{Source: "https://a.example/2", Type: "like", AuthorName: "Shown Liker", Status: model.WebmentionVerified},
		{Source: "https://a.example/3", Type: "reply", AuthorName: "Pending Replier", Content: "Not verified yet", Status: model.WebmentionPending},
		{Source: "https://a.example/4", Type: "reply", AuthorName: "Hidden Spammer", Content: "Buy now", Status: model.WebmentionVerified, IsSpam: true},
	} {
		row.ArticleID, row.Target, row.NextCheckAt, row.URL, row.AuthorURL = open.ID, "https://example.test/open-post", now, row.Source, "https://a.example/"
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("..")
	engine, translations := globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() { globalDynamicEngine.engine, translator.Trans = engine, translations })
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			solitudes.System.Config.Site.Theme = theme
			solitudes.System.Config.Admin.Theme = "default"
			if err := LoadTemplates(); err != nil {
				t.Fatal(err)
			}
			app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
			app.Use(trans)
			app.Get("/:slug", article)
			response, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/open-post", nil))
			if err != nil {
				t.Fatal(err)
			}
			document, err := goquery.NewDocumentFromReader(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %v", response.StatusCode, err)
			}
			if link := response.Header.Get("Link"); !strings.Contains(link, "<https://example.test/webmention>; rel=\"webmention\"") {
				t.Fatalf("Link header does not advertise the endpoint: %q", link)
			}
			if href, _ := document.Find(`link[rel="webmention"]`).Attr("href"); href != "https://example.test/webmention" {
				t.Fatalf("<link rel=webmention> = %q", href)
			}
			section := document.Find(`[data-testid="webmentions"]`)
			text := section.Text()
			for _, want := range []string{"Shown Replier", "A visible reply"} {
				if !strings.Contains(text, want) {
					t.Errorf("%s: missing %q", theme, want)
				}
			}
			if section.Find(`[data-testid="webmention-face"]`).Length() != 1 {
				t.Errorf("%s: like faces = %d, want 1", theme, section.Find(`[data-testid="webmention-face"]`).Length())
			}
			for _, hidden := range []string{"Pending Replier", "Hidden Spammer", "Buy now"} {
				if strings.Contains(document.Text(), hidden) {
					t.Errorf("%s: shows %q", theme, hidden)
				}
			}
			// Responses link out through the redirect page like any other outbound link.
			section.Find("a[href]").Each(func(_ int, link *goquery.Selection) {
				if href, _ := link.Attr("href"); strings.HasPrefix(href, "http") {
					t.Errorf("%s: direct outbound link %q", theme, href)
				}
			})

			closed, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/closed-post", nil))
			if err != nil {
				t.Fatal(err)
			}
			closedDocument, _ := goquery.NewDocumentFromReader(closed.Body)
			closed.Body.Close()
			if strings.Contains(closed.Header.Get("Link"), "webmention") || closedDocument.Find(`link[rel="webmention"], [data-testid="webmention-form"]`).Length() != 0 {
				t.Errorf("%s: an article closed to responses advertises the endpoint", theme)
			}
		})
	}
}
