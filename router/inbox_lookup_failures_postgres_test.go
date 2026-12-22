//go:build postgres_test

package router

import (
	"net/http"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// A deleted account's comments are removed as they are when each is
// removed, not as they were read before the first went. Removed as read,
// an answer to a comment removed before it still named that comment: the
// count of the article went wrong, and a member's answer to it was moved
// under the removed comment, which the database refused.
func TestPostgresADeletedAccountsCommentsGoInAnyOrder(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	gone := "https://gone.example/users/x"
	remote := func(content string, replyTo *string) model.Comment {
		t.Helper()
		id := "https://gone.example/notes/" + content
		comment := model.Comment{Nickname: "X", Content: content, ArticleID: &site.post.ID, ReplyTo: replyTo, Source: "activitypub",
			RemoteID: &id, RemoteAuthorURL: gone, CreatedAt: time.Now()}
		if err := site.db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		return comment
	}
	parent := remote("parent", nil)
	child := remote("child", &parent.ID)
	answer := model.Comment{Nickname: "Morgan", Content: "Member's answer", AccountID: &site.reader.ID, ArticleID: &site.post.ID, ReplyTo: &child.ID}
	if err := site.db.Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&site.post).UpdateColumn("comment_num", 3).Error; err != nil {
		t.Fatal(err)
	}
	if err := removeRemoteActor(gone); err != nil {
		t.Fatal(err)
	}
	var left []model.Comment
	if err := site.db.Where("article_id = ?", site.post.ID).Find(&left).Error; err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].ID != answer.ID || left[0].ReplyTo != nil {
		t.Fatalf("comments left: %+v", left)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if article.CommentNum != 1 {
		t.Fatalf("comment count %d, want 1 (the member's answer, now a root comment)", article.CommentNum)
	}
}

// The inbox asks again (503) when the database fails while it looks up
// what an activity is about, or removes a deleted account: taken for
// "nothing here", the reply, like or followed post was dropped, and a
// deleted account's data stayed, while the sender was told all was done.
func TestPostgresTheInboxAsksAgainWhenItsLookupsFail(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	bob := remote.actor("bob")
	post := func(t *testing.T, path string, activity map[string]any) {
		t.Helper()
		status, body := site.do(t, remote.signed(t, "bob", path, activity))
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status %d (%s), want 503", status, body)
		}
	}
	t.Run("the article liked", func(t *testing.T) {
		failReads(t, site.db, "articles")
		post(t, "/inbox", map[string]any{"id": bob + "#like-1", "type": "Like", "actor": bob, "object": articleObjectID(site.post.ID)})
	})
	t.Run("who follows the author", func(t *testing.T) {
		failReads(t, site.db, "followed_sources")
		note := remote.note("bob", "followed", "<p>For my followers</p>", true)
		post(t, "/inbox", map[string]any{"id": remote.server.URL + "/activities/followed", "type": "Create", "actor": bob, "object": note})
	})
	t.Run("the account written to", func(t *testing.T) {
		failReads(t, site.db, "accounts")
		post(t, "/ap/users/"+site.reader.ID+"/inbox", map[string]any{"id": bob + "#like-2", "type": "Like", "actor": bob, "object": articleObjectID(site.post.ID)})
	})
	t.Run("the followed post edited", func(t *testing.T) {
		failReads(t, site.db, "remote_posts")
		note := remote.note("bob", "edited", "<p>Edited for my followers</p>", true)
		post(t, "/inbox", map[string]any{"id": remote.server.URL + "/activities/edited", "type": "Update", "actor": bob, "object": note})
	})
	t.Run("the discussion a private reply continues", func(t *testing.T) {
		root := remote.note("bob", "discussed", "<p>Public, discussed</p>", true)
		site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/discussed", "type": "Create", "actor": bob, "object": root})
		// Taken for "no discussion", the reply to someone else, naming no
		// member, was dropped.
		failReads(t, site.db, "remote_posts")
		reply := remote.note("bob", "discussed-reply", "<p>For my followers, in the discussion</p>", false)
		reply["inReplyTo"] = root["id"]
		post(t, "/inbox", map[string]any{"id": remote.server.URL + "/activities/discussed-reply", "type": "Create", "actor": bob, "object": reply})
	})
	t.Run("removing a deleted account", func(t *testing.T) {
		if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: bob, Inbox: bob + "/inbox"}).Error; err != nil {
			t.Fatal(err)
		}
		failWrites(t, site.db, "fediverse_followers")
		post(t, "/inbox", map[string]any{"id": bob + "#delete", "type": "Delete", "actor": bob, "object": bob})
	})
}

// A comment is withdrawn from other servers only once its removal or
// hiding is saved: queued before, a removal that failed left it here and
// took it away everywhere else.
func TestPostgresAFailedCommentRemovalWithdrawsNothing(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	comment := memberCommentOnPost(t, site)
	failWrites(t, site.db, "comments")
	if err := deleteCommentAndWithdraw(comment, nil); err == nil {
		t.Fatal("the removal did not fail")
	}
	if _, err := setCommentSpam(comment, true, "", nil); err == nil {
		t.Fatal("hiding did not fail")
	}
	var queued int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id = ? AND activity LIKE 'Delete%'", commentObjectID(comment.ID)).Count(&queued).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if queued != 0 {
		t.Fatal("a comment still here was withdrawn from other servers")
	}
}

// A profile update whose profile cannot be read from the sender's server
// is refused (400), not answered 503: taken for this site's failure, the
// sender sent it again and again, each time fetched again.
func TestPostgresAProfileUpdateThatCannotBeReadIsRefused(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	if _, err := remoteActor(t.Context(), bob, true); err != nil {
		t.Fatal(err)
	}
	// Bob's server is gone; his key is known.
	remote.server.Close()
	update := map[string]any{"id": bob + "#update-profile", "type": "Update", "actor": bob,
		"object": map[string]any{"id": bob, "type": "Person", "name": "Bob Renamed"}}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", update)); status != http.StatusBadRequest {
		t.Fatalf("an update whose profile could not be read: %d %s", status, body)
	}
	// This site failing to keep it asks the sender again.
	t.Run("this site's failure", func(t *testing.T) {
		failReads(t, site.db, "actor_keys")
		if status, body := site.do(t, remote.signed(t, "bob", "/inbox", update)); status != http.StatusServiceUnavailable {
			t.Fatalf("an update this site could not fetch: %d %s", status, body)
		}
	})
}
