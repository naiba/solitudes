//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// Following an address reads it once. An account's address was read once to
// see that it is an account and again to store it; a feed's address was read
// once as an account and again as a feed.
func TestPostgresFollowingAnAddressReadsItOnce(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	follow := func(target string) {
		t.Helper()
		if status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {target}}); status != http.StatusSeeOther {
			t.Fatalf("follow %s: %d %s", target, status, location)
		}
	}
	follow(remote.actor("bob"))
	remote.mu.Lock()
	bobGets := remote.actorGets["bob"]
	remote.mu.Unlock()
	if bobGets != 1 {
		t.Fatalf("the account was read %d times, want once", bobGets)
	}

	var feedGets atomic.Int32
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedGets.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, "<?xml version='1.0'?><rss version='2.0'><channel><title>A blog</title><link>http://%s/</link>"+
			"<item><title>Entry</title><link>http://%s/entry</link><guid>http://%s/entry</guid><description>Text</description></item></channel></rss>", r.Host, r.Host, r.Host)
	}))
	t.Cleanup(feed.Close)
	follow(feed.URL + "/feed.xml")
	if got := feedGets.Load(); got != 1 {
		t.Fatalf("the feed was read %d times, want once", got)
	}
	var sources []model.FollowedSource
	site.db.Where("account_id = ?", site.reader.ID).Find(&sources)
	byKind := map[string]model.FollowedSource{}
	for _, source := range sources {
		byKind[source.Kind] = source
	}
	feedSource, account := byKind[model.FollowKindFeed], byKind[model.FollowKindFediverse]
	if len(sources) != 2 || feedSource.Target != feed.URL+"/feed.xml" || feedSource.Name != "A blog" ||
		account.Target != remote.actor("bob") || account.Handle != "@bob@"+remote.host() || account.Name != "Bob Remote" {
		t.Fatalf("follows stored as %+v", sources)
	}
}
