//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/naiba/solitudes/internal/model"
)

// A private message or reply sent twice with the same form (a double
// click, a reload) is saved and sent once; the second sending leads where
// the first went. Each sending saved and sent it again: two Creates went
// out, and the recipient got the message twice.
func TestPostgresAFormSentTwiceIsSavedOnce(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	followBob(t, site, remote)
	bob := remote.actor("bob")
	note := remote.note("bob", "a-post", "A post to answer.", true)
	site.inbox(t, remote, "bob", map[string]any{"type": "Create", "actor": bob, "id": note["id"].(string) + "/activity", "object": note})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	counts := func() (comments, creates int64) {
		t.Helper()
		if err := site.db.Model(&model.Comment{}).Where("account_id = ?", site.reader.ID).Count(&comments).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Model(&model.FediverseDelivery{}).Where("split_part(activity, ' ', 1) = 'Create'").Count(&creates).Error; err != nil {
			t.Fatal(err)
		}
		return comments, creates
	}
	twice := func(what, path string, form url.Values) string {
		t.Helper()
		form.Set("submission", uuid.NewString())
		beforeComments, beforeCreates := counts()
		status, _, first := site.page(t, http.MethodPost, path, "reader-session", form)
		if status != http.StatusSeeOther || first == "" {
			t.Fatalf("%s: %d %q", what, status, first)
		}
		status, _, again := site.page(t, http.MethodPost, path, "reader-session", form)
		if status != http.StatusSeeOther || again != first {
			t.Fatalf("%s sent again: %d %q, want to go to %q", what, status, again, first)
		}
		comments, creates := counts()
		if comments != beforeComments+1 || creates != beforeCreates+1 {
			t.Fatalf("%s sent twice: %d comments and %d Creates added, want 1 and 1", what, comments-beforeComments, creates-beforeCreates)
		}
		return first
	}
	twice("a new private message", "/following/private/new", url.Values{"recipients": {"@bob@" + remote.host()}, "content": {"Hello Bob."}})
	var message model.Comment
	if err := site.db.Take(&message, "account_id = ? AND direct_to <> ''", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	twice("a reply in a conversation", "/following/private/c/c-"+message.ID+"/reply", url.Values{"answer": {message.ID}, "content": {"And again."}})
	twice("a reply to a followed post", "/following/posts/"+post.ID+"/reply", url.Values{"content": {"An answer."}})
	// A form without its token is sent as it comes, each time.
	for range 2 {
		if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Without a token."}}); status != http.StatusSeeOther {
			t.Fatalf("a reply without a token: %d", status)
		}
	}
	var untokened int64
	if err := site.db.Model(&model.Comment{}).Where("content = 'Without a token.'").Count(&untokened).Error; err != nil || untokened != 2 {
		t.Fatalf("replies without a token: %d (%v), want 2", untokened, err)
	}
}

func TestPostgresSeparateMessagesShareAnAtomicSubmission(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	form := url.Values{"recipient": {remote.actor("bob"), remote.actor("carol")}, "submission": {uuid.NewString()}, "mode": {"separate"}, "content": {"Deliver this draft"}}
	const path = "/following/private/new"
	counts := func(want int64) {
		t.Helper()
		for query, expected := range map[string]int64{"SELECT count(*) FROM comments": want * 2, "SELECT count(*) FROM fediverse_deliveries": want * 2, "SELECT count(*) FROM form_submissions": want} {
			var n int64
			if err := site.db.Raw(query).Row().Scan(&n); err != nil || n != expected {
				t.Fatalf("%s: %d want %d (%v)", query, n, expected, err)
			}
		}
	}
	if err := site.db.Exec("ALTER TABLE fediverse_deliveries ADD CONSTRAINT reject_carol CHECK (inbox NOT LIKE '%/carol/inbox')").Error; err != nil {
		t.Fatal(err)
	}
	draft := func() {
		t.Helper()
		if status, body, _ := site.page(t, "POST", path, "reader-session", form); status != 200 || !strings.Contains(body, form.Get("content")) {
			t.Fatalf("draft lost: %d", status)
		}
	}
	draft()
	counts(0)
	if err := site.db.Exec("ALTER TABLE fediverse_deliveries DROP CONSTRAINT reject_carol").Error; err != nil {
		t.Fatal(err)
	}
	type result struct {
		code     int
		location string
	}
	start := make(chan struct{})
	responses := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			code, _, location := site.page(t, "POST", path, "reader-session", form)
			responses <- result{code, location}
		}()
	}
	close(start)
	a, b := <-responses, <-responses
	if a != b || a.code != 303 || a.location == "" {
		t.Fatalf("duplicate responses: %+v %+v", a, b)
	}
	counts(1)
	if status, _, _ := site.page(t, "POST", path, "author-session", form); status != 303 {
		t.Fatalf("same token, other sender: %d", status)
	}
	counts(2)
	form.Set("recipient", remote.actor("bob"))
	draft()
	counts(2)
}
