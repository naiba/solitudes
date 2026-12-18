//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/akismet"
)

// Work a request leaves running after it answers (notifications, feedback
// to Akismet) has finished when a test request returns. It ran on while the
// test that started it put the previous site settings back, and read them
// at the same time: the race detector failed unrelated tests now and then.
func TestPostgresTestRequestsReturnAfterTheirWorkAfterTheResponse(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/admin/report-spam", requireAdmin, reportSpam)
	solitudes.System.Config().Akismet = "test-key"
	var received atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Slower than the request, so the feedback is still on its way
		// when the request answers.
		time.Sleep(100 * time.Millisecond)
		received.Add(1)
		fmt.Fprint(w, "Thanks for making the web a better place.")
	}))
	t.Cleanup(stub.Close)
	previousEndpoint, previousClient := akismet.Endpoint, akismet.Client
	t.Cleanup(func() { akismet.Endpoint, akismet.Client = previousEndpoint, previousClient })
	akismet.Endpoint = func(key, method string) string { return stub.URL + "/" + method }
	akismet.Client = func() *http.Client { return stub.Client() }
	articleID := site.post.ID
	comment := model.Comment{Nickname: "Morgan", AccountID: &site.reader.ID, ArticleID: &articleID, Markdown: true, Content: "Plain words."}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&comment).Error; err != nil {
		t.Fatal(err)
	}
	status, body, _ := site.page(t, http.MethodPost, "/admin/report-spam?id="+comment.ID+"&aid="+articleID, "author-session", url.Values{})
	if status >= http.StatusBadRequest {
		t.Fatalf("report spam: %d %s", status, body)
	}
	if got := received.Load(); got != 1 {
		t.Fatalf("Akismet had %d reports when the request returned, want the one it sent", got)
	}
}
