//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// A verified response goes when its source is gone (404, 410), as the
// specification has it, and stays when the source turns the check away
// for a while (401, 403 from a firewall, 408, 429): removed at the first
// such answer, responses went whenever a site's firewall refused once.
func TestPostgresVerifiedResponsesGoOnlyWhenTheirSourceIsGone(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	source := &webmentionSource{pages: map[string]string{}, status: map[string]int{}}
	server := httptest.NewServer(source)
	t.Cleanup(server.Close)
	for status, stays := range map[int]bool{200: true, 401: true, 403: true, 408: true, 429: true, 404: false, 410: false} {
		path := fmt.Sprintf("/%d", status)
		source.status[path] = status
		if status == 200 {
			delete(source.status, path) // Explicit status responses omit the fixture body.
			source.pages[path] = strings.Repeat("a", 1<<20) + " https://example.test/story"
		}
		mention := model.Webmention{ArticleID: article.ID, Source: server.URL + path, Target: "https://example.test/story", Status: model.WebmentionVerified,
			Type: "reply", Content: "A verified reply", NeedsCheck: true, NextCheckAt: time.Now()}
		if err := db.Create(&mention).Error; err != nil {
			t.Fatal(err)
		}
		if err := verifyWebmention(server.Client(), &mention); err != nil {
			t.Fatalf("source answering %d: %v", status, err)
		}
		var left int64
		if err := db.Model(&model.Webmention{}).Where("id = ?", mention.ID).Count(&left).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if (left == 1) != stays {
			t.Errorf("source answering %d: kept %v, want %v", status, left == 1, stays)
		}
	}
}

// A target that could not be looked up puts the check off: taken for a
// target that no longer accepts responses, a database hiccup deleted
// verified responses.
func TestPostgresAFailedTargetLookupKeepsTheResponse(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	source := &webmentionSource{pages: map[string]string{"/r": replyEntryHTML("https://example.test/story", "Still here.")}, status: map[string]int{}}
	server := httptest.NewServer(source)
	t.Cleanup(server.Close)
	mention := model.Webmention{ArticleID: article.ID, Source: server.URL + "/r", Target: "https://example.test/story", Status: model.WebmentionVerified,
		Type: "reply", Content: "Still here.", NeedsCheck: true, NextCheckAt: time.Now()}
	if err := db.Create(&mention).Error; err != nil {
		t.Fatal(err)
	}
	failReads(t, db, "articles")
	if err := verifyWebmention(server.Client(), &mention); err != nil {
		t.Fatal(err)
	}
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil {
		t.Fatalf("the response is gone: %v", err)
	}
	if !stored.NeedsCheck || stored.LocalFailureSince == nil || stored.Attempts != 0 {
		t.Fatalf("after the failed lookup: %+v", stored)
	}
}

// Switched off, Webmention checks nothing either, like its sending queue:
// the checks went on, and responses were verified and shown.
func TestPostgresWebmentionChecksWaitWhileWebmentionIsOff(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	source := &webmentionSource{pages: map[string]string{"/r": replyEntryHTML("https://example.test/story", "A reply.")}, status: map[string]int{}}
	server := httptest.NewServer(source)
	t.Cleanup(server.Close)
	mention := queueWebmention(t, db, article, server.URL+"/r")
	solitudes.System.Config().Federation.WebmentionDisabled = true
	t.Cleanup(func() { solitudes.System.Config().Federation.WebmentionDisabled = false })
	verifyDueWebmentions(server.Client())
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.Status != model.WebmentionPending || !stored.NeedsCheck {
		t.Fatalf("checked while Webmention is off: %+v", stored)
	}
}

func TestPostgresWebmentionIncompleteResponse(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	for _, status := range []int{404, 410, 200, 206, 503} {
		for _, broken := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/broken=%t", status, broken), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if broken {
						w.Header().Set("Content-Length", "800")
					}
					w.WriteHeader(status)
					if broken {
						fmt.Fprint(w, "partial")
					} else {
						fmt.Fprint(w, strings.Repeat("x", 1<<20+1))
					}
				}))
				defer server.Close()
				m := model.Webmention{ArticleID: a.ID, Source: server.URL + "/reply", Target: "https://example.test/story", Status: model.WebmentionVerified, Type: "reply", Content: "visible reply", NeedsCheck: true, NextCheckAt: time.Now()}
				if err := db.Create(&m).Error; err != nil {
					t.Fatal(err)
				}
				if err := verifyWebmention(server.Client(), &m); err != nil {
					t.Fatal(err)
				}
				var n int64
				if err := db.Model(&model.Webmention{}).Where("id=?", m.ID).Count(&n).Error; err != nil {
					t.Fatal(err)
				}
				page, err := loadArticleWebmentions(db, a.ID)
				if err != nil {
					t.Fatal(err)
				}
				shown := false
				for _, reply := range page.Responses {
					shown = shown || reply.ID == m.ID
				}
				want := status != 404 && status != 410
				if (n == 1) != want || shown != want {
					t.Error(n, shown, want)
				}
			})
		}
	}
}
