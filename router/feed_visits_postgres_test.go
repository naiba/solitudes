//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresFeedSubscriberWindow(t *testing.T) {
	s := newFediverseTestSite(t)
	solitudes.System.SafeCache = &singleflight.Group{}
	if err := s.db.AutoMigrate(&model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	s.app.Get("/feed", feedHandler)
	s.app.Get("/feed/{format}", feedHandler)
	check := func(want int64) {
		t.Helper()
		code, data, _ := s.get(t, "/feed", "")
		var info struct{ Subscribers *int64 }
		if code != 200 || json.Unmarshal(data, &info) != nil || info.Subscribers == nil || *info.Subscribers != want {
			t.Fatalf("expected %d subscribers, got %d %s", want, code, data)
		}
	}
	check(0)
	now := time.Now()
	for ip, ages := range map[string][]time.Duration{
		"192.0.2.1": {time.Hour, 21 * time.Minute},
		"192.0.2.2": {24*time.Hour + time.Minute, time.Hour, 25 * time.Minute},
		"192.0.2.3": {24*time.Hour - time.Minute, time.Hour, 19 * time.Minute},
	} {
		for _, age := range ages {
			if err := s.db.Create(&model.FeedVisit{IP: ip, CreatedAt: now.Add(-age)}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	check(1)
	if code, _, _ := s.get(t, "/feed/invalid", ""); code != 400 {
		t.Errorf("invalid format %d", code)
	}
	check(1)
	for _, format := range []string{"rss", "atom", "json"} {
		if code, _, _ := s.get(t, "/feed/"+format, ""); code != 200 {
			t.Fatalf("feed %s: %d", format, code)
		}
	}
	check(2)
	for _, address := range []string{"", "192.0.2.3:8080"} {
		req := httptest.NewRequest("GET", "/feed/rss", nil)
		req.RemoteAddr = address
		recordFeedVisit(req)
	}
	var n int64
	if err := s.db.Model(&model.FeedVisit{}).Count(&n).Error; err != nil || n != 9 {
		t.Errorf("repeated poll, empty IP, or metadata request affected visits: %d %v", n, err)
	}
}

func TestPostgresFeedVisitLookupFailure(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	failReadsMentioning(t, db, "feed_visits", "192.0.2.1")
	recordFeedVisit(httptest.NewRequest("GET", "/feed/rss", nil))
	var n int64
	if err := db.Model(&model.FeedVisit{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("a failed lookup produced %d visits (%v)", n, err)
	}
}

func TestPostgresConcurrentFeedVisits(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	pool, err := concurrentRequestDB(t, db).DB()
	if err != nil {
		t.Fatal(err)
	}
	// Open both connections before starting. Otherwise the second connection's
	// handshake can take longer than the whole first request.
	first, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	var requests sync.WaitGroup
	start := make(chan struct{})
	for _, path := range []string{"/feed/rss", "/feed/atom"} {
		req := httptest.NewRequest("GET", path, nil)
		requests.Go(func() { <-start; recordFeedVisit(req) })
	}
	close(start)
	requests.Wait()
	var visits []model.FeedVisit
	if err := db.Find(&visits).Error; err != nil || len(visits) != 1 || visits[0].IP != "192.0.2.1" {
		t.Fatalf("concurrent feed polls stored %v (%v)", visits, err)
	}
}
