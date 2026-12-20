//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// newGroupMessageSite is the following site with the messages routes and
// bob and carol known to it.
func newGroupMessageSite(t *testing.T) (*followingTestSite, *followableServer) {
	t.Helper()
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/following/private/new", requireAccount, sendPrivateMessage)
	site.pages.Get("/following/private/recipients", requireAccount, messageRecipientSuggestions)
	remote := newFollowableServer(t)
	for _, user := range []string{"bob", "carol"} {
		if _, err := remoteActor(t.Context(), remote.actor(user), true); err != nil {
			t.Fatal(err)
		}
	}
	return site, remote
}

func sortedIDs(value any) string {
	ids := activitypub.IDs(value)
	sort.Strings(ids)
	return strings.Join(ids, " ")
}

// Several recipients together are one conversation: one Note to all of
// them, each mentioned; the answer of one goes back to all.
func TestPostgresPrivateMessagesToSeveralPeopleTogether(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	before := remote.webfingerGets
	status, _, location := site.page(t, http.MethodPost, "/following/private/new", "reader-session",
		url.Values{"recipients": {bob + ", @carol@" + remote.host()}, "mode": {"together"}, "content": {"Dinner on **Friday**?"}})
	// A typed handle may have moved. Only a picked actor id is stable.
	if remote.webfingerGets != before+1 {
		t.Fatalf("typed handles looked up %d times", remote.webfingerGets-before)
	}
	var messages []model.Comment
	site.db.Find(&messages, "account_id = ? AND direct_to <> ''", site.reader.ID)
	if len(messages) != 1 {
		t.Fatalf("messages stored: %d", len(messages))
	}
	conversation := "/following/private/c/c-" + messages[0].ID
	if status != http.StatusSeeOther || location != conversation+"?notice=message_sent" {
		t.Fatalf("send: %d %s", status, location)
	}
	if got := strings.Join(messages[0].DirectRecipients(), " "); got != bob+" "+carol {
		t.Fatalf("recipients stored as %q", got)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	// Both live on one server; each has an inbox of its own.
	if len(creates) != 2 {
		t.Fatalf("deliveries: %d", len(creates))
	}
	want := strings.Join([]string{bob, carol}, " ")
	if bob > carol {
		want = carol + " " + bob
	}
	for _, create := range creates {
		note := create.Embedded("object")
		tags, _ := note["tag"].([]any)
		if sortedIDs(note["to"]) != want || len(activitypub.IDs(note["cc"])) != 0 || len(tags) != 2 ||
			!strings.Contains(note.String("content"), "@<span>bob</span>") || !strings.Contains(note.String("content"), "@<span>carol</span>") {
			t.Fatalf("the message as delivered: %+v", create)
		}
	}
	// The sender sees whom it went to: the conversation's people.
	_, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if strings.Count(body, `data-testid="private-conversation"`) != 1 || !strings.Contains(body, "Bob Remote") || !strings.Contains(body, "Carol Remote") {
		t.Fatalf("the messages page: %s", body)
	}
	_, body, _ = site.page(t, http.MethodGet, conversation, "reader-session", nil)
	if title := body[strings.Index(body, `class="private-conversation-title"`):]; !strings.Contains(title[:strings.Index(title, "</h2>")], "Bob Remote") ||
		!strings.Contains(title[:strings.Index(title, "</h2>")], "Carol Remote") {
		t.Fatalf("the conversation does not name both: %s", body)
	}

	// Nobody answered yet: a reply in the conversation follows the message,
	// to the same people.
	status, _, _ = replyFromConversationPage(t, site, conversation, "Or Saturday?")
	var followUp model.Comment
	if err := site.db.Take(&followUp, "account_id = ? AND content = ?", site.reader.ID, "Or Saturday?").Error; err != nil || status != http.StatusSeeOther {
		t.Fatalf("follow-up: %d %v", status, err)
	}
	if followUp.DirectTo != messages[0].DirectTo || followUp.ReplyTo == nil || *followUp.ReplyTo != messages[0].ID || followUp.RemotePostID != nil {
		t.Fatalf("the follow-up stored as %+v", followUp)
	}
	deliverDueActivities()
	creates = remote.received("Create")
	if note := creates[len(creates)-1].Embedded("object"); note["inReplyTo"] != commentObjectID(messages[0].ID) || sortedIDs(note["to"]) != want {
		t.Fatalf("the follow-up as delivered: %+v", note)
	}

	// Carol answers all; Morgan's answer goes to carol and bob.
	answer := map[string]any{"id": remote.server.URL + "/notes/c1", "type": "Note", "attributedTo": carol, "content": "<p>Count me in.</p>",
		"inReplyTo": commentObjectID(messages[0].ID), "to": []any{actorID(site.reader.ID), bob}, "published": time.Now().UTC().Format(time.RFC3339)}
	if status, body := site.do(t, remote.signed(t, "carol", "/inbox", map[string]any{"id": remote.server.URL + "/activities/c1", "type": "Create",
		"actor": carol, "object": answer})); status != http.StatusAccepted {
		t.Fatalf("carol's answer: %d %s", status, body)
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", answer["id"]).Error; err != nil || post.Addressees != bob {
		t.Fatalf("carol's answer stored with addressees %q: %v", post.Addressees, err)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	hint := body[strings.Index(body, "id=\"following-reply-hint\""):]
	hint = hint[:strings.Index(hint, "</p>")]
	if !strings.Contains(hint, "@carol@"+remote.host()) || !strings.Contains(hint, "@bob@"+remote.host()) {
		t.Fatalf("the reply form names %q", hint)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Great, see you."}}); status != http.StatusSeeOther {
		t.Fatalf("answer: %d", status)
	}
	deliverDueActivities()
	creates = remote.received("Create")
	last := creates[len(creates)-1].Embedded("object")
	if sortedIDs(last["to"]) != want || last.IsPublic() {
		t.Fatalf("the answer in the conversation went to %v", last["to"])
	}

	// All of it is one conversation; answered from it, the reply follows
	// what was said last and goes to everyone.
	_, body, _ = site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if strings.Count(body, `data-testid="private-conversation"`) != 1 || !strings.Contains(body, "Great, see you.") {
		t.Fatalf("the messages page after the answers: %s", body)
	}
	_, body, _ = site.page(t, http.MethodGet, conversation, "reader-session", nil)
	order := []string{"<strong>Friday</strong>", "Or Saturday?", "Count me in.", "Great, see you."}
	for i, at := 1, strings.Index(body, order[0]); i < len(order); i++ {
		next := strings.Index(body, order[i])
		if at < 0 || next < at {
			t.Fatalf("the conversation is not in order (%q): %s", order[i], body)
		}
		at = next
	}
	var greatSeeYou model.Comment
	if err := site.db.Take(&greatSeeYou, "content = ?", "Great, see you.").Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := replyFromConversationPage(t, site, conversation, "Booked a table."); status != http.StatusSeeOther {
		t.Fatalf("reply in the conversation: %d", status)
	}
	deliverDueActivities()
	creates = remote.received("Create")
	if note := creates[len(creates)-1].Embedded("object"); note["inReplyTo"] != commentObjectID(greatSeeYou.ID) || sortedIDs(note["to"]) != want || note.IsPublic() {
		t.Fatalf("the reply from the conversation as delivered: %+v", note)
	}
}

// Sent separately, each recipient gets a message of their own, which counts
// as that many messages.
func TestPostgresPrivateMessagesToSeveralPeopleSeparately(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	status, _, location := site.page(t, http.MethodPost, "/following/private/new", "reader-session",
		url.Values{"recipients": {bob + " " + carol}, "mode": {"separate"}, "content": {"An invitation."}})
	if status != http.StatusSeeOther || location != "/following/private?notice=message_sent" {
		t.Fatalf("send: %d %s", status, location)
	}
	var messages []model.Comment
	site.db.Order("direct_to").Find(&messages, "account_id = ? AND direct_to <> ''", site.reader.ID)
	if len(messages) != 2 || messages[0].DirectTo == messages[1].DirectTo || strings.Contains(messages[0].DirectTo, " ") || strings.Contains(messages[1].DirectTo, " ") {
		t.Fatalf("stored: %+v", messages)
	}
	deliverDueActivities()
	for _, create := range remote.received("Create") {
		if to := activitypub.IDs(create.Embedded("object")["to"]); len(to) != 1 {
			t.Fatalf("a separate copy went to %v", to)
		}
	}
	// With one message left in the hour, two separate copies do not fit.
	if err := site.db.Create(&model.OutgoingCharge{AccountID: site.reader.ID, Units: outgoingPerHour - 3}).Error; err != nil {
		t.Fatal(err)
	}
	status, body, _ := site.page(t, http.MethodPost, "/following/private/new", "reader-session",
		url.Values{"recipients": {bob + " " + carol}, "mode": {"separate"}, "content": {"One too many."}})
	if status != http.StatusOK || !strings.Contains(body, "One too many.") {
		t.Fatalf("over the quota: %d", status)
	}
	var count int64
	if err := site.db.Model(&model.Comment{}).Where("content = ?", "One too many.").Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if count != 0 {
		t.Fatalf("%d copies were sent over the quota", count)
	}
}

// A recipient that fails stops the whole message and is named.
func TestPostgresAFailedRecipientStopsThePrivateMessage(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	nobody := "@nobody@" + remote.host()
	status, body, _ := site.page(t, http.MethodPost, "/following/private/new", "reader-session",
		url.Values{"recipients": {remote.actor("bob") + "," + nobody}, "content": {"Hello both."}})
	if status != http.StatusOK || !strings.Contains(body, "data-testid=\"private-failed\"") || !strings.Contains(body, nobody) || !strings.Contains(body, "Hello both.") {
		t.Fatalf("a failed recipient: %d %s", status, body)
	}
	var count int64
	if err := site.db.Model(&model.Comment{}).Where("direct_to <> ''").Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if count != 0 {
		t.Fatal("the message went to the others")
	}
	tooMany := make([]string, maxMessageRecipients+1)
	for i := range tooMany {
		tooMany[i] = "@user" + string(rune('a'+i)) + "@" + remote.host()
	}
	status, body, _ = site.page(t, http.MethodPost, "/following/private/new", "reader-session",
		url.Values{"recipients": {strings.Join(tooMany, ",")}, "content": {"Hello all."}})
	if status != http.StatusOK || !strings.Contains(body, "at most 10 people") {
		t.Fatalf("too many recipients: %d", status)
	}
}

// Typing suggests accounts this site knows, the one whose name was typed
// in full first, then the closest to the member, never blocked ones; ?to=
// fills the form in.
func TestPostgresPrivateMessageRecipientSuggestions(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	followBob(t, site, remote)
	for _, actor := range []model.RemoteActor{
		{ID: "https://blocked.example/users/bobby", PreferredUsername: "bobby", Name: "Bobby Blocked", Inbox: "https://blocked.example/inbox", FetchedAt: time.Now()},
		{ID: "https://other.example/users/bo", PreferredUsername: "bo", Name: "Aaron Bo", Inbox: "https://other.example/inbox", FetchedAt: time.Now()},
	} {
		if err := site.db.Create(&actor).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "blocked.example"}).Error; err != nil {
		t.Fatal(err)
	}
	suggest := func(query string) []composeRecipient {
		t.Helper()
		status, body, _ := site.page(t, http.MethodGet, "/following/private/recipients?q="+url.QueryEscape(query), "reader-session", nil)
		if status != http.StatusOK {
			t.Fatalf("suggestions for %q: %d", query, status)
		}
		var found []composeRecipient
		if err := json.Unmarshal([]byte(body), &found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	found := suggest("bo")
	for _, who := range found {
		if !strings.HasPrefix(who.Avatar, "/") || strings.HasPrefix(who.Avatar, "//") {
			t.Errorf("external contact avatar %s", who.Avatar)
		}
	}
	if len(found) != 2 || found[0].Value != "https://other.example/users/bo" || found[1].Value != remote.actor("bob") || found[1].Label != "@bob@"+remote.host() {
		t.Fatalf("suggestions for bo: %+v", found)
	}
	if found := suggest("b"); len(found) != 2 || found[0].Value != remote.actor("bob") {
		t.Fatalf("suggestions for b, the closest first: %+v", found)
	}
	if found := suggest("@carol@" + remote.host()[:3]); len(found) != 1 || found[0].Value != remote.actor("carol") {
		t.Fatalf("suggestions for a handle: %+v", found)
	}
	if found := suggest("%"); len(found) != 0 {
		t.Fatalf("a wildcard matched %+v", found)
	}
	// Members without a fediverse account have no suggestions.
	if status, _, _ := site.page(t, http.MethodGet, "/following/private/recipients?q=bo", "", nil); status == http.StatusOK {
		t.Fatal("a visitor was given suggestions")
	}
	_, body, _ := site.page(t, http.MethodGet, "/following/private?to="+url.QueryEscape(remote.actor("carol")), "reader-session", nil)
	if !strings.Contains(body, "data-testid=\"private-compose\" open") && !strings.Contains(body, "class=\"private-compose\" open") {
		t.Fatalf("the form is not open for a prefilled recipient")
	}
	if !strings.Contains(body, "@carol@"+remote.host()) {
		t.Fatal("the prefilled recipient is not shown by its handle")
	}
}

// The people of other servers on the reading pages have a message link.
func TestPostgresAccountsOfOtherServersCanBeWrittenTo(t *testing.T) {
	site, remote := newGroupMessageSite(t)
	followBob(t, site, remote)
	link := "/following/private?to=" + url.QueryEscape(remote.actor("bob"))
	_, body, _ := site.page(t, http.MethodGet, "/following/sources?group=all", "reader-session", nil)
	if !strings.Contains(body, "data-testid=\"following-source-message\"") || !strings.Contains(body, strings.ReplaceAll(link, "&", "&amp;")) {
		t.Fatalf("the following list has no message link: %s", body)
	}
	note := remote.note("bob", "p1", "<p>Hello</p>", true)
	site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/p1", "type": "Create", "actor": remote.actor("bob"), "object": note}))
	_, body, _ = site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if !strings.Contains(body, "data-testid=\"remote-post-message\"") {
		t.Fatal("a followed post has no message link")
	}
	// On a reply page, the people answering from other servers can be
	// written to by authors, not by visitors.
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Hi Bob."}}); status != http.StatusSeeOther {
		t.Fatalf("reply: %d", status)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "remote_post_id = ? AND account_id = ?", post.ID, site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	answer := map[string]any{"id": remote.server.URL + "/notes/a1", "type": "Note", "attributedTo": remote.actor("bob"), "content": "<p>Hi Morgan.</p>",
		"inReplyTo": commentObjectID(reply.ID), "to": []any{activitypub.PublicAudience}, "cc": []any{actorID(site.reader.ID)},
		"published": time.Now().UTC().Format(time.RFC3339)}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/a1", "type": "Create",
		"actor": remote.actor("bob"), "object": answer})); status != http.StatusAccepted {
		t.Fatalf("bob's answer: %d %s", status, body)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "reader-session", nil); !strings.Contains(body, "data-testid=\"reply-conversation-message\"") {
		t.Fatalf("the reply page has no message link for its author: %s", body)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "", nil); strings.Contains(body, "reply-conversation-message") {
		t.Fatal("a visitor was offered to write a private message")
	}
}
