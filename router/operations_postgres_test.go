//go:build postgres_test

package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
)

func operationalRequest(app http.Handler, method, path, session string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Origin", "https://example.test")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if session != "" {
		r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	return w
}

func TestPostgresOperationalEndpoints(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
		t.Fatal(err)
	}
	provider := activeOIDCProvider
	t.Cleanup(func() { activeOIDCProvider = provider })
	app := newApp()
	for _, path := range []string{"/-/live", "/-/ready"} {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			w := operationalRequest(app, method, path, "", nil)
			if method == "POST" && w.Code != 405 || method != "POST" && (w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || method == "HEAD" && w.Body.Len() != 0) {
				t.Errorf("%s %s: %d %s", method, path, w.Code, w.Header().Get("Cache-Control"))
			}
		}
	}
	src := model.FeedSource{URL: "https://news.example/feed?token=feed-secret", NextFetchAt: time.Now().Add(time.Hour), Failures: 3, ETag: "known"}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	f := model.FollowedSource{AccountID: s.reader.ID, Target: src.URL, Kind: model.FollowKindFeed, State: model.FollowStateFailing}
	if err := s.db.Create(&f).Error; err != nil {
		t.Fatal(err)
	}
	path := "/admin/feeds/" + f.ID + "/refresh"
	if w := operationalRequest(app, "POST", path, "reader-session", nil); w.Code != 403 {
		t.Errorf("editor refresh %d", w.Code)
	}
	for _, id := range []string{uuid.NewString(), "unknown"} {
		if w := operationalRequest(app, "POST", "/admin/feeds/"+id+"/refresh", "author-session", nil); w.Code != 404 {
			t.Errorf("absent feed reported as scheduled: %d", w.Code)
		}
	}
	for _, status := range []int{202, 409} {
		w := operationalRequest(app, "POST", path, "author-session", nil)
		if w.Code != status || strings.Contains(w.Body.String(), "feed-secret") {
			t.Errorf("refresh %d want %d", w.Code, status)
		}
	}
	var got model.FeedSource
	if err := s.db.Take(&got, "url=?", src.URL).Error; err != nil || got.NextFetchAt.After(time.Now()) || got.Failures != 3 || got.ETag != "known" {
		t.Error("lost poll state or did not schedule", err)
	}
	form := url.Values{"content": {"[missing](/read/" + s.post.ID + "/poll)\n\n![lost](/upload/missing-image.png)"}, "visibility": {"public"}}
	if w := operationalRequest(app, "POST", "/admin/publish/check", "reader-session", form); w.Code != http.StatusForbidden {
		t.Errorf("editor used admin preflight: %d", w.Code)
	}
	w := operationalRequest(app, "POST", "/account/publish/check", "reader-session", form)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"poll"`) || !strings.Contains(w.Body.String(), `"image"`) {
		t.Errorf("preflight %d", w.Code)
	}
}

func TestPostgresWorkerOwnership(t *testing.T) {
	dsn := os.Getenv("SOLITUDES_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("dedicated PostgreSQL required")
	}
	ctx := t.Context()
	owner, err := workerLease(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	if competing, err := workerLease(ctx, dsn); err == nil {
		competing.Close(ctx)
		t.Fatal("two owners acquired one queue")
	}
	if err := owner.Close(ctx); err != nil {
		t.Fatal(err)
	}
	successor, err := workerLease(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := successor.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresOperationHistory(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	if err := db.AutoMigrate(&model.OperationDay{}); err != nil {
		t.Fatal(err)
	}
	previousDays, previousSaved, previousSamples := operations.days, savedDays, operationSnapshot()
	operations.days = nil
	savedDays = make(map[string]runtimeCounters)
	t.Cleanup(func() {
		operations.days = previousDays
		savedDays = previousSaved
		operations.samples = previousSamples
	})
	now := time.Now().UTC()
	previous := uuid.NewString()
	for _, age := range []int{0, 1, 29, 30} {
		row := model.OperationDay{Instance: previous, Day: now.AddDate(0, 0, -age).Format(time.DateOnly), OperationCounts: model.OperationCounts{Delivered: 3, Rejected: 1, Verified: 1, BadSignature: 1, LastVerified: now.Unix()}}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	recordDelivery(40*time.Millisecond, true, false)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := flushHistory(db.WithContext(cancelled), now); err == nil {
		t.Fatal("failed write was acknowledged")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			recordDelivery(time.Millisecond, false, true)
			if err := flushHistory(db, now); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for range 2 {
		if err := flushHistory(db, now); err != nil {
			t.Fatal(err)
		}
	}
	var rows []model.OperationDay
	if err := db.Order("day").Find(&rows).Error; err != nil || len(rows) != 4 || rows[0].Day != now.AddDate(0, 0, -29).Format(time.DateOnly) {
		t.Fatalf("retention %+v %v", rows, err)
	}
	var row model.OperationDay
	if err := db.Take(&row, "instance=?", processID).Error; err != nil || row.Deferred != 8 || row.Delivered != 1 || row.DeliveryTime != 48*time.Millisecond {
		t.Fatal(row, err)
	}
	var h runtimeHealth
	if err := h.readHistory(db, now); err != nil {
		t.Fatal(err)
	}
	if len(h.History) != 7 || h.History[0].Sent != 4 || h.History[0].SendErrors != 9 || h.History[0].SendRate != "30.8%" || h.History[1].ReceiveRate != "50.0%" || h.History[2].SendRate != "—" || h.LastSent == "—" || h.LastInbound == "—" {
		t.Fatalf("incorrect daily totals: %+v", h)
	}
}

func TestPostgresPublishCheckVisibility(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Post("/account/publish/check", requirePublishRole, checkArticleLinks)
	closed := time.Now().Add(-time.Hour)
	poll := model.Article{Title: "closed", Slug: "closed-poll", ObjectType: "Question", Content: "vote", TemplateID: solitudes.ArticleTemplateID, Visibility: model.VisibilityPublic, NotePoll: &model.Poll{Choices: []string{"A", "B"}, Counts: []int64{2, 1}, EndsAt: &closed}}
	if err := s.db.Create(&poll).Error; err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	newFediverseClient = func() *http.Client {
		return &http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != "HEAD" || req.URL.Host != "visible.example" || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" || req.Referer() != "" {
				t.Errorf("unexpected request %s %s", req.Method, req.URL)
			}
			calls.Add(1)
			status := 200
			switch req.URL.Path {
			case "/gone":
				status = 410
			case "/denied":
				status = 403
			}
			return &http.Response{StatusCode: status, Body: http.NoBody, Request: req, Header: http.Header{"Content-Type": {"text/html"}}}, nil
		})}
	}
	post := func(content, visibility, session string, status int) linkReport {
		t.Helper()
		code, body, _ := s.page(t, "POST", "/account/publish/check", session, url.Values{"content": {content}, "visibility": {visibility}})
		if code != status || strings.Contains(body, "secret") {
			t.Fatalf("got %d expected %d", code, status)
		}
		var result linkReport
		if status == 200 {
			if err := json.Unmarshal([]byte(body), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	draft := "[poll](/read/" + poll.ID + "/poll)\n\n[ok](/hello-fediverse)\n\n[bad](https://visible.example/gone?secret=1)\n\n[duplicate](https://visible.example/gone?secret=1#anchor)\n\n![not image](https://visible.example/image)\n\n[needs login](https://visible.example/denied)\n\n```access:private\n[hidden](https://secret.example/)\n```\n"
	for _, visibility := range []string{"private", "members", "editors"} {
		if result := post(draft, visibility, "reader-session", 200); !result.Restricted || result.Checked != 0 {
			t.Error("checked restricted draft")
		}
	}
	post(draft, "", "reader-session", 400)
	post(draft, "public", "", 403)
	if calls.Load() != 0 {
		t.Fatal("restricted content left the site")
	}
	r := post(draft, "public", "reader-session", 200)
	if calls.Load() != 3 || r.Checked != 5 || len(r.Warnings) != 3 || r.Warnings[0].Status != 410 || r.Warnings[1].Reason != "format" || r.Warnings[2].Reason != "unknown" {
		t.Fatalf("warnings %+v calls %d", r, calls.Load())
	}
	if err := s.db.Model(&poll).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	r = post("[hidden](/read/"+poll.ID+"/poll)", "public", "author-session", 200)
	if len(r.Warnings) != 1 || r.Warnings[0].Kind != "poll" || r.Warnings[0].Reason != "missing" {
		t.Error(r)
	}
	var many strings.Builder
	for i := 0; i < articleCheckLimit+5; i++ {
		fmt.Fprintf(&many, "[link](https://visible.example/%d)\n\n", i)
	}
	r = post(many.String(), "public", "reader-session", 200)
	if r.Skipped != 5 || r.Checked != articleCheckLimit || calls.Load() != int32(3+articleCheckLimit) {
		t.Error("unbounded scan", r, calls.Load())
	}
}

func TestPostgresManualRefreshConcurrency(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Post("/admin/feeds/{id}/refresh", requireAdmin, refreshFeed)
	src := model.FeedSource{URL: "https://reader.example/feed", NextFetchAt: time.Now().Add(time.Hour)}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	follow := model.FollowedSource{Kind: model.FollowKindFeed, AccountID: s.reader.ID, Target: src.URL, State: model.FollowStateActive}
	if err := s.db.Create(&follow).Error; err != nil {
		t.Fatal(err)
	}
	path := "/admin/feeds/" + follow.ID + "/refresh"
	// Deliver the earliest request to PostgreSQL last. Using a timestamp
	// sampled in the HTTP handler accepts it again after a newer request.
	entered, release := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	if err := s.db.Callback().Update().Before("gorm:begin_transaction").Register("delay_first_refresh", func(tx *gorm.DB) {
		if tx.Statement.Table == "feed_sources" && paused.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	request := func() {
		code, _, _ := s.page(t, "POST", path, "author-session", nil)
		switch code {
		case 202:
			accepted.Add(1)
		case 409:
		default:
			t.Error(code)
		}
	}
	first := make(chan struct{})
	go func() { defer close(first); request() }()
	select {
	case <-entered:
	case <-first:
		t.Fatal("initial refresh did not update the source")
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("initial refresh did not reach PostgreSQL")
	}
	var group sync.WaitGroup
	for range 5 {
		group.Go(request)
	}
	group.Wait()
	close(release)
	<-first
	if accepted.Load() != 1 {
		t.Fatal("duplicate or missed refresh", accepted.Load())
	}
	var requests atomic.Int32
	newFediverseClient = func() *http.Client {
		return &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			if status, _, _ := s.page(t, "POST", path, "author-session", nil); status != 409 {
				t.Error("rescheduled live poll", status)
			}
			return &http.Response{StatusCode: 503, Request: r, Body: http.NoBody}, nil
		})}
	}
	pollDueFeeds(time.Now())
	pollDueFeeds(time.Now())
	var got model.FeedSource
	if err := s.db.Take(&got, "url=?", src.URL).Error; err != nil || requests.Load() != 1 || got.Failures != 1 || got.FailureKind != "origin" {
		t.Error(requests.Load(), got, err)
	}
}

func TestPostgresDiscussionInterruptedReply(t *testing.T) {
	newFollowingTestSite(t, "indie")
	var called atomic.Bool
	newFediverseClient = func() *http.Client {
		return &http.Client{Transport: requestTransport(func(*http.Request) (*http.Response, error) {
			called.Store(true)
			panic("interrupted reply")
		})}
	}
	c := threadCrawl{ctx: t.Context(), seen: map[string]bool{}}
	found := c.items(activitypub.Object{"items": []any{"https://remote.example/reply"}}, "https://remote.example/post")
	if !called.Load() || len(found) != 0 || len(c.withdrawn) != 0 || !egress.IsLocal(c.localErr) {
		t.Errorf("interrupted discussion was marked complete: called=%v found=%v withdrawn=%v err=%v", called.Load(), found, c.withdrawn, c.localErr)
	}
}
