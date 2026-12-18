//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A feed's next read is counted from when it was read, not from when the
// pass began: late in a long pass, a feed was read again too early.
func TestPostgresAFeedsNextReadCountsFromItsRead(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Write([]byte("<?xml version=\"1.0\"?><rss version=\"2.0\"><channel><title>Blog</title><link>https://blog.example/</link></channel></rss>"))
	}))
	t.Cleanup(server.Close)
	passStart := time.Now().Add(-feedPollInterval - time.Hour)
	source := model.FeedSource{URL: server.URL + "/feed", NextFetchAt: passStart.Add(-time.Minute)}
	if err := site.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFeed, Target: source.URL, State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	pollDueFeeds(passStart)
	if err := site.db.Take(&source, "url = ?", source.URL).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if source.LastFetchedAt == nil || !source.NextFetchAt.After(time.Now().Add(feedPollInterval-time.Minute)) {
		t.Fatalf("read at %v, next read at %v", source.LastFetchedAt, source.NextFetchAt)
	}
}
