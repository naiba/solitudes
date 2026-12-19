//go:build postgres_test

package router

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A moderation action that finds its object already so changes nothing,
// and records nothing: hiding a hidden response, blocking a blocked image
// or unblocking one not blocked each left a record of a change that never
// was, burying the ones that matter.
func TestPostgresModerationThatChangesNothingIsNotRecorded(t *testing.T) {
	db, admin, _, article := batchFixture(t)
	previousDir := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previousDir })
	app := batchTestApp(&admin)
	app.Post("/admin/webmentions/{id}/{action}", moderateWebmention)
	app.Post("/admin/image-cache/{name}/{action}", moderateImageCache)

	mention := model.Webmention{ArticleID: article.ID, Source: "https://other.example/post", Target: "https://example.test/batch-story", Status: model.WebmentionVerified}
	if err := db.Create(&mention).Error; err != nil {
		t.Fatal(err)
	}
	image := &imageCacheEntry{URL: "https://other.example/picture.png", FetchedAt: time.Now(), AccessedAt: time.Now()}
	image.Name = imageCacheName(image.URL)
	if err := writeImageEntry(image); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		path    string
		records int
	}{
		{"/admin/webmentions/" + mention.ID + "/hide", 1},
		{"/admin/webmentions/" + mention.ID + "/hide", 0},
		{"/admin/webmentions/" + mention.ID + "/show", 1},
		{"/admin/image-cache/" + image.Name + "/unblock", 0},
		{"/admin/image-cache/" + image.Name + "/block", 1},
		{"/admin/image-cache/" + image.Name + "/block", 0},
		{"/admin/image-cache/" + image.Name + "/unblock", 1},
	} {
		status, body, events := sendAdminRequest(t, db, app, http.MethodPost, step.path, "", nil)
		if status != http.StatusNoContent || len(events) != step.records {
			t.Fatalf("%s: %d %s, records %+v, want %d", step.path, status, body, events, step.records)
		}
		for _, event := range events {
			if event.Outcome != "success" || event.ActorID != admin.ID {
				t.Fatalf("%s: record %+v", step.path, event)
			}
		}
	}
	var stored model.Webmention
	if err := db.Take(&stored, "id = ?", mention.ID).Error; err != nil || stored.IsSpam {
		t.Fatalf("the response after hiding and showing it: %+v %v", stored, err)
	}
	if status, _, _ := sendAdminRequest(t, db, app, http.MethodPost, "/admin/webmentions/00000000-0000-4000-8000-000000000000/hide", "", nil); status != http.StatusNotFound {
		t.Fatalf("hiding a missing response: %d, want 404", status)
	}
}

// A moderation decision is saved with its audit record, or not at all:
// recorded after its commit, a change whose record failed was saved with
// nobody to answer for it.
func TestPostgresAModerationIsSavedOnlyWithItsRecord(t *testing.T) {
	db, admin, _, article := batchFixture(t)
	app := batchTestApp(&admin)
	app.Delete("/admin/webmentions/{id}", deleteWebmention)
	mention := model.Webmention{ArticleID: article.ID, Source: "https://other.example/post", Target: "https://example.test/batch-story", Status: model.WebmentionVerified}
	if err := db.Create(&mention).Error; err != nil {
		t.Fatal(err)
	}
	comment := model.Comment{Nickname: "Reader", Content: "hello", Version: 1, ArticleID: &article.ID}
	if err := db.Create(&comment).Error; err != nil {
		t.Fatal(err)
	}
	failInserts(t, db, "audit_events")
	if status, _, _ := sendAdminRequest(t, db, app, http.MethodDelete, "/admin/webmentions/"+mention.ID, "", nil); status != http.StatusInternalServerError {
		t.Fatalf("deleting a response whose record failed: %d, want 500", status)
	}
	if err := db.Take(&model.Webmention{}, "id = ?", mention.ID).Error; err != nil {
		t.Fatalf("the response was deleted without its record: %v", err)
	}
	if status, _, _ := postBatch(t, db, app, "comments", "delete", comment.ID); status != http.StatusInternalServerError {
		t.Fatalf("failed audit: %d", status)
	}
	if err := db.Take(&model.Comment{}, "id = ?", comment.ID).Error; err != nil {
		t.Fatalf("the comment was deleted without its record: %v", err)
	}
}

// Deleting one article from the editor is saved with its audit record:
// written after the deletion's commit, a failed record left an article
// gone with nobody to answer for it.
func TestPostgresAnArticleDeletionIsSavedOnlyWithItsRecord(t *testing.T) {
	db, admin, _, article := batchFixture(t)
	app := batchTestApp(&admin)
	app.Delete("/admin/articles", deleteArticle)
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previousSearch := solitudes.System.Search
	solitudes.System.Search = index
	t.Cleanup(func() { solitudes.System.Search = previousSearch })
	const actor = "https://reader.example/users/alice"
	grant := model.QuoteGrant{AccountID: admin.ID, Target: articleObjectIDOf(&article), Actor: actor,
		Inbox: actor + "/inbox", RequestID: actor + "/requests/quote", Quote: actor + "/notes/quote", State: "approved"}
	if err := db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}
	checkGrant := func(state string, withdrawals int) {
		t.Helper()
		var stored model.QuoteGrant
		if err := db.Take(&stored, "id=?", grant.ID).Error; err != nil || stored.State != state {
			t.Fatalf("quote state %q, want %q: %v", stored.State, state, err)
		}
		stamp := quoteStamp(grant.ID)
		deletes := queuedPayloads(t, db, "Delete", stamp)
		if len(deletes) != withdrawals || len(deletes) > 0 && activitypub.ID(deletes[0]["object"]) != stamp {
			t.Fatalf("quote withdrawals for %s: %v, want %d", stamp, deletes, withdrawals)
		}
	}
	failInserts(t, db, "audit_events")
	if status, body, _ := sendAdminRequest(t, db, app, http.MethodDelete, "/admin/articles?id="+article.ID, "", nil); status != http.StatusInternalServerError {
		t.Fatalf("deleting an article whose record failed: %d %s, want 500", status, body)
	}
	if err := db.Take(&model.Article{}, "id = ?", article.ID).Error; err != nil {
		t.Fatalf("the article was deleted without its record: %v", err)
	}
	checkGrant("approved", 0)
	if err := db.Callback().Create().Remove("test:fail-inserts-audit_events"); err != nil {
		t.Fatal(err)
	}
	status, body, events := sendAdminRequest(t, db, app, http.MethodDelete, "/admin/articles?id=%7B"+article.ID+"%7D", "", nil)
	if status >= 400 || len(events) != 1 || events[0].Action != "article.delete" || events[0].TargetID != article.ID || events[0].ActorID != admin.ID {
		t.Fatalf("deleting the article: %d %s, records %+v", status, body, events)
	}
	if err := db.Take(&model.Article{}, "id = ?", article.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("query after deletion: %v, want article not found", err)
	}
	checkGrant("revoked", 1)
}
func TestPostgresStaleAdminAndUnchangedModeration(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	db := site.db
	app := batchTestApp(&site.author)
	app.Post("/admin/users/{id}/role", setUserRole)
	app.Post("/admin/users/{id}/clear", adminClearUserProfile)
	post := model.RemotePost{ObjectID: "https://source.example/posts/old", AuthorID: "https://source.example/alice", PublishedAt: time.Now(), DeletedAt: &site.post.CreatedAt}
	if err := db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	status, result, events := postBatch(t, db, app, "remote-posts", "delete", post.ID)
	if status != 200 || result.Unchanged != 1 || len(events) != 0 {
		t.Errorf("already withdrawn %d %+v %+v", status, result, events)
	}
	for _, tc := range []struct {
		path string
		want int
	}{{"/admin/fediverse/posts/purge", 200}, {"/admin/users/" + site.reader.ID + "/following/clear", 303}} {
		if code, _, _ := site.page(t, http.MethodPost, tc.path, "author-session", url.Values{"host": {"source.example"}}); code != tc.want {
			t.Errorf("%s %d", tc.path, code)
		}
	}
	app.Post("/admin/purge", purgeRemotePosts)
	for _, tc := range []struct {
		path, body string
		want       int
	}{{"/admin/purge", "host=source.example", 200}, {"/admin/users/" + site.reader.ID + "/clear", "confirm=clear", 303}} {
		code, _, records := sendAdminRequest(t, db, app, "POST", tc.path, "application/x-www-form-urlencoded", []byte(tc.body))
		if code != tc.want || len(records) != 0 {
			t.Errorf("%s %d %+v", tc.path, code, records)
		}
	}
	mention := model.Webmention{ArticleID: site.post.ID, Source: "https://a.test/x", Target: "https://example.test/story", Status: model.WebmentionVerified}
	if err := db.Create(&mention).Error; err != nil {
		t.Fatal(err)
	}
	status, result, events = postBatch(t, db, app, "webmentions", "hide", "{"+mention.ID+"}")
	if status != 200 || result.Done != 1 || len(events) != 1 || events[0].TargetID != mention.ID {
		t.Errorf("canonical id %d %+v %+v", status, result, events)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", site.author.ID).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	status, _, events = sendAdminRequest(t, db, app, "POST", "/admin/users/"+site.reader.ID+"/role", "application/x-www-form-urlencoded", []byte("role=user"))
	var target model.Account
	if err := db.Take(&target, "id=?", site.reader.ID).Error; err != nil || target.Role != model.RoleAdmin || len(events) != 1 || events[0].Outcome != "denied" {
		t.Errorf("role %s records %+v %v", target.Role, events, err)
	}
	if status != 403 {
		t.Errorf("demotion by former admin: %d", status)
	}
}

func TestPostgresLongModerationRechecksOperator(t *testing.T) {
	for _, table := range []string{"followed_sources", "remote_posts"} {
		t.Run(table, func(t *testing.T) {
			s := newFollowingTestSite(t, "indie")
			app := batchTestApp(&s.author)
			app.Post("/admin/fediverse/posts/purge", purgeRemotePosts)
			app.Post("/admin/users/{id}/following/clear", clearMemberFollows)
			path := "/admin/fediverse/posts/purge"
			for _, suffix := range []string{"one", "two"} {
				target := "https://remote.example/" + suffix
				var row any = &model.RemotePost{ObjectID: target, AuthorID: target, PublishedAt: time.Now()}
				if table == "followed_sources" {
					row = &model.FollowedSource{Target: target, AccountID: s.reader.ID, Kind: model.FollowKindFeed}
					path = "/admin/users/" + s.reader.ID + "/following/clear"
				}
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			changed := false
			if err := s.db.Callback().Create().After("gorm:create").Register("demote_after_first_removal", func(tx *gorm.DB) {
				if changed || tx.Statement.Table != "audit_events" {
					return
				}
				changed = true
				if err := tx.Session(&gorm.Session{NewDB: true}).Model(&model.Account{}).Where("id=?", s.author.ID).Update("role", model.RoleUser).Error; err != nil {
					t.Error(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			status, _, events := sendAdminRequest(t, s.db, app, "POST", path, "application/x-www-form-urlencoded", []byte("host=remote.example"))
			var n int64
			if err := s.db.Table(table).Count(&n).Error; err != nil || n != 1 || !changed || status != 403 || len(events) != 2 || events[0].Outcome != "success" || events[1].Outcome != "denied" {
				t.Errorf("%s remained %d status %d events %+v %v", table, n, status, events, err)
			}
		})
	}
}
