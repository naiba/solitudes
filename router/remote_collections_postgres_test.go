//go:build postgres_test

package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresRemoteCollectionRefresh(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, s, remote)
	doc := remote.note("bob", "post", "Visible post", true)
	target := doc["id"].(string)
	likes := remote.server.URL + "/notes/likes"
	doc["likes"] = likes
	replies := remote.server.URL + "/notes/discussion"
	doc["replies"] = replies
	remote.notes[replies] = map[string]any{"id": replies, "type": "Collection", "totalItems": 3}
	remote.noteFetches = &fetchTracker{}
	doc["shares"] = map[string]any{"type": "Collection", "totalItems": 0}
	remote.notes[likes] = map[string]any{"id": likes, "type": "Collection", "totalItems": 17}
	s.inbox(t, remote, "bob", map[string]any{"type": "Create", "actor": remote.actor("bob"), "id": target + "/activity", "object": doc})
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", target).Error; err != nil {
		t.Fatal(err)
	}
	if post.LikeCount != nil || post.ShareCount == nil || *post.ShareCount != 0 {
		t.Fatal("unknown and zero conflated")
	}
	for i, n := range []int{17, 17, 17, 0} {
		remote.mu.Lock()
		switch i {
		case 1:
			remote.notes[likes]["id"] = target
		case 2:
			delete(remote.notes, likes)
		case 3:
			remote.notes[likes] = map[string]any{"id": likes, "type": "Collection", "totalItems": 0}
		}
		remote.mu.Unlock()
		before := remote.noteFetches.started()
		if err := fetchThread(context.Background(), &post); err != nil {
			t.Fatal(err)
		}
		if i == 0 && remote.noteFetches.started()-before != 3 {
			t.Errorf("expected one read each of post, likes and replies, got %d", remote.noteFetches.started()-before)
		}
		var saved model.RemotePost
		if err := s.db.Take(&saved, "id=?", post.ID).Error; err != nil || saved.DeletedAt != nil || saved.ReplyCount == nil || *saved.ReplyCount != 3 || saved.LikeCount == nil || *saved.LikeCount != int64(n) {
			t.Fatalf("refresh %d: count %v expected %d, %v", i, saved.LikeCount, n, err)
		}
	}
}

func TestPostgresDiscussionCountParity(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	root := model.RemotePost{ObjectID: "https://social.example/root", AuthorID: "https://social.example/author", Kind: model.FollowKindFediverse, PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	child := model.RemotePost{ObjectID: root.ObjectID + "/reply", AuthorID: root.AuthorID, Kind: root.Kind, ThreadRootID: &root.ID, InReplyTo: root.ObjectID, PublishedAt: time.Now()}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	copy := model.Comment{RemotePostID: &root.ID, Source: "activitypub", RemoteID: &child.ObjectID, RemoteAuthorURL: child.AuthorID, Content: "Answer", Version: 1}
	if err := s.db.Create(&copy).Error; err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		c := model.Comment{RemotePostID: &child.ID, AccountID: &s.reader.ID, Content: "Nested", Version: 1, HeldWhileClosed: i == 1, IsSpam: i == 2}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, expected := range []int{2, 0} {
		rows, err := loadDiscussion(s.db, &root, s.reader.ID)
		if err != nil || len(rows) != expected {
			t.Fatalf("discussion size %d expected %d %v", len(rows), expected, err)
		}
		totals, err := replyCounts(s.db, s.reader.ID, []string{root.ID, child.ID})
		if err != nil || totals[root.ID] != int64(expected) || totals[child.ID] != int64(expected) {
			t.Errorf("timeline %v discussion %d %v", totals, expected, err)
		}
		if err := s.db.Model(&copy).Update("is_spam", true).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresRemotePublicPreview(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	var hits atomic.Int32
	var base string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		actor := base + "/author"
		note := func(id, body string) map[string]any {
			return map[string]any{"id": base + id, "url": base + id, "type": "Note", "attributedTo": actor, "content": body, "to": []string{activitypub.PublicAudience}}
		}
		post := note("/post", "history-sample")
		post["likes"] = map[string]any{"type": "Collection", "totalItems": 61, "items": []any{map[string]any{"type": "Like", "actor": base + "/fan", "object": base + "/post", "id": base + "/activity", "to": []string{activitypub.PublicAudience}}, map[string]any{"type": "Like", "actor": base + "/forbidden", "object": base + "/other", "id": base + "/bad"}}}
		post["shares"] = map[string]any{"type": "Collection", "id": base + "/shares", "totalItems": 2}
		var doc any
		switch r.URL.Path {
		case "/shares":
			doc = map[string]any{"id": base + "/shares", "type": "Collection", "first": base + "/shared"}
		case "/shared":
			doc = map[string]any{"id": base + "/shared", "type": "CollectionPage", "partOf": base + "/shares", "next": base + "/shared", "items": []any{
				map[string]any{"type": "Announce", "actor": base + "/booster", "object": base + "/post", "to": activitypub.PublicAudience},
				map[string]any{"type": "Announce", "actor": base + "/forbidden", "object": base + "/post", "to": actor + "/followers"},
			}}
		case "/author":
			doc = map[string]any{"id": actor, "type": "Person", "outbox": base + "/outbox", "featured": base + "/pins"}
		case "/outbox":
			hidden := note("/hidden", "forbidden")
			hidden["to"] = []string{actor + "/followers"}
			fake := note("/fake", "forbidden")
			fake["attributedTo"] = base + "/another"
			items := []any{}
			for _, o := range []any{post, hidden, fake, note("/moderated", "forbidden")} {
				items = append(items, map[string]any{"type": "Create", "actor": actor, "object": o, "to": []string{activitypub.PublicAudience}})
			}
			doc = map[string]any{"id": base + "/outbox", "type": "OrderedCollection", "orderedItems": items}
		case "/pins":
			doc = map[string]any{"id": base + "/pins", "type": "OrderedCollection", "orderedItems": []string{base + "/pinned"}}
		case "/pinned":
			doc = note("/pinned", "pinned-sample")
		case "/post":
			doc = post
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(doc)
	}))
	defer server.Close()
	base = server.URL
	source := model.FollowedSource{AccountID: s.reader.ID, Target: base + "/author", Kind: model.FollowKindFediverse, State: model.FollowStateActive, Name: "Author"}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	post := model.RemotePost{ObjectID: base + "/post", Kind: source.Kind, AuthorID: source.Target, PublishedAt: time.Now()}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(post.ID, source.Target, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{RemotePostID: &post.ID, AccountID: &s.reader.ID, Content: "moderated parent", IsSpam: true, Version: 1}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	moderated := base + "/moderated"
	if err := s.db.Create(&model.Comment{RemotePostID: &post.ID, ReplyTo: &parent.ID, RemoteID: &moderated, RemoteAuthorURL: source.Target, Content: "moderated reply", Source: "activitypub", Version: 1}).Error; err != nil {
		t.Fatal(err)
	}
	app := newAppWithRoutes(nil)
	request := func(path, token string, want int) string {
		req := httptest.NewRequest("GET", "https://example.test"+path, nil)
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), "forbidden") {
			t.Fatalf("%s %d %.180s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	history := "/following/sources/" + source.ID + "/history"
	interactions := "/following/posts/" + post.ID + "/interactions"
	for _, path := range []string{history, interactions} {
		request(path, "author-session", 404)
	}
	if hits.Load() != 0 {
		t.Fatal("read before authorization")
	}
	body := request(history, "reader-session", 200)
	if !strings.Contains(body, "history-sample") || !strings.Contains(body, "pinned-sample") {
		t.Fatal("missing public history or pin")
	}
	if body = request(interactions, "reader-session", 200); !strings.Contains(body, "· 61") || !strings.Contains(body, "/fan") || strings.Count(body, "/booster</a>") != 1 {
		t.Fatal("missing original total or visible actor")
	}
	var n int64
	if err := s.db.Model(&model.RemotePost{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("preview imported content %d %v", n, err)
	}
	if err := s.db.Model(&post).Update("visibility", model.AudienceFollowers).Error; err != nil {
		t.Fatal(err)
	}
	before := hits.Load()
	request(interactions, "reader-session", 404)
	if hits.Load() != before {
		t.Error("fetched a private collection")
	}
}

func TestPostgresOriginalStatusDetails(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	var base string
	var forged atomic.Bool
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uri := base + "/users/author/statuses/123"
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("forwarded credentials")
		}
		switch r.URL.Path {
		case "/users/author/statuses/123":
			json.NewEncoder(w).Encode(map[string]any{"id": uri, "type": "Note", "attributedTo": base + "/users/author", "to": []string{activitypub.PublicAudience}, "content": "post"})
		case "/api/v1/statuses/123":
			if forged.Load() {
				uri += "/another"
			}
			json.NewEncoder(w).Encode(map[string]any{"uri": uri, "id": "123", "visibility": "public", "favourites_count": 38, "reblogs_count": 0, "quotes_count": 1, "replies_count": 12})
		case "/api/v1/statuses/123/favourited_by":
			lists.Add(1)
			json.NewEncoder(w).Encode([]map[string]any{{"url": base + "/@fan", "display_name": "Original member"}})
		case "/api/v1/statuses/123/quotes":
			http.Error(w, "no access", 401)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	base = srv.URL
	a := base + "/users/author"
	post := model.RemotePost{ObjectID: a + "/statuses/123", Kind: model.FollowKindFediverse, AuthorID: a, PublishedAt: time.Now()}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.RemotePostRecipient{AccountID: s.reader.ID, PostID: post.ID, PublicMention: true}).Error; err != nil {
		t.Fatal(err)
	}
	app := newAppWithRoutes(nil)
	for _, invalid := range []bool{false, true} {
		forged.Store(invalid)
		req := httptest.NewRequest("GET", "https://example.test/following/posts/"+post.ID+"/interactions", nil)
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "Original member") == invalid || lists.Load() != 1 {
			t.Fatalf("wrong member visibility %t %d %d", invalid, rec.Code, lists.Load())
		}
	}
	var got model.RemotePost
	if err := s.db.First(&got, "id=?", post.ID).Error; err != nil || got.LikeCount == nil || *got.LikeCount != 38 || got.ShareCount == nil || *got.ShareCount != 0 {
		t.Fatalf("lost counts: %+v %v", got, err)
	}
}

func TestCollectionBoundaries(t *testing.T) {
	const origin = "https://social.example/posts/original"
	for _, bad := range []map[string]any{
		{"type": "Collection", "id": "https://another.example/likes", "totalItems": float64(12)},
		{"type": "Collection", "to": "https://social.example/followers", "totalItems": float64(12)},
		{"type": "Note", "totalItems": float64(12)},
		{"type": "Collection", "totalItems": -1.0},
		{"type": "Collection", "totalItems": 0.5},
		{"type": "Collection", "totalItems": 1e17},
	} {
		doc := activitypub.Object{"id": origin, "likes": bad}
		if n := collectionCount(doc, "likes"); n != nil {
			t.Errorf("accepted invalid total %v from %v", *n, bad)
		}
	}
	for _, n := range []float64{0, 42, 9007199254740991} {
		doc := activitypub.Object{"id": origin, "likes": map[string]any{"id": origin + "/likes", "type": "Collection", "totalItems": n}}
		if v := collectionCount(doc, "likes"); v == nil || *v != int64(n) {
			t.Errorf("valid total lost: %v", n)
		}
	}
	reader := newCollectionReader(t.Context(), origin, 2)
	for _, link := range []any{"https://another.example/next", map[string]any{"type": "Collection", "to": "https://social.example/users/alex", "items": []any{1}}, map[string]any{"type": "Collection", "id": origin + "/likes", "first": map[string]any{"type": "CollectionPage", "partOf": origin + "/shares", "items": []any{1}}}} {
		if got := reader.items(link, 10); len(got) != 0 || reader.remaining != 2 {
			t.Errorf("read out-of-scope page %v", got)
		}
	}
	if got := reader.items(map[string]any{"type": "OrderedCollection", "orderedItems": []any{1, 2, 3}}, 2); len(got) != 2 || !reader.incomplete {
		t.Errorf("unbounded preview: %v", got)
	}
}

func TestPostgresObservedCountOrdering(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	at := time.Now().UTC().Truncate(time.Microsecond)
	p := model.RemotePost{ObjectID: "https://social.example/post", AuthorID: "https://social.example/author", PublishedAt: at, Kind: model.FollowKindFediverse, RemoteUpdatedAt: &at}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	store := func(start, revision time.Time, key string, n float64) error {
		return storeObservedCounts(s.db, &p, activitypub.Object{"id": p.ObjectID, "attributedTo": p.AuthorID, "to": activitypub.PublicAudience, "updated": revision.Format(time.RFC3339Nano), key: map[string]any{"type": "Collection", "totalItems": n}}, start)
	}
	errs := make(chan error, 3)
	go func() { errs <- store(at, at, "likes", 10) }()
	go func() { errs <- store(at.Add(time.Second), at, "likes", 0) }()
	go func() { errs <- store(at, at, "shares", 7) }()
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if err := store(at.Add(2*time.Second), at.Add(-time.Second), "shares", 2); err != nil {
		t.Fatal(err)
	}
	var got model.RemotePost
	if err := s.db.First(&got, "id=?", p.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.LikeCount == nil || *got.LikeCount != 0 || got.ShareCount == nil || *got.ShareCount != 7 || got.QuoteCount != nil || got.LikeCountAt == nil || !got.LikeCountAt.Equal(at.Add(time.Second)) || got.ShareCountAt == nil || !got.ShareCountAt.Equal(at) {
		t.Fatalf("lost partial or newer observation %+v", got)
	}
	if staleCounts(&got, at.Add(threadFetchCooldown-time.Microsecond)) || !staleCounts(&got, at.Add(threadFetchCooldown)) {
		t.Fatal("per-field refresh boundary lost")
	}
}
