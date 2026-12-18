//go:build postgres_test

package router

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// Many cached pictures are checked together. Deleting an article checked
// every picture of its comments one by one, each check reading the
// comments, followed posts and introductions in full: an article answered
// by a few hundred fediverse accounts took half a minute to delete.
func TestPostgresImageReferenceChecksReadTheTablesOncePerBatch(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	previousDir := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previousDir })
	db := site.db
	articleID := site.post.ID
	create := func(row any) {
		t.Helper()
		if err := db.Omit("Account", "Article", "RemotePost").Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	const count = 120
	var addresses []string
	wantKept := map[string]bool{}
	for i := 0; i < count; i++ {
		// An underscore and a query with & check the text search: LIKE
		// treats _ as any character, and stored HTML writes & as &amp;.
		raw := fmt.Sprintf("https://images.example/batch_%03d.png?w=1&h=%d", i, i)
		addresses = append(addresses, raw)
		name := imageCacheName(raw)
		if err := writeImageEntry(&imageCacheEntry{Name: name, URL: raw, Type: "image/png", Size: 3, FetchedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(imageDataPath(name), []byte("png"), 0o600); err != nil {
			t.Fatal(err)
		}
		kept := true
		switch i % 10 {
		case 0:
			remoteID := fmt.Sprintf("https://social.example/statuses/avatar-%d", i)
			create(&model.Comment{Nickname: "Lin", ArticleID: &articleID, Source: "activitypub", RemoteID: &remoteID, RemoteAvatar: raw, Content: "plain"})
		case 1:
			create(&model.RemoteActor{ID: fmt.Sprintf("https://social.example/users/u%d", i), Icon: raw})
		case 2:
			create(&model.FollowedSource{AccountID: site.author.ID, Kind: model.FollowKindFeed, Target: fmt.Sprintf("https://blog%d.example/feed.xml", i), Icon: raw})
		case 3:
			create(&model.RemotePost{ObjectID: fmt.Sprintf("https://social.example/statuses/icon-%d", i), Kind: model.FollowKindFediverse, AuthorIcon: raw, PublishedAt: time.Now()})
		case 4:
			create(&model.Webmention{ArticleID: articleID, Source: fmt.Sprintf("https://site%d.example/reply", i), Target: "https://example.test/hello-fediverse", AuthorPhoto: raw})
		case 5:
			create(&model.Comment{Nickname: "Ada", AccountID: &site.author.ID, ArticleID: &articleID, Markdown: true, Content: "![p](" + raw + ")"})
		case 6:
			create(&model.RemotePost{ObjectID: fmt.Sprintf("https://social.example/statuses/content-%d", i), Kind: model.FollowKindFediverse,
				Content: fmt.Sprintf(`<p><img src="https://images.example/batch_%03d.png?w=1&amp;h=%d" alt=""></p>`, i, i), PublishedAt: time.Now()})
		case 7:
			if err := db.Model(&site.reader).Update("bio", site.reader.Bio+" ![b]("+raw+")").Error; err != nil {
				t.Fatal(err)
			}
			site.reader.Bio += " ![b](" + raw + ")"
		case 9:
			create(&model.RemotePost{ObjectID: fmt.Sprintf("https://social.example/photos/%d", i), Kind: model.FollowKindFediverse, Attachments: model.EncodeAttachments([]remoteAttachment{{URL: raw}}), PublishedAt: time.Now()})
		case 8:
			// Only a longer address that contains this one is shown.
			create(&model.Comment{Nickname: "Ada", AccountID: &site.author.ID, ArticleID: &articleID, Markdown: true, Content: "![p](" + raw + "0)"})
			kept = false
		}
		wantKept[raw] = kept
	}

	var mu sync.Mutex
	reads := 0
	countRead := func(*gorm.DB) {
		mu.Lock()
		reads++
		mu.Unlock()
	}
	for _, callbacks := range []interface {
		Register(string, func(*gorm.DB)) error
	}{db.Callback().Query().Before("gorm:query"), db.Callback().Row().Before("gorm:row"), db.Callback().Raw().Before("gorm:raw")} {
		if err := callbacks.Register("count_image_reference_reads", countRead); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		db.Callback().Query().Remove("count_image_reference_reads")
		db.Callback().Row().Remove("count_image_reference_reads")
		db.Callback().Raw().Remove("count_image_reference_reads")
	})

	forgetCachedImages(addresses)

	for _, raw := range addresses {
		_, err := readImageEntry(imageCacheName(raw))
		if (err == nil) != wantKept[raw] {
			t.Errorf("%s: cached %v, want %v", raw, err == nil, wantKept[raw])
		}
	}
	// One read of the picture columns and one of each text column per
	// batch of addresses; one by one it was four reads per address.
	batches := (count + imageReferenceBatchSize - 1) / imageReferenceBatchSize
	if reads > 4*batches {
		t.Fatalf("%d reads for %d addresses, want at most %d", reads, count, 4*batches)
	}
}
