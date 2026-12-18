//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Pictures leave the image cache, copy and record, when the introduction or
// comment that showed them changes or goes, unless something else on the
// site still shows the same address. Blocked records stay.
func TestPostgresImageCacheFollowsTheContentThatUsesIt(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	previousDir := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previousDir })
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previousSearch := solitudes.System.Search
	solitudes.System.Search = index
	t.Cleanup(func() { solitudes.System.Search = previousSearch })
	site.pages.Post("/account/profile", requireAccount, updateAccountProfile)
	site.pages.Post("/admin/users/{id}/clear-profile", requireAdmin, adminClearUserProfile)

	const host = "https://images.example"
	address := func(name string) string { return host + "/" + name }
	// An underscore and a query with & check the text search: LIKE treats _
	// as any character, and stored HTML writes & as &amp;.
	only, shared, sharedWithPost := address("only_mine.png"), address("shared.png"), address("post.png?w=1&h=2")
	commentOnly, commentShared, blocked := address("comment.png"), address("comment-shared.png"), address("blocked.png")
	articlePicture, remoteAvatar := address("article-comment.png"), address("avatar.png")
	cache := func(raw string) {
		t.Helper()
		name := imageCacheName(raw)
		if err := writeImageEntry(&imageCacheEntry{Name: name, URL: raw, Type: "image/png", Size: 3, FetchedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(imageDataPath(name), []byte("png"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cached := func(raw string) bool {
		_, metaErr := os.Stat(imageMetaPath(imageCacheName(raw)))
		_, dataErr := os.Stat(imageDataPath(imageCacheName(raw)))
		return metaErr == nil && dataErr == nil
	}
	for _, raw := range []string{only, shared, sharedWithPost, commentOnly, commentShared, articlePicture, remoteAvatar} {
		cache(raw)
	}
	cache(blocked)
	if err := removeImageCacheEntry(imageCacheName(blocked), true); err != nil {
		t.Fatal(err)
	}

	// Morgan's introduction shows three pictures; Ada's shows one of them,
	// and a followed post shows another.
	if err := site.db.Model(&site.reader).Update("bio", "Me: ![a]("+only+") ![b]("+shared+") ![c]("+sharedWithPost+")").Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&site.author).Update("bio", "Hi ![b]("+shared+")").Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemotePost{ObjectID: "https://social.example/statuses/1", Kind: model.FollowKindFediverse,
		AuthorName: "Lin", Content: `<p><img src="https://images.example/post.png?w=1&amp;h=2" alt=""></p>`, PublishedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	status, _, _ := site.page(t, http.MethodPost, "/account/profile", "reader-session", url.Values{"nickname": {"Morgan"}, "username": {"morgan"}, "bio": {"No pictures now."}})
	if status != http.StatusSeeOther {
		t.Fatalf("profile update: %d", status)
	}
	if cached(only) || !cached(shared) || !cached(sharedWithPost) {
		t.Fatalf("after the profile change: only %v, shared %v, shared with a post %v", cached(only), cached(shared), cached(sharedWithPost))
	}
	// Ada's introduction cleared by an administrator: her picture is unused now.
	if status, _, _ := site.page(t, http.MethodPost, "/admin/users/"+site.author.ID+"/clear-profile", "author-session", url.Values{"confirm": {"clear"}}); status != http.StatusSeeOther {
		t.Fatalf("clear profile: %d", status)
	}
	if cached(shared) {
		t.Fatal("a picture no introduction shows stayed cached")
	}

	// Comments: deleting one removes what only it showed; a picture another
	// comment shows, and a blocked record, stay.
	articleID := site.post.ID
	mine := model.Comment{Nickname: "Morgan", AccountID: &site.reader.ID, ArticleID: &articleID, Markdown: true,
		Content: "![c](" + commentOnly + ") ![s](" + commentShared + ") ![x](" + blocked + ")"}
	theirs := model.Comment{Nickname: "Ada", AccountID: &site.author.ID, ArticleID: &articleID, Markdown: true, Content: "Same: ![s](" + commentShared + ")"}
	for _, comment := range []*model.Comment{&mine, &theirs} {
		if err := site.db.Omit("Account", "Article", "RemotePost").Create(comment).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := removeComment(mine, nil); err != nil {
		t.Fatal(err)
	}
	if entry, err := readImageEntry(imageCacheName(blocked)); cached(commentOnly) || !cached(commentShared) || err != nil || !entry.Blocked {
		t.Fatalf("after deleting the comment: only %v, shared %v, blocked record %+v %v", cached(commentOnly), cached(commentShared), entry, err)
	}

	// Deleting the article deletes its comments and their pictures.
	remoteID := "https://social.example/statuses/answer"
	answer := model.Comment{Nickname: "Lin", ArticleID: &articleID, Source: "activitypub", RemoteID: &remoteID, RemoteAvatar: remoteAvatar, Content: "plain"}
	pictured := model.Comment{Nickname: "Ada", AccountID: &site.author.ID, ArticleID: &articleID, Markdown: true, Content: "![p](" + articlePicture + ")"}
	for _, comment := range []*model.Comment{&answer, &pictured} {
		if err := site.db.Omit("Account", "Article", "RemotePost").Create(comment).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteArticleByID(&site.author, site.post.ID, nil); err != nil {
		t.Fatal(err)
	}
	if cached(articlePicture) || cached(commentShared) || cached(remoteAvatar) {
		t.Fatalf("after deleting the article: %v %v %v", cached(articlePicture), cached(commentShared), cached(remoteAvatar))
	}
}
