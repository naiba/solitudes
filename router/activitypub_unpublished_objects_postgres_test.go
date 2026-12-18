//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// switchActivityPub turns the site's ActivityPub switch on or off for the
// rest of the test.
func switchActivityPub(t *testing.T, on bool) {
	t.Helper()
	previous := solitudes.System.Config().Federation.ActivityPubDisabled
	solitudes.System.Config().Federation.ActivityPubDisabled = !on
	t.Cleanup(func() { solitudes.System.Config().Federation.ActivityPubDisabled = previous })
}

// What is taken down while ActivityPub is switched off is withdrawn all
// the same: the Creates still waiting go, and a Delete waits for the
// switch to come back on. Withdrawals were skipped while it was off, and
// a Create waiting for a retry sent an article made private, or a
// comment under it, to its followers' servers once it was back on.
func TestPostgresWhatIsTakenDownWhileActivityPubIsOffIsWithdrawn(t *testing.T) {
	for _, takeDown := range []string{"made private", "deleted"} {
		t.Run(takeDown, func(t *testing.T) {
			site, save := editorSite(t)
			status, commentID := postComment(t, site, "A comment sent before the switch")
			if status != http.StatusOK || commentID == "" {
				t.Fatalf("comment: %d %q", status, commentID)
			}
			if err := federateArticle(&site.post, "Create"); err != nil {
				t.Fatal(err)
			}
			if len(queuedPayloads(t, site.db, "Create", articleObjectID(site.post.ID))) != 1 || len(queuedPayloads(t, site.db, "Create", commentObjectID(commentID))) != 1 {
				t.Fatal("the Creates were not queued")
			}
			// Waiting for a retry, as when the followers' server was down.
			if err := site.db.Model(&model.FediverseDelivery{}).Where("true").Update("next_attempt_at", time.Now().Add(time.Hour)).Error; err != nil {
				t.Fatal(err)
			}
			switchActivityPub(t, false)
			if takeDown == "deleted" {
				if err := deleteArticleByID(&site.author, site.post.ID, nil); err != nil {
					t.Fatal(err)
				}
			} else if status := save(articleForm(site.post, model.VisibilityPrivate, "go,web")); status != http.StatusOK {
				t.Fatalf("making the article private: %d", status)
			}
			solitudes.System.Config().Federation.ActivityPubDisabled = false
			for _, id := range []string{articleObjectID(site.post.ID), commentObjectID(commentID)} {
				if creates := queuedPayloads(t, site.db, "Create", id); len(creates) != 0 {
					t.Errorf("%s: %d Creates still queued", id, len(creates))
				}
				if deletes := queuedPayloads(t, site.db, "Delete", id); len(deletes) != 1 {
					t.Errorf("%s: %d Deletes queued, want 1", id, len(deletes))
				}
			}
		})
	}
}

// Before a Create or Update goes out, its object is checked as it is now:
// one that is no longer published (made private, deleted, or of an
// earlier generation) is dropped. The queue trusted that every withdrawal
// had taken back what was queued; one that did not (switched off, a
// delivery an administrator retried) sent what was taken down.
func TestPostgresACreateOfWhatIsNoLongerPublishedIsNotSent(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFakeFediverseServer(t)
	inbox := remote.server.URL + "/inbox"
	// Rebuilding an article before delivery also checks its follower
	// audience. Give every generation the same authorized destination.
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: remote.server.URL + "/users/bob", Inbox: inbox}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := actorKey(site.author.ID); err != nil {
		t.Fatal(err)
	}
	private := model.Article{Title: "Private now", Slug: "private-now", Content: "secret", AuthorID: &site.author.ID, Visibility: model.VisibilityPrivate, TemplateID: solitudes.ArticleTemplateID}
	if err := site.db.Create(&private).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("federation_generation", 1).Error; err != nil {
		t.Fatal(err)
	}
	queue := func(kind, objectID string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"type": kind, "actor": actorID(site.author.ID), "object": map[string]any{"id": objectID, "type": "Article"}})
		if err := site.db.Create(&model.FediverseDelivery{AccountID: site.author.ID, Inbox: inbox, Payload: string(payload), Activity: kind + " Article",
			ObjectID: objectID, NextAttemptAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	queue("Create", articleObjectID(private.ID))
	queue("Update", articleObjectID(private.ID))
	queue("Create", articleObjectID(site.post.ID))       // generation 0, withdrawn
	queue("Create", articleObjectID(site.post.ID)+"/g1") // the current one
	queue("Create", articleObjectID("00000000-0000-4000-8000-000000000000"))
	deliverDueActivities()
	var sent []string
	remote.mu.Lock()
	for _, body := range remote.bodies {
		var activity map[string]any
		if err := json.Unmarshal(body, &activity); err != nil {
			t.Fatal(err)
		}
		object, _ := activity["object"].(map[string]any)
		sent = append(sent, activity["type"].(string)+" "+object["id"].(string))
	}
	remote.mu.Unlock()
	if len(sent) != 1 || sent[0] != "Create "+articleObjectID(site.post.ID)+"/g1" {
		t.Fatalf("sent %v, want only the Create of the current generation", sent)
	}
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d deliveries left, want the unpublished ones dropped", left)
	}
}
