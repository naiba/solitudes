//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// Followers-only posts reach the members whose follow the author accepted,
// and nobody else here; a member's reply to one is a private message to the
// author with no public page; private messages, private replies and
// mentions sent to members are listed on their messages page; private
// messages from strangers go through Akismet.
func TestPostgresFollowersOnlyPostsAndPrivateMessages(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if err := site.db.AutoMigrate(&model.AuditEvent{}, &model.LoginSummary{}); err != nil {
		t.Fatal(err)
	}
	remote := newFollowableServer(t)
	solitudes.System.Config().Akismet = "test-key"
	akismetChecks := useAkismetRecorder(t)
	shared := func(user string, activity map[string]any) {
		t.Helper()
		if status, body := site.do(t, remote.signed(t, user, "/inbox", activity)); status != http.StatusAccepted {
			t.Fatalf("shared inbox %s: %d %s", activity["type"], status, body)
		}
	}
	create := func(user, id string, note map[string]any) {
		t.Helper()
		shared(user, map[string]any{"id": remote.server.URL + "/activities/" + id, "type": "Create", "actor": remote.actor(user), "object": note})
	}

	// Morgan's follow of bob is accepted; Ada's is still waiting.
	followBob(t, site, remote)
	if err := site.db.Create(&model.FollowedSource{AccountID: site.author.ID, Kind: model.FollowKindFediverse, Target: remote.actor("bob"),
		Name: "Bob", State: model.FollowStatePending, FollowActivityID: remote.actor("bob") + "#pending"}).Error; err != nil {
		t.Fatal(err)
	}

	// A followers-only post, delivered once to the shared inbox.
	secret := remote.note("bob", "f1", "<p>Only for my followers</p>", false)
	create("bob", "f1", secret)
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", secret["id"]).Error; err != nil {
		t.Fatalf("the followers-only post was not kept: %v", err)
	}
	var recipients []model.RemotePostRecipient
	site.db.Find(&recipients, "post_id = ?", post.ID)
	if post.Visibility != model.AudienceFollowers || len(recipients) != 1 || recipients[0].AccountID != site.reader.ID || recipients[0].Mentioned {
		t.Fatalf("stored as %s for %+v", post.Visibility, recipients)
	}
	if len(akismetChecks.taken()) != 0 {
		t.Fatal("a post of a followed account was sent to Akismet")
	}
	_, body, _ := site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if !strings.Contains(body, "Only for my followers") || !strings.Contains(body, `data-testid="remote-post-audience"`) || strings.Contains(body, "remote-post-boost-button") {
		t.Fatalf("the follower's reading page: %s", body)
	}
	// Ada's pending follow lists bob's posts, but not this one.
	if _, body, _ := site.page(t, http.MethodGet, "/following", "author-session", nil); strings.Contains(body, "Only for my followers") {
		t.Fatal("a member whose follow is pending saw a followers-only post")
	}
	if status, _, _ := site.page(t, http.MethodGet, "/following/posts/"+post.ID, "author-session", nil); status != http.StatusNotFound {
		t.Fatalf("a member whose follow is pending opened it: %d", status)
	}

	// It can be liked, not boosted.
	if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"announce"}}); status != http.StatusBadRequest {
		t.Fatalf("boost of a followers-only post: %d", status)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}}); status != http.StatusSeeOther {
		t.Fatalf("like of a followers-only post: %d", status)
	}

	// Morgan's reply goes to bob only and has no public page.
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	if !strings.Contains(body, `following-hint-private`) {
		t.Fatalf("the reply form does not say the reply is private: %s", body)
	}
	status, _, location := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Glad to be one of them."}})
	var reply model.Comment
	if err := site.db.Take(&reply, "remote_post_id = ?", post.ID).Error; err != nil {
		t.Fatal(err)
	}
	if status != http.StatusSeeOther || location != "/following/posts/"+post.ID+"?focus_post="+post.ID+"&focus="+reply.ID+"#d-"+reply.ID || !reply.Private {
		t.Fatalf("private reply: %d %s %+v", status, location, reply)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 1 {
		t.Fatalf("reply deliveries %+v", creates)
	}
	note := creates[0].Embedded("object")
	if note.IsPublic() || activitypub.Object(creates[0]).IsPublic() || strings.Join(activitypub.IDs(note["to"]), " ") != remote.actor("bob") ||
		len(activitypub.IDs(note["cc"])) != 0 || note["url"] != nil || activitypub.ID(note["inReplyTo"]) != secret["id"] || note["tag"] == nil {
		t.Fatalf("private reply as delivered: %+v", creates[0])
	}
	if likes := remote.received("Like"); len(likes) != 1 || activitypub.ID(likes[0]["object"]) != secret["id"] {
		t.Fatalf("Like delivered as %+v", likes)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/@morgan", "", nil); strings.Contains(body, "Glad to be one of them") {
		t.Fatal("the public profile lists a private reply")
	}
	if status, _, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "", nil); status != http.StatusNotFound {
		t.Fatalf("a visitor opened a private reply: %d", status)
	}
	if status, _, location := site.page(t, http.MethodGet, "/replies/"+reply.ID, "reader-session", nil); status != http.StatusFound || location != "/following/posts/"+post.ID+"?focus_post="+post.ID+"&focus="+reply.ID+"#d-"+reply.ID {
		t.Fatalf("the author of a private reply: %d %s", status, location)
	}
	if status, body, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "author-session", nil); status != http.StatusOK || !strings.Contains(body, `data-testid="reply-private"`) {
		t.Fatalf("an administrator reviewing a private reply: %d", status)
	}
	// The Note is served to bob, who received it, and to no one else.
	fetchReply := func(user string) int {
		request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+reply.ID, nil)
		request.Header.Set("Accept", activitypub.ContentType)
		if user != "" {
			if err := activitypub.Sign(request, nil, remote.actor(user)+"#main-key", remote.keys[user][1]); err != nil {
				t.Fatal(err)
			}
		}
		status, _ := site.do(t, request)
		return status
	}
	if _, err := remoteActor(t.Context(), remote.actor("carol"), false); err != nil {
		t.Fatal(err)
	}
	if fetchReply("") != http.StatusNotFound || fetchReply("carol") != http.StatusNotFound || fetchReply("bob") != http.StatusOK {
		t.Fatalf("fetching the private reply: anonymous %d, carol %d, bob %d", fetchReply(""), fetchReply("carol"), fetchReply("bob"))
	}

	// Bob answers Morgan privately: the answer joins the discussion and the
	// messages page, unread until seen.
	answer := remote.note("bob", "f2", "<p>Welcome, Morgan.</p>", false)
	answer["to"], answer["cc"], answer["inReplyTo"] = []string{actorID(site.reader.ID)}, []string{}, commentObjectID(reply.ID)
	create("bob", "f2", answer)
	var stored model.RemotePost
	if err := site.db.Take(&stored, "object_id = ?", answer["id"]).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Visibility != model.AudienceDirect || stored.ThreadRootID == nil || *stored.ThreadRootID != post.ID {
		t.Fatalf("answer stored as %+v", stored)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if !strings.Contains(body, `data-testid="following-private-unread"`) || strings.Contains(body, "Welcome, Morgan.") {
		t.Fatalf("the reading page should count the unread answer and not list it: %s", body)
	}

	// Carol, whom nobody here follows, writes to Morgan: checked by Akismet.
	// (Morgan's own reply was checked as members' replies always are.)
	akismetChecks.taken()
	message := remote.note("carol", "m1", "<p>Hello Morgan, loved your reply.</p>", false)
	message["to"], message["cc"] = []string{actorID(site.reader.ID)}, []string{}
	create("carol", "m1", message)
	spam := remote.note("carol", "m2", "<p>Visit my casino</p>", false)
	spam["to"], spam["cc"] = []string{actorID(site.reader.ID)}, []string{}
	create("carol", "m2", spam)
	unchecked := remote.note("carol", "m3", "<p>Sent during an outage</p>", false)
	unchecked["to"], unchecked["cc"] = []string{actorID(site.reader.ID)}, []string{}
	create("carol", "m3", unchecked)
	if checks := akismetChecks.taken(); len(checks) != 3 || checks[0].Get("comment_type") != "message" {
		t.Fatalf("Akismet checks %+v", checks)
	}
	// Carol replies to Ada's article for her followers, naming Ada: not a
	// comment of the article, a message to Ada.
	aside := remote.note("carol", "a1", "<p>A thought just for you, Ada.</p>", false)
	aside["to"], aside["cc"], aside["inReplyTo"] = []string{remote.actor("carol") + "/followers"}, []string{actorID(site.author.ID)}, articleObjectID(site.post.ID)
	create("carol", "a1", aside)
	var comments int64
	if err := site.db.Model(&model.Comment{}).Where("article_id = ?", site.post.ID).Count(&comments).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if comments != 0 {
		t.Fatal("a private reply to an article became a public comment")
	}

	// The messages page lists conversations: Bob's answer in the discussion
	// of his post, and Carol's message. Listing them does not mark them
	// read; opening a conversation does.
	status, body, _ = site.page(t, http.MethodGet, "/following/private", "reader-session", nil)
	if status != http.StatusOK || strings.Count(body, `data-testid="private-conversation"`) != 2 || !strings.Contains(body, "Welcome, Morgan.") ||
		!strings.Contains(body, "loved your reply") || strings.Contains(body, "casino") || strings.Contains(body, "outage") ||
		strings.Count(body, `data-testid="private-new"`) != 2 || strings.Contains(body, "A thought just for you") {
		t.Fatalf("Morgan's messages page %d: %s", status, body)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); strings.Count(body, `data-testid="private-new"`) != 2 {
		t.Fatal("listing the conversations marked them read")
	}
	var carolMessage model.RemotePost
	if err := site.db.Take(&carolMessage, "object_id = ?", message["id"]).Error; err != nil {
		t.Fatal(err)
	}
	status, body, _ = site.page(t, http.MethodGet, "/following/private/c/p-"+carolMessage.ID, "reader-session", nil)
	if status != http.StatusOK || strings.Count(body, `data-testid="private-message"`) != 1 || !strings.Contains(body, "loved your reply") ||
		strings.Contains(body, "Welcome, Morgan.") || !strings.Contains(body, `data-testid="private-conversation-form"`) {
		t.Fatalf("Carol's conversation %d: %s", status, body)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); strings.Count(body, `data-testid="private-new"`) != 1 {
		t.Fatal("opening Carol's conversation did not mark it read, or marked the other one too")
	}
	if status, body, _ := site.page(t, http.MethodGet, "/following/private/c/p-"+post.ID, "reader-session", nil); status != http.StatusOK || !strings.Contains(body, "Welcome, Morgan.") {
		t.Fatalf("the conversation in the discussion of Bob's post %d: %s", status, body)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); strings.Contains(body, `data-testid="private-new"`) || strings.Contains(body, `data-testid="following-private-unread"`) {
		t.Fatal("opening every conversation did not mark them all read")
	}
	// Someone else's conversation, or a made-up key, is not found.
	if status, _, _ := site.page(t, http.MethodGet, "/following/private/c/p-"+carolMessage.ID, "author-session", nil); status != http.StatusNotFound {
		t.Fatalf("Ada opened Morgan's conversation: %d", status)
	}
	if status, _, _ := site.page(t, http.MethodGet, "/following/private/c/x-"+carolMessage.ID, "reader-session", nil); status != http.StatusNotFound {
		t.Fatalf("a made-up conversation key: %d", status)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following/private", "author-session", nil)
	if !strings.Contains(body, "A thought just for you") || !strings.Contains(body, "Hello fediverse") || strings.Contains(body, "Welcome, Morgan.") {
		t.Fatalf("Ada's messages page: %s", body)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	if !strings.Contains(body, "Welcome, Morgan.") || strings.Count(body, `data-testid="discussion-private"`) != 2 {
		t.Fatalf("the discussion of the followers-only post: %s", body)
	}

	// Held messages wait for an administrator.
	status, body, _ = site.page(t, http.MethodGet, "/admin/fediverse/posts?view=list&held=1", "author-session", nil)
	if status != http.StatusOK || strings.Count(body, `data-testid="remote-post-held"`) != 2 || !strings.Contains(body, `data-batch-action="release"`) {
		t.Fatalf("held messages for review %d: %s", status, body)
	}
	var held model.RemotePost
	if err := site.db.Take(&held, "object_id = ?", unchecked["id"]).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	payload, _ := json.Marshal(map[string]any{"action": "release", "ids": []string{held.ID}})
	request := httptest.NewRequest(http.MethodPost, "https://example.test/admin/batch/remote-posts", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://example.test")
	request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "author-session"})
	recorder := httptest.NewRecorder()
	site.pages.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"done":1`) {
		t.Fatalf("release: %d %s", recorder.Code, recorder.Body.String())
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following/private", "reader-session", nil); !strings.Contains(body, "Sent during an outage") || strings.Contains(body, "casino") {
		t.Fatal("the released message is not shown, or the held one is")
	}

	// An edit applies and keeps the post private; it is not withdrawn.
	edited := map[string]any{}
	for key, value := range secret {
		edited[key] = value
	}
	edited["content"] = "<p>Only for my followers, edited</p>"
	shared("bob", map[string]any{"id": remote.server.URL + "/activities/f1-edit", "type": "Update", "actor": remote.actor("bob"), "object": edited})
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if post.DeletedAt != nil || !strings.Contains(post.Content, "edited") || post.Visibility != model.AudienceFollowers {
		t.Fatalf("after the edit: %+v", post)
	}

	// Messages stay past the retention time until removed; a followers-only
	// post nobody answered goes like any other.
	other := remote.note("bob", "f3", "<p>Another one for followers</p>", false)
	create("bob", "f3", other)
	old := time.Now().Add(-2 * model.FollowedContentRetention)
	if err := site.db.Model(&model.RemotePost{}).Where("1 = 1").Updates(map[string]any{"published_at": old, "created_at": old}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.RemotePostOrigin{}).Where("1 = 1").Update("received_at", old).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), site.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := site.db.Model(&model.RemotePost{}).Where("object_id = ?", other["id"]).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 {
		t.Fatal("an old followers-only post nobody answered stayed")
	}
	var message1 model.RemotePost
	if err := site.db.Take(&message1, "object_id = ?", message["id"]).Error; err != nil {
		t.Fatal("an old private message was removed before the member removed it")
	}
	if status, _, _ := site.page(t, http.MethodPost, "/following/private/"+message1.ID+"/remove", "reader-session", url.Values{}); status != http.StatusSeeOther {
		t.Fatalf("remove: %d", status)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), site.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.RemotePost{}).Where("object_id = ?", message["id"]).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var strayRecipients int64
	if err := site.db.Model(&model.RemotePostRecipient{}).Where("post_id NOT IN (SELECT id FROM remote_posts)").Count(&strayRecipients).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 0 || strayRecipients != 0 {
		t.Fatalf("after removing the message: %d posts, %d recipients left", left, strayRecipients)
	}

	// Bob deletes the post Morgan answered: the reply keeps a marker.
	shared("bob", map[string]any{"id": remote.server.URL + "/activities/f1-delete", "type": "Delete", "actor": remote.actor("bob"),
		"object": map[string]any{"id": secret["id"], "type": "Tombstone"}})
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if post.DeletedAt == nil || post.Content != "" {
		t.Fatalf("deleted post kept as %+v", post)
	}
}

func TestPostgresMentionedFollowerTimeline(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	for _, name := range []string{"ordinary", "unrelated"} {
		n := r.note("bob", name, "visible-"+name, false)
		n["cc"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
		if name == "unrelated" {
			n["inReplyTo"] = r.server.URL + "/notes/unknown"
		}
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "actor": r.actor("bob"), "id": r.actor("bob") + "/" + name, "object": n})
	}
	for _, session := range []string{"reader-session", "author-session"} {
		code, page, _ := s.page(t, "GET", "/following", session, nil)
		if code != 200 || strings.Contains(page, "visible-ordinary") != (session == "reader-session") || strings.Contains(page, "visible-unrelated") {
			t.Error(session, code)
		}
	}
}
