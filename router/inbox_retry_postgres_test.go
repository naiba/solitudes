//go:build postgres_test

package router

import (
	"net/http"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// The inbox refuses (400) only what is wrong with the activity itself.
// What it could not save (a database that failed for a moment) is answered
// 503 with Retry-After: answered 400, the sender dropped the activity for
// good, as a 4xx tells it to.
func TestPostgresInboxAsksToRetryWhatItCouldNotSave(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	post := func(activity map[string]any) *http.Response {
		t.Helper()
		response, err := testRequest(site.app, remote.signed(t, "bob", "/inbox", activity))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response
	}
	if response := post(map[string]any{"id": bob + "#follows/x", "type": "Follow", "actor": bob, "object": bob}); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("a follow of an account not on this site: %d", response.StatusCode)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: bob, Inbox: bob + "/inbox", FollowID: bob + "#follows/1"}).Error; err != nil {
		t.Fatal(err)
	}
	failWrites(t, site.db, "fediverse_followers")
	response := post(map[string]any{"id": bob + "#undo-1", "type": "Undo", "actor": bob,
		"object": map[string]any{"id": bob + "#follows/1", "type": "Follow", "actor": bob, "object": actorID(site.author.ID)}})
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		t.Fatalf("an unfollow the database could not save: %d, Retry-After %q", response.StatusCode, response.Header.Get("Retry-After"))
	}
}

// An Undo may name the follow it withdraws by its id alone, without
// embedding it: the follower was kept, and still sent everything.
func TestPostgresAnUndoNamingAFollowByItsIdUnfollows(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	for _, follower := range []model.FediverseFollower{
		{AccountID: site.author.ID, ActorID: bob, Inbox: bob + "/inbox", FollowID: bob + "#follows/1"},
		// Someone else's follow with the same id stays: only its sender
		// may withdraw it.
		{AccountID: site.author.ID, ActorID: remote.actor("carol"), Inbox: remote.actor("carol") + "/inbox", FollowID: bob + "#follows/1"},
	} {
		if err := site.db.Create(&follower).Error; err != nil {
			t.Fatal(err)
		}
	}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": bob + "#undo-1", "type": "Undo", "actor": bob, "object": bob + "#follows/1"})); status != http.StatusAccepted {
		t.Fatalf("undo: %d %s", status, body)
	}
	var left []string
	site.db.Model(&model.FediverseFollower{}).Order("actor_id").Pluck("actor_id", &left)
	if len(left) != 1 || left[0] != remote.actor("carol") {
		t.Fatalf("followers after bob's undo: %v", left)
	}
}
