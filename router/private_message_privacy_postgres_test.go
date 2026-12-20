//go:build postgres_test

package router

import (
	"errors"
	"gorm.io/gorm"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// receivePrivate stores a direct message to the given members, as the
// inbox does.
func receivePrivate(t *testing.T, site *followingTestSite, post model.RemotePost, recipients ...*model.Account) model.RemotePost {
	t.Helper()
	post.Kind, post.Visibility, post.PublishedAt = model.FollowKindFediverse, model.AudienceDirect, time.Now()
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	for _, account := range recipients {
		if err := site.db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: account.ID, Mentioned: true, ReceivedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return post
}

// sendPrivate stores a member's private message.
func sendPrivate(t *testing.T, site *followingTestSite, account *model.Account, comment model.Comment) model.Comment {
	t.Helper()
	comment.Nickname, comment.AccountID, comment.Private, comment.Markdown = account.Nickname, &account.ID, true, true
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&comment).Error; err != nil {
		t.Fatal(err)
	}
	return comment
}

var conversationLink = regexp.MustCompile(`/following/private/c/[a-z]-[0-9a-f-]+`)

// An answer to a member's private message quotes that message only to
// that member. Quoted to every member it reached, an account answering
// Ada and copying in Morgan showed Morgan what Ada had written to it.
func TestPostgresAnAnswerQuotesOnlyTheViewersOwnMessage(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	bob := "https://social.example/users/bob"
	secret := sendPrivate(t, site, &site.author, model.Comment{DirectTo: bob, Content: "The secret plan of Ada"})
	receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/answer", AuthorID: bob, AuthorName: "Bob",
		Content: "<p>Sure thing</p>", InReplyTo: commentObjectID(secret.ID)}, &site.author, &site.reader)
	status, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, "Sure thing") {
		t.Fatalf("Morgan's messages %d: %s", status, body)
	}
	if strings.Contains(body, "secret plan") {
		t.Fatal("Morgan's messages page quotes Ada's message")
	}
	link := conversationLink.FindString(body)
	if link == "" {
		t.Fatalf("no conversation link: %s", body)
	}
	status, body, _ = site.page(t, http.MethodGet, link, "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, "Sure thing") || strings.Contains(body, "secret plan") {
		t.Fatalf("Morgan's conversation %d quotes Ada's message: %s", status, body)
	}
	// Ada herself still sees what Bob answered.
	_, body, _ = site.page(t, http.MethodGet, "/following/private", "author-session", nil)
	if !strings.Contains(body, "Sure thing") {
		t.Fatalf("Ada's messages: %s", body)
	}
}

// The reply form names the people the reply goes to: the newest message's
// author and its addressees. It named everyone in the conversation, and a
// member who meant to answer one of them reached another.
func TestPostgresAConversationReplyNamesWhoGetsIt(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	bob, dave := "https://social.example/users/bob", "https://social.example/users/dave"
	for actor, name := range map[string]string{bob: "Bob", dave: "Dave"} {
		if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: actor + "/inbox", PreferredUsername: strings.ToLower(name), Name: name,
			URL: actor, FetchedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	group := sendPrivate(t, site, &site.reader, model.Comment{DirectTo: bob + " " + dave, Content: "Hello both"})
	receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/bob-answer", AuthorID: bob, AuthorName: "Bob",
		Content: "<p>Only Bob answers</p>", InReplyTo: commentObjectID(group.ID)}, &site.reader)
	status, body, _ := site.page(t, http.MethodGet, "/following/private/c/c-"+group.ID, "reader-session", nil)
	if status != http.StatusOK {
		t.Fatalf("the conversation: %d %s", status, body)
	}
	hint := regexp.MustCompile(`(?s)id="private-conversation-hint"[^>]*>(.*?)</p>`).FindStringSubmatch(body)
	if hint == nil || !strings.Contains(hint[1], "@bob@social.example") || strings.Contains(hint[1], "@dave@social.example") {
		t.Fatalf("the reply form says: %q", hint)
	}
	// And the reply goes where the form said.
	answer := conversationAnswer.FindStringSubmatch(body)
	if answer == nil {
		t.Fatalf("the form names no message to answer: %s", body)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/following/private/c/c-"+group.ID+"/reply", "reader-session", map[string][]string{"content": {"Thanks Bob"}, "answer": {answer[1]}}); status != http.StatusSeeOther {
		t.Fatalf("reply: %d", status)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "content = ?", "Thanks Bob").Error; err != nil {
		t.Fatal(err)
	}
	if names := mentionNames(sentRecipients(&reply), ","); names != "@bob@social.example" {
		t.Fatalf("the reply went to %q", names)
	}
}

// The page of a reply in a private conversation answers 404 before it
// redirects: redirected first, anyone knowing an answer's id learned it
// existed and the id of the conversation it belongs to.
func TestPostgresAPrivateReplyIsNotRedirectedForStrangers(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	post := receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/dm", AuthorID: "https://social.example/users/bob",
		AuthorName: "Bob", Content: "<p>Psst</p>"}, &site.reader)
	root := sendPrivate(t, site, &site.reader, model.Comment{RemotePostID: &post.ID, Content: "Private answer"})
	answer := model.Comment{Nickname: "Bob", Content: "Private follow-up", RemotePostID: &post.ID, ReplyTo: &root.ID, Private: true,
		Source: "activitypub", RemoteAuthorURL: post.AuthorID}
	remoteID := "https://social.example/notes/follow-up"
	answer.RemoteID = &remoteID
	if err := site.db.Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, location := site.page(t, http.MethodGet, "/replies/"+answer.ID, "", nil); status != http.StatusNotFound {
		t.Fatalf("a visitor opened a private answer: %d to %s", status, location)
	}
	// The member, and an administrator reviewing it, are taken there.
	for _, token := range []string{"reader-session", "author-session"} {
		if status, _, location := site.page(t, http.MethodGet, "/replies/"+answer.ID, token, nil); status != http.StatusMovedPermanently || !strings.Contains(location, root.ID) {
			t.Fatalf("%s: %d to %s", token, status, location)
		}
	}
}

// A followed account's post counts on the follows page only when the
// member may read it. Counting every post, a followers-only post that
// reached another member showed in the count.
func TestPostgresTheFollowsPageCountsOnlyReadablePosts(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	bob := "https://social.example/users/bob"
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: bob, Name: "Bob",
		State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	for i, visibility := range []string{model.AudiencePublic, model.AudienceFollowers} {
		post := model.RemotePost{ObjectID: "https://social.example/notes/" + visibility, Kind: model.FollowKindFediverse, AuthorID: bob,
			AuthorName: "Bob", Content: "<p>Post</p>", Visibility: visibility, PublishedAt: time.Now().Add(-time.Duration(i) * time.Minute)}
		if err := site.db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Create(&model.RemotePostOrigin{PostID: post.ID, Source: bob, ReceivedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
		// The followers-only post reached Ada, not Morgan.
		if visibility == model.AudienceFollowers {
			if err := site.db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: site.author.ID, ReceivedAt: time.Now()}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	status, body, _ := site.page(t, http.MethodGet, "/following/sources?group=all", "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, "1 posts") {
		t.Fatalf("Morgan's follows page %d: %s", status, body)
	}
}

// A message delivered again to more members is checked again for the new
// ones: kept as first checked, a message first sent to a follower reached
// strangers unchecked the second time. Judged spam, it is held for those
// strangers only: held as a whole, the follower who had read it lost it
// to a check made for someone else.
func TestPostgresAMessageDeliveredAgainIsCheckedForNewStrangers(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	useAkismetRecorder(t)
	followBob(t, site, remote)
	message := remote.note("bob", "again", "<p>Visit my casino</p>", false)
	create := func(id string, to ...string) {
		t.Helper()
		message["to"], message["cc"] = to, []string{}
		if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/" + id,
			"type": "Create", "actor": remote.actor("bob"), "object": message})); status != http.StatusAccepted {
			t.Fatalf("create %s: %d %s", id, status, body)
		}
	}
	// To Morgan, who follows Bob: not checked.
	create("first", actorID(site.reader.ID))
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); !strings.Contains(body, "casino") {
		t.Fatalf("Morgan's messages: %s", body)
	}
	// Again, to Ada as well, who does not follow Bob.
	create("second", actorID(site.reader.ID), actorID(site.author.ID))
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "author-session", nil); strings.Contains(body, "casino") {
		t.Fatal("a stranger got the message unchecked")
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); !strings.Contains(body, "casino") {
		t.Fatalf("the follower lost the message held for a stranger: %s", body)
	}
	if unread := privateUnreadCount(&site.author); unread != 0 {
		t.Fatalf("the stranger counts %d unread messages, want the held one left out", unread)
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", message["id"]).Error; err != nil {
		t.Fatal(err)
	}
	for account, want := range map[string]bool{site.author.ID: true, site.reader.ID: false} {
		var row model.RemotePostRecipient
		if err := site.db.Take(&row, "post_id = ? AND account_id = ?", post.ID, account).Error; err != nil || row.HeldAsSpam != want {
			t.Fatalf("held for %s: %v, want %v (%v)", account, row.HeldAsSpam, want, err)
		}
	}
}

// A different Create cannot add even a held grant for the original text.
func TestPostgresAMessageDeliveredAgainIsCheckedAsItIsShown(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	followBob(t, site, remote)
	message := remote.note("bob", "switched", "<p>Visit my casino</p>", false)
	create := func(id string, to ...string) {
		t.Helper()
		message["to"], message["cc"] = to, []string{}
		if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/" + id,
			"type": "Create", "actor": remote.actor("bob"), "object": message})); status != http.StatusAccepted {
			t.Fatalf("create %s: %d %s", id, status, body)
		}
	}
	create("first", actorID(site.reader.ID))
	message["content"] = "<p>Hello, a friendly note.</p>"
	create("second", actorID(site.reader.ID), actorID(site.author.ID))
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "author-session", nil); strings.Contains(body, "casino") {
		t.Fatal("a stranger got the stored message, checked only as its harmless second text")
	}
	var row model.RemotePostRecipient
	if err := site.db.Table("remote_post_recipients AS x").Select("x.*").Joins("JOIN remote_posts p ON p.id = x.post_id").
		Where("p.object_id = ? AND x.account_id = ?", message["id"], site.author.ID).Take(&row).Error; !errors.Is(err, gorm.ErrRecordNotFound) || len(checks.taken()) != 0 {
		t.Fatalf("unexpected grant or check: %+v %v", row, err)
	}
}

// rememberActor caches a remote account, as fetching it would.
func rememberActor(t *testing.T, site *followingTestSite, actor, name string) {
	t.Helper()
	if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: actor + "/inbox", PreferredUsername: strings.ToLower(name), Name: name,
		URL: actor, FetchedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
}

var conversationAnswer = regexp.MustCompile(`name="answer" value="([^"]+)"`)

// Private replies in the discussion of a public post are conversations of
// their own, each with the people it was sent to. Grouped by the post they
// were under, anyone could write to a member under that post: the message
// joined the member's conversation with someone else, and, newest, took
// the member's next reply.
func TestPostgresAStrangerCannotJoinAConversationInADiscussion(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	alice, eve := "https://social.example/users/alice", "https://social.example/users/eve"
	rememberActor(t, site, alice, "Alice")
	rememberActor(t, site, eve, "Eve")
	root := model.RemotePost{ObjectID: "https://social.example/notes/public-root", Kind: model.FollowKindFediverse, AuthorID: "https://social.example/users/bob",
		AuthorName: "Bob", Content: "<p>Public</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := site.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	fromAlice := receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/alice-1", AuthorID: alice, AuthorName: "Alice",
		Content: "<p>Psst, about this post</p>", InReplyTo: root.ObjectID, ThreadRootID: &root.ID}, &site.reader)
	receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/eve-1", AuthorID: eve, AuthorName: "Alice",
		Content: "<p>Answer me instead</p>", InReplyTo: root.ObjectID, ThreadRootID: &root.ID}, &site.reader)
	_, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if n := strings.Count(body, `data-testid="private-conversation"`); n != 2 {
		t.Fatalf("%d conversations, want Alice's and the other one apart: %s", n, body)
	}
	key := "/following/private/c/p-" + fromAlice.ID
	status, body, _ := site.page(t, http.MethodGet, key, "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, "Psst") || strings.Contains(body, "Answer me instead") {
		t.Fatalf("Alice's conversation %d: %s", status, body)
	}
	answer := conversationAnswer.FindStringSubmatch(body)
	if answer == nil {
		t.Fatalf("the form names no message to answer: %s", body)
	}
	if status, _, _ := site.page(t, http.MethodPost, key+"/reply", "reader-session", map[string][]string{"content": {"For Alice"}, "answer": {answer[1]}}); status != http.StatusSeeOther {
		t.Fatalf("reply: %d", status)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "content = ?", "For Alice").Error; err != nil {
		t.Fatal(err)
	}
	if recipients := sentRecipients(&reply); len(recipients) != 1 || recipients[0].actor != alice {
		t.Fatalf("the reply went to %+v", recipients)
	}
}

// A reply answers the message the page showed last when it was opened:
// a message arriving meanwhile took the reply, and it reached someone the
// member had not seen. A message not in the conversation is refused.
func TestPostgresAConversationReplyAnswersTheMessageShown(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	bob, dave := "https://social.example/users/bob", "https://social.example/users/dave"
	rememberActor(t, site, bob, "Bob")
	rememberActor(t, site, dave, "Dave")
	group := sendPrivate(t, site, &site.reader, model.Comment{DirectTo: bob + " " + dave, Content: "Hello both"})
	receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/bob-1", AuthorID: bob, AuthorName: "Bob",
		Content: "<p>Bob answers</p>", InReplyTo: commentObjectID(group.ID)}, &site.reader)
	key := "/following/private/c/c-" + group.ID
	_, body, _ := site.page(t, http.MethodGet, key, "reader-session", nil)
	answer := conversationAnswer.FindStringSubmatch(body)
	if answer == nil {
		t.Fatalf("the form names no message to answer: %s", body)
	}
	// Dave answers while the page is open.
	receivePrivate(t, site, model.RemotePost{ObjectID: "https://social.example/notes/dave-1", AuthorID: dave, AuthorName: "Dave",
		Content: "<p>Dave answers</p>", InReplyTo: commentObjectID(group.ID)}, &site.reader)
	reply := func(content string, answer []string) int {
		t.Helper()
		status, _, _ := site.page(t, http.MethodPost, key+"/reply", "reader-session", map[string][]string{"content": {content}, "answer": answer})
		return status
	}
	token := "9c75a592-30a2-46df-b757-d28c2c6a7395"
	if err := site.db.Create(&model.FormSubmission{AccountID: site.reader.ID, Token: token, Digest: "other", Location: "/"}).Error; err != nil {
		t.Fatal(err)
	}
	status, again, _ := site.page(t, http.MethodPost, key+"/reply", "reader-session", map[string][]string{"content": {"For Bob only"}, "answer": {answer[1]}, "submission": {token}})
	if status != 200 || !strings.Contains(again, answer[0]) || !strings.Contains(again, "For Bob only</textarea>") {
		t.Errorf("changed draft recipient: %d %v", status, conversationAnswer.FindStringSubmatch(again))
	}
	if status, _, _ := site.page(t, http.MethodPost, key+"/reply", "reader-session", map[string][]string{"content": {"Changed audience"}, "answer": {answer[1]}, "audience": {"old"}}); status != 200 {
		t.Errorf("stale audience: %d", status)
	}
	if status := reply("To Bob", []string{answer[1]}); status != http.StatusSeeOther {
		t.Fatalf("reply: %d", status)
	}
	var sent model.Comment
	if err := site.db.Take(&sent, "content = ?", "To Bob").Error; err != nil {
		t.Fatal(err)
	}
	if names := mentionNames(sentRecipients(&sent), ","); names != "@bob@social.example" {
		t.Fatalf("the reply went to %q, want Bob, whose message the page showed", names)
	}
	// Naming no message of the conversation (a page opened before the form
	// named one), the reply is not sent: the page comes back with the text
	// kept. Answered 400, the member lost what they had written.
	for _, refused := range [][]string{nil, {"not-a-message"}, {uuid.NewString()}} {
		status, body, _ := site.page(t, http.MethodPost, key+"/reply", "reader-session", map[string][]string{"content": {"Refused <b>draft</b>"}, "answer": refused})
		if status != http.StatusOK || !strings.Contains(body, "Refused &lt;b&gt;draft&lt;/b&gt;</textarea>") || !strings.Contains(body, "private_conversation_changed") && !strings.Contains(body, `data-testid="following-notice"`) {
			t.Fatalf("answering %v: %d, want the page again with the text: %s", refused, status, body)
		}
	}
	var refusedSent int64
	if err := site.db.Model(&model.Comment{}).Where("content LIKE ?", "Refused%").Count(&refusedSent).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if refusedSent != 0 {
		t.Fatal("a reply naming no message of the conversation was sent")
	}
}

// replyFromConversationPage answers a conversation as the page's form
// does: the message it answers is the one the page names.
func replyFromConversationPage(t *testing.T, site *followingTestSite, conversation, content string) (int, string, string) {
	t.Helper()
	status, body, _ := site.page(t, http.MethodGet, conversation, "reader-session", nil)
	answer := conversationAnswer.FindStringSubmatch(body)
	if status != http.StatusOK || answer == nil {
		t.Fatalf("the conversation %s: %d, no message to answer: %s", conversation, status, body)
	}
	return site.page(t, http.MethodPost, conversation+"/reply", "reader-session", map[string][]string{"content": {content}, "answer": {answer[1]}})
}

// The author of a private answer in someone else's conversation opens it:
// compared with the conversation's author only, the answer's own author
// got 404.
func TestPostgresTheAuthorOfAPrivateAnswerOpensIt(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	post := model.RemotePost{ObjectID: "https://social.example/notes/followers-only", Kind: model.FollowKindFediverse, AuthorID: "https://social.example/users/bob",
		AuthorName: "Bob", Content: "<p>For followers</p>", Visibility: model.AudienceFollowers, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{Nickname: site.author.Nickname, AccountID: &site.author.ID, RemotePostID: &post.ID, Content: "Ada's reply", Markdown: true}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	answer := sendPrivate(t, site, &site.reader, model.Comment{RemotePostID: &post.ID, ReplyTo: &root.ID, Content: "Morgan, privately"})
	if status, _, location := site.page(t, http.MethodGet, "/replies/"+answer.ID, "reader-session", nil); status != http.StatusMovedPermanently || !strings.Contains(location, root.ID) {
		t.Fatalf("the answer's author: %d to %s", status, location)
	}
	if status, _, _ := site.page(t, http.MethodGet, "/replies/"+answer.ID, "", nil); status != http.StatusNotFound {
		t.Fatalf("a visitor: %d", status)
	}
}
