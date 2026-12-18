//go:build postgres_test

package router

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A blocked account on a server that is not blocked leaves its follows
// with a Reject its server takes, and gets nothing else: neither what was
// queued for its own inbox, nor what is queued for it later. Its follows
// were only deleted here: its server still counted them, and public posts
// delivered to the shared inbox for other followers reached it as well.
func TestPostgresABlockedAccountLeavesItsFollowsWithAReject(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFakeFediverseServer(t)
	alice, bob := remote.actorID(), remote.server.URL+"/users/bob"
	shared := remote.server.URL + "/inbox"
	for _, follower := range []model.FediverseFollower{
		{AccountID: site.author.ID, ActorID: alice, Inbox: alice + "/inbox", SharedInbox: shared, FollowID: alice + "#follow/1"},
		{AccountID: site.author.ID, ActorID: bob, Inbox: bob + "/inbox", SharedInbox: shared, FollowID: bob + "#follow/1"},
	} {
		if err := site.db.Create(&follower).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := actorKey(site.author.ID); err != nil {
		t.Fatal(err)
	}
	// Cached as its Follow cached it; blocked accounts stay cached (see
	// model.PruneUnusedRemoteActors), and their inbox with them.
	if err := site.db.Create(&model.RemoteActor{ID: alice, Inbox: alice + "/inbox", SharedInbox: shared, FetchedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	author := actorID(site.author.ID)
	queue := func(inbox, id string) {
		t.Helper()
		if err := enqueueDelivery(site.author.ID, []string{inbox}, map[string]any{"id": author + "#" + id, "type": "Create", "actor": author,
			"object": map[string]any{"id": author + "#note-" + id, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
	}
	queue(alice+"/inbox", "for-alice")
	queue(shared, "for-the-server")
	if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: alice}).Error; err != nil {
		t.Fatal(err)
	}
	if err := cleanUpAfterBlocks(); err != nil {
		t.Fatal(err)
	}
	var followers []string
	if err := site.db.Model(&model.FediverseFollower{}).Order("actor_id").Pluck("actor_id", &followers).Error; err != nil {
		t.Fatal(err)
	}
	if len(followers) != 1 || followers[0] != bob {
		t.Fatalf("followers after the block: %v, want only bob", followers)
	}
	var queued []model.FediverseDelivery
	if err := site.db.Order("created_at").Find(&queued).Error; err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, row := range queued {
		kinds[row.Inbox] += row.Activity + ";"
	}
	if kinds[alice+"/inbox"] != "Reject Follow;" || kinds[shared] != "Create Note;" {
		t.Fatalf("queued after the block: %v, want the Reject for alice and the server's Create", kinds)
	}
	// Queued for alice later (a delivery prepared before the block was
	// saved): refused when it is due.
	queue(alice+"/inbox", "late")
	deliverDueActivities()
	got := map[string][]string{}
	remote.mu.Lock()
	for i, request := range remote.received {
		var activity map[string]any
		if err := json.Unmarshal(remote.bodies[i], &activity); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
		object, _ := activity["object"].(map[string]any)
		got[request.URL.Path] = append(got[request.URL.Path], activity["type"].(string)+" "+object["id"].(string))
	}
	remote.mu.Unlock()
	if len(got["/users/alice/inbox"]) != 1 || got["/users/alice/inbox"][0] != "Reject "+alice+"#follow/1" || len(got["/inbox"]) != 1 {
		t.Fatalf("delivered: %v, want only the Reject to alice and the Create to the shared inbox", got)
	}
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("next_attempt_at <= ?", time.Now().Add(time.Minute)).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("deliveries left: %d", left)
	}
}
