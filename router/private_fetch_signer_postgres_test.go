//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// Another account of the recipient's own server that declares the
// recipient's key id and copies the public key (which anyone can read) no
// longer keeps the recipient from a private reply: the signer is chosen
// among those the reply was sent to. The first account verifying the key
// was taken, and the recipient got a 404.
func TestPostgresAPrivateReplyReachesItsRecipientAmongKeyClaimants(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/following/private/new", requireAccount, sendPrivateMessage)
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	if err := site.db.Create(&model.RemoteActor{ID: remote.actor("eve"), Inbox: remote.actor("eve") + "/inbox",
		KeyID: bob + "#main-key", PublicKeyPEM: remote.keys["bob"][0], FetchedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	site.page(t, http.MethodPost, "/following/private/new", "reader-session", url.Values{"recipients": {"@bob@" + remote.host()}, "content": {"Hello Bob."}})
	var message model.Comment
	if err := site.db.Take(&message, "account_id = ? AND direct_to <> ''", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+message.ID, nil)
	request.Header.Set("Accept", activitypub.ContentType)
	if err := activitypub.Sign(request, nil, bob+"#main-key", remote.keys["bob"][1]); err != nil {
		t.Fatal(err)
	}
	if status, _ := site.do(t, request); status != http.StatusOK {
		t.Fatalf("bob fetching the message sent to him: %d", status)
	}
}
