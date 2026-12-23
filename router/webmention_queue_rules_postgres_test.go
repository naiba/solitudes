//go:build postgres_test

package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// A notification queued again while it is being sent is sent again: the
// send that started before wrote "sent" over the new request, and the
// second notice (for a later edit) was lost.
func TestPostgresAnOutgoingWebmentionQueuedAgainDuringItsSendIsKept(t *testing.T) {
	for _, status := range []int{http.StatusAccepted, http.StatusServiceUnavailable, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) { checkRequeuedWebmention(t, status) })
	}
}

func checkRequeuedWebmention(t *testing.T, firstStatus int) {
	site := newFediverseTestSite(t)
	source := "https://example.test/hello-fediverse"
	var target string
	var posts atomic.Int32
	posted := make(chan error, 1)
	before := time.Now().Add(-time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// The author saves the article again meanwhile.
			if r.URL.Path != "/endpoint" || r.PostFormValue("source") != source || r.PostFormValue("target") != target {
				t.Errorf("unexpected notification %s %v", r.URL.Path, r.PostForm)
			}
			if posts.Add(1) == 1 {
				posted <- queueOutgoingWebmentions(source, nil, nil, map[string]bool{target: true})
				w.WriteHeader(firstStatus)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><head><link rel=\"webmention\" href=\"/endpoint\"></head><body>post</body></html>")
	}))
	t.Cleanup(server.Close)
	target = server.URL + "/post"
	if err := site.db.Create(&model.OutgoingWebmention{UpdatedAt: before, Source: source, Target: target, Status: model.OutgoingWebmentionPending, NextAttemptAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	sendDueWebmentions(newFediverseClient())
	var row model.OutgoingWebmention
	if err := site.db.Take(&row, "source = ? AND target = ?", source, target).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	if posts.Load() != 1 || len(posted) != 1 {
		t.Fatalf("POST count %d", posts.Load())
	}
	if err := <-posted; err != nil || !row.UpdatedAt.After(before) {
		t.Fatalf("requeue %v %v", row.UpdatedAt, err)
	}
	if row.Status != model.OutgoingWebmentionPending || row.Attempts != 0 || row.Error != "" || row.NextAttemptAt.After(time.Now().Add(time.Microsecond)) || row.SentAt != nil || row.LocalFailureSince != nil {
		t.Fatalf("the notification queued again during its send became %s after %d attempts", row.Status, row.Attempts)
	}
	sendDueWebmentions(newFediverseClient())
	var sent model.OutgoingWebmention
	if err := site.db.Take(&sent, "id=?", row.ID).Error; err != nil || posts.Load() != 2 || sent.Status != model.OutgoingWebmentionSent || sent.Attempts != 1 || sent.SentAt == nil || sent.Endpoint != server.URL+"/endpoint" || sent.Error != "" {
		t.Fatalf("requeued notification after %d POSTs: %+v %v", posts.Load(), sent, err)
	}
	sendDueWebmentions(newFediverseClient())
	if posts.Load() != 2 {
		t.Errorf("sent notification posted again: %d", posts.Load())
	}
}

// A repeated notification of a response already stored passes a full
// quota: it updates its row, it does not add one. It was refused with a
// Retry-After of an hour.
func TestPostgresARepeatedNotificationPassesAFullQuota(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	for i := 1; i <= maxQueuedWebmentionsPerSourceHost; i++ {
		if status := postWebmentionFrom(t, app, fmt.Sprintf("198.51.100.%d", i), fmt.Sprintf("https://bridge.example/r%d", i), "https://example.test/story"); status != http.StatusAccepted {
			t.Fatalf("notification %d: %d", i, status)
		}
	}
	if status := postWebmentionFrom(t, app, "203.0.113.7", "https://bridge.example/r1", "https://example.test/story"); status != http.StatusAccepted {
		t.Fatalf("a repeated notification with the quota full: %d", status)
	}
	if status := postWebmentionFrom(t, app, "203.0.113.8", "https://bridge.example/new", "https://example.test/story"); status != http.StatusTooManyRequests {
		t.Fatalf("a new notification with the quota full: %d", status)
	}
}

// A source whose host is longer than a host name can be is refused as a
// bad request: stored, it overflowed the host column and answered 500.
func TestPostgresAnOverlongSourceHostIsABadRequest(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := "https://" + strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 60) + "." + strings.Repeat("e", 60) + ".example/p"
	if status := postWebmentionFrom(t, app, "198.51.100.1", source, "https://example.test/story"); status != http.StatusBadRequest {
		t.Fatalf("a source host of %d characters: %d", len(source)-len("https://")-len("/p"), status)
	}
}

func TestPostgresWebmentionQuotaPreservesHistory(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := "https://bridge.example/reply"
	old := queueWebmention(t, db, a, source)
	if err := db.Model(&old).Updates(map[string]any{"status": model.WebmentionVerified, "is_spam": true, "needs_check": false, "content": "hidden"}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxQueuedWebmentionsPerSourceHost; i++ {
		if code := postWebmentionFrom(t, app, fmt.Sprintf("198.51.100.%d", i+1), fmt.Sprintf("https://bridge.example/%d", i), old.Target); code != 202 {
			t.Fatal(code)
		}
	}
	if code, _ := postWebmention(t, app, source, old.Target); code != 429 {
		t.Errorf("completed row %d", code)
	}
	if err := db.Model(&a).UpdateColumn("slug", "moved").Error; err != nil {
		t.Fatal(err)
	}
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	if code, _ := postWebmention(t, app, source, old.Target); code != 429 {
		t.Errorf("replacement %d", code)
	}
	var kept model.Webmention
	if err := db.Take(&kept, "id=?", old.ID).Error; err != nil || kept.ArticleID != a.ID || !kept.IsSpam || kept.Content != "hidden" || kept.NeedsCheck {
		t.Errorf("lost old mention %+v %v", kept, err)
	}
}
func TestPostgresWebmentionDocumentIdentity(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	old := queueWebmention(t, db, a, "https://BRIDGE.example:443/reply#old")
	if err := db.Model(&old).Updates(map[string]any{"status": model.WebmentionVerified, "is_spam": true, "needs_check": false}).Error; err != nil {
		t.Fatal(err)
	}
	if code, _ := postWebmention(t, app, "https://bridge.example/reply#new", old.Target); code != 202 {
		t.Fatal(code)
	}
	var rows []model.Webmention
	if err := db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != old.ID || !rows[0].IsSpam || !rows[0].NeedsCheck {
		t.Errorf("aliases %d %v", len(rows), err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jump" {
			http.Redirect(w, r, "/story", 302)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<link rel="canonical" href="/story">`)
	}))
	defer server.Close()
	m := model.Webmention{Source: server.URL + "/jump", Target: server.URL + "/story"}
	if got, err := inspectWebmentionSource(t.Context(), server.Client(), &m); err != nil || got != nil {
		t.Errorf("self link %v %v", got, err)
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		fmt.Fprint(w, old.Target)
	}))
	defer slow.Close()
	row := queueWebmention(t, db, a, slow.URL)
	if err := verifyWebmention(&http.Client{Timeout: 10 * time.Millisecond}, &row); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&row, "id=?", row.ID).Error; err != nil || row.Status != model.WebmentionVerified {
		t.Errorf("short timeout %v %v", row.Status, err)
	}
}
func TestPostgresWebmentionInFlightWithdrawal(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "old", model.VisibilityPublic, false)
	target := "https://other.example/post"
	if err := db.Create(&model.SentWebmention{ArticleID: a.ID, Target: target}).Error; err != nil {
		t.Fatal(err)
	}
	row := model.OutgoingWebmention{ArticleID: &a.ID, Source: publicBaseURL() + "/old/v1", Target: target, NextAttemptAt: time.Now()}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	before := row.UpdatedAt
	a.Slug = "new"
	a.Content = "removed"
	if err := sendArticleWebmentions(&a, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&row, "id=?", row.ID).Error; err != nil || !row.Withdrawn || !row.UpdatedAt.After(before) || row.Status != "pending" {
		t.Errorf("old send can still write back %v %v", row.UpdatedAt, err)
	}
}
func TestPostgresNotifierOwnsNewQueueSlot(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := "https://bridge.example/one"
	for i, ip := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"} {
		if i == 1 {
			if err := db.Model(&model.Webmention{}).Where("source=?", source).Updates(map[string]any{"needs_check": false, "status": model.WebmentionVerified}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if code := postWebmentionFrom(t, app, ip, source, "https://example.test/story"); code != 202 {
			t.Fatal(code)
		}
		var row model.Webmention
		want := ip
		if i == 2 {
			want = "198.51.100.2"
		}
		if err := db.Take(&row, "source=?", source).Error; err != nil || row.NotifierIP != want || !row.NeedsCheck {
			t.Errorf("notifier %s want %s %v", row.NotifierIP, want, err)
		}
	}
}
func TestPostgresWebmentionStopsWithinPass(t *testing.T) {
	for _, send := range []bool{false, true} {
		t.Run(fmt.Sprint(send), func(t *testing.T) {
			db := newWebmentionTestSite(t)
			a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
			cfg := solitudes.System.Config()
			defer func() { cfg.Federation.WebmentionDisabled = false }()
			calls := 0
			client := &http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				cfg.Federation.WebmentionDisabled = true
				return &http.Response{StatusCode: 200, Header: http.Header{"Link": {"</endpoint>; rel=webmention"}, "Content-Type": {"text/plain"}}, Request: req, Body: io.NopCloser(strings.NewReader("https://example.test/story"))}, nil
			})}
			for _, u := range []string{"https://source.example/a", "https://source.example/b"} {
				if send {
					if err := db.Create(&model.OutgoingWebmention{Source: "https://example.test/story", Target: u, Status: model.OutgoingWebmentionPending, NextAttemptAt: time.Now()}).Error; err != nil {
						t.Fatal(err)
					}
				} else {
					queueWebmention(t, db, a, u)
				}
			}
			var n int64
			if send {
				sendDueWebmentions(client)
				if err := db.Model(&model.OutgoingWebmention{}).Where("status=? AND attempts=0", model.OutgoingWebmentionPending).Count(&n).Error; err != nil || n != 2 {
					t.Errorf("pending %d %v", n, err)
				}
			} else {
				verifyDueWebmentions(client)
				if err := db.Model(&model.Webmention{}).Where("needs_check AND attempts=0").Count(&n).Error; err != nil || n < 1 {
					t.Errorf("remaining %d %v", n, err)
				}
			}
			if calls != 1 {
				t.Errorf("%d requests after starting pass", calls)
			}
		})
	}
}

func TestPostgresWithdrawnHiddenWebmention(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	site := &webmentionSource{pages: map[string]string{}, status: map[string]int{}}
	server := httptest.NewServer(site)
	defer server.Close()
	for _, gone := range []int{0, 404, 410} {
		path := fmt.Sprintf("/post%d", gone)
		source := server.URL + path
		notify := func() {
			t.Helper()
			if code, msg := postWebmention(t, app, source, "https://example.test/story"); code != 202 {
				t.Fatalf("%d %s", code, msg)
			}
			verifyDueWebmentions(server.Client())
		}
		link := "<a href=\"https://example.test/story\">text</a>"
		site.pages[path] = link
		notify()
		var row model.Webmention
		if err := db.Take(&row, "source=?", source).Error; err != nil || row.Status != model.WebmentionVerified {
			t.Fatalf("initial %s %v", row.Status, err)
		}
		if err := moderateWebmentionByID(row.ID, "hide", nil); err != nil {
			t.Fatal(err)
		}
		site.status[path] = gone
		site.pages[path] = "removed"
		notify()
		var visible int64
		if err := db.Model(&model.Webmention{}).Where("source=? AND (status='verified' OR needs_check OR content<>'')", source).Count(&visible).Error; err != nil || visible != 0 {
			t.Errorf("withdrawn %d %v", visible, err)
		}
		site.status[path] = 0
		site.pages[path] = link
		notify()
		var restored model.Webmention
		if err := db.Take(&restored, "source=?", source).Error; err != nil || !restored.IsSpam || restored.Status != model.WebmentionVerified {
			t.Errorf("gone=%d hidden=%t status=%s err=%v", gone, restored.IsSpam, restored.Status, err)
		}
		if err := moderateWebmentionByID(restored.ID, "show", nil); err != nil {
			t.Fatal(err)
		}
		if err := db.Take(&restored, "id=?", restored.ID).Error; err != nil || restored.IsSpam {
			t.Errorf("explicit show: %v", err)
		}
	}
}
func TestPostgresWebmentionDefaultPort(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	for target, want := range map[string]int{"https://example.test:443/story": 202, "http://example.test:80/story": 202, "https://example.test:80/story": 400} {
		if status, _ := postWebmention(t, app, "https://remote.example/page", target); status != want {
			t.Errorf("%s: %d", target, status)
		}
	}
}

func TestPostgresHiddenWebmentionFollowsArticleRename(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	old := queueWebmention(t, db, a, "https://bridge.example/reply#old")
	if err := db.Model(&old).Updates(map[string]any{"is_spam": true, "needs_check": false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&a).UpdateColumn("slug", "renamed").Error; err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	target := "https://example.test/renamed"
	if code, _ := postWebmention(t, app, "https://bridge.example/reply#new", target); code != 202 {
		t.Fatal(code)
	}
	var rows []model.Webmention
	if err := db.Where("article_id=?", a.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != old.ID || rows[0].Target != target || !rows[0].IsSpam || !rows[0].NeedsCheck {
		t.Errorf("lost article moderation %+v %v", rows, err)
	}
}

func TestPostgresVisibleWebmentionFollowsRename(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(410) }))
	defer server.Close()
	old := queueWebmention(t, db, a, server.URL+"/reply#first")
	if err := db.Model(&old).Updates(map[string]any{"status": model.WebmentionVerified, "needs_check": false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&a).UpdateColumn("slug", "new-story").Error; err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	target := "https://example.test/new-story"
	if status, _ := postWebmention(t, app, server.URL+"/reply#next", target); status != 202 {
		t.Fatal(status)
	}
	var rows []model.Webmention
	if err := db.Where("article_id=?", a.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != old.ID || rows[0].Target != target || rows[0].IsSpam || !rows[0].NeedsCheck {
		t.Fatalf("duplicate after rename %+v %v", rows, err)
	}
	if err := moderateWebmentionByID(old.ID, "hide", nil); err != nil {
		t.Fatal(err)
	}
	if shown, err := loadArticleWebmentions(db, a.ID); err != nil || shown.Count() != 0 {
		t.Fatal(shown, err)
	}
	if err := moderateWebmentionByID(old.ID, "show", nil); err != nil {
		t.Fatal(err)
	}
	if shown, err := loadArticleWebmentions(db, a.ID); err != nil || shown.Count() != 1 {
		t.Fatal(shown, err)
	}
	verifyDueWebmentions(server.Client())
	var remaining int64
	if err := db.Model(&model.Webmention{}).Where("article_id=?", a.ID).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatal(remaining, err)
	}
}

func TestPostgresHeldWebmentionAdminFilter(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/admin/webmentions", requireAdmin, webmentionsPage)
	a := createWebmentionArticle(t, s.db, "closed", model.VisibilityPublic, true)
	row := queueWebmention(t, s.db, a, "https://example.org/held-response")
	if err := s.db.Model(&row).Updates(map[string]any{"status": "verified", "held_while_closed": true}).Error; err != nil {
		t.Fatal(err)
	}
	for filter, want := range map[string]int{"visible": 0, "pending": 1, "all": 1, "hidden": 0} {
		code, body, _ := s.page(t, "GET", "/admin/webmentions?status="+filter, "author-session", nil)
		if code != 200 || strings.Contains(body, row.ID) != (want == 1) {
			t.Errorf("%s includes held=%t status=%d", filter, strings.Contains(body, row.ID), code)
		}
		found := false
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, "?status="+filter+"\"") {
				found = strings.Contains(line, fmt.Sprintf("<span>%d</span>", want))
			}
		}
		if !found {
			t.Errorf("missing %s count %d", filter, want)
		}
	}
}

func TestPostgresOutgoingWebmentionRetryLimit(t *testing.T) {
	site := newFediverseTestSite(t)
	const source = "https://example.test/article"
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/story":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<link rel='webmention' href='/endpoint'>")
		case r.Method == http.MethodPost && r.URL.Path == "/endpoint":
			if r.PostFormValue("source") != source || r.PostFormValue("target") != "http://"+r.Host+"/story" {
				t.Errorf("unexpected notification %v", r.PostForm)
			}
			switch posts.Add(1) {
			case 1:
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				w.WriteHeader(http.StatusRequestTimeout)
			case 7:
				w.WriteHeader(http.StatusAccepted)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	target := server.URL + "/story"
	if err := queueOutgoingWebmentions(source, nil, nil, map[string]bool{target: true}); err != nil {
		t.Fatal(err)
	}
	read := func() model.OutgoingWebmention {
		t.Helper()
		var rows []model.OutgoingWebmention
		if err := site.db.Where("source=? AND target=?", source, target).Find(&rows).Error; err != nil || len(rows) != 1 {
			t.Fatalf("queued notifications %d: %v", len(rows), err)
		}
		return rows[0]
	}
	client := newFediverseClient()
	id := read().ID
	for attempt := 1; attempt <= 6; attempt++ {
		before := time.Now()
		sendDueWebmentions(client)
		row := read()
		wantStatus, wantError := model.OutgoingWebmentionPending, "503"
		if attempt == 1 {
			wantError = "429"
		} else if attempt == 2 {
			wantError = "408"
		}
		if attempt == 6 {
			wantStatus = model.OutgoingWebmentionFailed
		}
		if row.ID != id || row.Attempts != attempt || row.Status != wantStatus || !strings.Contains(row.Error, wantError) || row.Endpoint != server.URL+"/endpoint" || row.SentAt != nil || row.LocalFailureSince != nil || int(posts.Load()) != attempt {
			t.Fatalf("attempt %d after %d POSTs: %+v", attempt, posts.Load(), row)
		}
		if attempt < 6 {
			delay := time.Duration(attempt*attempt) * 10 * time.Minute
			if row.NextAttemptAt.Before(before.Add(delay-time.Microsecond)) || row.NextAttemptAt.After(time.Now().Add(delay+time.Microsecond)) {
				t.Fatalf("attempt %d due %v, want delay %v", attempt, row.NextAttemptAt, delay)
			}
		}
		sendDueWebmentions(client)
		if int(posts.Load()) != attempt || !read().UpdatedAt.Equal(row.UpdatedAt) {
			t.Fatalf("unexpected retry after attempt %d", attempt)
		}
		if attempt < 6 {
			result := site.db.Model(&row).UpdateColumn("next_attempt_at", time.Now().Add(-time.Second))
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("making retry due: %d %v", result.RowsAffected, result.Error)
			}
		}
	}
	if err := resendOutgoingWebmentionByID(id); err != nil {
		t.Fatal(err)
	}
	if row := read(); row.ID != id || row.Status != model.OutgoingWebmentionPending || row.Attempts != 0 || row.Error != "" || row.SentAt != nil || row.LocalFailureSince != nil || row.NextAttemptAt.After(time.Now().Add(time.Microsecond)) {
		t.Fatalf("manual retry retained failure: %+v", row)
	}
	sendDueWebmentions(client)
	sendDueWebmentions(client)
	if row := read(); row.ID != id || row.Status != model.OutgoingWebmentionSent || row.Attempts != 1 || row.Error != "" || row.SentAt == nil || row.LocalFailureSince != nil || posts.Load() != 7 {
		t.Fatalf("manual retry after %d POSTs: %+v", posts.Load(), row)
	}
}
