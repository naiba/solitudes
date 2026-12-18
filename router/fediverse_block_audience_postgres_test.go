//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// queueRaw queues an activity for one inbox as the queue stores it.
func queueRaw(t *testing.T, site *followingTestSite, accountID, inbox string, activity map[string]any) {
	t.Helper()
	if activity["type"] == "Follow" {
		request := model.FollowedSource{AccountID: accountID, Kind: model.FollowKindFediverse, State: model.FollowStatePending, Target: activity["object"].(string), FollowActivityID: activity["id"].(string)}
		if err := site.db.Create(&request).Error; err != nil {
			t.Fatal(err)
		}
	}
	prepared, err := prepareDelivery(accountID, []string{inbox}, activity)
	if err != nil {
		t.Fatal(err)
	}
	if err := site.db.Transaction(prepared.storeIn); err != nil {
		t.Fatal(err)
	}
}

// deliveredTo lists what a fake server received, as "path type object".
func deliveredTo(t *testing.T, remote *fakeFediverseServer) []string {
	t.Helper()
	remote.mu.Lock()
	defer remote.mu.Unlock()
	var got []string
	for i, request := range remote.received {
		var activity map[string]any
		if err := json.Unmarshal(remote.bodies[i], &activity); err != nil {
			t.Fatal(err)
		}
		object := activity["object"]
		if embedded, ok := object.(map[string]any); ok {
			object = embedded["id"]
		}
		got = append(got, request.URL.Path+" "+activity["type"].(string)+" "+object.(string))
	}
	return got
}

// A delivery is refused under an account block by whom it reaches: the
// people it names that receive at its inbox and, for a post to the
// author's followers, the followers that do. Refused by inbox alone, a
// blocked account alone on its server still got what was queued for its
// shared inbox, and on a server giving every account one inbox, blocking
// one account dropped what was sent to the others.
func TestPostgresABlockRefusesWhatReachesOnlyTheBlockedAccount(t *testing.T) {
	t.Run("a shared inbox the blocked account alone receives at", func(t *testing.T) {
		site := newFollowingTestSite(t, "indie")
		remote := newFakeFediverseServer(t)
		alice, shared := remote.actorID(), remote.server.URL+"/inbox"
		if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: alice, Inbox: alice + "/inbox", SharedInbox: shared, FollowID: alice + "#follow/1"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Create(&model.RemoteActor{ID: alice, Inbox: alice + "/inbox", SharedInbox: shared, FetchedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := actorKey(site.author.ID); err != nil {
			t.Fatal(err)
		}
		author := actorID(site.author.ID)
		post := func(id string) map[string]any {
			return map[string]any{"id": author + "#" + id, "type": "Create", "actor": author, "to": []any{"https://www.w3.org/ns/activitystreams#Public"},
				"cc": []any{author + "/followers"}, "object": map[string]any{"id": author + "#note-" + id, "type": "Note"}}
		}
		queueRaw(t, site, site.author.ID, shared, post("before"))
		if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: alice}).Error; err != nil {
			t.Fatal(err)
		}
		if err := cleanUpAfterBlocks(); err != nil {
			t.Fatal(err)
		}
		queueRaw(t, site, site.author.ID, shared, post("prepared-before-the-block"))
		deliverDueActivities()
		got := deliveredTo(t, remote)
		if len(got) != 1 || got[0] != "/users/alice/inbox Reject "+alice+"#follow/1" {
			t.Fatalf("delivered %v, want only the Reject", got)
		}
	})
	t.Run("one inbox for every account of a server", func(t *testing.T) {
		site := newFollowingTestSite(t, "indie")
		remote := newFakeFediverseServer(t)
		inbox := remote.server.URL + "/inbox"
		blocked, other := remote.server.URL+"/users/blocked", remote.server.URL+"/users/other"
		for _, actor := range []string{blocked, other} {
			if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: inbox, FetchedAt: time.Now()}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if _, err := actorKey(site.reader.ID); err != nil {
			t.Fatal(err)
		}
		member := actorID(site.reader.ID)
		var wantedID string
		message := func(id, to string) map[string]any {
			cm := model.Comment{AccountID: &site.reader.ID, Private: true, DirectTo: to, Content: id}
			if err := site.db.Create(&cm).Error; err != nil {
				t.Fatal(err)
			}
			if to == other {
				wantedID = commentObjectID(cm.ID)
			}
			return map[string]any{"id": member + "#" + id, "type": "Create", "actor": member, "to": []any{to},
				"object": map[string]any{"id": commentObjectID(cm.ID), "type": "Note", "to": []any{to}}}
		}
		queueRaw(t, site, site.reader.ID, inbox, message("to-other", other))
		queueRaw(t, site, site.reader.ID, inbox, message("to-blocked", blocked))
		queueRaw(t, site, site.reader.ID, inbox, map[string]any{"id": member + "#follow", "type": "Follow", "actor": member, "object": other})
		if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: blocked}).Error; err != nil {
			t.Fatal(err)
		}
		if err := cleanUpAfterBlocks(); err != nil {
			t.Fatal(err)
		}
		queueRaw(t, site, site.reader.ID, inbox, message("to-blocked-later", blocked))
		deliverDueActivities()
		got := deliveredTo(t, remote)
		want := map[string]bool{"/inbox Create " + wantedID: true, "/inbox Follow " + other: true}
		if len(got) != len(want) {
			t.Fatalf("delivered %v, want the message to the other account and the Follow", got)
		}
		for _, delivery := range got {
			if !want[delivery] {
				t.Fatalf("delivered %v, want the message to the other account and the Follow", got)
			}
			delete(want, delivery)
		}
	})
}

// Cleanup may still be pending when a slow inbox accepts the next item.
func TestPostgresDeliveryObservesBlockInsideBatch(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	db := otherTestConnection(t, site.db)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			if err := db.Create(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "127.0.0.1"}).Error; err != nil {
				t.Error(err)
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	member := actorID(site.reader.ID)
	for _, name := range []string{"alice", "bob"} {
		queueRaw(t, site, site.reader.ID, server.URL+"/inbox", map[string]any{"id": member + "#follow-" + name, "type": "Follow", "actor": member, "object": server.URL + "/users/" + name})
	}
	deliverDueActivities()
	if got := requests.Load(); got != 1 {
		t.Fatalf("received %d deliveries, want only the one before the block", got)
	}
	var pending int64
	if err := db.Model(&model.FediverseDelivery{}).Where("inbox = ?", server.URL+"/inbox").Count(&pending).Error; err != nil || pending != 0 {
		t.Fatalf("pending %d: %v", pending, err)
	}
}
