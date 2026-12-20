//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"gorm.io/gorm"
)

func TestPostgresArticleNotificationHistory(t *testing.T) {
	for _, mode := range []string{"paused", "limit"} {
		t.Run(mode, func(t *testing.T) {
			s := newFediverseTestSite(t)
			other := newWebmentionReceiver(t)
			target := other.server.URL + "/original"
			link := "[original](" + target + ")"
			a := s.post
			save := func(content string) {
				a.Content = content
				if err := sendArticleWebmentions(&a, false); err != nil {
					t.Fatal(err)
				}
			}
			send := func() {
				var row model.OutgoingWebmention
				if err := s.db.Take(&row, "target=? AND status='pending'", target).Error; err != nil {
					t.Fatal(err)
				}
				client := newFediverseClient()
				defer client.CloseIdleConnections()
				sendOutgoingWebmention(client, &row, &serverLocks{})
				if got := other.drain(); len(got) != 1 || !strings.HasSuffix(got[0], target) {
					t.Fatal(got)
				}
			}
			var prefix string
			if mode == "limit" {
				for i := 1; i < 100; i++ {
					prefix += fmt.Sprintf("[link](%s/post/%d) ", other.server.URL, i)
				}
			}
			save(prefix + link)
			send()
			if mode == "paused" {
				solitudes.System.Config().Federation.WebmentionDisabled = true
				save("removed")
				save(link)
				solitudes.System.Config().Federation.WebmentionDisabled = false
			} else {
				prefix = "[extra](" + other.server.URL + "/extra) " + prefix
				save(prefix + link)
			}
			var rememberedDuringEdit, pending int64
			if err := s.db.Model(&model.SentWebmention{}).Where("target=?", target).Count(&rememberedDuringEdit).Error; err != nil || rememberedDuringEdit != 1 {
				t.Errorf("history %d: %v", rememberedDuringEdit, err)
			}
			if mode == "paused" {
				send()
			} else if err := s.db.Model(&model.OutgoingWebmention{}).Where("status='pending'").Count(&pending).Error; err != nil || pending != 100 {
				t.Fatal(pending, err)
			}
			save(prefix + "removed")
			var row model.OutgoingWebmention
			var remembered int64
			if err := s.db.Take(&row, "target=?", target).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Model(&model.SentWebmention{}).Where("target=?", target).Count(&remembered).Error; err != nil {
				t.Fatal(err)
			}
			if remembered != 0 || row.Status != model.OutgoingWebmentionPending {
				t.Fatalf("removal: %d links, status %s", remembered, row.Status)
			}
			send()
		})
	}
}

func TestPostgresRetainedFeedIdentity(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	now := time.Now()
	old := now.Add(-60 * 24 * time.Hour)
	for _, mode := range []string{"images", "guid", "redirect", "aged"} {
		source := "https://example.org/feed/" + mode
		link := "https://example.org/item/" + mode
		a := &gofeed.Item{Link: link, GUID: "A", Title: "first", Enclosures: []*gofeed.Enclosure{{URL: link + ".jpg", Type: "image/jpeg"}}}
		if mode == "aged" {
			a.PublishedParsed = &old
		}
		if err := storeFeedFrom(source, source, &gofeed.Feed{Items: []*gofeed.Item{a}}, now, true); err != nil {
			t.Fatal(err)
		}
		var p model.RemotePost
		if err := s.db.Take(&p, "url=?", link).Error; err != nil || !strings.Contains(p.Attachments, link+".jpg") {
			t.Fatal(err, p)
		}
		c := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "discussion"}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		final := source
		items := []*gofeed.Item{a}
		switch mode {
		case "images":
			a.Image = &gofeed.Image{URL: "https://example.org/inline.jpg"}
			a.Enclosures = append(a.Enclosures, a.Enclosures[0])
			a.Content = "<img src='https://example.org/inline.jpg'>"
		case "guid":
			a.GUID = ""
			if err := storeFeedItems(source, &gofeed.Feed{Items: items}, now, false); err != nil {
				t.Fatal(err)
			}
			a.GUID = "A"
			items = append(items, &gofeed.Item{Link: link, GUID: "B", Title: "other"})
		default:
			final = link
		}
		a.Title = "edited"
		if err := s.db.Transaction(func(tx *gorm.DB) error {
			if err := protectRedirectedFeedLinks(tx, source, final); err != nil {
				return err
			}
			return storeFeedFromIn(tx, source, final, &gofeed.Feed{Items: items}, now, false)
		}); err != nil {
			t.Fatal(err)
		}
		var kept model.RemotePost
		if err := s.db.Take(&kept, "id=? AND EXISTS(SELECT 1 FROM comments c WHERE c.remote_post_id=remote_posts.id AND c.id=?)", p.ID, c.ID).Error; err != nil {
			t.Fatal(err)
		}
		var titles []string
		if err := s.db.Model(&model.RemotePost{}).Where("feed_digest=?", model.FeedDigest(source)).Pluck("title", &titles).Error; err != nil {
			t.Fatal(err)
		}
		want := 1
		if mode == "guid" {
			want = 2
		}
		if len(titles) != want || kept.Title != "edited" || mode == "images" && (!strings.Contains(kept.Content, "inline.jpg") || strings.Count(kept.Attachments, link+".jpg") != 1 || strings.Contains(kept.Attachments, "inline.jpg")) || final == link && kept.URL != "" {
			t.Errorf("%s: %v, retained %s %s %s", mode, titles, kept.Title, kept.Content, kept.Attachments)
		}
	}
}

func TestPostgresFollowedActorRefresh(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	src := model.FollowedSource{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: bob, Name: "PreviousRemoteName", State: model.FollowStateActive}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []model.FollowedSource{
		{AccountID: s.author.ID, Kind: model.FollowKindFeed, Target: bob + "/feed", State: model.FollowStateActive},
		{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: r.actor("carol"), State: model.FollowStatePending},
		{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: r.actor("dave"), State: model.FollowStateRefused},
	} {
		if err := s.db.Create(&excluded).Error; err != nil {
			t.Fatal(err)
		}
	}
	s.app.Get("/ap/users/:id/:collection", fediverseCollection)
	status, body, _ := s.get(t, "/ap/users/"+s.author.ID+"/following", activitypub.ContentType)
	var collection struct {
		Total int   `json:"totalItems"`
		Items []any `json:"orderedItems"`
	}
	if status != 200 || json.Unmarshal([]byte(body), &collection) != nil || collection.Total != 1 || len(collection.Items) != 0 || strings.Contains(string(body), bob) {
		t.Error(status, body)
	}
	s.inbox(t, r, "bob", map[string]any{"id": bob + "/update", "type": "Update", "actor": bob, "object": map[string]any{"id": bob, "type": "Person"}})
	var actor model.RemoteActor
	if err := s.db.Take(&actor, "id=?", bob).Error; err != nil {
		t.Fatal(err)
	}
	code, html, _ := s.page(t, "GET", "/following/sources?group=all", "author-session", nil)
	if code != 200 || actor.Name != "Bob Remote" || strings.Contains(html, src.Name) || !strings.Contains(html, actor.Name) {
		t.Error(code, actor.Name, strings.Contains(html, src.Name))
	}
}

func TestPostgresFeedBlockedDuringPoll(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	var once sync.Once
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "127.0.0.1"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/source" {
			http.Redirect(w, req, "http://127.0.0.1:"+strings.Split(req.Host, ":")[1]+"/final", 302)
			return
		}
		if req.Header.Get("If-None-Match") == "skipped" {
			w.WriteHeader(304)
			return
		}
		once.Do(func() {
			if err := s.db.Create(&block).Error; err != nil {
				t.Error(err)
			}
		})
		w.Header().Set("ETag", "skipped")
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, "<rss version='2.0'><channel><title>News</title><item><guid>entry</guid><title>retry</title></item></channel></rss>")
	}))
	defer server.Close()
	source := model.FeedSource{URL: strings.Replace(server.URL, "127.0.0.1", "localhost", 1) + "/source", NextFetchAt: time.Now()}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	load := func() {
		if err := s.db.Take(&source, "url=?", source.URL).Error; err != nil {
			t.Fatal(err)
		}
	}
	load()
	pollFeed(&source)
	load()
	once.Do(func() { t.Fatal("no final request") })
	if block.ID == "" || source.LastFetchedAt != nil || source.ETag != "" || source.ProtectedDestination != "" || source.LastError == "" || source.FailureKind != "policy" {
		t.Errorf("blocked poll: %+v", source)
	}
	checkFeedTitles(t, s.db, source.URL, nil)
	if err := s.db.Delete(&block).Error; err != nil {
		t.Fatal(err)
	}
	pollFeed(&source)
	load()
	if source.ETag != "skipped" || source.LastFetchedAt == nil || source.FailureKind != "" {
		t.Error(source)
	}
	checkFeedTitles(t, s.db, source.URL, []string{"retry"})
}

// A block arriving between the conditional GET and import must not turn the
// rejected response into a validator that hides the edit after unblocking.
func TestPostgresBlockedFeedEditKeepsLastSuccessfulPoll(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	const originalDate = "Mon, 02 Jan 2006 15:04:05 GMT"
	const editedDate = "Tue, 03 Jan 2006 15:04:05 GMT"
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "127.0.0.1"}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/source" {
			http.Redirect(w, req, "http://127.0.0.1:"+strings.Split(req.Host, ":")[1]+"/feed", http.StatusFound)
			return
		}
		n := requests.Add(1)
		etag, modified := req.Header.Get("If-None-Match"), req.Header.Get("If-Modified-Since")
		var wantTag, wantModified string
		switch n {
		case 2, 3:
			wantTag, wantModified = "original", originalDate
		case 4:
			wantTag, wantModified = "edited", editedDate
		}
		if etag != wantTag || modified != wantModified {
			t.Errorf("poll %d sent validators %q, %q", n, etag, modified)
		}
		if n == 2 {
			if err := s.db.Create(&block).Error; err != nil {
				t.Error(err)
			}
		}
		if etag == "edited" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		title, date := "original", originalDate
		if n > 1 {
			title, date = "edited", editedDate
		}
		w.Header().Set("ETag", title)
		w.Header().Set("Last-Modified", date)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, "<rss version='2.0'><channel><title>%s</title><item><guid>entry</guid><title>%s</title></item></channel></rss>", title, title)
	}))
	defer server.Close()
	source := model.FeedSource{URL: strings.Replace(server.URL, "127.0.0.1", "localhost", 1) + "/source", NextFetchAt: time.Now()}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	load := func() model.FeedSource {
		t.Helper()
		var saved model.FeedSource
		if err := s.db.Take(&saved, "url=?", source.URL).Error; err != nil {
			t.Fatal(err)
		}
		return saved
	}
	poll := func() model.FeedSource {
		t.Helper()
		before := load()
		pollFeed(&before)
		return load()
	}
	first := poll()
	if first.LastFetchedAt == nil || first.ProtectedDestination != feedDestinationDigest(server.URL+"/feed") || first.ETag != "original" || first.LastModified != originalDate {
		t.Fatalf("first poll: %+v", first)
	}
	var entry model.RemotePost
	if err := s.db.Take(&entry, "title=?", "original").Error; err != nil {
		t.Fatal(err)
	}
	rejected := poll()
	if rejected.LastFetchedAt == nil || !first.LastFetchedAt.Equal(*rejected.LastFetchedAt) ||
		rejected.ETag != first.ETag || rejected.LastModified != first.LastModified ||
		rejected.Title != first.Title || rejected.ProtectedDestination != first.ProtectedDestination ||
		rejected.Failures != 1 || rejected.LastError == "" || rejected.LocalFailureSince != nil {
		t.Fatalf("blocked update changed the successful snapshot or failure attribution: %+v", rejected)
	}
	checkFeedTitles(t, s.db, source.URL, []string{"original"})
	if err := s.db.Delete(&block).Error; err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"recovered", "not modified"} {
		saved := poll()
		if saved.LastFetchedAt == nil || !saved.LastFetchedAt.After(*first.LastFetchedAt) || saved.Title != "edited" || saved.ETag != "edited" || saved.LastModified != editedDate || saved.Failures != 0 || saved.LastError != "" {
			t.Fatalf("%s: %+v", phase, saved)
		}
		checkFeedTitles(t, s.db, source.URL, []string{"edited"})
		if err := s.db.Take(&model.RemotePost{}, "id=? AND title=?", entry.ID, "edited").Error; err != nil {
			t.Fatal(phase, err)
		}
	}
	if requests.Load() != 4 {
		t.Errorf("got %d document requests, want 4", requests.Load())
	}
}
