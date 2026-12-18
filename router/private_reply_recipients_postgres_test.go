//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A member's private reply keeps going to the people it was sent to: once
// the remote reply it answered is removed (its answers move up to what it
// answered), it is not served to the author of the post it was under.
// Worked out again from the comments above it, an answer sent to Carol
// alone was then served to Bob, and its withdrawal went to him.
func TestPostgresAPrivateReplyKeepsItsRecipients(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	for _, actor := range []string{bob, carol} {
		if _, err := remoteActor(t.Context(), actor, false); err != nil {
			t.Fatal(err)
		}
	}
	post := model.RemotePost{ObjectID: remote.server.URL + "/notes/followers", Kind: model.FollowKindFediverse, AuthorID: bob, AuthorName: "Bob",
		Content: "<p>For followers</p>", Visibility: model.AudienceFollowers, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	carolsID := remote.server.URL + "/notes/carol-answer"
	carols := model.Comment{Nickname: "Carol", Content: "Carol answers", Source: "activitypub", RemoteID: &carolsID, RemoteAuthorURL: carol,
		RemotePostID: &post.ID, Private: true}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&carols).Error; err != nil {
		t.Fatal(err)
	}
	// As the reply forms save it: prepared, then saved.
	answer := model.Comment{Nickname: site.reader.Nickname, AccountID: &site.reader.ID, Account: &site.reader, Content: "Only for Carol", Markdown: true,
		RemotePostID: &post.ID, ReplyTo: &carols.ID, Private: true, CreatedAt: time.Now()}
	if err := fixPrivateReplyRecipients(&answer); err != nil || answer.PrivateTo != carol {
		t.Fatalf("snapshot = %q: %v", answer.PrivateTo, err)
	}
	if _, err := commentDelivery(&answer, nil, "Create"); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	if err := removeComment(carols, nil); err != nil {
		t.Fatal(err)
	}
	var stored model.Comment
	if err := site.db.Preload("Account").Take(&stored, "id = ?", answer.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.ReplyTo != nil {
		t.Fatalf("the answer still answers %v", *stored.ReplyTo)
	}
	if targets, err := privateReplyRecipients(&stored.ID, &post); err != nil || len(targets) != 1 || targets[0].actor != carol {
		t.Errorf("continuation: %+v %v", targets, err)
	}
	object, err := commentObject(&stored, nil)
	if err != nil {
		t.Fatal(err)
	}
	if to := object["to"].([]string); len(to) != 1 || to[0] != carol {
		t.Fatalf("the answer goes to %v, want carol only", to)
	}
	for _, allowed := range []int{http.StatusOK, http.StatusNotFound} {
		if allowed == http.StatusNotFound {
			if err := site.db.Model(&answer).Update("private_to", "").Error; err != nil {
				t.Fatal(err)
			}
		}
		for user, want := range map[string]int{"bob": http.StatusNotFound, "carol": allowed} {
			request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+answer.ID, nil)
			request.Header.Set("Accept", activitypub.ContentType)
			if err := activitypub.Sign(request, nil, remote.actor(user)+"#main-key", remote.keys[user][1]); err != nil {
				t.Fatal(err)
			}
			if status, _ := site.do(t, request); status != want {
				t.Errorf("%s fetching the answer: %d, want %d", user, status, want)
			}
		}
	}

}

// Private Create activities take the remote_posts path. A deleted parent
// with local replies is kept as a tombstone, never reattached to Bob.
func TestPostgresDeletedPrivateDiscussionParentCannotBroadenAnAnswer(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			r := newFollowableServer(t)
			followBob(t, s, r)
			send := func(user, kind string, object any) {
				t.Helper()
				s.inbox(t, r, user, map[string]any{"type": kind, "actor": r.actor(user), "id": r.actor(user) + "/activities/" + kind, "object": object})
			}
			root := r.note("bob", "discussion", "Public question", true)
			send("bob", "Create", root)
			child := r.note("carol", "answer", "Private answer", false)
			child["inReplyTo"] = root["id"]
			child["to"] = []string{actorID(s.reader.ID)}
			send("carol", "Create", child)
			var p model.RemotePost
			if err := s.db.Take(&p, "object_id=?", child["id"]).Error; err != nil || p.ThreadRootID == nil || !p.IsPrivate() {
				t.Fatalf("private child %+v: %v", p, err)
			}
			path := "/following/posts/" + p.ID + "/reply"
			if status, _, _ := s.page(t, "POST", path, "reader-session", url.Values{"content": {"Only Carol"}}); status != 303 {
				t.Fatal(status)
			}
			var answer model.Comment
			if err := s.db.Take(&answer, "remote_post_id=?", p.ID).Error; err != nil || answer.PrivateTo != r.actor("carol") {
				t.Fatalf("answer %+v %v", answer, err)
			}
			deliverDueActivities()
			sibling := receivePrivate(t, s, model.RemotePost{AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/live", ThreadRootID: p.ThreadRootID, Content: "Live sibling"}, &s.reader)
			send("carol", "Delete", child["id"])
			discussion := "/following/posts/" + *p.ThreadRootID
			for _, query := range []string{"", "?reply_post=" + p.ID + "&reply_to=" + answer.ID} {
				code, body, _ := s.page(t, "GET", discussion+query, "reader-session", nil)
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				links := doc.Find(`a[data-testid="discussion-reply"]`)
				if code != 200 || !strings.Contains(body, "Only Carol") || links.Filter(`[href*="reply_to=`+answer.ID+`"]`).Length() != 0 || links.Filter(`[href*="reply_post=`+sibling.ID+`"]`).Length() != 1 || query != "" && doc.Find(`form[data-testid="following-reply-form"]`).Length() != 0 {
					t.Error("withdrawn parent actions", code, query, links.Length())
				}
			}
			if status, _, _ := s.page(t, "POST", path, "reader-session", url.Values{"content": {"Still private"}, "reply_to": {answer.ID}}); status != 410 {
				t.Fatalf("reply after Delete: %d", status)
			}
			deliverDueActivities()
			sent := r.received("Create")
			if len(sent) != 1 || sortedIDs(sent[0].Embedded("object")["to"]) != r.actor("carol") {
				t.Fatalf("unexpected audience %+v", sent)
			}
		})
	}
}

func TestPostgresFollowerReplyNeedsKnownDiscussion(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	for _, parent := range []string{articleObjectIDOf(&s.post), bob + "/unknown"} {
		known := parent != bob+"/unknown"
		name := "unknown"
		if known {
			name = "known"
		}
		note := r.note("bob", name, "For followers", false)
		note["inReplyTo"] = parent
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/create/" + name, "object": note, "actor": bob})
		var posts []model.RemotePost
		if err := s.db.Find(&posts, "object_id=?", note["id"]).Error; err != nil {
			t.Fatal(err)
		}
		if !known {
			if len(posts) != 0 {
				t.Fatal("unknown reply entered timeline")
			}
			continue
		}
		if len(posts) != 1 {
			t.Fatal(len(posts))
		}
		var recipient model.RemotePostRecipient
		if err := s.db.Take(&recipient, "post_id=? AND account_id=?", posts[0].ID, s.reader.ID).Error; err != nil || recipient.Mentioned {
			t.Fatal(err, recipient.Mentioned)
		}
		if err := s.db.Take(&model.RemotePostOrigin{}, "post_id=? AND source=?", posts[0].ID, bob).Error; err != nil {
			t.Fatal(err)
		}
	}
}
