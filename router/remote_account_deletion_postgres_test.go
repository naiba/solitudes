//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A deleted account's server announces the deletion to every server the
// account knew, most of which never heard of it here. Each one made this
// site ask the account's server twice whether it was gone, waiting for the
// answers, and read every comment, to remove nothing. An account with
// nothing here is taken as deleted at once; one with anything here is
// still confirmed with its server first.
func TestPostgresDeleteOfAnAccountWithNothingHereAsksNobody(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var asked atomic.Int32
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusGone)
	}))
	t.Cleanup(gone.Close)
	deleteAccount := func(actor string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"id": actor + "#delete", "type": "Delete", "actor": actor, "object": actor})
		request := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
		request.Header.Set("Content-Type", activitypub.ContentType)
		status, _ := site.do(t, request)
		return status
	}
	if status := deleteAccount(gone.URL + "/users/stranger"); status != http.StatusAccepted {
		t.Fatalf("Delete of an account unknown here: %d", status)
	}
	if got := asked.Load(); got != 0 {
		t.Fatalf("asked the server of an account unknown here %d times", got)
	}

	// Known only by a reply it left (no copy of the account is kept): its
	// server is asked, and the reply goes.
	commenter := gone.URL + "/users/commenter"
	articleID := site.post.ID
	remoteID := gone.URL + "/notes/1"
	reply := model.Comment{Nickname: "Commenter", ArticleID: &articleID, Source: "activitypub", RemoteID: &remoteID, RemoteAuthorURL: commenter, Content: "Hello."}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	if status := deleteAccount(commenter); status != http.StatusAccepted {
		t.Fatalf("Delete of an account that replied here: %d", status)
	}
	if asked.Load() == 0 {
		t.Fatal("an account with a reply here was taken as deleted without asking its server")
	}
	var left int64
	if err := site.db.Model(&model.Comment{}).Where("remote_author_url = ?", commenter).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatalf("%d replies of the deleted account kept", left)
	}
}

func TestPostgresOnlyRecipientIdentifiesActor(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	a, b, d := "https://actor.example/a", "https://actor.example/"+strings.Repeat("b", 3500), "https://actor.example/d"
	if err := s.db.Create(&model.Comment{Private: true, DirectTo: a, PrivateTo: b, AccountID: &s.reader.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.RemotePost{Kind: "fediverse", ObjectID: "https://actor.example/post", Addressees: d}).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, b, d, a + "other"} {
		if known, err := remoteActorHasDataHere(id); err != nil || known != (id != a+"other") {
			t.Fatal(len(id), known, err)
		}
	}
	if err := removeRemoteActor(a); err != nil {
		t.Fatal(err)
	}
	if known, err := remoteActorHasDataHere(a); err != nil || known {
		t.Fatal(known, err)
	}
}
