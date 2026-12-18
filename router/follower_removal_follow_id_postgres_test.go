//go:build postgres_test

package router

import (
	"testing"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// A follower removed while it follows again (a new Follow id) is removed
// with a Reject of the follow it has now. Removed by account and actor
// alone, the new follow was deleted while the Reject named the old one:
// the follower's server kept the new follow, and nothing reached it.
func TestPostgresAFollowerRemovedWhileItFollowsAgainIsRejectedAsItIsNow(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	const actor = "https://remote.example/users/x"
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: actor, Inbox: actor + "/inbox", FollowID: actor + "#follow/1"}).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeWriting(t, site.db, "delete", "fediverse_followers", func(db *gorm.DB) {
		db.Model(&model.FediverseFollower{}).Where("account_id = ? AND actor_id = ?", site.author.ID, actor).Update("follow_id", actor+"#follow/2")
	})
	if err := removeFollower(site.author.ID, actor, nil); err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := site.db.Model(&model.FediverseFollower{}).Where("actor_id = ?", actor).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	current, old := queuedPayloads(t, site.db, "Reject", actor+"#follow/2"), queuedPayloads(t, site.db, "Reject", actor+"#follow/1")
	if left != 0 || len(current) != 1 || len(old) != 0 {
		t.Fatalf("followers left %d, Rejects of the new follow %d and of the old %d, want the follow made meanwhile rejected", left, len(current), len(old))
	}
}
