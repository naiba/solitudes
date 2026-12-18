//go:build postgres_test

package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// temporaryImageCache points the image cache at a fresh directory and
// returns how to cache an address and whether it is still cached.
func temporaryImageCache(t *testing.T) (cache func(string), cached func(string) bool) {
	t.Helper()
	previousDir := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previousDir })
	cache = func(raw string) {
		t.Helper()
		name := imageCacheName(raw)
		if err := writeImageEntry(&imageCacheEntry{Name: name, URL: raw, Type: "image/png", Size: 3, FetchedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(imageDataPath(name), []byte("png"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cached = func(raw string) bool {
		_, err := os.Stat(imageMetaPath(imageCacheName(raw)))
		return err == nil
	}
	return cache, cached
}

// A deleted remote account's picture leaves the cache: it was forgotten
// while the account's row still named it, so it always counted as shown.
func TestPostgresDeletedRemoteAccountTakesItsPicture(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	cache, cached := temporaryImageCache(t)
	actor := "https://remote.example/users/bob"
	icon := "https://remote.example/media/bob.png"
	cache(icon)
	if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: actor + "/inbox", Icon: icon, FetchedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	remoteID := "https://remote.example/notes/1"
	if err := site.db.Create(&model.Comment{Nickname: "Bob", Content: "hi", Source: "activitypub", RemoteID: &remoteID, RemoteAuthorURL: actor,
		RemoteAvatar: icon, ArticleID: &site.post.ID}).Error; err != nil {
		t.Fatal(err)
	}
	removeRemoteActor(actor)
	if cached(icon) {
		t.Fatal("the deleted account's picture stayed cached")
	}
}

// Responses go with their article, and their authors' pictures with them.
func TestPostgresDeletedArticleTakesItsResponsesPictures(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	cache, cached := temporaryImageCache(t)
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previousSearch := solitudes.System.Search
	solitudes.System.Search = index
	t.Cleanup(func() { solitudes.System.Search = previousSearch })
	photo := "https://alice.example/alice.png"
	cache(photo)
	if err := site.db.Create(&model.Webmention{ArticleID: site.post.ID, Source: "https://alice.example/reply", Target: "https://example.test/" + site.post.Slug,
		Status: model.WebmentionVerified, Type: "reply", AuthorPhoto: photo, NextCheckAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := deleteArticleByID(&site.author, site.post.ID, nil); err != nil {
		t.Fatal(err)
	}
	if cached(photo) {
		t.Fatal("the picture of a response to the deleted article stayed cached")
	}
}

// A response an administrator deletes, or one its source took back,
// takes its author's picture.
func TestPostgresRemovedResponseTakesItsPicture(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	cache, cached := temporaryImageCache(t)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusGone) }))
	t.Cleanup(source.Close)
	response := func(name string) (model.Webmention, string) {
		t.Helper()
		photo := "https://" + name + ".example/photo.png"
		cache(photo)
		mention := model.Webmention{ArticleID: site.post.ID, Source: source.URL + "/" + name, Target: "https://example.test/" + site.post.Slug,
			Status: model.WebmentionVerified, Type: "reply", AuthorPhoto: photo, NextCheckAt: time.Now()}
		if err := site.db.Create(&mention).Error; err != nil {
			t.Fatal(err)
		}
		return mention, photo
	}
	deleted, deletedPhoto := response("deleted")
	batched, batchedPhoto := response("batched")
	withdrawn, withdrawnPhoto := response("withdrawn")
	if err := deleteWebmentionByID(deleted.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := batchOperations["webmentions"]["delete"].run(&site.author, batched.ID, noBatchRecord); err != nil {
		t.Fatal(err)
	}
	// Its source is gone (410): the response is removed when checked again.
	if err := site.db.Model(&withdrawn).Updates(map[string]any{"needs_check": true, "next_check_at": time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(source.Client())
	var left int64
	if err := site.db.Model(&model.Webmention{}).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatalf("%d responses left", left)
	}
	for name, photo := range map[string]string{"deleted": deletedPhoto, "batch-deleted": batchedPhoto, "withdrawn": withdrawnPhoto} {
		if cached(photo) {
			t.Errorf("the %s response's picture stayed cached", name)
		}
	}
}

// The hourly cleanup of followed posts and of cached remote accounts takes
// the pictures only they showed.
func TestPostgresRemoteContentCleanupTakesItsPictures(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	cache, cached := temporaryImageCache(t)
	icon, postImage := "https://stray.example/icon.png", "https://social.example/media/old.png"
	cache(icon)
	cache(postImage)
	old := time.Now().Add(-60 * 24 * time.Hour)
	if err := site.db.Create(&model.RemoteActor{ID: "https://stray.example/users/relay", Inbox: "https://stray.example/inbox", Icon: icon, FetchedAt: old}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemotePost{ObjectID: "https://social.example/notes/old", Kind: model.FollowKindFediverse, AuthorName: "Lin",
		Content: "<p><img src=\"" + postImage + "\" alt=\"\"></p>", PublishedAt: old, CreatedAt: old}).Error; err != nil {
		t.Fatal(err)
	}
	if err := pruneRemoteContent(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	var actors, posts int64
	if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", "https://stray.example/users/relay").Count(&actors).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Model(&model.RemotePost{}).Where("object_id = ?", "https://social.example/notes/old").Count(&posts).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if actors != 0 || posts != 0 {
		t.Fatalf("cleanup kept the account %d and the post %d", actors, posts)
	}
	if cached(icon) || cached(postImage) {
		t.Fatalf("pictures stayed cached: account %v, post %v", cached(icon), cached(postImage))
	}
}

func TestPostgresReclaimReplacedImages(t *testing.T) {
	s, r := newGroupMessageSite(t)
	cache, cached := temporaryImageCache(t)
	old := []string{"https://media.example/public.png", "https://media.example/private.png", "https://media.example/avatar.png"}
	shared := "https://media.example/shared.png"
	fresh := "https://media.example/fresh.png"
	cache(fresh)
	for _, raw := range append(old, shared) {
		cache(raw)
		entry, err := readImageEntry(imageCacheName(raw))
		if err != nil {
			t.Fatal(err)
		}
		entry.FetchedAt = time.Now().Add(-2 * imageCacheFreshFor)
		if err := writeImageEntry(entry); err != nil {
			t.Fatal(err)
		}
	}
	actor := &model.RemoteActor{ID: r.actor("bob")}
	for i, name := range []string{"public", "private"} {
		n := r.note("bob", name, `before <img src="`+old[i]+`">`, i == 0)
		if i == 1 {
			n["to"] = []string{actorID(s.reader.ID)}
		}
		p, ok := readRemotePost(n, actor)
		if !ok || p.IsPrivate() != (i == 1) || !strings.Contains(p.Content, old[i]) {
			t.Fatal(p)
		}
		if err := s.db.Create(p).Error; err != nil {
			t.Fatal(err)
		}
		n["content"] = `after <img src="` + shared + `">`
		n["updated"] = "2026-01-01T00:00:00Z"
		if err := updateFollowedPost(n, actor); err != nil {
			t.Fatal(err)
		}
		var edited model.RemotePost
		if err := s.db.Take(&edited, "id=?", p.ID).Error; err != nil || !strings.Contains(edited.Content, shared) {
			t.Fatal(err, edited.Content)
		}
	}
	target := "https://example.test/" + s.post.Slug
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="` + target + `">story</a>`))
	}))
	t.Cleanup(source.Close)
	m := model.Webmention{ArticleID: s.post.ID, Source: source.URL + "/reply", Target: target, Status: model.WebmentionVerified, Type: "reply", AuthorPhoto: old[2], NeedsCheck: true, NextCheckAt: time.Now().Add(-time.Minute)}
	if err := s.db.Create(&m).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(source.Client())
	var verified model.Webmention
	if err := s.db.Take(&verified, "id=?", m.ID).Error; err != nil || verified.AuthorPhoto != "" || verified.NeedsCheck || verified.Status != model.WebmentionVerified {
		t.Fatal(err, verified)
	}
	pruneImageCache()
	for _, raw := range old {
		if _, err := os.Stat(imageDataPath(imageCacheName(raw))); cached(raw) || !os.IsNotExist(err) {
			t.Error("old image", raw, err)
		}
	}
	if !cached(shared) || !cached(fresh) {
		t.Error("removed live or fresh image")
	}
}
