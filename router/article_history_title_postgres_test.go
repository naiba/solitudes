//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func TestPostgresPublishSnapshotsTitleWithContent(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	// A save queues its Webmentions with it (see articleChangeWork): their
	// tables are part of saving.
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.SentWebmention{}, &model.OutgoingWebmention{}); err != nil {
		t.Fatal(err)
	}
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	solitudes.System = (&solitudes.SysVariable{DB: db, Search: index}).WithConfig(&model.Config{})
	owner := model.Account{Email: "revision-editor@example.test", Role: model.RoleEditor}
	admin := model.Account{Email: "revision-admin@example.test", Role: model.RoleAdmin}
	reader := model.Account{Email: "revision-reader@example.test", Role: model.RoleUser}
	other := model.Account{Email: "other-editor@example.test", Role: model.RoleEditor}
	for _, account := range []*model.Account{&owner, &admin, &reader, &other} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	a := model.Article{AuthorID: &owner.ID, UpdatedByID: &owner.ID, Title: `初稿 <标题> & "引号"`, Slug: "versioned-title", Content: "Original body", Version: 1, TemplateID: solitudes.ArticleTemplateID}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	viewer := &owner
	app := newTestRouter()
	app.Post("/account/publish", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, viewer)
		return publishHandler(writer, httpRequest)
	})
	save := func(title, body, slug, newVersion string) int {
		t.Helper()
		form := url.Values{"id": {a.ID}, "title": {title}, "content": {body}, "slug": {slug}, "object_type": {model.ObjectArticle}, "visibility": {"public"}, "template": {"1"}, "new_version": {newVersion}}
		form.Set("author_id", reader.ID)
		form.Set("updated_by_id", reader.ID)
		req := httptest.NewRequest(http.MethodPost, "/account/publish", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := save("Second title", a.Content, a.Slug, "1"); status != 200 {
		t.Fatalf("title-only revision: %d", status)
	}
	viewer = &admin
	if status := save("Third title", "Third body", a.Slug, "1"); status != 200 {
		t.Fatalf("administrator revision: %d", status)
	}
	if status := save("Corrected third title", "Corrected body", a.Slug, "0"); status != 200 {
		t.Fatalf("in-place edit: %d", status)
	}
	for _, unauthorized := range []*model.Account{nil, &reader, &other} {
		viewer = unauthorized
		if status := save("Forbidden title", "Forbidden body", a.Slug, "1"); status != 403 {
			t.Fatalf("unauthorized revision: %d", status)
		}
	}
	// A failed article write must roll back its historical title and body too.
	occupied := model.Article{Title: "Occupied", Slug: "occupied", TemplateID: solitudes.ArticleTemplateID}
	if err := db.Create(&occupied).Error; err != nil {
		t.Fatal(err)
	}
	viewer = &owner
	if status := save("Failed title", "Failed body", occupied.Slug, "1"); status != 500 {
		t.Fatalf("duplicate slug unexpectedly saved: %d", status)
	}
	var history []model.ArticleHistory
	if err := db.Where("article_id = ?", a.ID).Order("version").Find(&history).Error; err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Version != 1 || history[1].Version != 2 ||
		history[0].Title != a.Title || history[1].Title != "Second title" || history[0].Content != a.Content || history[1].Content != a.Content ||
		history[0].EditorID == nil || *history[0].EditorID != owner.ID || history[1].EditorID == nil || *history[1].EditorID != admin.ID {
		t.Fatalf("revision snapshots are inconsistent: %+v", history)
	}
	if history[1].UpdatedByID == nil || *history[1].UpdatedByID != owner.ID || history[1].UpdatedAt.IsZero() {
		t.Fatal("snapshot lost the editor of the previous revision")
	}
	var current model.Article
	if err := db.Take(&current, "id = ?", a.ID).Error; err != nil {
		t.Fatal(err)
	}
	if current.Version != 3 || current.Title != "Corrected third title" || current.Content != "Corrected body" || *current.AuthorID != owner.ID {
		t.Fatalf("unexpected current article: %+v", current)
	}
	if current.UpdatedByID == nil || *current.UpdatedByID != admin.ID || !current.UpdatedAt.After(history[1].UpdatedAt) {
		t.Fatal("creator and latest editor were not kept separate")
	}
	viewer = &owner
	if status := save(current.Title, "Owner minor edit", a.Slug, "0"); status != 200 {
		t.Fatalf("owner minor edit: %d", status)
	}
	if err := db.Take(&current, "id = ?", a.ID).Error; err != nil {
		t.Fatal(err)
	}
	if current.Version != 3 || current.UpdatedByID == nil || *current.UpdatedByID != owner.ID || *current.AuthorID != owner.ID {
		t.Fatal("minor edit did not update the editor independently")
	}
}

func TestPostgresRevisionTitlesAcrossThemes(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}); err != nil {
		t.Fatal(err)
	}
	a := model.Article{Title: "20000229123456", Slug: "history-titles", Content: "Current body", TemplateID: solitudes.ArticleTemplateID, Version: 3}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	earlierEdit := a.CreatedAt.Add(-24 * time.Hour).UTC().Truncate(time.Second)
	historicalTitle := `旧标题 <img src=x onerror=alert(1)> & "引号"`
	for _, row := range []model.ArticleHistory{
		{ArticleID: a.ID, Version: 1, Title: "First title", Content: "Original body"},
		{ArticleID: a.ID, Version: 2, Title: historicalTitle, Content: "Previous body", CreatedAt: earlierEdit.Add(-time.Hour), UpdatedAt: earlierEdit},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("..")
	previous, engine, translations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previous, engine, translations
	})
	for _, theme := range []string{"cactus", "folio", "indie"} {
		cfg := &model.Config{}
		cfg.Site.Theme, cfg.Admin.Theme = theme, "default"
		solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(cfg)
		if err := LoadTemplates(); err != nil {
			t.Fatal(err)
		}
		app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
		app.Use(trans)
		app.Get("/:slug/:version?", article)
		for _, template := range []byte{solitudes.ArticleTemplateID, solitudes.PageTemplateID} {
			if err := db.Model(&a).Update("template_id", template).Error; err != nil {
				t.Fatal(err)
			}
			for _, language := range []string{"zh-CN", "en"} {
				for _, version := range []struct{ path, title, suffix string }{
					{"/v1", "First title", " v1"}, {"/v2", historicalTitle, " v2"}, {"", a.Title, ""},
				} {
					req := httptest.NewRequest(http.MethodGet, "/"+a.Slug+version.path, nil)
					req.Header.Set("Accept-Language", language)
					resp, err := testRequest(app, req)
					if err != nil {
						t.Fatal(err)
					}
					doc, err := goquery.NewDocumentFromReader(resp.Body)
					resp.Body.Close()
					if err != nil || resp.StatusCode != 200 {
						t.Fatalf("%s %s: status=%d, %v", theme, version.path, resp.StatusCode, err)
					}
					wantTitle := version.title + version.suffix
					if !strings.HasPrefix(doc.Find("title").Text(), wantTitle) {
						t.Fatalf("%s document title: %s", theme, doc.Find("title").Text())
					}
					for _, selector := range []string{`meta[property="og:title"]`, `meta[name="twitter:title"]`} {
						if value, _ := doc.Find(selector).Attr("content"); !strings.HasPrefix(value, wantTitle) {
							t.Fatalf("%s metadata title: %s", selector, value)
						}
					}
					if template == solitudes.ArticleTemplateID {
						modified := doc.Find(`meta[property="article:modified_time"]`)
						if version.path == "/v1" && modified.Length() != 0 {
							t.Fatalf("%s emitted a modification date for an undated revision", theme)
						}
						if version.path == "/v2" && modified.AttrOr("content", "") != earlierEdit.Format(time.RFC3339) {
							t.Fatalf("%s wrong modification date: %q", theme, modified.AttrOr("content", ""))
						}
						heading := doc.Find(`[data-testid="site-article"] h1`).First()
						if strings.TrimSpace(heading.Text()) != version.title || heading.Find("img,script").Length() != 0 {
							t.Fatalf("%s heading title missing or unescaped: %s", theme, heading.Text())
						}
					} else if label, _ := doc.Find(`[data-testid="site-page"]`).Attr("aria-label"); label != version.title {
						t.Fatalf("%s standalone page title: %s", theme, label)
					}
				}
			}
		}
	}
}

func TestPostgresNoteTitleFollowsPublicationAndRevision(t *testing.T) {
	site, save := editorSite(t)
	site.pages.Get("/", index)
	site.pages.Get("/readers", readerCircle)
	site.pages.Get("/search", search)
	site.pages.Get("/:slug/:version?", article)
	open := func(path string) *goquery.Document {
		t.Helper()
		status, page, _ := site.page(t, http.MethodGet, "/"+path, "", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
		if err != nil || status != 200 {
			t.Fatalf("open %q: status=%d, %v", path, status, err)
		}
		return doc
	}
	heading := func(path string) string {
		t.Helper()
		return strings.TrimSpace(open(path).Find(`[data-testid="site-article"] h1`).First().Text())
	}
	publish := func(a model.Article, tags, revision string) model.Article {
		t.Helper()
		a.ObjectType = "Note"
		form := articleForm(a, model.VisibilityPublic, tags)
		form.Set("new_version", revision)
		form.Set("generated_note_title", "true")
		if status := save(form); status != 200 {
			t.Fatalf("publish %q: %d", a.Content, status)
		}
		var saved model.Article
		if err := site.db.Take(&saved, "content = ?", a.Content).Error; err != nil {
			t.Fatal(err)
		}
		return saved
	}
	for _, a := range []model.Article{
		{Slug: "200002291234", Title: "200002291234", Content: "Explicit matching title and URL"},
		{Slug: "20000229123456", Content: "Custom URL without a title"},
		{Slug: "journal", Title: "20000229123456", Content: "Explicit numeric title"},
	} {
		saved := publish(a, "Note", "0")
		if got := heading(saved.Slug); got != saved.Title || got == "" {
			t.Errorf("author's numeric title %q displayed as %q", saved.Title, got)
		}
	}
	note := publish(model.Article{Content: "Automatically titled note"}, "Note", "0")
	date := heading(note.Slug)
	if note.Title != note.Slug || len(note.Title) != 14 || date == note.Title || !strings.Contains(date, note.Title[8:10]+":"+note.Title[10:12]) {
		t.Fatalf("untitled note %q displayed as %q", note.Title, date)
	}
	if err := site.db.Create(&model.Comment{ArticleID: &note.ID, Version: note.Version, Content: "A note reply", AccountID: &site.author.ID}).Error; err != nil {
		t.Fatal(err)
	}
	for _, list := range []struct {
		path, selector string
		count          int
	}{
		{"", `[data-testid="home-recent-comment"]`, 1},
		{"readers", `[data-testid="reader-circle-activity-link"]`, 2},
		{"@ada", `[data-testid="public-profile-article"], [data-testid="public-profile-comment-article"]`, 2},
		{"search?w=automatically", ".search-result-title", 1},
	} {
		text := open(list.path).Find(list.selector).Text()
		if strings.Count(text, date) != list.count || strings.Contains(text, note.Title) {
			t.Errorf("/%s: expected %d occurrences of %q in %q", list.path, list.count, date, text)
		}
	}
	note.Slug = "renamed-note"
	note = publish(note, "Note", "0")
	if got := heading(note.Slug); got != date {
		t.Errorf("changing the URL changed the date to %q", got)
	}
	note.Title = "200101010000"
	note = publish(note, "Note", "1")
	if got := heading(note.Slug); got != note.Title {
		t.Errorf("edited title displayed as %q", got)
	}
	if got := heading(note.Slug + "/v1"); got != date {
		t.Errorf("archived automatic title displayed as %q, want %q", got, date)
	}
}

func TestPostgresNoteTitleAfterTagChanges(t *testing.T) {
	for _, edit := range []string{"publish", "delete", "merge"} {
		t.Run(edit, func(t *testing.T) {
			site, save := editorSite(t)
			note := model.Article{ObjectType: "Note", Content: "Note retaining its timestamp"}
			if status := save(articleForm(note, model.VisibilityPublic, "Note,Diary")); status != 200 {
				t.Fatalf("publish: %d", status)
			}
			if err := site.db.Take(&note, "content = ?", note.Content).Error; err != nil || !note.GeneratedNoteTitle {
				t.Fatalf("expected an automatic title: %v", err)
			}
			switch edit {
			case "publish":
				if status := save(articleForm(note, model.VisibilityPublic, "Diary")); status != 200 {
					t.Fatalf("remove tag in editor: %d", status)
				}
			case "delete":
				if err := retag("Note", ""); err != nil {
					t.Fatal(err)
				}
			case "merge":
				if err := retag("Note", "Diary"); err != nil {
					t.Fatal(err)
				}
			}
			var article model.Article
			if err := site.db.Take(&article, "id = ?", note.ID).Error; err != nil || article.RawTags != "Diary" || !article.GeneratedNoteTitle || article.ObjectType != "Note" || article.Title != note.Title {
				t.Fatalf("after removing Note: tags=%q generated=%v title=%q err=%v", article.RawTags, article.GeneratedNoteTitle, article.Title, err)
			}
		})
	}
}
