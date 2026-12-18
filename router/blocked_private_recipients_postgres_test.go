//go:build postgres_test

package router

import (
	"gorm.io/gorm"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A blocked account is left out of the private messages and replies sent
// after it was blocked: out of their recipients (to) and mentions, and it
// can no longer fetch one with a signed request. Only its inbox was
// skipped: the other recipients' server, told it was mentioned, passed
// the message on, and it fetched the text itself with its own key.
func TestPostgresABlockedAccountIsLeftOutOfPrivateMessages(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/following/private/new", requireAccount, sendPrivateMessage)
	remote := newFollowableServer(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	site.page(t, http.MethodPost, "/following/private/new", "reader-session", url.Values{
		"recipients": {"@bob@" + remote.host() + " @carol@" + remote.host()}, "together": {"on"}, "content": {"Hello both."}})
	var message model.Comment
	if err := site.db.Preload("Account").Take(&message, "account_id = ? AND direct_to <> ''", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if len(message.DirectRecipients()) != 2 {
		t.Fatalf("the message went to %v, want bob and carol", message.DirectRecipients())
	}
	if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 1 {
		t.Fatalf("queued deliveries %v", creates)
	}
	if len(remote.destinations) != 1 || remote.destinations[0] != remote.host()+"/users/carol/inbox" || sortedIDs(creates[0]["to"]) != carol {
		t.Errorf("actual delivery %v to %v", remote.destinations, creates[0]["to"])
	}
	note := creates[0].Embedded("object")
	if to := activitypub.IDs(note["to"]); len(to) != 1 || to[0] != carol || strings.Contains(activitypub.HTMLToText(note.String("content"), 1000), "@bob") || strings.Join(activitypub.IDs(note["tag"]), " ") != carol {
		t.Errorf("queued recipient filter: %v", creates)
	}
	status, _, _ := site.page(t, "POST", "/following/private/c/c-"+message.ID+"/reply", "author-session", url.Values{"answer": {message.ID}, "content": {"unauthorized"}})
	if status != 404 {
		t.Fatalf("replying to another member's conversation: %d", status)
	}
	status, _, _ = site.page(t, "POST", "/following/private/c/c-"+message.ID+"/reply", "reader-session", url.Values{"answer": {message.ID}, "content": {"continued"}})
	var follow model.Comment
	if err := site.db.Take(&follow, "content = ?", "continued").Error; err != nil || status != 303 || follow.DirectTo != carol {
		t.Errorf("follow-up: %d %q %v", status, follow.DirectTo, err)
	}
	object, err := directMessageObject(&message)
	if err != nil {
		t.Fatal(err)
	}
	if to := object["to"].([]string); len(to) != 1 || to[0] != carol {
		t.Errorf("a follow-up goes to %v, want carol only", to)
	}
	for _, tag := range object["tag"].([]any) {
		if href, _ := tag.(map[string]any)["href"].(string); href == bob {
			t.Errorf("bob is still mentioned: %v", object["tag"])
		}
	}
	if strings.Contains(object["content"].(string), "@bob") {
		t.Errorf("bob is still named in the text: %s", object["content"])
	}
	if names := sentRecipients(&message); len(names) != 1 || names[0].actor != carol {
		t.Errorf("the page says the reply goes to %v, want carol only", names)
	}
	post := model.RemotePost{AuthorID: carol, Addressees: carol + " " + bob}
	recipients, err := privateReplyRecipients(nil, &post)
	if err != nil {
		t.Fatal(err)
	}
	if len(recipients) != 1 || recipients[0].actor != carol {
		t.Errorf("a private reply goes to %v, want carol only", recipients)
	}
	if err := cleanUpAfterBlocks(); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Where("target=?", bob).Delete(&model.FediverseBlock{}).Error; err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]int{"bob": http.StatusNotFound, "carol": http.StatusOK} {
		request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+message.ID, nil)
		request.Header.Set("Accept", activitypub.ContentType)
		if err := activitypub.Sign(request, nil, remote.actor(user)+"#main-key", remote.keys[user][1]); err != nil {
			t.Fatal(err)
		}
		if status, _ := site.do(t, request); status != want {
			t.Errorf("%s fetching the message: %d, want %d", user, status, want)
		}
	}
}

// Unblocking before the worker wakes must not restore the original payload.
func TestPostgresUnblockingBeforePrivateDeliveryDoesNotRestoreRecipients(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	status, _, _ := site.page(t, http.MethodPost, "/following/private/new", "reader-session", url.Values{
		"recipient": {bob, carol}, "mode": {"together"}, "content": {"Dinner on Friday?"}})
	if status != http.StatusSeeOther {
		t.Fatalf("send: %d", status)
	}
	var queued int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("activity = ?", "Create Note").Count(&queued).Error; err != nil || queued != 2 {
		t.Fatalf("queued before blocking: %d, %v", queued, err)
	}
	var cm model.Comment
	if err := site.db.Take(&cm, "direct_to LIKE ?", "%"+bob+"%").Error; err != nil {
		t.Fatal(err)
	}
	// Prepare a second message for release, then let block cleanup win
	// before the moderator commits. The first is already queued.
	held := model.Comment{AccountID: cm.AccountID, Private: true, DirectTo: cm.DirectTo, Content: "Under review", IsSpam: true}
	if err := site.db.Create(&held).Error; err != nil {
		t.Fatal(err)
	}
	state, err := commentState(&held)
	if err != nil {
		t.Fatal(err)
	}
	work, err := spamChangeWork(held.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	work.dependsOn(state)
	if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error; err != nil {
		t.Fatal(err)
	}
	if err := cleanUpAfterBlocks(); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Transaction(func(tx *gorm.DB) error { return work.confirm(tx) }); err != errChangedMeanwhile {
		t.Errorf("stale audience confirmed: %v", err)
	}
	if err := site.db.Take(&held, "id=?", held.ID).Error; err != nil {
		t.Fatal(err)
	}
	if changed, err := setConversationCommentSpam(held, false, nil); err != nil || !changed {
		t.Fatalf("restore %v %v", changed, err)
	}
	if result := site.db.Where("target = ?", bob).Delete(&model.FediverseBlock{}); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("unblock: %v, rows %d", result.Error, result.RowsAffected)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 2 || len(remote.destinations) != 2 || remote.destinations[1] != remote.host()+"/users/carol/inbox" || remote.destinations[0] != remote.host()+"/users/carol/inbox" {
		t.Fatalf("deliveries: %v to %v", creates, remote.destinations)
	}
	for _, created := range creates {
		note := created.Embedded("object")
		if sortedIDs(created["to"]) != carol || sortedIDs(note["to"]) != carol || sortedIDs(note["tag"]) != carol || strings.Contains(note.String("content"), "@bob") {
			t.Fatalf("audience after unblock: %v", created)
		}
	}
}
