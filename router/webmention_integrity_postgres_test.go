//go:build postgres_test

package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// postWebmentionFrom notifies from one address, as one sending server.
func postWebmentionFrom(t *testing.T, handler http.Handler, ip, source, target string) int {
	t.Helper()
	status, err := sendWebmentionFrom(handler, ip, source, target)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// sendWebmentionFrom posts a notification as from ip; for goroutines,
// which may not stop the test.
func sendWebmentionFrom(handler http.Handler, ip, source, target string) (int, error) {
	form := url.Values{"source": {source}, "target": {target}}
	request := httptest.NewRequest(http.MethodPost, "/webmention", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.RemoteAddr = ip + ":4000"
	response, err := testRequest(handler, request)
	if err != nil {
		return 0, err
	}
	response.Body.Close()
	return response.StatusCode, nil
}

func replyEntryHTML(target, text string) string {
	return "<article class=\"h-entry\"><a class=\"p-author h-card\" href=\"https://alice.example/\">Alice</a>" +
		"<a class=\"u-in-reply-to\" href=\"" + target + "\">in reply to</a><p class=\"e-content\">" + text + "</p></article>"
}

func TestPostgresAHiddenWebmentionStaysHiddenWhenItsTextChanges(t *testing.T) {
	db := newWebmentionTestSite(t)
	solitudes.System.Config().Akismet = "test-key"
	useAkismetRecorder(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	source := &webmentionSource{pages: map[string]string{"/r": replyEntryHTML("https://example.test/story", "Edited, harmless text.")}, status: map[string]int{}}
	server := httptest.NewServer(source)
	t.Cleanup(server.Close)
	mention := model.Webmention{ArticleID: article.ID, Source: server.URL + "/r", Target: "https://example.test/story", Status: model.WebmentionVerified,
		Type: "reply", Content: "The text a moderator hid.", IsSpam: true, NeedsCheck: true, NextCheckAt: time.Now()}
	if err := db.Create(&mention).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(server.Client())
	if err := db.Take(&mention, "id = ?", mention.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !mention.IsSpam || mention.Content != "Edited, harmless text." {
		t.Fatalf("after an edit the check passed: %+v", mention)
	}
}

func TestPostgresWebmentionsToAnOldArticleAddressStillCount(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	article := createWebmentionArticle(t, db, "new-name", model.VisibilityPublic, false)
	if err := db.Create(&model.RedirectRule{SourcePath: "/old-name", ArticleID: &article.ID}).Error; err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	source := &webmentionSource{pages: map[string]string{"/r": replyEntryHTML("https://example.test/old-name", "Still here.")}, status: map[string]int{}}
	server := httptest.NewServer(source)
	t.Cleanup(server.Close)
	if status := postWebmentionFrom(t, app, "203.0.113.9", server.URL+"/r", "https://example.test/old-name"); status != http.StatusAccepted {
		t.Fatalf("a Webmention to the old address: %d", status)
	}
	verifyDueWebmentions(server.Client())
	var mention model.Webmention
	if err := db.Take(&mention, "source = ?", server.URL+"/r").Error; err != nil || mention.Status != model.WebmentionVerified || mention.ArticleID != article.ID {
		t.Fatalf("the response to the old address: %+v %v", mention, err)
	}
	// The fediverse looks articles up by address the same way (localObjectFor).
	if found, ok, err := webmentionTargetArticle("https://example.test/old-name"); err != nil || !ok || found.ID != article.ID {
		t.Fatalf("the old address names %+v", found)
	}
}

func TestPostgresOneSenderCannotFillTheWebmentionQueue(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	// One source host, from many addresses.
	for i := 1; i <= maxQueuedWebmentionsPerSourceHost+1; i++ {
		status := postWebmentionFrom(t, app, fmt.Sprintf("198.51.100.%d", i), fmt.Sprintf("https://slow.example/p%d", i), "https://example.test/story")
		if want := map[bool]int{true: http.StatusTooManyRequests, false: http.StatusAccepted}[i > maxQueuedWebmentionsPerSourceHost]; status != want {
			t.Fatalf("notification %d from one source host: %d, want %d", i, status, want)
		}
	}
	// The same host written another way (a trailing dot, its default
	// port, capitals) counted as another host, with a quota of its own.
	// Nor did a source without a path, whose query or fragment the
	// database took for part of the host.
	for i, source := range []string{"https://slow.example.:443/a", "https://SLOW.example:443/b", "https://slow.example./c",
		"https://slow.example?1", "https://slow.example#top", "https://slow.example"} {
		if status := postWebmentionFrom(t, app, fmt.Sprintf("192.0.2.%d", i+1), source, "https://example.test/story"); status != http.StatusTooManyRequests {
			t.Fatalf("%s, the same host written another way: %d", source, status)
		}
	}
	// Sources without a path, written with a query: the database read the
	// query as part of the host, so none of them counted and one host
	// could fill the whole queue.
	for i := 1; i <= maxQueuedWebmentionsPerSourceHost+1; i++ {
		status := postWebmentionFrom(t, app, fmt.Sprintf("198.18.0.%d", i), fmt.Sprintf("https://bare.example?%d", i), "https://example.test/story")
		if want := map[bool]int{true: http.StatusTooManyRequests, false: http.StatusAccepted}[i > maxQueuedWebmentionsPerSourceHost]; status != want {
			t.Fatalf("notification %d from a source without a path: %d, want %d", i, status, want)
		}
	}
	// One sender, naming many source hosts.
	for i := 1; i <= maxQueuedWebmentionsPerNotifier+1; i++ {
		status := postWebmentionFrom(t, app, "203.0.113.50", fmt.Sprintf("https://site%d.example/p", i), "https://example.test/story")
		if want := map[bool]int{true: http.StatusTooManyRequests, false: http.StatusAccepted}[i > maxQueuedWebmentionsPerNotifier]; status != want {
			t.Fatalf("notification %d from one address: %d, want %d", i, status, want)
		}
	}
}

func TestPostgresANotificationDuringVerificationIsNotLost(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	var mention model.Webmention
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The source notifies again while its page is being read.
		if err := db.Model(&model.Webmention{}).Where("id = ?", mention.ID).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now(), "updated_at": time.Now().Add(time.Second)}).Error; err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, replyEntryHTML("https://example.test/story", "First version."))
	}))
	t.Cleanup(server.Close)
	mention = queueWebmention(t, db, article, server.URL+"/r")
	verifyDueWebmentions(server.Client())
	if err := db.Take(&mention, "id = ?", mention.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !mention.NeedsCheck {
		t.Fatalf("the notification sent during the check was dropped: %+v", mention)
	}
}

func TestPostgresWebmentionTargetsAreTheArticlesAddress(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	if status := postWebmentionFrom(t, app, "203.0.113.9", "https://alice.example/a", "https://example.test/story?copy=2"); status != http.StatusBadRequest {
		t.Fatalf("a target with a query: %d", status)
	}
	if status := postWebmentionFrom(t, app, "203.0.113.9", "https://alice.example/b", "HTTPS://EXAMPLE.TEST/story#comments"); status != http.StatusAccepted {
		t.Fatalf("a target with a fragment: %d", status)
	}
	var mention model.Webmention
	if err := db.Take(&mention, "source = ?", "https://alice.example/b").Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if mention.Target != "https://example.test/story" {
		t.Fatalf("stored target %q", mention.Target)
	}
}

// A target sent as http:// is stored as this site's https:// address; the
// source still links the http:// one, and that is the same page.
func TestPostgresAWebmentionLinkingTheHTTPAddressIsKept(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	if status := postWebmentionFrom(t, app, "203.0.113.9", "https://alice.example/c", "http://example.test/story"); status != http.StatusAccepted {
		t.Fatalf("an http:// target: %d", status)
	}
	var received model.Webmention
	if err := db.Take(&received, "source = ?", "https://alice.example/c").Error; err != nil || received.Target != "https://example.test/story" {
		t.Fatalf("stored target %q: %v", received.Target, err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/note.txt" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			io.WriteString(w, "Read http://example.test/story today.")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, replyEntryHTML("http://example.test/story", "Over plain HTTP."))
	}))
	t.Cleanup(server.Close)
	reply := queueWebmention(t, db, article, server.URL+"/reply")
	note := queueWebmention(t, db, article, server.URL+"/note.txt")
	verifyDueWebmentions(server.Client())
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", reply.ID).Error; err != nil {
		t.Fatalf("a reply linking the http:// address was removed: %v", err)
	}
	if stored.Status != model.WebmentionVerified || stored.Type != "reply" || stored.Content != "Over plain HTTP." {
		t.Fatalf("the reply linking the http:// address: %+v", stored)
	}
	var text model.Webmention
	if err := db.Take(&text, "id = ?", note.ID).Error; err != nil || text.Status != model.WebmentionVerified {
		t.Fatalf("a text linking the http:// address: %+v %v", text, err)
	}
}

// Notifications arriving together cannot pass the queue quota between them:
// each counted the queue before any of them was added.
func TestPostgresConcurrentWebmentionsKeepTheQueueQuota(t *testing.T) {
	db := newWebmentionTestSite(t)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	const before = maxQueuedWebmentionsPerSourceHost - 5
	for i := 1; i <= before; i++ {
		if status := postWebmentionFrom(t, app, fmt.Sprintf("198.51.100.%d", i), fmt.Sprintf("https://busy.example/p%d", i), "https://example.test/story"); status != http.StatusAccepted {
			t.Fatalf("notification %d: %d", i, status)
		}
	}
	var wait sync.WaitGroup
	statuses := make([]int, 20)
	failures := make([]error, 20)
	for i := 1; i <= 20; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			// Not t.Fatal: only the test's own goroutine may stop it.
			statuses[i-1], failures[i-1] = sendWebmentionFrom(app, fmt.Sprintf("203.0.113.%d", i), fmt.Sprintf("https://busy.example/q%d", i), "https://example.test/story")
		}()
	}
	wait.Wait()
	accepted := 0
	for i, status := range statuses {
		if failures[i] != nil {
			t.Fatalf("notification %d: %v", i+1, failures[i])
		}
		switch status {
		case http.StatusAccepted:
			accepted++
		case http.StatusTooManyRequests:
		default:
			t.Fatalf("notification %d: %d, want 202 or 429", i+1, status)
		}
	}
	if accepted != 5 {
		t.Fatalf("%d notifications taken, want the 5 the quota had left", accepted)
	}
	var queued int64
	if err := db.Model(&model.Webmention{}).Where("needs_check AND source LIKE ?", "https://busy.example/%").Count(&queued).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if queued != maxQueuedWebmentionsPerSourceHost {
		t.Fatalf("%d notifications of one host queued, the quota is %d", queued, maxQueuedWebmentionsPerSourceHost)
	}
}
