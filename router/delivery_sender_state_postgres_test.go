//go:build postgres_test

package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// Sender eligibility is cached for one batch only. Previously an account
// stayed paused for the entire pass: given the right back
// while its withdrawal was being sent, the account's new Create, read
// later in the same pass, was taken for one a paused account may not send
// and deleted unsent.
func TestPostgresAnAccountResumedDuringAPassSendsItsNewPosts(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	other := otherTestConnection(t, site.db)
	var mu sync.Mutex
	var received []string
	resumed := false
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var activity map[string]any
		if err := json.Unmarshal(body, &activity); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		received = append(received, activity["type"].(string))
		first := !resumed
		resumed = true
		mu.Unlock()
		if first {
			// Given the right back, the author publishes at once.
			if err := other.Model(&model.Account{}).Where("id = ?", site.reader.ID).Updates(map[string]any{"role": model.RoleEditor, "federation_paused_at": nil}).Error; err != nil {
				t.Error(err)
				return
			}
			author := actorID(site.reader.ID)
			payload, _ := json.Marshal(map[string]any{"id": author + "#create", "type": "Create", "actor": author,
				"object": map[string]any{"id": author + "#note", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}})
			if err := other.Create(&model.FediverseDelivery{AccountID: site.reader.ID, Inbox: server.URL + "/inbox", Payload: string(payload),
				Activity: "Create Note", ObjectID: author + "#note", NextAttemptAt: time.Now()}).Error; err != nil {
				t.Error(err)
				return
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	if err := pauseAccount(site.db, site.reader.ID); err != nil {
		t.Fatal(err)
	}
	author := actorID(site.reader.ID)
	if err := enqueueDelivery(site.reader.ID, []string{server.URL + "/inbox"}, map[string]any{"id": author + "#delete", "type": "Delete", "actor": author,
		"object": author + "#withdrawn"}); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 || received[0] != "Delete" || received[1] != "Create" {
		t.Fatalf("received %v, want the withdrawal and then the new post", received)
	}
}

func TestPostgresFailedPauseLeavesWithdrawalsForTheNextPass(t *testing.T) {
	site := federatedReader(t)
	remote := newFakeFediverseServer(t)
	for _, id := range []string{"first", "second"} {
		if err := enqueueDelivery(site.reader.ID, []string{remote.server.URL + "/inbox"}, map[string]any{"id": actorID(site.reader.ID) + "#delete-" + id, "actor": actorID(site.reader.ID), "type": "Delete", "object": actorID(site.reader.ID) + "#" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	failInserts(t, site.db, "fediverse_deliveries")
	deliverDueActivities()
	var left int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("account_id = ? AND NOT failed AND attempts = 0", site.reader.ID).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 2 || len(remote.deliveries()) != 0 {
		t.Fatalf("pause failed: %d untouched withdrawals, want both pending", left)
	}
	if err := site.db.Callback().Create().Remove("test:fail-inserts-fediverse_deliveries"); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if readerPausedAt(t, site) == nil || len(remote.deliveries()) != 2 {
		t.Fatalf("next pass: paused %v, sent %d withdrawals", readerPausedAt(t, site), len(remote.deliveries()))
	}
}
