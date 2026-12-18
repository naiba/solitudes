//go:build postgres_test

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// An unsigned Delete of an account counts only when the account's own
// server answers 410. A 404 may be temporary. The fetch refused a redirect to another host,
// but passed that host's status on, and a 410 there (an old path after a
// change of domain, an open redirect) erased the account's data here.
func TestPostgresUnsignedSelfDeleteIgnoresAnotherHostsAnswer(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusGone) }))
	t.Cleanup(gone.Close)
	moved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, gone.URL+r.URL.Path, http.StatusMovedPermanently)
	}))
	t.Cleanup(moved.Close)
	bob := moved.URL + "/users/bob"
	if err := site.db.Create(&model.RemoteActor{ID: bob, Inbox: bob + "/inbox", FetchedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: bob, Inbox: bob + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, status, err := signedFetch(context.Background(), bob); err == nil || status != 0 {
		t.Fatalf("a redirect to another host answered status %d (%v): only the account's own server speaks for it", status, err)
	}
	body, _ := json.Marshal(map[string]any{"id": bob + "#delete", "type": "Delete", "actor": bob, "object": bob})
	request := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
	request.Header.Set("Content-Type", activitypub.ContentType)
	if status, _ := site.do(t, request); status != http.StatusUnauthorized {
		t.Fatalf("unsigned Delete answered by another host: %d", status)
	}
	failReads(t, site.db, "actor_keys")
	retry := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
	retry.Header.Set("Content-Type", activitypub.ContentType)
	response := httptest.NewRecorder()
	site.app.ServeHTTP(response, retry)
	if status := response.Code; status != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" {
		t.Errorf("local signing failure: %d", status)
	}
	var followers, actors int64
	if err := site.db.Model(&model.FediverseFollower{}).Where("actor_id = ?", bob).Count(&followers).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", bob).Count(&actors).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if followers != 1 || actors != 1 {
		t.Fatalf("another host's 410 removed the account: followers %d, actors %d", followers, actors)
	}
}
