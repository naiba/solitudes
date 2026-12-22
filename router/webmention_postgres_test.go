//go:build postgres_test

package router

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
	"github.com/naiba/solitudes/pkg/translator"
)

func newWebmentionTestSite(t *testing.T) *gorm.DB {
	t.Helper()
	// httptest binds ephemeral loopback ports, unlike production egress.
	allowed := webmentionPortAllowed
	webmentionPortAllowed = func(u *url.URL) bool { return allowed(u) || u.Hostname() == "127.0.0.1" }
	t.Cleanup(func() { webmentionPortAllowed = allowed })
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Account{}, &model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.RedirectRule{}, &model.Webmention{}, &model.SentWebmention{}, &model.OutgoingWebmention{}, &model.FediverseBlock{}); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	conf := &model.Config{}
	conf.Site.Domain = "example.test"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(conf)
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

func TestPostgresWebmentionEndpointAcceptsOnlyPublicArticles(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "open-post", model.VisibilityPublic, false)
	createWebmentionArticle(t, db, "members-post", model.VisibilityMembers, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := "https://alice.example/reply"
	for _, tc := range []struct{ name, source, target string }{
		{"unsupported port", "https://alice.example:8081/post", "https://example.test/open-post"},
		{"index size", "https://alice.example/" + strings.Repeat("x", 2800), "https://example.test/open-post"},
		{"missing source", "", "https://example.test/open-post"},
		{"missing target", source, ""},
		{"source is not http", "javascript:alert(1)", "https://example.test/open-post"},
		{"source equals target", "https://example.test/open-post", "https://example.test/open-post#x"},
		{"another site", source, "https://elsewhere.example/open-post"},
		{"unknown article", source, "https://example.test/no-such-post"},
		{"restricted article", source, "https://example.test/members-post"},
		{"system page", source, "https://example.test/tags/open-post"},
	} {
		if status, body := postWebmention(t, app, tc.source, tc.target); status != http.StatusBadRequest {
			t.Errorf("%s: status %d (%s), want 400", tc.name, status, body)
		}
	}
	var count int64
	if err := db.Model(&model.Webmention{}).Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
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
	if err := db.Take(&repeated, "id = ?", queued.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if repeated.Status != model.WebmentionVerified || !repeated.NeedsCheck || repeated.Attempts != 0 || !repeated.IsSpam {
		t.Fatalf("repeat notification: %+v", repeated)
	}
	if err := db.Model(&model.Webmention{}).Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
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
	if err := db.Model(&stored).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(server.Client())
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.Content != "Lovely piece, edited." {
		t.Fatalf("edited reply not updated: %q", stored.Content)
	}

	// The reply no longer links here: the mention is removed.
	site.pages["/reply"] = `<article class="h-entry"><p class="e-content">Changed my mind.</p></article>`
	if err := db.Model(&stored).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(server.Client())
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("unlinked reply kept: %v", err)
	}

	// A deleted source (410 Gone) removes the mention too.
	site.pages["/gone"] = `<a href="https://example.test/story">x</a>`
	gone := queueWebmention(t, db, article, server.URL+"/gone")
	verifyDueWebmentions(server.Client())
	site.status["/gone"] = http.StatusGone
	if err := db.Model(&model.Webmention{}).Where("id = ?", gone.ID).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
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
	if err := db.Model(&shown).Update("status", model.WebmentionVerified).Error; err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt < maxWebmentionAttempts; attempt++ {
		verifyDueWebmentions(server.Client())
		var row model.Webmention
		if err := db.Take(&row, "id = ?", pending.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if row.Attempts != attempt || !row.NeedsCheck || !row.NextCheckAt.After(time.Now()) {
			t.Fatalf("attempt %d: %+v", attempt, row)
		}
		// Make the retry due now instead of waiting for the back-off.
		if err := db.Model(&model.Webmention{}).Where("needs_check = ?", true).Update("next_check_at", time.Now()).Error; err != nil {
			t.Fatal(err)
		}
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
	// On a port the site may reach (80): on the test server's own port,
	// the port rule refused it before the address was looked at.
	mention := queueWebmention(t, db, article, "http://127.0.0.1/internal")
	// Through a proxy that would tunnel anywhere: the site itself must refuse.
	proxy := egresstest.Use(t, nil, nil)
	for attempt := 1; attempt <= maxWebmentionAttempts; attempt++ {
		verifyDueWebmentions(publicFetchClient())
		if len(proxy.Targets()) != 0 {
			t.Fatalf("loopback reached proxy %v", proxy.Targets())
		}
		if attempt < maxWebmentionAttempts {
			var row model.Webmention
			if err := db.Take(&row, "id=?", mention.ID).Error; err != nil || row.Attempts != attempt || !row.NeedsCheck || !row.NextCheckAt.After(time.Now()) {
				t.Fatalf("attempt %d: %+v %v", attempt, row, err)
			}
			if err := db.Model(&row).Update("next_check_at", time.Now()).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Take(&model.Webmention{}, "id = ?", mention.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("a mention from a private address was kept: %v", err)
	}
	address := "http://127.0.0.1/internal"
	if response, err := publicFetchClient().Get(address); !errors.Is(err, egress.ErrUnsafeAddress) {
		if response != nil {
			response.Body.Close()
		}
		t.Fatalf("fetching %s: %v, want the private address refused", address, err)
	}
}

func TestPostgresWebmentionVerificationDropsMentionsOfArticlesThatClosed(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusGone)
	}))
	defer server.Close()
	verified := queueWebmention(t, db, article, server.URL+"/verified")
	if err := db.Model(&verified).Update("status", model.WebmentionVerified).Error; err != nil {
		t.Fatal(err)
	}
	mention := queueWebmention(t, db, article, server.URL+"/late")
	if err := db.Model(&article).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(server.Client())
	if err := db.Take(&verified, "id = ?", verified.ID).Error; err != nil || requests.Load() != 0 || !verified.NeedsCheck || verified.Status != model.WebmentionVerified {
		t.Errorf("verified response: %+v %v", verified, err)
	}
	if err := db.Take(&model.Webmention{}, "id = ?", mention.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("a mention of a now private article was kept: %v", err)
	}
	if err := db.Model(&article).Update("visibility", model.VisibilityPublic).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(server.Client())
	if shown, err := loadArticleWebmentions(db, article.ID); err != nil || shown.Count() != 0 {
		t.Errorf("withdrawn mention resurfaced %d %v", shown.Count(), err)
	}
	if err := db.Take(&verified, "id=?", verified.ID).Error; err != gorm.ErrRecordNotFound || requests.Load() != 1 {
		t.Errorf("lost accepted withdrawal %v", err)
	}
}

func TestPostgresCommentLinksDoNotSendWebmentions(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	s.pages.Get("/{slug}", article)
	const target = "https://example.org/flowers"
	if !webmentionEnabled() {
		t.Fatal("Webmention must be enabled to test which links get notified")
	}
	status, id := postComment(t, s, "See [these flowers]("+target+").")
	if status != http.StatusOK || id == "" {
		t.Fatalf("comment was not published: %d", status)
	}
	status, body, _ := s.page(t, http.MethodGet, articlePathOf(&s.post), "", nil)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if status != http.StatusOK || err != nil || doc.Find("#comment-"+id+" .comment-markdown a").AttrOr("href", "") != externalLink(target) {
		t.Fatalf("expected a publicly visible comment with a redirected link: %d %v", status, err)
	}
	var count int64
	if err := s.db.Model(&model.OutgoingWebmention{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unexpected Webmention jobs after posting a comment: %d %v", count, err)
	}
}

func TestPostgresArticlePagesAdvertiseAndShowWebmentions(t *testing.T) {
	db := newWebmentionTestSite(t)
	open := createWebmentionArticle(t, db, "open-post", model.VisibilityPublic, false)
	closedPost := createWebmentionArticle(t, db, "closed-post", model.VisibilityPublic, true)
	now := time.Now()
	for _, row := range []model.Webmention{
		{Source: "https://a.example/1", Type: "reply", AuthorName: "Shown Replier", Content: "A visible reply", Status: model.WebmentionVerified},
		{Source: "https://a.example/5", Type: "mention", AuthorName: "Pictured Mentioner", AuthorPhoto: "https://a.example/me.png", Content: "With a photo", Status: model.WebmentionVerified},
		{Source: "https://a.example/2", Type: "like", AuthorName: "Shown Liker", Status: model.WebmentionVerified},
		{Source: "https://a.example/3", Type: "reply", AuthorName: "Pending Replier", Content: "Not verified yet", Status: model.WebmentionPending},
		{Source: "https://a.example/4", Type: "reply", AuthorName: "Hidden Spammer", Content: "Buy now", Status: model.WebmentionVerified, IsSpam: true},
	} {
		row.ArticleID, row.Target, row.NextCheckAt, row.URL, row.AuthorURL = open.ID, "https://example.test/open-post", now, row.Source, "https://a.example/"
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	// On the closed article: one response from before it closed, one held.
	for _, row := range []model.Webmention{
		{Source: "https://b.example/1", Type: "reply", AuthorName: "Earlier Replier", Content: "Before closing", Status: model.WebmentionVerified},
		{Source: "https://b.example/2", Type: "reply", AuthorName: "Late Replier", Content: "After closing", Status: model.WebmentionVerified, HeldWhileClosed: true},
	} {
		row.ArticleID, row.Target, row.NextCheckAt, row.URL, row.AuthorURL = closedPost.ID, "https://example.test/closed-post", now, row.Source, "https://b.example/"
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("..")
	engine, translations := globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() { globalDynamicEngine.engine, translator.Trans = engine, translations })
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			solitudes.System.Config().Site.Theme = theme
			solitudes.System.Config().Admin.Theme = "default"
			if err := LoadTemplates(); err != nil {
				t.Fatal(err)
			}
			app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
			app.Use(trans)
			app.Get("/:slug", article)
			req := httptest.NewRequest(http.MethodGet, "/open-post", nil)
			req.Header.Set("Accept-Language", "zh-CN")
			response, err := testRequest(app, req)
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
			if section.Find("details").Length() != 0 || section.Find(".webmention-list .webmention").Length() != 1 {
				t.Errorf("%s: a verified mention should appear directly in the list", theme)
			}
			mentions := document.Find("[data-testid=article-byline] a[href='#webmentions']")
			if mentions.Length() != 1 || mentions.Text() != "1 条站外引用" {
				t.Errorf("the byline should count mentions separately from replies and likes, got %q", mentions.Text())
			}
			// A reader must know which of the two addresses to submit and
			// that the source needs a link back to this article.
			form := section.Find("[data-testid=webmention-form]")
			link := document.Find("#article-like a[href='#webmention-source']")
			if link.Length() != 0 || form.Find("#webmention-source").Length() != 1 || form.ParentsFiltered("details").Length() != 0 {
				t.Errorf("%s: expected a visible submission field without a duplicate toolbar link", theme)
			}
			if ids := document.Find("#article-like, #webmentions, #comments, #reply, #comment-list").Map(func(_ int, el *goquery.Selection) string { return el.AttrOr("id", "") }); strings.Join(ids, ",") != "article-like,webmentions,comments,reply,comment-list" {
				t.Errorf("%s: discussion order %v", theme, ids)
			}
			hint := form.Find("label[for=webmention-source]").Text()
			if !strings.Contains(hint, "本文链接") || !strings.Contains(hint, "那篇文章的网址") || form.Find("input[name=source][type=url]").Length() != 1 || form.Find("input[name=target]").AttrOr("value", "") != "https://example.test/open-post" || form.Find("button").Text() != "提交网址" {
				t.Errorf("expected a link-back instruction and the external post address, got %q", hint)
			}
			discussion := document.Find("#comment-list")
			if discussion.Find("[data-testid=comment-entry].webmention.h-cite.p-comment").Length() != 1 || document.Find("[data-testid=article-comment-count]").Text() != "1" || !strings.Contains(section.Text(), "Pictured Mentioner") || strings.Contains(discussion.Text(), "Pictured Mentioner") {
				t.Errorf("%s: replies and mentions are not separated", theme)
			}
			for _, want := range []string{"Shown Replier", "A visible reply"} {
				if !strings.Contains(discussion.Text(), want) || strings.Contains(section.Text(), want) {
					t.Errorf("%s: missing or duplicated %q", theme, want)
				}
			}
			blog := discussion.Find(".webmention")
			if blog.Find(".comment-role").Text() != "来自博客" || blog.Find(".p-content[data-testid=comment-plain]").Text() != "A visible reply" || blog.Find(".comment-actions .comment-reply-btn.webmention-reply").Length() != 1 || blog.Find("form, [data-comment-id], [data-report-kind], [data-testid=comment-permalink]").Length() != 0 || strings.Contains(blog.Text(), "·v0") {
				t.Fatalf("%s: invalid blog metadata, body or actions: %q", theme, blog.Text())
			}
			if blog.Find("[data-testid=webmention-author]").AttrOr("href", "") != externalLink("https://a.example/") || blog.Find("[data-testid=webmention-permalink]").AttrOr("href", "") != externalLink("https://a.example/1") || blog.Find("time.dt-published").Length() != 1 {
				t.Fatalf("%s: missing blog author or original post", theme)
			}
			// An external author URL must not become a third-party avatar seed.
			// Only the author's real photo carries u-photo.
			avatars := map[string]*goquery.Selection{}
			document.Find(`#webmentions [data-testid="webmention"], #comment-list .webmention`).Each(func(_ int, item *goquery.Selection) {
				avatars[item.Find(".p-name").First().Text()] = item.Find(`[data-testid="webmention-avatar"]`)
			})
			if photo := avatars["Pictured Mentioner"]; photo == nil || photo.Length() != 1 || photo.AttrOr("src", "") != proxiedImageURL("https://a.example/me.png") || !photo.HasClass("u-photo") {
				// The photo loads through the signed image proxy so visitors
				// never contact the responder's site.
				t.Errorf("%s: the source's photo is not shown as the author's through the image proxy", theme)
			}
			if generated := avatars["Shown Replier"]; generated == nil || generated.Length() != 1 || generated.AttrOr("src", "") != "/logo.png" || generated.HasClass("u-photo") {
				t.Errorf("%s: a reply without a photo must use the local logo without u-photo", theme)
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
			document.Find("#webmentions a[href], #comment-list .webmention a[href]").Each(func(_ int, link *goquery.Selection) {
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
			// Closed comments still take responses (they are held), so the
			// endpoint stays discoverable; only the hand-written form goes.
			if !strings.Contains(closed.Header.Get("Link"), `rel="webmention"`) || closedDocument.Find(`link[rel="webmention"]`).Length() != 1 {
				t.Errorf("%s: a closed article stopped advertising the endpoint", theme)
			}
			if closedDocument.Find(`[data-testid="webmention-form"], a[href="#webmention-source"]`).Length() != 0 {
				t.Errorf("%s: a closed article offers the response form", theme)
			}
			if text := closedDocument.Text(); !strings.Contains(text, "Before closing") || strings.Contains(text, "After closing") {
				t.Errorf("%s: a closed article must show responses from before it closed and hold later ones", theme)
			}
		})
	}
}

// Closing comments used to refuse Webmentions, losing them for good. They are
// now accepted and held, and shown once comments open again.
func TestPostgresWebmentionToClosedArticleIsHeldUntilCommentsReopen(t *testing.T) {
	db := newWebmentionTestSite(t)
	closedPost := createWebmentionArticle(t, db, "closed-post", model.VisibilityPublic, true)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := "https://alice.example/late-reply"
	if status, body := postWebmention(t, app, source, "https://example.test/closed-post"); status != http.StatusAccepted {
		t.Fatalf("a response to a closed article: status %d (%s), want 202", status, body)
	}
	var held model.Webmention
	if err := db.Take(&held, "source = ?", source).Error; err != nil || !held.HeldWhileClosed {
		t.Fatalf("the response is not held: %+v %v", held, err)
	}
	if err := db.Model(&held).Update("status", model.WebmentionVerified).Error; err != nil {
		t.Fatal(err)
	}
	if shown, _ := loadArticleWebmentions(db, closedPost.ID); shown.Count() != 0 {
		t.Fatalf("a held response is shown while comments are closed")
	}
	if err := reopenArticleComments(db, closedPost.ID); err != nil {
		t.Fatal(err)
	}
	if shown, _ := loadArticleWebmentions(db, closedPost.ID); shown.Count() != 1 {
		t.Fatalf("a held response is not shown after comments reopened")
	}
}

// A source can respond to two articles that used the same address at
// different times. Verification and moderation belong to each article.
func TestPostgresWebmentionReusedAddressLifecycle(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	original := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	const oldURL = "https://example.test/story"
	const newURL = "https://example.test/renamed"
	var requests atomic.Int32
	var page atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body := page.Load().(string)
		if body == "" {
			w.WriteHeader(http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, body)
	}))
	defer server.Close()
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	notify := func(target string) {
		t.Helper()
		if status, body := postWebmention(t, app, server.URL+"/response", target); status != http.StatusAccepted {
			t.Fatalf("%s: %d %s", target, status, body)
		}
	}
	verify := func(body string, want int32) {
		t.Helper()
		page.Store(body)
		before := requests.Load()
		verifyDueWebmentions(server.Client())
		if got := requests.Load() - before; got != want {
			t.Fatalf("source fetched %d times, want %d", got, want)
		}
	}
	check := func(articleID, id, text string, hidden, pending bool) string {
		t.Helper()
		var rows []model.Webmention
		if err := db.Where("article_id=?", articleID).Find(&rows).Error; err != nil || len(rows) != 1 {
			t.Fatalf("article %s: %+v %v", articleID, rows, err)
		}
		row := rows[0]
		if (id != "" && row.ID != id) || row.Source != server.URL+"/response" || row.Status != model.WebmentionVerified || row.Content != text ||
			row.IsSpam != hidden || row.NeedsCheck != pending || row.Attempts != 0 || row.LocalFailureSince != nil {
			t.Fatalf("want id=%q text=%q hidden=%v pending=%v, got %+v", id, text, hidden, pending, row)
		}
		var article model.Article
		if err := db.Take(&article, "id=?", articleID).Error; err != nil {
			t.Fatal(err)
		}
		stored := article.CommentNum
		_, err := discussionPage(db, &article, 1, 20, nil)
		shown := article.Comments
		if err != nil || stored != uint(len(shown)) || (hidden && len(shown) != 0) ||
			(!hidden && (len(shown) != 1 || shown[0].WebmentionReply == nil || shown[0].ID != row.ID || shown[0].Content != text)) {
			t.Fatalf("article %s count %d responses %+v: %v", articleID, stored, shown, err)
		}
		return row.ID
	}
	notify(oldURL)
	verify(replyEntryHTML(oldURL, "first"), 1)
	id := check(original.ID, "", "first", false, false)
	if err := moderateWebmentionByID(id, "hide", nil); err != nil {
		t.Fatal(err)
	}
	notify(oldURL)
	if err := db.Model(&original).Updates(map[string]any{"slug": "renamed", "visibility": model.VisibilityPrivate}).Error; err != nil {
		t.Fatal(err)
	}
	replacement := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	verify("", 0)
	check(original.ID, id, "first", true, true)
	notify(oldURL)
	verify(replyEntryHTML(oldURL, "second"), 1)
	other := check(replacement.ID, "", "second", false, false)
	check(original.ID, id, "first", true, true)
	if err := db.Model(&original).Update("visibility", model.VisibilityPublic).Error; err != nil {
		t.Fatal(err)
	}
	verify(replyEntryHTML(newURL, "edited"), 1)
	check(original.ID, id, "edited", true, false)
	check(replacement.ID, other, "second", false, false)
	notify(oldURL)
	verify("", 1)
	var remaining int64
	if err := db.Model(&model.Webmention{}).Where("article_id=?", replacement.ID).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("gone source left %d responses: %v", remaining, err)
	}
	check(original.ID, id, "edited", true, false)
	notify(newURL)
	verify(replyEntryHTML(newURL, "restored"), 1)
	check(original.ID, id, "restored", true, false)
	if err := moderateWebmentionByID(id, "show", nil); err != nil {
		t.Fatal(err)
	}
	check(original.ID, id, "restored", false, false)
	if err := deleteWebmentionByID(id, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&original, "id=?", original.ID).Error; err != nil || original.CommentNum != 0 {
		t.Fatalf("deleted Webmention still counted: %d %v", original.CommentNum, err)
	}
}

func TestPostgresArticleBacklinkIdentity(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	dot := createWebmentionArticle(t, db, "story.", model.VisibilityPublic, false)
	if err := db.Create(&model.RedirectRule{SourcePath: "/old", ArticleID: &a.ID}).Error; err != nil {
		t.Fatal(err)
	}
	const story = "https://example.test/story"
	const encoded = "https://example.test/%73tory"
	const old = "https://example.test/old"
	pages := map[string]string{"/encoded": replyEntryHTML(encoded, "encoded"), "/canonical": replyEntryHTML(encoded, "canonical"), "/text": encoded, "/tooShort": story + "..", "/dot": story + "..", "/pending": replyEntryHTML(story, "pending"), "/reverse": replyEntryHTML(story, "reverse"), "/taken": replyEntryHTML(old, "taken")}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := pages[r.URL.Path]
		kind := "text/plain"
		if strings.Contains(page, "<") {
			kind = "text/html"
		}
		w.Header().Set("Content-Type", kind)
		io.WriteString(w, page)
	}))
	defer server.Close()
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	for path, targets := range map[string][]string{"/encoded": {encoded}, "/canonical": {story}, "/text": {encoded}, "/tooShort": {story}, "/dot": {story + "."}, "/pending": {story, old}, "/reverse": {old, story}, "/taken": {old}} {
		for _, target := range targets {
			if code, body := postWebmention(t, app, server.URL+path, target); code != 202 {
				t.Fatal(code, body)
			}
		}
	}
	createWebmentionArticle(t, db, "old", model.VisibilityPublic, false)
	verifyDueWebmentions(server.Client())
	for path := range pages {
		var rows []model.Webmention
		if err := db.Where("source=?", server.URL+path).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if path == "/taken" || path == "/tooShort" {
			if len(rows) != 0 {
				t.Error(path, rows)
			}
			continue
		}
		want := a.ID
		if path == "/dot" {
			want = dot.ID
		}
		if len(rows) != 1 || rows[0].ArticleID != want || rows[0].Status != model.WebmentionVerified || rows[0].NeedsCheck || strings.Contains(pages[path], "<") && (rows[0].Content != path[1:] || rows[0].Type != "reply") {
			t.Errorf("%s %+v", path, rows)
		}
	}
}
func TestPostgresEncodedArticleSourceAndEntry(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	const story = "https://example.test/story"
	const encoded = "https://example.test/%73tory"
	if code, _ := postWebmention(t, app, encoded, story); code != 400 {
		t.Errorf("encoded self reference got %d", code)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<article class="h-entry"><p class="e-content">unrelated</p></article><article class="h-entry"><p class="e-content"><a href="https://example.test/%73tory">selected</a></p></article>`)
	}))
	defer server.Close()
	if code, body := postWebmention(t, app, server.URL+"/entries", story); code != 202 {
		t.Fatal(code, body)
	}
	var row model.Webmention
	if err := db.Take(&row, "source=?", server.URL+"/entries").Error; err != nil {
		t.Fatal(err)
	}
	if err := verifyWebmention(server.Client(), &row); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&row, "id=?", row.ID).Error; err != nil || row.Content != "selected" || row.Status != model.WebmentionVerified {
		t.Error(row.Content, row.Status, err)
	}
}

func TestPostgresParenthesizedArticleBacklink(t *testing.T) {
	db := newWebmentionTestSite(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "(https://example.test/story(2)).")
	}))
	defer server.Close()
	for _, slug := range []string{"story", "story(2)"} {
		a := createWebmentionArticle(t, db, slug, model.VisibilityPublic, false)
		row := queueWebmention(t, db, a, server.URL)
		if err := verifyWebmention(server.Client(), &row); err != nil {
			t.Fatal(err)
		}
		list, err := loadArticleWebmentions(db, a.ID)
		if err != nil || (list.Count() == 1) != (slug == "story(2)") {
			t.Error(slug, list.Count(), err)
		}
	}
}
func TestPostgresIndependentWebmentionWindows(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	var rows []model.Webmention
	for i := range 506 {
		kind := "like"
		if i >= 501 {
			kind = "reply"
		}
		source := "https://reader.example/" + strconv.Itoa(i)
		row := model.Webmention{ArticleID: a.ID, Source: source, URL: source, AuthorName: "Reader", Target: "https://example.test/story", Status: model.WebmentionVerified, CreatedAt: time.Unix(1700000000+int64(i), 0), Type: kind, Content: "Latest reply", IsSpam: i == 502, HeldWhileClosed: i == 503}
		if i == 504 {
			row.Status = model.WebmentionPending
		}
		if i == 505 {
			row.Type = "bookmark"
		}
		rows = append(rows, row)
	}
	if err := db.CreateInBatches(&rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	got, err := loadArticleWebmentions(db, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count() != 502 || got.LikeCount != 501 || got.ResponseCount != 0 || got.BookmarkCount != 1 {
		t.Errorf("total %d likes %d replies %d bookmarks %d", got.Count(), got.LikeCount, got.ResponseCount, got.BookmarkCount)
	}
	if len(got.Likes) != 500 || got.Likes[0].ID != rows[1].ID || got.Likes[499].ID != rows[500].ID {
		t.Errorf("expected the 500 most recent likes, got %d likes", len(got.Likes))
	}
	if len(got.Responses) != 0 || len(got.Bookmarks) != 1 || got.Bookmarks[0].ID != rows[505].ID {
		t.Errorf("unexpected visible replies or bookmarks: %v %v", got.Responses, got.Bookmarks)
	}
	t.Chdir("..")
	engine, translations := globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() { globalDynamicEngine.engine, translator.Trans = engine, translations })
	solitudes.System.Config().Admin.Theme = "default"
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			solitudes.System.Config().Site.Theme = theme
			if err := LoadTemplates(); err != nil {
				t.Fatal(err)
			}
			app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
			app.Use(trans)
			app.Get("/:slug", article)
			resp, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/story", nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			doc, err := goquery.NewDocumentFromReader(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("article status %d: %v", resp.StatusCode, err)
			}
			// The action bar counts every verified like, even when the face list is capped.
			total := doc.Find("#article-like [data-testid=article-like-count]")
			if total.Length() != 1 || total.Text() != "501" {
				t.Errorf("expected one like total of 501, got %d counters showing %q", total.Length(), total.Text())
			}
			if n := doc.Find("[data-testid=webmention-likes] li").Length(); n != 500 {
				t.Errorf("visible likes = %d, want 500", n)
			}
			if n := doc.Find("[data-testid=webmention-bookmarks] li").Length(); n != 1 {
				t.Errorf("visible bookmarks = %d, want 1", n)
			}
			reply := doc.Find("#comment-list [data-testid=comment-entry].webmention")
			if reply.Length() != 1 || reply.AttrOr("id", "") != "comment-"+rows[501].ID || reply.Find("[data-testid=webmention-author]").AttrOr("id", "") != "webmention-"+rows[501].ID || reply.Find(".p-content").Text() != "Latest reply" {
				t.Errorf("expected one visible reply, got %d with first ID %q and text %q", reply.Length(), reply.AttrOr("id", ""), reply.Find(".p-content").Text())
			}
		})
	}
}
