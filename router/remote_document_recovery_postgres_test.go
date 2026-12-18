//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresAnnounceOriginRecovery(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	sender := newFollowableServer(t)
	bob := sender.actor("bob")
	if err := s.db.Create(&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: bob, State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	var failure atomic.Int32
	var hits atomic.Int32
	// Hold both retry fetches until neither can take the existing-post shortcut.
	fetching := make(chan struct{}, 2)
	resume := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		base := "http://" + r.Host
		path := r.URL.Path
		author := base + "/author/" + strings.Split(path, "/")[2]
		if strings.HasPrefix(path, "/notes/invalid") {
			json.NewEncoder(w).Encode(map[string]any{"type": "Tombstone", "id": base + path, "attributedTo": author})
			return
		}
		if code := failure.Load(); code != 0 && (strings.HasPrefix(path, "/notes/post") || strings.HasPrefix(path, "/author/")) {
			w.WriteHeader(int(code))
			return
		}
		if path == "/notes/post503" {
			select {
			case fetching <- struct{}{}:
			case <-resume:
			}
			select {
			case <-resume:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", activitypub.ContentType)
		if strings.HasPrefix(path, "/author/") {
			json.NewEncoder(w).Encode(map[string]any{"type": "Person", "id": author, "inbox": author + "/inbox", "name": "Carol"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"type": "Note", "id": base + path, "content": "public note " + path, "attributedTo": author, "to": []string{activitypub.PublicAudience}})
	}))
	defer origin.Close()
	for _, part := range []string{"post", "actor", "invalid"} {
		for _, code := range []int{503, 429, 408, 404, 410, 403} {
			name := fmt.Sprintf("%s%d", part, code)
			obj := origin.URL + "/notes/" + name
			aid := bob + "/announces/" + name
			boost := map[string]any{"id": aid, "actor": bob, "object": obj, "type": "Announce", "to": []string{activitypub.PublicAudience}}
			send := func() int {
				res, err := testRequest(s.app, sender.signed(t, "bob", "/inbox", boost))
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode == 503 && res.Header.Get("Retry-After") == "" {
					t.Error("missing Retry-After")
				}
				return res.StatusCode
			}
			check := func(wantPosts, wantOrigins int64) {
				t.Helper()
				var p, n int64
				if err := s.db.Model(&model.RemotePost{}).Where("object_id=?", obj).Count(&p).Error; err != nil {
					t.Fatal(err)
				}
				if err := s.db.Model(&model.RemotePostOrigin{}).Where("source=? AND announce_id=?", bob, aid).Count(&n).Error; err != nil {
					t.Fatal(err)
				}
				status, body, _ := s.page(t, "GET", "/following", "reader-session", nil)
				visible := strings.Contains(body, "public note /notes/"+name)
				t.Logf("%s posts=%d origins=%d visible=%t", name, p, n, visible)
				if status != 200 || p != wantPosts || n != wantOrigins || visible != (wantOrigins == 1) {
					t.Fatal(status, p, n, visible)
				}
			}
			failure.Store(int32(code))
			hits.Store(0)
			want := 503
			if part == "invalid" || code == 403 || code == 404 || code == 410 {
				want = 202
			}
			if got := send(); got != want || hits.Load() == 0 || part == "invalid" && hits.Load() != 1 {
				t.Errorf("%s: %d, want %d, hits %d", name, got, want, hits.Load())
			}
			check(0, 0)
			if want == 202 {
				continue
			}
			failure.Store(0)
			if name == "post503" {
				requests := []*http.Request{sender.signed(t, "bob", "/inbox", boost), sender.signed(t, "bob", "/inbox", boost)}
				results := make(chan int, len(requests))
				for _, req := range requests {
					go func() {
						rec := httptest.NewRecorder()
						s.app.ServeHTTP(rec, req)
						results <- rec.Code
					}()
				}
				deadline := time.After(5 * time.Second)
			waitForFetches:
				for range requests {
					select {
					case <-fetching:
					case <-deadline:
						t.Error("the two retries did not reach the origin together")
						break waitForFetches
					}
				}
				close(resume)
				for range requests {
					if status := <-results; status != http.StatusAccepted {
						t.Errorf("concurrent retry: %d", status)
					}
				}
			} else if send() != http.StatusAccepted {
				t.Fatal(name)
			}
			check(1, 1)
			if err := s.db.Take(&model.RemotePostOrigin{}, "source=? AND announce_id=? AND post_id IN (?)", bob, aid,
				s.db.Model(&model.RemotePost{}).Select("id").Where("object_id=? AND author_id=?", obj, origin.URL+"/author/"+name)).Error; err != nil {
				t.Fatalf("%s: origin does not reference the author's post: %v", name, err)
			}
			if send() != http.StatusAccepted {
				t.Fatal(name)
			}
			check(1, 1)
			// An already accepted retry may arrive again after Undo. The
			// original post remains cached, but the boost must stay gone.
			s.inbox(t, sender, "bob", map[string]any{"id": bob + "/undo/" + name, "type": "Undo", "actor": bob, "object": boost})
			check(1, 0)
			if send() != http.StatusAccepted {
				t.Fatal(name)
			}
			check(1, 0)
		}
	}
}

func TestPostgresPlainBacklinkRecheck(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	createWebmentionArticle(t, db, "story?", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	const target = "https://example.test/story"
	var page atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := page.Load().(string)
		typ := "text/plain"
		if strings.HasPrefix(body, "<") {
			typ = "text/html"
		}
		w.Header().Set("Content-Type", typ)
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	for i, item := range []string{"Have you read " + target + "?", "Have you read " + target + "?!", target + ".", target + "?copy=2", target + "%3F", "<a href='" + target + "?'>story</a>", "<a href='" + target + "'>story</a>?", "Have you read (" + target + ")?", target + "?", target + "!"} {
		src := fmt.Sprintf("%s/%d", server.URL, i)
		notify := func() {
			if code, b := postWebmention(t, app, src, target); code != 202 {
				t.Fatal(code, b)
			}
			verifyDueWebmentions(server.Client())
		}
		page.Store(target)
		notify()
		var original model.Webmention
		if err := db.Take(&original, "source=? AND article_id=? AND status=?", src, a.ID, model.WebmentionVerified).Error; err != nil {
			t.Fatal(err)
		}
		page.Store(item)
		notify()
		var rows []model.Webmention
		if err := db.Where("source=?", src).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		want := 1
		if strings.Contains(item, "?copy=") || strings.Contains(item, "%3F") || strings.Contains(item, "story?'") {
			want = 0
		}
		if len(rows) != want {
			t.Errorf("%q: %d rows want %d", item, len(rows), want)
		}
		if len(rows) > 0 && (rows[0].ID != original.ID || rows[0].NeedsCheck || rows[0].Status != model.WebmentionVerified) {
			t.Fatal(rows)
		}
	}
	for _, suffix := range []string{"?", "?copy=2", "%3F"} {
		status, _ := postWebmention(t, app, server.URL+"/target", target+suffix)
		want := 400
		if suffix == "%3F" {
			want = 202
		}
		if status != want {
			t.Error(suffix, status)
		}
	}
}
