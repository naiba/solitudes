//go:build postgres_test

package router

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// pauseAccount pauses an account the way syncFederationState leaves it:
// a reader again, its fediverse account paused.
func pauseAccount(db *gorm.DB, id string) error {
	return db.Model(&model.Account{}).Where("id = ?", id).Updates(map[string]any{"role": model.RoleUser, "federation_paused_at": time.Now()}).Error
}

// A paused account still withdraws what it published: Mastodon takes a
// Delete or an Undo from a suspended account. Dropped, what was deleted
// here during or just before a pause stayed on other servers for good.
// And nothing else goes out under it: a Create saved while its author was
// being paused went out under the paused account.
func TestPostgresAPausedAccountOnlyWithdraws(t *testing.T) {
	publicArticle := func(t *testing.T, site *followingTestSite) model.Article {
		t.Helper()
		article := model.Article{Title: "Published", Slug: "published-" + site.reader.ID[:8], Content: "Text.", TemplateID: solitudes.ArticleTemplateID, Version: 1,
			Visibility: model.VisibilityPublic, AuthorID: &site.reader.ID}
		if err := site.db.Create(&article).Error; err != nil {
			t.Fatal(err)
		}
		return article
	}
	t.Run("a pause keeps the queued withdrawals", func(t *testing.T) {
		site := federatedReader(t)
		article := publicArticle(t, site)
		if err := federateArticle(&article, "Create"); err != nil {
			t.Errorf("federate article: %v", err)
		}
		if err := site.db.Delete(&model.Article{}, "id = ?", article.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := federateArticle(&article, "Delete"); err != nil {
			t.Errorf("federate article: %v", err)
		}
		if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
			t.Fatal(err)
		}
		syncFederationState(site.reader.ID)
		if readerPausedAt(t, site) == nil {
			t.Fatal("not paused")
		}
		if deletes := queuedPayloads(t, site.db, "Delete", articleObjectID(article.ID)); len(deletes) != 1 {
			t.Fatalf("the Delete queued before the pause: %d, want 1", len(deletes))
		}
		var others []model.FediverseDelivery
		site.db.Where("account_id = ? AND split_part(activity, ' ', 1) <> 'Delete'", site.reader.ID).Find(&others)
		if len(others) != 1 || others[0].Activity != profileUpdateActivity {
			t.Fatalf("queued besides the Delete: %+v, want only the notice of the pause", others)
		}
	})
	t.Run("an article deleted while its author is paused is withdrawn", func(t *testing.T) {
		site, _ := editorSite(t)
		if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/reader-follower", Inbox: "https://remote.example/inbox"}).Error; err != nil {
			t.Fatal(err)
		}
		article := publicArticle(t, site)
		if err := pauseAccount(site.db, site.reader.ID); err != nil {
			t.Fatal(err)
		}
		if err := deleteArticleByID(&site.author, article.ID, nil); err != nil {
			t.Fatal(err)
		}
		if deletes := queuedPayloads(t, site.db, "Delete", articleObjectID(article.ID)); len(deletes) != 1 {
			t.Fatalf("Deletes of the article: %d, want 1", len(deletes))
		}
	})
	t.Run("a paused account's queue sends only its withdrawals", func(t *testing.T) {
		site := newFollowingTestSite(t, "indie")
		remote := newFakeFediverseServer(t)
		inbox := []string{remote.server.URL + "/users/alice/inbox"}
		for _, kind := range []string{"Create", "Delete"} {
			if err := enqueueDelivery(site.reader.ID, inbox, map[string]any{"id": "https://example.test/" + kind, "type": kind, "actor": actorID(site.reader.ID),
				"object": map[string]any{"id": "https://example.test/note-" + kind, "type": "Note"}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := pauseAccount(site.db, site.reader.ID); err != nil {
			t.Fatal(err)
		}
		deliverDueActivities()
		var kinds []string
		for _, delivery := range remote.deliveries() {
			kinds = append(kinds, delivery.Type())
		}
		if len(kinds) != 1 || kinds[0] != "Delete" {
			t.Fatalf("sent from the paused account: %v, want only the Delete", kinds)
		}
		var left int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("account_id = ?", site.reader.ID).Count(&left).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if left != 0 {
			t.Fatalf("deliveries left: %d", left)
		}
	})
	t.Run("an account first seen unable to publish by the queue keeps its withdrawals", func(t *testing.T) {
		// Its right was taken while ActivityPub was off: never paused, the
		// queue pauses it (see mayStillSend).
		site := federatedReader(t)
		remote := newFakeFediverseServer(t)
		if err := enqueueDelivery(site.reader.ID, []string{remote.server.URL + "/users/alice/inbox"}, map[string]any{"id": "https://example.test/withdrawn",
			"type": "Delete", "actor": actorID(site.reader.ID), "object": "https://example.test/withdrawn-note"}); err != nil {
			t.Fatal(err)
		}
		if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
			t.Fatal(err)
		}
		deliverDueActivities()
		deliverDueActivities()
		deletes := 0
		for _, delivery := range remote.deliveries() {
			if delivery.Type() == "Delete" {
				deletes++
			}
		}
		if readerPausedAt(t, site) == nil || deletes != 1 {
			t.Fatalf("paused %v, Deletes sent %d, want paused and 1", readerPausedAt(t, site), deletes)
		}
	})
	t.Run("an article saved while its author is paused", func(t *testing.T) {
		site, save := editorSite(t)
		changeBeforeLocking(t, site.db, "accounts", func(db *gorm.DB) {
			if err := pauseAccount(db, site.author.ID); err != nil {
				t.Error(err)
			}
		})
		// The author changed after the save was prepared: it is refused as
		// changed meanwhile (the editor keeps the text), nothing saved.
		if status := save(articleForm(site.post, model.VisibilityPublic, "go,web")); status != http.StatusConflict {
			t.Fatalf("saving the article: %d, want 409", status)
		}
		var stored model.Article
		if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil || strings.Join(stored.Tags, ",") != strings.Join(site.post.Tags, ",") {
			t.Fatalf("the article after the refused save: tags %v, want %v (%v)", stored.Tags, site.post.Tags, err)
		}
		if updates := queuedPayloads(t, site.db, "Update", articleObjectID(site.post.ID)); len(updates) != 0 {
			t.Fatalf("Updates queued under the paused author: %d", len(updates))
		}
	})
	t.Run("a comment written while its writer is paused", func(t *testing.T) {
		site, _ := editorSite(t)
		changeBeforeLocking(t, site.db, "accounts", func(db *gorm.DB) {
			if err := pauseAccount(db, site.reader.ID); err != nil {
				t.Error(err)
			}
		})
		status, id := postComment(t, site, "Written while paused")
		if status != http.StatusOK || id == "" {
			t.Fatalf("comment: %d %q", status, id)
		}
		var creates int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id LIKE ?", commentObjectID(id)+"%").Count(&creates).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if creates != 0 {
			t.Fatalf("Creates queued under the paused writer: %d", creates)
		}
	})
}
