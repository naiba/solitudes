//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A member writes a private message to an account of another server, not
// only answers one: it goes to that account only, is listed with the
// member's messages, and its answer comes back there.
func TestPostgresMembersWritePrivateMessagesToOtherServers(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/following/private/new", requireAccount, sendPrivateMessage)
	remote := newFollowableServer(t)
	bob := remote.actor("bob")

	status, _, location := site.page(t, http.MethodPost, "/following/private/new", "reader-session",
		url.Values{"recipients": {"@bob@" + remote.host()}, "content": {"Hello Bob, a **question**."}})
	var message model.Comment
	if err := site.db.Take(&message, "account_id = ? AND direct_to <> ''", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	// Sent, the member lands in the new conversation.
	conversation := "/following/private/c/c-" + message.ID
	if status != http.StatusSeeOther || location != conversation+"?notice=message_sent" {
		t.Fatalf("send: %d %s", status, location)
	}
	if message.DirectTo != bob || !message.Private || message.RemotePostID != nil || message.ArticleID != nil {
		t.Fatalf("stored as %+v", message)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 1 {
		t.Fatalf("delivered to bob: %+v", creates)
	}
	note := creates[0].Embedded("object")
	if strings.Join(activitypub.IDs(note["to"]), " ") != bob || len(activitypub.IDs(note["cc"])) != 0 || note.IsPublic() ||
		note["inReplyTo"] != nil || note["tag"] == nil || !strings.Contains(note.String("content"), "<strong>question</strong>") {
		t.Fatalf("the message as delivered: %+v", creates[0])
	}

	// Only bob may fetch it.
	fetch := func(user string) int {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+message.ID, nil)
		request.Header.Set("Accept", activitypub.ContentType)
		if user != "" {
			if err := activitypub.Sign(request, nil, remote.actor(user)+"#main-key", remote.keys[user][1]); err != nil {
				t.Fatal(err)
			}
		}
		status, _ := site.do(t, request)
		return status
	}
	if _, err := remoteActor(t.Context(), remote.actor("carol"), true); err != nil {
		t.Fatal(err)
	}
	if fetch("") != http.StatusNotFound || fetch("carol") != http.StatusNotFound || fetch("bob") != http.StatusOK {
		t.Fatalf("fetching the message: anonymous %d, carol %d, bob %d", fetch(""), fetch("carol"), fetch("bob"))
	}

	// It starts a conversation on Morgan's messages page; it has no public
	// page.
	_, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if strings.Count(body, `data-testid="private-conversation"`) != 1 || !strings.Contains(body, "Bob Remote") || !strings.Contains(body, "Hello Bob, a question.") ||
		!strings.Contains(body, `href="`+conversation+`"`) {
		t.Fatalf("the messages page: %s", body)
	}
	if _, body, _ := site.page(t, http.MethodGet, conversation, "reader-session", nil); !strings.Contains(body, `data-testid="private-sent"`) ||
		!strings.Contains(body, "Bob Remote") || !strings.Contains(body, "<strong>question</strong>") {
		t.Fatalf("the conversation: %s", body)
	}
	for _, viewer := range []string{"reader-session", "author-session", ""} {
		if status, _, _ := site.page(t, http.MethodGet, "/replies/"+message.ID, viewer, nil); status != http.StatusNotFound {
			t.Fatalf("a reply page for the message (%q): %d", viewer, status)
		}
	}
	// Administrators review it with the other replies.
	if _, body, _ := site.page(t, http.MethodGet, "/admin/comments?scope=replies", "author-session", nil); !strings.Contains(body, "admin-comment-direct-target") || !strings.Contains(body, "Hello Bob") {
		t.Fatalf("the comment review: %s", body)
	}

	// Bob answers: the answer says which message it answers.
	answer := map[string]any{"id": remote.server.URL + "/notes/a1", "type": "Note", "attributedTo": bob, "content": "<p>Sure, ask away.</p>",
		"inReplyTo": commentObjectID(message.ID), "to": []string{actorID(site.reader.ID)}, "published": time.Now().UTC().Format(time.RFC3339)}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/a1", "type": "Create",
		"actor": bob, "object": answer})); status != http.StatusAccepted {
		t.Fatalf("bob's answer: %d %s", status, body)
	}
	// The answer joins the conversation, after the message it answers.
	_, body, _ = site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if strings.Count(body, `data-testid="private-conversation"`) != 1 || !strings.Contains(body, "Sure, ask away.") || strings.Count(body, `data-testid="private-new"`) != 1 {
		t.Fatalf("the answer on the messages page: %s", body)
	}
	_, body, _ = site.page(t, http.MethodGet, conversation, "reader-session", nil)
	if sent, answered := strings.Index(body, "<strong>question</strong>"), strings.Index(body, "Sure, ask away."); sent < 0 || answered < sent {
		t.Fatalf("the conversation after the answer: %s", body)
	}
	var answerPost model.RemotePost
	if err := site.db.Take(&answerPost, "object_id = ?", answer["id"]).Error; err != nil {
		t.Fatal(err)
	}

	// Answered in the conversation, the reply follows Bob's answer.
	status, _, location = replyFromConversationPage(t, site, conversation, "Thanks, here it is.")
	var followUp model.Comment
	if err := site.db.Take(&followUp, "account_id = ? AND content = ?", site.reader.ID, "Thanks, here it is.").Error; err != nil {
		t.Fatal(err)
	}
	if status != http.StatusSeeOther || location != conversation+"#m-"+followUp.ID {
		t.Fatalf("reply in the conversation: %d %s", status, location)
	}
	if followUp.RemotePostID == nil || *followUp.RemotePostID != answerPost.ID || !followUp.Private || followUp.DirectTo != "" {
		t.Fatalf("the reply stored as %+v", followUp)
	}
	deliverDueActivities()
	creates = remote.received("Create")
	if reply := creates[len(creates)-1].Embedded("object"); reply["inReplyTo"] != answer["id"] || strings.Join(activitypub.IDs(reply["to"]), " ") != bob || reply.IsPublic() {
		t.Fatalf("the reply as delivered: %+v", reply)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); strings.Count(body, `data-testid="private-conversation"`) != 1 ||
		!strings.Contains(body, "Thanks, here it is.") {
		t.Fatalf("the messages page after the reply: %s", body)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/replies/"+followUp.ID+"/delete", "reader-session", url.Values{"return_to": {"/following/private"}}); status != http.StatusSeeOther {
		t.Fatalf("withdraw the reply: %d", status)
	}
	deliverDueActivities()
	deletesBefore := len(remote.received("Delete"))
	if deletesBefore != 1 || activitypub.ID(remote.received("Delete")[0]["object"]) != commentObjectID(followUp.ID) {
		t.Fatalf("withdrawal: %v", remote.received("Delete"))
	}

	// A recipient that cannot be found, or is of this site: the form says
	// so and keeps what was written.
	for recipient, notice := range map[string]string{"@nobody@" + remote.host(): "No fediverse account was found there", "@ada@example.test": "That is an account of this site"} {
		status, body, _ := site.page(t, http.MethodPost, "/following/private/new", "reader-session", url.Values{"recipients": {recipient}, "content": {"Keep this text."}})
		if status != http.StatusOK || !strings.Contains(body, notice) || !strings.Contains(body, "Keep this text.") || !strings.Contains(body, recipient) {
			t.Fatalf("sending to %s: %d %s", recipient, status, body)
		}
	}

	// Hidden as spam it is withdrawn; restored it is sent again.
	if _, err := setCommentSpam(message, true, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Take(&message, "id = ?", message.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if _, err := setCommentSpam(message, false, "", nil); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if len(remote.received("Delete")) != deletesBefore+1 || len(remote.received("Create")) != 3 {
		t.Fatalf("hide and restore sent %d deletions and %d creations", len(remote.received("Delete"))-deletesBefore, len(remote.received("Create")))
	}

	if restored := remote.received("Create")[2].Embedded("object").String("id"); restored == commentObjectID(message.ID) {
		t.Errorf("reused tombstone %s", restored)
	}
	site.app.Get("/ap/comments/:id/:generation", fediverseComment)
	reqOld := httptest.NewRequest("GET", commentObjectID(message.ID), nil)
	reqOld.Header.Set("Accept", activitypub.ContentType)
	if code, _ := site.do(t, reqOld); code != 404 {
		t.Errorf("stranger learns old private URI: %d", code)
	}
	for uri, want := range map[string]int{commentObjectID(message.ID): 410, remote.received("Create")[2].Embedded("object").String("id"): 200} {
		req := httptest.NewRequest("GET", uri, nil)
		req.Header.Set("Accept", activitypub.ContentType)
		if err := activitypub.Sign(req, nil, bob+"#main-key", remote.keys["bob"][1]); err != nil {
			t.Fatal(err)
		}
		if code, _ := site.do(t, req); code != want {
			t.Errorf("%s = %d want %d", uri, code, want)
		}
	}
	// Morgan withdraws it.
	status, _, location = site.page(t, http.MethodPost, "/replies/"+message.ID+"/delete", "reader-session", url.Values{"return_to": {"/following/private"}})
	if status != http.StatusSeeOther || location != "/following/private?notice=message_deleted" {
		t.Fatalf("withdraw: %d %s", status, location)
	}
	deliverDueActivities()
	if len(remote.received("Delete")) != deletesBefore+2 {
		t.Fatalf("withdrawals delivered: %d", len(remote.received("Delete")))
	}
}
