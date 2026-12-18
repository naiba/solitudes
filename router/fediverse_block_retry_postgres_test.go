//go:build postgres_test

package router

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// failFollowerRemovals makes removing a follower fail while *failing.
func failFollowerRemovals(t *testing.T, db *gorm.DB, failing *bool) {
	t.Helper()
	name := "test:fail-follower-removals"
	if err := db.Callback().Delete().Before("gorm:delete").Register(name, func(tx *gorm.DB) {
		if *failing && tx.Statement.Table == "fediverse_followers" {
			tx.AddError(errors.New("simulated lock timeout"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Delete().Remove(name) })
}

// A block is saved with its audit record, then cleans up what the server
// already had here. A cleanup that failed is made again, every hour and
// when the block is submitted again. It was never made again: submitted
// again, the block was answered "already blocked", and the blocked
// server's follows stayed, receiving public posts.
func TestPostgresABlockWhoseCleanupFailedIsCleanedUpLater(t *testing.T) {
	const actor = "https://evil.example/users/x"
	setUp := func(t *testing.T) *fediverseTestSite {
		site := newFediverseTestSite(t)
		adminFediverseRoutes(t, site)
		if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: actor, Inbox: actor + "/inbox", FollowID: actor + "#follow"}).Error; err != nil {
			t.Fatal(err)
		}
		failing := true
		failFollowerRemovals(t, site.db, &failing)
		if status, body := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/blocks", url.Values{"target": {"evil.example"}})); status != http.StatusServiceUnavailable {
			t.Fatalf("a block whose cleanup failed: %d %s, want 503", status, body)
		}
		var block model.FediverseBlock
		if err := site.db.Take(&block, "target = ?", "evil.example").Error; err != nil || block.CleanedAt != nil {
			t.Fatalf("the block: %+v %v, want saved and not cleaned up", block, err)
		}
		var records int64
		if err := site.db.Model(&model.AuditEvent{}).Where("action = ? AND target_id = ?", "fediverse.block.create", block.ID).Count(&records).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if records != 1 {
			t.Fatalf("audit records of the block: %d, want 1", records)
		}
		if err := deleteFediverseBlockByID(block.ID, func(*model.FediverseBlock) moderationRecord { return nil }); err == nil {
			t.Fatal("lifted unfinished block")
		}
		if err := site.db.Take(&block, "id=?", block.ID).Error; err != nil {
			t.Fatal(err)
		}
		failing = false
		return site
	}
	followersLeft := func(site *fediverseTestSite) int64 {
		var count int64
		if err := site.db.Model(&model.FediverseFollower{}).Where("actor_id = ?", actor).Count(&count).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return count
	}
	cleaned := func(site *fediverseTestSite) bool {
		var block model.FediverseBlock
		if err := site.db.Take(&block, "target = ?", "evil.example").Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return block.CleanedAt != nil
	}
	t.Run("submitted again", func(t *testing.T) {
		site := setUp(t)
		if status, _ := site.do(t, adminForm(http.MethodPost, "/admin/fediverse/blocks", url.Values{"target": {"evil.example"}})); status != http.StatusConflict {
			t.Fatalf("submitted again: %d, want 409", status)
		}
		if followersLeft(site) != 0 || !cleaned(site) {
			t.Fatal("the cleanup was not made when the block was submitted again")
		}
	})
	t.Run("by the hourly maintenance", func(t *testing.T) {
		site := setUp(t)
		if err := cleanUpAfterBlocks(); err != nil {
			t.Fatal(err)
		}
		if followersLeft(site) != 0 || !cleaned(site) {
			t.Fatal("the cleanup was not made by the maintenance")
		}
	})
}

// A blocked account gets nothing, even while its follow is still stored
// (its cleanup failed or has not run): only blocked servers were left out
// of deliveries, and a blocked account still received public posts.
func TestPostgresABlockedAccountIsSentNothing(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	const blocked, other = "https://evil.example/users/x", "https://good.example/users/y"
	for _, actor := range []string{blocked, other} {
		if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: actor, Inbox: actor + "/inbox"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Create(&model.RemoteActor{ID: actor, Inbox: actor + "/inbox"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Typed with another case and a final dot, it names the same account.
	kind, target, err := parseBlockTarget("HTTPS://Evil.Example./users/x")
	if err != nil || kind != model.FediverseBlockActor || target != blocked {
		t.Fatalf("the account's block target: %s %q %v, want %q", kind, target, err, blocked)
	}
	if err := site.db.Create(&model.FediverseBlock{Kind: kind, Target: target}).Error; err != nil {
		t.Fatal(err)
	}
	inboxes, err := followerInboxes(site.reader.ID)
	if err != nil || len(inboxes) != 1 || inboxes[0] != other+"/inbox" {
		t.Fatalf("followers' inboxes: %v %v, want only %s", inboxes, err, other+"/inbox")
	}
	for actor, want := range map[string]string{blocked: "", other: other + "/inbox"} {
		if inbox, err := addresseeInbox(actor); err != nil || inbox != want {
			t.Fatalf("inbox of %s as addressed: %q %v, want %q", actor, inbox, err, want)
		}
	}
}
func TestPostgresBlockCleanupSurvivesConcurrentRevocation(t *testing.T) {
	s := newFediverseTestSite(t)
	a, b, c := "https://a.example/user", "https://b.example/user", "https://c.example/user"
	cm := model.Comment{Private: true, DirectTo: a + " " + b + " " + c, AccountID: &s.author.ID, Content: "private"}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeWriting(t, s.db, "update", "comments", func(db *gorm.DB) {
		if err := db.Model(&model.Comment{}).Where("id=?", cm.ID).Update("direct_to", a+" "+c).Error; err != nil {
			t.Fatal(err)
		}
	})
	if err := forgetPrivateRecipients(s.db, func(id string) bool { return id == a }); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&cm, "id=?", cm.ID).Error; err != nil || cm.DirectTo != c {
		t.Errorf("stale grant %q %v", cm.DirectTo, err)
	}
	d := model.FediverseDelivery{AccountID: s.author.ID, Inbox: c, Payload: "malformed"}
	if err := s.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	if err := applyFediverseBlock(nil); err != nil {
		t.Error(err)
	}
	if err := s.db.Take(&d, "id=?", d.ID).Error; err != nil || !d.Failed || d.LastError == "" {
		t.Errorf("corrupt delivery %v %v", d.Failed, err)
	}
}
func TestPostgresPausedProfileAndEndedBroadcasts(t *testing.T) {
	s := newFediverseTestSite(t)
	actor := "https://remote.example/user"
	inbox := actor + "/inbox"
	f := model.FediverseFollower{AccountID: s.author.ID, ActorID: actor, Inbox: inbox}
	if err := s.db.Create(&f).Error; err != nil {
		t.Fatal(err)
	}
	a := s.author
	for _, name := range []string{"Old name", "Latest name"} {
		a.Nickname = name
		solitudes.System.Config().Federation.ActivityPubDisabled = name == "Latest name"
		update, err := profileUpdateDelivery(&a)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.Transaction(update.storeIn); err != nil {
			t.Fatal(err)
		}
	}
	solitudes.System.Config().Federation.ActivityPubDisabled = false
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows, "account_id=?", a.ID).Error; err != nil || len(rows) != 1 {
		t.Fatal(err, len(rows))
	}
	if !strings.Contains(rows[0].Payload, "Latest name") {
		t.Error("stale profile")
	}
	ann, err := prepareDelivery(a.ID, []string{inbox}, map[string]any{"type": "Announce", "actor": actorID(a.ID), "object": actor + "/post", "cc": []string{actorID(a.ID) + "/followers"}})
	if err != nil || ann == nil {
		t.Fatal(err)
	}
	rows = append(rows, ann.rows...)
	blocks, err := loadFediverseBlockList()
	if err != nil {
		t.Fatal(err)
	}
	r, err := blocks.deliveryRefusals()
	if err != nil {
		t.Fatal(err)
	}
	for _, ended := range []bool{false, true} {
		if ended {
			if err := s.db.Where("actor_id=?", actor).Delete(&model.FediverseFollower{}).Error; err != nil {
				t.Fatal(err)
			}
		}
		for i := range rows {
			if refuse, err := r.refuses(&rows[i]); err != nil || refuse != ended {
				t.Errorf("%s ended=%t refused=%t %v", rows[i].Activity, ended, refuse, err)
			}
		}
	}
}
