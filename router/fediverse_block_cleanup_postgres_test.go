//go:build postgres_test

package router

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// Blocking a server checks every follower, queued delivery, followed source
// and followed post against the blocks with the blocks read once. One query
// per row made blocking a server take ten seconds on a site with 5000
// followers, past the request timeout on a larger one.
func TestPostgresBlockingAServerReadsTheBlocksOnce(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	db := site.db
	const others = 30
	create := func(row any) {
		t.Helper()
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < others; i++ {
		actor := fmt.Sprintf("https://server%d.example/users/u%d", i, i)
		create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: actor, Inbox: actor + "/inbox"})
		create(&model.FediverseDelivery{AccountID: site.author.ID, Inbox: actor + "/inbox", Payload: "{}", Activity: "Create", NextAttemptAt: time.Now().Add(time.Hour)})
		create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: actor, State: model.FollowStateActive})
		create(&model.RemotePost{ObjectID: actor + "/notes/1", Kind: model.FollowKindFediverse, AuthorID: actor, URL: actor + "/notes/1", PublishedAt: time.Now()})
	}
	// On the blocked server and on one of its subdomains.
	for _, actor := range []string{"https://blocked.example/users/b", "https://social.blocked.example/users/c"} {
		create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: actor, Inbox: actor + "/inbox"})
		create(&model.FediverseDelivery{AccountID: site.author.ID, Inbox: actor + "/inbox", Payload: "{}", Activity: "Create", NextAttemptAt: time.Now().Add(time.Hour)})
		create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: actor, State: model.FollowStateActive})
		create(&model.RemotePost{ObjectID: actor + "/notes/1", Kind: model.FollowKindFediverse, AuthorID: actor, URL: actor + "/notes/1", PublishedAt: time.Now()})
	}
	// A single account blocked on a server that is not.
	single := "https://server0.example/users/u0"
	create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: single})
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "blocked.example"}
	create(&block)

	reads := countReads(t, db)
	var blockReads atomic.Int32
	const countBlocks = "test:count-block-lookups"
	if err := db.Callback().Query().Before("gorm:query").Register(countBlocks, func(tx *gorm.DB) {
		if tx.Statement.Table == "fediverse_blocks" {
			blockReads.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(countBlocks) })
	if err := applyFediverseBlock(&block); err != nil {
		t.Fatal(err)
	}
	if got := blockReads.Load(); got != 1 {
		t.Errorf("%d block lookups, want one including the personal Reject", got)
	}
	// Each blocked post needs a lock and an interaction check. The cost
	// must not grow with the number of unaffected rows.
	got := reads()
	t.Logf("%d reads to apply a block", got)
	if got > 20 {
		t.Fatalf("%d reads to apply a block, want at most 20", got)
	}
	left := func(table any, column string) []string {
		var values []string
		if err := db.Model(table).Order(column).Pluck(column, &values).Error; err != nil {
			t.Fatal(err)
		}
		return values
	}
	// The personal inbox keeps one Reject in place of the queued Create.
	var actions []string
	if err := db.Model(&model.FediverseDelivery{}).Where("inbox = ?", single+"/inbox").Pluck("activity", &actions).Error; err != nil {
		t.Fatal(err)
	}
	if len(actions) != 1 || strings.SplitN(actions[0], " ", 2)[0] != "Reject" {
		t.Fatalf("blocked account's queue = %v, want one Reject", actions)
	}
	for _, check := range []struct {
		name   string
		values []string
		want   int
	}{
		{"followers", left(&model.FediverseFollower{}, "actor_id"), others - 1},
		{"deliveries", left(&model.FediverseDelivery{}, "inbox"), others},
		{"followed sources", left(&model.FollowedSource{}, "target"), others - 1},
		{"followed posts", left(&model.RemotePost{}, "author_id"), others - 1},
	} {
		if len(check.values) != check.want {
			t.Errorf("%s left: %d, want %d", check.name, len(check.values), check.want)
		}
		for _, value := range check.values {
			if value == single || value == "" || strings.Contains(value, "blocked.example") {
				t.Errorf("%s: kept %q of a blocked account", check.name, value)
			}
		}
	}
}
