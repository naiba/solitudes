//go:build postgres_test

package router

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A server that cannot be reached costs one attempt: its other deliveries
// wait, untouched, until it is tried again (see
// TestPostgresAnUnreachableServerDoesNotHoldBackTheOthers). Sent one after
// the other, each waited for its own timeout (20 seconds) and held up the
// whole batch.
func TestPostgresAnUnreachableServerIsTriedOncePerPass(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conn.Close()
		}
	}()
	dead := "http://" + listener.Addr().String()
	for _, name := range []string{"a", "b", "c"} {
		if err := enqueueDelivery(site.author.ID, []string{dead + "/users/" + name + "/inbox"}, map[string]any{"id": actorID(site.author.ID) + "#create-" + name,
			"type": "Create", "actor": actorID(site.author.ID), "object": map[string]any{"id": actorID(site.author.ID) + "#note-" + name, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	deliverDueActivities()
	if n := accepted.Load(); n != 1 {
		t.Fatalf("the unreachable server was tried %d times in one pass", n)
	}
	var tried model.FediverseDelivery
	if err := site.db.Take(&tried, "attempts = 1").Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var untouched int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("attempts = 0 AND NOT failed AND next_attempt_at = ?", tried.NextAttemptAt).Count(&untouched).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if untouched != 2 {
		t.Fatalf("%d deliveries wait untouched for the server's next try, want 2", untouched)
	}
}

// Activities about one object reach an inbox in the order they were
// queued, also when the first is retried later: an Update sent before its
// Create is ignored, and a Create retried after its Delete brought the
// deleted content back. A Delete takes back what is still queued.
func TestPostgresActivitiesAboutOneObjectKeepTheirOrder(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var mu sync.Mutex
	var received []string
	refuse := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var activity activitypub.Object
		json.NewDecoder(r.Body).Decode(&activity)
		mu.Lock()
		defer mu.Unlock()
		received = append(received, activity.Type())
		if refuse {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	inbox := server.URL + "/inbox"
	note := map[string]any{"id": actorID(site.author.ID) + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}
	send := func(kind string) {
		t.Helper()
		if err := enqueueDelivery(site.author.ID, []string{inbox}, map[string]any{"id": actorID(site.author.ID) + "#" + kind, "type": kind,
			"actor": actorID(site.author.ID), "object": note}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	send("Create")
	deliverDueActivities() // refused for now: retried in a few minutes
	send("Update")
	mu.Lock()
	refuse = false
	mu.Unlock()
	deliverDueActivities()
	mu.Lock()
	got := append([]string(nil), received...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("the Update went before the Create it follows: %v", got)
	}
	send("Delete")
	var queued []model.FediverseDelivery
	site.db.Where("object_id = ?", note["id"]).Order("created_at").Find(&queued)
	if len(queued) != 1 || queued[0].Activity != "Delete Note" {
		var kinds []string
		for _, row := range queued {
			kinds = append(kinds, row.Activity)
		}
		t.Fatalf("after the Delete, queued: %v", kinds)
	}
}
