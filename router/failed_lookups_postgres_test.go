//go:build postgres_test

package router

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// failReadsMentioning makes the reads of one table that name a value
// fail, as under a statement timeout, and leaves its other reads alone.
func failReadsMentioning(t *testing.T, db *gorm.DB, table, value string) {
	t.Helper()
	var mu sync.Mutex
	name := "test:fail-reads-mentioning-" + value
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if tx.Statement.Table == table && strings.Contains(fmt.Sprintf("%v", tx.Statement.Clauses["WHERE"].Expression), value) {
			tx.AddError(errors.New("simulated statement timeout"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(name) })
}

// queuedDeliveries lists the inboxes deliveries were queued for.
func queuedDeliveries(t *testing.T, site *followingTestSite) []string {
	t.Helper()
	var inboxes []string
	if err := site.db.Model(&model.FediverseDelivery{}).Order("created_at").Pluck("inbox", &inboxes).Error; err != nil {
		t.Fatal(err)
	}
	return inboxes
}

// A member's reply whose parent cannot be read is not sent, and not shown
// to anyone: built as if it answered nothing, a private answer to Carol
// went to Bob, whose post it was under, and Bob could fetch it; a public
// one went out as an answer to the article.
func TestPostgresAReplyWhoseParentCannotBeReadGoesNowhere(t *testing.T) {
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
	private := model.Comment{Nickname: site.reader.Nickname, AccountID: &site.reader.ID, Content: "Only for Carol", Markdown: true,
		RemotePostID: &post.ID, ReplyTo: &carols.ID, Private: true}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&private).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	articleParentID := remote.server.URL + "/notes/carol-on-article"
	articleParent := model.Comment{Nickname: "Carol", Content: "Carol on the article", Source: "activitypub", RemoteID: &articleParentID,
		RemoteAuthorURL: carol, ArticleID: &site.post.ID}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&articleParent).Error; err != nil {
		t.Fatal(err)
	}
	public := model.Comment{Nickname: site.reader.Nickname, AccountID: &site.reader.ID, Content: "Answering Carol", Markdown: true,
		ArticleID: &site.post.ID, ReplyTo: &articleParent.ID}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&public).Error; err != nil {
		t.Fatal(err)
	}
	failReadsMentioning(t, site.db, "comments", carols.ID)
	failReadsMentioning(t, site.db, "comments", articleParent.ID)
	federateComment(private.ID, "Create")
	federateComment(public.ID, "Create")
	if queued := queuedDeliveries(t, site); len(queued) != 0 {
		t.Fatalf("replies whose parent could not be read went to %v", queued)
	}
	request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+private.ID, nil)
	request.Header.Set("Accept", activitypub.ContentType)
	if err := activitypub.Sign(request, nil, bob+"#main-key", remote.keys["bob"][1]); err != nil {
		t.Fatal(err)
	}
	if status, body := site.do(t, request); status == http.StatusOK {
		t.Fatalf("Bob fetched the answer to Carol: %s", body)
	}
	// Withdrawn as it was built, the Delete of either missed Carol: the
	// removal waits for a read that works.
	for _, comment := range []model.Comment{private, public} {
		if err := deleteCommentAndWithdraw(comment, nil); err == nil {
			t.Fatal("a comment whose withdrawal could not be built was deleted")
		}
		var left int64
		if err := site.db.Model(&model.Comment{}).Where("id = ?", comment.ID).Count(&left).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if left != 1 {
			t.Fatal("the comment is gone")
		}
	}
}

// Lookups that fail are not taken for absence on a member's requests: an
// undo, the private replies a signed server asks for, a reply page.
func TestPostgresMemberRequestsDoNotTakeFailedLookupsForAbsence(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	post := model.RemotePost{ObjectID: remote.server.URL + "/notes/liked", Kind: model.FollowKindFediverse, AuthorID: remote.actor("bob"), AuthorName: "Bob",
		Content: "<p>Liked</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemoteReaction{AccountID: site.reader.ID, PostID: post.ID, Kind: model.ReactionLike, ActivityID: actorID(site.reader.ID) + "#like"}).Error; err != nil {
		t.Fatal(err)
	}
	t.Run("undoing a like", func(t *testing.T) {
		failReads(t, site.db, "remote_reactions")
		// Taken for "not liked", nothing was undone and the page said done.
		if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}, "undo": {"1"}}); status == http.StatusSeeOther {
			t.Fatal("an undo whose like could not be read answered done")
		}
	})
	reply := model.Comment{Nickname: site.reader.Nickname, AccountID: &site.reader.ID, Content: "Private answer", Markdown: true,
		RemotePostID: &post.ID, Private: true}
	if err := site.db.Omit("Account", "Article", "RemotePost").Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := remoteActor(t.Context(), remote.actor("bob"), false); err != nil {
		t.Fatal(err)
	}
	t.Run("a signed server asking for a private reply", func(t *testing.T) {
		failReads(t, site.db, "remote_actors")
		request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+reply.ID, nil)
		request.Header.Set("Accept", activitypub.ContentType)
		if err := activitypub.Sign(request, nil, remote.actor("bob")+"#main-key", remote.keys["bob"][1]); err != nil {
			t.Fatal(err)
		}
		// 404 is final: the server dropped the reply it was sent.
		if status, _ := site.do(t, request); status == http.StatusNotFound {
			t.Fatal("a private reply whose readers could not be read answered 404")
		}
	})
	t.Run("a reply page", func(t *testing.T) {
		failReads(t, site.db, "comments")
		if status, _, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "reader-session", nil); status == http.StatusNotFound {
			t.Fatal("a reply page whose reply could not be read answered 404")
		}
	})
	t.Run("a reply fetched by a server", func(t *testing.T) {
		failReads(t, site.db, "comments")
		if status, _ := site.do(t, httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/"+reply.ID, nil)); status == http.StatusNotFound {
			t.Fatal("a comment that could not be read answered 404")
		}
	})
}
