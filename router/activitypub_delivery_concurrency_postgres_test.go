//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/activitypub"
)

// Followers' servers are sent to at once, each server's activities in the
// order they were queued.
func TestPostgresDeliveriesGoToSeveralInboxesAtOnceAndInOrder(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var mu sync.Mutex
	inFlight, mostAtOnce := 0, 0
	received := map[string][]string{}
	var inboxes []string
	together := newRendezvous()
	for range 6 {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			inFlight++
			mostAtOnce = max(mostAtOnce, inFlight)
			current := inFlight
			mu.Unlock()
			together.arrive(current)
			var activity activitypub.Object
			json.NewDecoder(r.Body).Decode(&activity)
			mu.Lock()
			inFlight--
			_, step, _ := strings.Cut(activity.String("id"), "#")
			received[server.URL+r.URL.Path] = append(received[server.URL+r.URL.Path], step)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(server.Close)
		inboxes = append(inboxes, server.URL+"/inbox")
	}
	object := map[string]any{"id": actorID(site.author.ID) + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}
	// Queued one after the other, as an article is published and edited
	// twice. (A Delete would take back what is still queued: see
	// TestPostgresActivitiesAboutOneObjectKeepTheirOrder.)
	for _, step := range []struct{ name, kind string }{{"create", "Create"}, {"edit-1", "Update"}, {"edit-2", "Update"}} {
		if err := enqueueDelivery(site.author.ID, inboxes, map[string]any{"id": actorID(site.author.ID) + "#" + step.name, "type": step.kind,
			"actor": actorID(site.author.ID), "object": object}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	deliverDueActivities()
	mu.Lock()
	defer mu.Unlock()
	if mostAtOnce < 2 || mostAtOnce > deliveryConcurrency {
		t.Fatalf("at most %d deliveries at once, want between 2 and %d", mostAtOnce, deliveryConcurrency)
	}
	for _, inbox := range inboxes {
		if got := strings.Join(received[inbox], " "); got != "create edit-1 edit-2" {
			t.Fatalf("%s received %q", inbox, got)
		}
	}
}

// One server is sent one request at a time, whichever of its inboxes it is
// for: the deliveries were grouped by inbox, and a server without a shared
// inbox got up to eight at once from the followers it hosts.
func TestPostgresDeliveriesToOneServerGoOneAtATime(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var mu sync.Mutex
	inFlight, mostAtOnce := 0, 0
	var received []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		mostAtOnce = max(mostAtOnce, inFlight)
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		var activity activitypub.Object
		json.NewDecoder(r.Body).Decode(&activity)
		mu.Lock()
		inFlight--
		_, step, _ := strings.Cut(activity.String("id"), "#")
		received = append(received, r.URL.Path+" "+step)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	inboxes := []string{server.URL + "/users/a/inbox", server.URL + "/users/b/inbox", server.URL + "/users/c/inbox"}
	object := map[string]any{"id": actorID(site.author.ID) + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}
	for _, step := range []struct{ name, kind string }{{"create", "Create"}, {"edit", "Update"}} {
		if err := enqueueDelivery(site.author.ID, inboxes, map[string]any{"id": actorID(site.author.ID) + "#" + step.name, "type": step.kind,
			"actor": actorID(site.author.ID), "object": object}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	deliverDueActivities()
	mu.Lock()
	defer mu.Unlock()
	if mostAtOnce != 1 {
		t.Fatalf("one server received %d requests at once", mostAtOnce)
	}
	order := strings.Join(received, ", ")
	for _, inbox := range []string{"/users/a/inbox", "/users/b/inbox", "/users/c/inbox"} {
		if create, edit := strings.Index(order, inbox+" create"), strings.Index(order, inbox+" edit"); create < 0 || edit < create {
			t.Fatalf("%s received out of order: %s", inbox, order)
		}
	}
}
