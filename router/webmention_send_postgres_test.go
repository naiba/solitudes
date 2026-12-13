//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// webmentionReceiver is another site with an endpoint; it records which
// targets were notified.
type webmentionReceiver struct {
	server *httptest.Server
	mu     sync.Mutex
	pings  []string
}

func newWebmentionReceiver(t *testing.T) *webmentionReceiver {
	receiver := &webmentionReceiver{}
	receiver.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/endpoint" {
			r.ParseForm()
			receiver.mu.Lock()
			receiver.pings = append(receiver.pings, r.PostForm.Get("source")+" -> "+r.PostForm.Get("target"))
			receiver.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><link rel=\"webmention\" href=\"/endpoint\"></head><body>post</body></html>"))
	}))
	t.Cleanup(receiver.server.Close)
	return receiver
}

func (r *webmentionReceiver) drain() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	pings := r.pings
	r.pings = nil
	return pings
}

func TestPostgresSendingWebmentionsTellsAddedRemovedAndWithdrawnLinks(t *testing.T) {
	site := newFediverseTestSite(t)
	originalSender := sendWebmentionsInBackground
	sendWebmentionsInBackground = deliverWebmentions
	t.Cleanup(func() { sendWebmentionsInBackground = originalSender })
	other := newWebmentionReceiver(t)
	first, second := other.server.URL+"/first", other.server.URL+"/second"
	article := site.post
	article.Content = "Read [this](" + first + "#part) and [that](" + second + "). Also [mine](https://example.test/other)."
	sendArticleWebmentions(&article, false)
	source := "https://example.test/hello-fediverse"
	got := map[string]bool{}
	for _, ping := range other.drain() {
		got[ping] = true
	}
	if len(got) != 2 || !got[source+" -> "+first] || !got[source+" -> "+second] {
		t.Fatalf("first save notified %v", got)
	}
	var remembered int64
	site.db.Model(&model.SentWebmention{}).Where("article_id = ?", article.ID).Count(&remembered)
	if remembered != 2 {
		t.Fatalf("remembered %d targets", remembered)
	}

	// The second link is removed: both are told, so the second site can withdraw the mention.
	article.Content = "Read [this](" + first + ")."
	sendArticleWebmentions(&article, false)
	if pings := other.drain(); len(pings) != 2 {
		t.Fatalf("edit notified %v", pings)
	}
	site.db.Model(&model.SentWebmention{}).Where("article_id = ?", article.ID).Count(&remembered)
	if remembered != 1 {
		t.Fatalf("after the edit remembered %d targets", remembered)
	}

	// A restricted article mentions nobody: the remaining site is told once more.
	article.Visibility = model.VisibilityMembers
	sendArticleWebmentions(&article, true)
	if pings := other.drain(); len(pings) != 1 || pings[0] != source+" -> "+first {
		t.Fatalf("withdrawal notified %v", pings)
	}
	site.db.Model(&model.SentWebmention{}).Where("article_id = ?", article.ID).Count(&remembered)
	if remembered != 0 {
		t.Fatalf("a withdrawn article still remembers %d targets", remembered)
	}
}
