//go:build postgres_test

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

func TestPostgresHistoryInheritsLatestAudienceAndHistoricalFragments(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.Article{}, &model.ArticleHistory{}, &model.Comment{}, &model.Webmention{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	owner := model.Account{Email: "history-owner@example.test", Role: model.RoleUser, EmailVerifiedAt: &now}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	unverifiedOwner := owner
	unverifiedOwner.EmailVerifiedAt = nil
	readers := []struct {
		name    string
		account *model.Account
		allowed [4]bool // public, members, editors, private (independent of implementation)
	}{
		{"guest", nil, [4]bool{true, false, false, false}},
		{"unverified", &model.Account{Role: model.RoleUser}, [4]bool{true, false, false, false}},
		{"member", &model.Account{Role: model.RoleUser, EmailVerifiedAt: &now}, [4]bool{true, true, false, false}},
		{"editor", &model.Account{Role: model.RoleEditor, EmailVerifiedAt: &now}, [4]bool{true, true, true, false}},
		{"demoted-author", &owner, [4]bool{true, true, false, true}},
		{"unverified-author", &unverifiedOwner, [4]bool{true, false, false, true}},
		{"admin", &model.Account{Role: model.RoleAdmin}, [4]bool{true, true, true, true}},
		{"disabled-admin", &model.Account{Role: model.RoleAdmin, DisabledAt: &now}, [4]bool{true, false, false, false}},
	}
	// The current public revision loads each reader's reactions by account UUID.
	// Keep both author variants tied to the same persisted owner.
	for _, reader := range readers {
		if reader.account == nil || reader.account.ID != "" {
			continue
		}
		reader.account.Email = "history-" + reader.name + "@example.test"
		if err := db.Create(reader.account).Error; err != nil {
			t.Fatal(err)
		}
	}
	a := model.Article{AuthorID: &owner.ID, Title: "Revision access", Slug: "revision-access", Version: 2,
		TemplateID: solitudes.ArticleTemplateID,
		Content:    "current-body-token\n\n```access:private\npreviously-open-token\n```\n\nhistorically-private-token"}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	history := model.ArticleHistory{ArticleID: a.ID, Version: 1, Title: "Original revision title", Content: "## Historical public heading\n\npreviously-open-token\n\n" +
		"```access:members\n## Historical member heading\n\nmember-history-token\n```\n\n" +
		"```access:editors\n## Historical editor heading\n\neditor-history-token\n```\n\n" +
		"```access:private\n## Historical private heading\n\nhistorically-private-token\n![secret](https://private-history.example/image.png)\n```\n\n" +
		"````access:members\n```access:private\nnested-history-token\n```\n````"}
	if err := db.Create(&history).Error; err != nil {
		t.Fatal(err)
	}
	t.Chdir("..")
	previous, engine, translations := solitudes.System, globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() {
		solitudes.System, globalDynamicEngine.engine, translator.Trans = previous, engine, translations
	})
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			conf := &model.Config{}
			conf.Site.Theme, conf.Admin.Theme = theme, "default"
			conf.Site.Domain = "example.test"
			solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(conf)
			if err := LoadTemplates(); err != nil {
				t.Fatal(err)
			}
			var viewer *model.Account
			app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
			app.Use(trans)
			app.Use(func(writer http.ResponseWriter, httpRequest *http.Request) error {
				requestValue(httpRequest, solitudes.CtxAccount, viewer)
				return nil
			})
			app.Get("/:slug/compare/:versions?", articleCompare)
			app.Get("/:slug/:version?", article)
			language := "en"
			request := func(t *testing.T, suffix string, status int) (string, http.Header) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "/"+a.Slug+suffix, nil)
				req.Header.Set("Accept-Language", language)
				resp, err := testRequest(app, req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != status {
					t.Fatalf("%s: status %d, want %d: %s", suffix, resp.StatusCode, status, body)
				}
				return string(body), resp.Header
			}
			for _, templateID := range []byte{solitudes.ArticleTemplateID, solitudes.PageTemplateID} {
				// Change only the latest row: history must immediately follow both
				// tightening and reopening its audience, without rewriting revisions.
				for vi, visibility := range []model.ArticleVisibility{model.VisibilityPublic, model.VisibilityMembers, model.VisibilityEditors, model.VisibilityPrivate, model.VisibilityPublic} {
					if err := db.Model(&a).Updates(map[string]interface{}{"visibility": visibility, "template_id": templateID}).Error; err != nil {
						t.Fatal(err)
					}
					for _, reader := range readers {
						t.Run(string(visibility)+"/"+reader.name, func(t *testing.T) {
							viewer = reader.account
							canRead := reader.allowed[vi%4]
							if !canRead {
								for _, suffix := range []string{"", "/v1", "/v2", "/v999", "/compare/v1...v2"} {
									body, headers := request(t, suffix, http.StatusNotFound)
									for _, token := range []string{a.Title, history.Title, "current-body-token", "previously-open-token", "historically-private-token"} {
										if strings.Contains(body, token) {
											t.Fatalf("unauthorized response leaked %q", token)
										}
									}
									if headers.Get("Location") != "" || !strings.Contains(headers.Get("Cache-Control"), "no-store") {
										t.Fatal("unauthorized response redirected or was cacheable")
									}
								}
								return
							}
							body, headers := request(t, "/v1", http.StatusOK)
							compared, compareHeaders := request(t, "/compare/v1...v2", http.StatusOK)
							for token, visible := range map[string]bool{"member-history-token": reader.allowed[1], "editor-history-token": reader.allowed[2], "nested-history-token": reader.allowed[1] && reader.allowed[3], "private-history.example": reader.allowed[3]} {
								if strings.Contains(compared, token) != visible {
									t.Fatalf("comparison leaked or omitted fragment %q", token)
								}
							}
							if !strings.Contains(compareHeaders.Get("Cache-Control"), "no-store") || !strings.Contains(compareHeaders.Get("X-Robots-Tag"), "noindex") {
								t.Fatal("comparison is cacheable or indexable")
							}
							for token, visible := range map[string]bool{
								history.Title:           true,
								"previously-open-token": true, "current-body-token": false,
								"member-history-token": reader.allowed[1], "Historical member heading": reader.allowed[1],
								"editor-history-token": reader.allowed[2], "Historical editor heading": reader.allowed[2],
								"historically-private-token": reader.allowed[3], "Historical private heading": reader.allowed[3],
								"private-history.example": reader.allowed[3], "nested-history-token": reader.allowed[1] && reader.allowed[3],
							} {
								if strings.Contains(body, token) != visible {
									t.Fatalf("historical fragment %q visibility: want %v", token, visible)
								}
							}
							if !strings.Contains(body, "noindex") {
								t.Fatal("historical page is indexable")
							}
							if visibility != model.VisibilityPublic && !strings.Contains(headers.Get("Cache-Control"), "no-store") {
								t.Fatal("restricted history is cacheable")
							}
							current, _ := request(t, "", http.StatusOK)
							for page, html := range map[string]string{"current": current, "history": body, "comparison": compared} {
								doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
								if err != nil {
									t.Fatal(err)
								}
								canonical := doc.Find(`link[rel="canonical"]`)
								if visibility == model.VisibilityPublic {
									if href, _ := canonical.Attr("href"); canonical.Length() != 1 || href != "https://example.test/"+a.Slug {
										t.Fatalf("%s: public canonical must point to the main article, got %q", page, href)
									}
								} else if canonical.Length() != 0 {
									t.Fatalf("%s: non-public article must not output a canonical link", page)
								}
							}
							if !strings.Contains(current, a.Title) || strings.Contains(current, history.Title) {
								t.Fatal("current article did not retain its own title")
							}
							if strings.Contains(current, "previously-open-token") != reader.allowed[3] || !strings.Contains(current, "historically-private-token") {
								t.Fatal("latest fragments incorrectly inherited historical policy")
							}
							if templateID == solitudes.ArticleTemplateID && !strings.Contains(current, `href="/revision-access/v1"`) {
								t.Fatal("authorized reader missing history link")
							}
							_, headers = request(t, "/v2", http.StatusMovedPermanently)
							if headers.Get("Location") != "/"+a.Slug {
								t.Fatal("incorrect latest version redirect")
							}
							for _, suffix := range []string{"/v999", "/v0", "/v", "/x1", "/v-1", "/vnope", "/v18446744073709551616"} {
								request(t, suffix, http.StatusNotFound)
							}
						})
					}
				}
			}
			// The public history entry must not claim author/admin-only access
			// in any theme or supported language.
			viewer = nil
			if err := db.Model(&a).Updates(map[string]interface{}{"visibility": model.VisibilityPublic, "template_id": solitudes.ArticleTemplateID}).Error; err != nil {
				t.Fatal(err)
			}
			for _, locale := range []struct{ language, label string }{{"en", "Revision history"}, {"zh", "历史版本"}} {
				t.Run("history-label/"+locale.language, func(t *testing.T) {
					language = locale.language
					body, _ := request(t, "", http.StatusOK)
					doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					history := doc.Find("[data-testid=article-history]")
					link := history.Find(`nav a[href="/revision-access/v1"]`)
					if history.Find("#article-history-title").Text() != locale.label || link.Text() != "v1" || link.ParentsFiltered("details").Length() != 0 {
						t.Fatalf("missing visible %s history entry", locale.language)
					}
					for _, obsolete := range []string{"仅作者和管理员可见", "author and administrators only"} {
						if strings.Contains(body, obsolete) {
							t.Fatalf("obsolete history restriction rendered: %s", obsolete)
						}
					}
				})
			}
		})
	}
	var stored model.ArticleHistory
	if err := db.First(&stored, "article_id = ? AND version = ?", a.ID, 1).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Content != history.Content || stored.Title != history.Title {
		t.Fatal("reading or changing latest visibility mutated historical source")
	}
}
