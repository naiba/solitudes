//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// slowServers are several other sites that each take a while to answer.
// They record how many requests were in progress at once, overall and on
// each site.
type slowServers struct {
	servers    []*httptest.Server
	mu         sync.Mutex
	inFlight   int
	mostAtOnce int
	perServer  map[string]int
	mostOnOne  int
	together   *rendezvous
}

// rendezvous holds the first requests until two are in flight, so a test
// sees requests at once whenever the code sends them at once. A fixed
// sleep only made that likely: on a slow machine the second request could
// arrive after the first had answered. Requests sent one at a time give
// up waiting after the timeout, and the test sees one at a time.
type rendezvous struct {
	once sync.Once
	met  chan struct{}
}

func newRendezvous() *rendezvous { return &rendezvous{met: make(chan struct{})} }

// arrive reports how many are in flight, counted by the caller under its
// lock, and waits for a second one.
func (r *rendezvous) arrive(inFlight int) {
	if inFlight >= 2 {
		r.once.Do(func() { close(r.met) })
	}
	select {
	case <-r.met:
	case <-time.After(5 * time.Second):
	}
}

func newSlowServers(t *testing.T, count int, answer func(w http.ResponseWriter, r *http.Request)) *slowServers {
	t.Helper()
	slow := &slowServers{perServer: map[string]int{}, together: newRendezvous()}
	for i := 0; i < count; i++ {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			slow.mu.Lock()
			slow.inFlight++
			slow.perServer[r.Host]++
			slow.mostAtOnce = max(slow.mostAtOnce, slow.inFlight)
			slow.mostOnOne = max(slow.mostOnOne, slow.perServer[r.Host])
			inFlight := slow.inFlight
			slow.mu.Unlock()
			slow.together.arrive(inFlight)
			answer(w, r)
			slow.mu.Lock()
			slow.inFlight--
			slow.perServer[r.Host]--
			slow.mu.Unlock()
		}))
		t.Cleanup(server.Close)
		slow.servers = append(slow.servers, server)
	}
	return slow
}

// check fails unless several sites were asked at once, no more than limit,
// and never one site twice at once.
func (slow *slowServers) check(t *testing.T, limit int) {
	t.Helper()
	slow.mu.Lock()
	defer slow.mu.Unlock()
	if slow.mostAtOnce < 2 || slow.mostAtOnce > limit {
		t.Fatalf("at most %d requests at once, want between 2 and %d", slow.mostAtOnce, limit)
	}
	if slow.mostOnOne != 1 {
		t.Fatalf("one site got %d requests at once, want one at a time", slow.mostOnOne)
	}
}

// Sources are checked on several sites at once: one at a time, a source
// that never answered held every other response for its whole timeout.
func TestPostgresWebmentionSourcesOnSeveralSitesAreCheckedAtOnce(t *testing.T) {
	db := newWebmentionTestSite(t)
	article := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	slow := newSlowServers(t, 4, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<article class="h-entry"><a class="p-author h-card" href="https://alice.example/">Alice</a>
			<a class="u-in-reply-to" href="https://example.test/story">in reply to</a><p class="e-content">Lovely piece.</p></article>`)
	})
	for _, server := range slow.servers {
		for _, path := range []string{"/first", "/second"} {
			queueWebmention(t, db, article, server.URL+path)
		}
	}
	verifyDueWebmentions(&http.Client{Timeout: 5 * time.Second})
	var verified int64
	if err := db.Model(&model.Webmention{}).Where("status = ? AND NOT needs_check", model.WebmentionVerified).Count(&verified).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if verified != 8 {
		t.Fatalf("%d of 8 responses verified", verified)
	}
	slow.check(t, webmentionCheckConcurrency)
}

// Outgoing Webmentions go to several sites at once.
func TestPostgresOutgoingWebmentionsGoToSeveralSitesAtOnce(t *testing.T) {
	site := newFediverseTestSite(t)
	slow := newSlowServers(t, 4, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><link rel="webmention" href="/endpoint"></head><body>post</body></html>`)
	})
	for _, server := range slow.servers {
		for _, path := range []string{"/first", "/second"} {
			row := model.OutgoingWebmention{Source: "https://example.test/hello-fediverse", Target: server.URL + path,
				Status: model.OutgoingWebmentionPending, NextAttemptAt: time.Now()}
			if err := site.db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	sendDueWebmentions(newFediverseClient())
	var sent int64
	if err := site.db.Model(&model.OutgoingWebmention{}).Where("status = ?", model.OutgoingWebmentionSent).Count(&sent).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if sent != 8 {
		t.Fatalf("%d of 8 Webmentions sent", sent)
	}
	slow.check(t, outgoingWebmentionConcurrency)
}

// Followed feeds on several sites are read at once: one at a time, a few
// hundred feeds of slow sites did not fit in the half hour between polls.
func TestPostgresFeedsOnSeveralSitesAreReadAtOnce(t *testing.T) {
	site := newFediverseTestSite(t)
	slow := newSlowServers(t, 4, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, "<?xml version='1.0'?><rss version='2.0'><channel><title>Blog</title><link>http://%s/</link>"+
			"<item><title>Entry</title><link>http://%s%s/entry</link><guid>http://%s%s/entry</guid><description>Text</description></item></channel></rss>",
			r.Host, r.Host, r.URL.Path, r.Host, r.URL.Path)
	})
	var feeds []string
	for _, server := range slow.servers {
		for _, path := range []string{"/first.xml", "/second.xml"} {
			feeds = append(feeds, server.URL+path)
		}
	}
	for _, feed := range feeds {
		if err := site.db.Create(&model.FeedSource{URL: feed, NextFetchAt: time.Now().Add(-time.Minute)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Create(&model.FollowedSource{AccountID: site.author.ID, Kind: model.FollowKindFeed, Target: feed,
			State: model.FollowStateActive}).Error; err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	pollDueFeeds(now)
	var polled int64
	if err := site.db.Model(&model.FeedSource{}).Where("next_fetch_at > ? AND failures = 0", now).Count(&polled).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if polled != int64(len(feeds)) {
		t.Fatalf("%d of %d feeds read", polled, len(feeds))
	}
	slow.check(t, feedPollConcurrency)
}
