//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/akismet"
)

// akismetRecorder answers comment-check like Akismet: text containing
// "casino" is spam, text containing "outage" makes the service fail.
type akismetRecorder struct {
	mu     sync.Mutex
	checks []url.Values
}

func (r *akismetRecorder) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if err := request.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.checks = append(r.checks, request.PostForm)
	r.mu.Unlock()
	content := request.PostForm.Get("comment_content")
	switch {
	case strings.Contains(content, "outage"):
		w.WriteHeader(http.StatusServiceUnavailable)
	case strings.Contains(content, "casino"):
		w.Write([]byte("true"))
	default:
		w.Write([]byte("false"))
	}
}

func (r *akismetRecorder) taken() []url.Values {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.checks
	r.checks = nil
	return out
}

func useAkismetRecorder(t *testing.T) *akismetRecorder {
	t.Helper()
	recorder := &akismetRecorder{}
	server := httptest.NewServer(recorder)
	t.Cleanup(server.Close)
	previousEndpoint, previousClient := akismet.Endpoint, akismet.Client
	t.Cleanup(func() { akismet.Endpoint, akismet.Client = previousEndpoint, previousClient })
	akismet.Endpoint = func(key, method string) string { return server.URL + "/" + key + "/" + method }
	akismet.Client = func() *http.Client { return server.Client() }
	return recorder
}

// Responses with text used to be shown as soon as the source linked here,
// with no spam check. Now text goes through Akismet like a comment; a
// response without text (a bare link) is not sent.
func TestPostgresWebmentionTextGoesThroughAkismet(t *testing.T) {
	db := newWebmentionTestSite(t)
	solitudes.System.Config().Akismet = "test-key"
	recorder := useAkismetRecorder(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	site := &webmentionSource{pages: map[string]string{}, status: map[string]int{}}
	server := httptest.NewServer(site)
	defer server.Close()
	reply := func(text string) string {
		return `<article class="h-entry"><a class="p-author h-card" href="https://alice.example/">Alice</a>
		<a class="u-in-reply-to" href="https://example.test/story">in reply to</a><p class="e-content">` + text + `</p></article>`
	}
	verify := func(path string) model.Webmention {
		t.Helper()
		var mention model.Webmention
		if err := db.Take(&mention, "source = ?", server.URL+path).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if err := db.Model(&mention).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
		verifyDueWebmentions(server.Client())
		if err := db.Take(&mention, "source = ?", server.URL+path).Error; err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return mention
	}
	queue := func(path string) {
		t.Helper()
		mention := queueWebmention(t, db, article, server.URL+path)
		if err := db.Model(&mention).Update("notifier_ip", "203.0.113.7").Error; err != nil {
			t.Fatal(err)
		}
	}

	site.pages["/kind"] = reply("Lovely piece.")
	queue("/kind")
	if got := verify("/kind"); got.Status != model.WebmentionVerified || got.IsSpam {
		t.Fatalf("a kind reply was hidden: %+v", got)
	}
	checks := recorder.taken()
	if len(checks) != 1 {
		t.Fatalf("want one Akismet check for a reply with text, got %d", len(checks))
	}
	for field, want := range map[string]string{"user_ip": "203.0.113.7", "comment_type": "reply", "comment_author": "Alice",
		"comment_author_url": "https://alice.example/", "comment_content": "Lovely piece.", "permalink": "https://example.test/story",
		"user_agent": "Webmention"} {
		if got := checks[0].Get(field); got != want {
			t.Errorf("Akismet field %s = %q, want %q", field, got, want)
		}
	}
	if blog := checks[0].Get("blog"); !strings.Contains(blog, "example.test") {
		t.Errorf("Akismet blog = %q", blog)
	}

	// Unchanged text is not checked again: a response a moderator restored
	// stays visible.
	verify("/kind")
	if checks := recorder.taken(); len(checks) != 0 {
		t.Fatalf("unchanged text was checked again: %d", len(checks))
	}

	// Edited text is checked again, and spam is hidden.
	site.pages["/kind"] = reply("Visit my casino.")
	if got := verify("/kind"); !got.IsSpam || got.Content != "Visit my casino." {
		t.Fatalf("an edit into spam was not hidden: %+v", got)
	}
	if checks := recorder.taken(); len(checks) != 1 {
		t.Fatalf("edited text checked %d times, want 1", len(checks))
	}

	// A failed check hides the response for review.
	site.pages["/outage"] = reply("During the outage.")
	queue("/outage")
	if got := verify("/outage"); got.Status != model.WebmentionVerified || !got.IsSpam {
		t.Fatalf("a response whose check failed was published: %+v", got)
	}
	recorder.taken()

	// A bare link has no text to check.
	site.pages["/link"] = `<p>See <a href="https://example.test/story">this story</a>.</p>`
	queue("/link")
	if got := verify("/link"); got.Status != model.WebmentionVerified || got.IsSpam || got.Content != "" {
		t.Fatalf("a bare link: %+v", got)
	}
	if checks := recorder.taken(); len(checks) != 0 {
		t.Fatalf("a response without text was sent to Akismet")
	}

	// Without a key nothing is sent and text is shown.
	solitudes.System.Config().Akismet = ""
	site.pages["/unchecked"] = reply("Visit my casino too.")
	queue("/unchecked")
	if got := verify("/unchecked"); got.IsSpam {
		t.Fatalf("without an Akismet key a response was hidden: %+v", got)
	}
	if checks := recorder.taken(); len(checks) != 0 {
		t.Fatalf("Akismet was asked without a key")
	}
}
