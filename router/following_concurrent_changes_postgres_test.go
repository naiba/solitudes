//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

func countDeliveries(t *testing.T, db *gorm.DB, kind, objectID string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&model.FediverseDelivery{}).Where("split_part(activity, ' ', 1) = ? AND object_id = ?", kind, objectID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// A like, boost or follow taken back is taken back once, and only the one
// the member saw. A second request, or one whose like was undone and made
// again meanwhile, sent another Undo, which also withdrew the new Like
// still queued (see prepareDelivery): the post's author was told of an
// Undo and never of the like the page showed.
func TestPostgresTakingBackALikeOrFollowTakesBackOnlyWhatWasThere(t *testing.T) {
	setup := func(t *testing.T) (*followingTestSite, *followableServer, model.FollowedSource, model.RemotePost) {
		site := newFollowingTestSite(t, "indie")
		remote := newFollowableServer(t)
		source := followBob(t, site, remote)
		note := remote.note("bob", "taken-back", "<p>Hello</p>", true)
		site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/taken-back", "type": "Create", "actor": remote.actor("bob"), "object": note})
		var post model.RemotePost
		if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
			t.Fatal(err)
		}
		return site, remote, source, post
	}
	t.Run("a like undone while it is made again", func(t *testing.T) {
		site, remote, _, post := setup(t)
		site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}})
		site.db.Where("1 = 1").Delete(&model.FediverseDelivery{})
		changeBeforeWriting(t, site.db, "delete", "remote_reactions", func(db *gorm.DB) {
			db.Where("account_id = ? AND post_id = ?", site.reader.ID, post.ID).Delete(&model.RemoteReaction{})
			db.Create(&model.RemoteReaction{AccountID: site.reader.ID, PostID: post.ID, Kind: model.ReactionLike, ActivityID: newActivityID(site.reader.ID), CreatedAt: time.Now()})
			db.Create(&model.FediverseDelivery{AccountID: site.reader.ID, Inbox: remote.server.URL + "/users/bob/inbox", Payload: "{}", Activity: "Like",
				ObjectID: post.ObjectID, NextAttemptAt: time.Now()})
		})
		site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}, "undo": {"1"}})
		if likes, undos := countDeliveries(t, site.db, "Like", post.ObjectID), countDeliveries(t, site.db, "Undo", post.ObjectID); likes != 1 || undos != 0 {
			t.Fatalf("the like made meanwhile: %d Likes, %d Undos queued", likes, undos)
		}
	})
	t.Run("an unfollow while followed again", func(t *testing.T) {
		site, remote, source, _ := setup(t)
		bob := remote.actor("bob")
		site.db.Where("1 = 1").Delete(&model.FediverseDelivery{})
		changeBeforeWriting(t, site.db, "delete", "followed_sources", func(db *gorm.DB) {
			db.Delete(&model.FollowedSource{}, "id = ?", source.ID)
			db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: bob, State: model.FollowStatePending,
				FollowActivityID: followActivityID(site.reader.ID)})
			db.Create(&model.FediverseDelivery{AccountID: site.reader.ID, Inbox: remote.server.URL + "/users/bob/inbox", Payload: "{}", Activity: "Follow",
				ObjectID: bob, NextAttemptAt: time.Now()})
		})
		site.page(t, http.MethodPost, "/following/sources/"+source.ID+"/remove", "reader-session", nil)
		if follows, undos := countDeliveries(t, site.db, "Follow", bob), countDeliveries(t, site.db, "Undo", bob); follows != 1 || undos != 0 {
			t.Fatalf("the follow made meanwhile: %d Follows, %d Undos queued", follows, undos)
		}
	})
	t.Run("a follow asked again while it is removed", func(t *testing.T) {
		site, remote, source, _ := setup(t)
		bob := remote.actor("bob")
		site.db.Model(&model.FollowedSource{}).Where("id = ?", source.ID).Update("state", model.FollowStateRefused)
		site.db.Where("1 = 1").Delete(&model.FediverseDelivery{})
		changeBeforeWriting(t, site.db, "update", "followed_sources", func(db *gorm.DB) {
			db.Delete(&model.FollowedSource{}, "id = ?", source.ID)
		})
		// The follow found is not asked again (the Follow went out for a
		// follow this site no longer had): the member's follow is made
		// anew, stored with its request.
		_, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}})
		var follows []model.FollowedSource
		site.db.Find(&follows, "account_id = ? AND target = ?", site.reader.ID, bob)
		if count := countDeliveries(t, site.db, "Follow", bob); count != 1 || len(follows) != 1 || follows[0].ID == source.ID ||
			follows[0].State != model.FollowStatePending || !strings.Contains(location, "notice=follow_requested") {
			t.Fatalf("a follow removed meanwhile: %d Follows queued, follows %+v, answered %s", count, follows, location)
		}
	})
}
