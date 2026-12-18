//go:build postgres_test

package router

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// countReads counts the queries run on db until the test ends.
func countReads(t *testing.T, db *gorm.DB) func() int {
	t.Helper()
	var mu sync.Mutex
	reads := 0
	count := func(*gorm.DB) {
		mu.Lock()
		reads++
		mu.Unlock()
	}
	const name = "count_fanout_reads"
	if err := db.Callback().Query().Before("gorm:query").Register(name, count); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().Before("gorm:row").Register(name, count); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Callback().Query().Remove(name)
		db.Callback().Row().Remove(name)
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return reads
	}
}

// Followers on one server share its inbox: the list names each inbox once.
// Every follower was read and listed, 5000 rows for 200 servers on each
// article and comment of a popular author.
func TestPostgresFollowerInboxesListEachInboxOnce(t *testing.T) {
	site := newFediverseTestSite(t)
	var want []string
	for server := 0; server < 3; server++ {
		shared := fmt.Sprintf("https://server%d.example/inbox", server)
		want = append(want, shared)
		for user := 0; user < 4; user++ {
			actor := fmt.Sprintf("https://server%d.example/users/u%d", server, user)
			if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: actor, Inbox: actor + "/inbox", SharedInbox: shared}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	// A server without a shared inbox is sent to at the follower's own.
	alone := "https://alone.example/users/me"
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: alone, Inbox: alone + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	want = append(want, alone+"/inbox")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://port.example/users/a", Inbox: "https://port.example:443/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	want = append(want, "https://port.example:443/inbox")
	inboxes, err := followerInboxes(site.author.ID)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(inboxes)
	sort.Strings(want)
	if strings.Join(inboxes, " ") != strings.Join(want, " ") {
		t.Fatalf("inboxes %v, want %v", inboxes, want)
	}
}

// Queuing an activity checks the blocked servers once for all its inboxes:
// one lookup per inbox made each comment of a popular author wait for 200.
func TestPostgresQueuingAnActivityChecksBlockedServersOnce(t *testing.T) {
	site := newFediverseTestSite(t)
	for _, target := range []string{"blocked.example", "blockedparent.example"} {
		if err := site.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: target}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var inboxes []string
	for i := 0; i < 40; i++ {
		inboxes = append(inboxes, fmt.Sprintf("https://server%d.example/inbox", i))
	}
	inboxes = append(inboxes, "https://blocked.example/inbox", "https://social.blockedparent.example/inbox", inboxes[0])
	reads := countReads(t, site.db)
	if err := enqueueDelivery(site.author.ID, inboxes, map[string]any{"id": actorID(site.author.ID) + "#note", "type": "Create",
		"actor": actorID(site.author.ID), "object": map[string]any{"id": actorID(site.author.ID) + "/note", "type": "Note"}}); err != nil {
		t.Fatal(err)
	}
	if got := reads(); got > 1 {
		t.Fatalf("%d reads to queue one activity, want one", got)
	}
	var queued []string
	site.db.Model(&model.FediverseDelivery{}).Order("inbox").Pluck("inbox", &queued)
	if len(queued) != 40 {
		t.Fatalf("%d deliveries queued, want 40 (blocked servers and the repeated inbox left out): %v", len(queued), queued)
	}
	for _, inbox := range queued {
		if strings.Contains(inbox, "blocked") {
			t.Fatalf("queued for a blocked server: %s", inbox)
		}
	}
}

func TestPostgresUntrustedFollowerInboxOwnership(t *testing.T) {
	s, r := newGroupMessageSite(t)
	other := newFollowableServer(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	for _, row := range []model.FediverseFollower{{AccountID: s.author.ID, ActorID: bob, Inbox: bob + "/inbox", SharedInbox: other.server.URL + "/shared"}, {AccountID: s.author.ID, ActorID: carol, Inbox: other.server.URL + "/wrong"}} {
		if err := s.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if addresses, err := followerInboxes(s.author.ID); err != nil || len(addresses) != 1 || addresses[0] != bob+"/inbox" {
		t.Errorf("untrusted follower inboxes %v: %v", addresses, err)
	}
	if err := removeFollower(s.author.ID, carol, nil); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if got := other.received("Reject"); len(got) > 0 {
		t.Errorf("sent Reject across hosts: %v", got)
	}
}

func TestPostgresBroadcastRequiresCurrentFollow(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	f := model.FediverseFollower{AccountID: s.reader.ID, ActorID: bob, Inbox: bob + "/inbox"}
	if err := s.db.Create(&f).Error; err != nil {
		t.Fatal(err)
	}
	refusals, err := (&fediverseBlockList{}).deliveryRefusals()
	if err != nil {
		t.Fatal(err)
	}
	check := func(kind, cc string, want bool) {
		t.Helper()
		d := model.FediverseDelivery{AccountID: s.reader.ID, Inbox: f.Inbox, Payload: fmt.Sprintf(`{"type":%q,"to":["%s/followers"],"cc":[%q],"object":{"type":"Article"}}`, kind, actorID(s.reader.ID), cc)}
		if got, err := refusals.refuses(&d); err != nil || got != want {
			t.Errorf("%s %s refused %t %v", kind, cc, got, err)
		}
	}
	check("Create", "", false)
	if err := s.db.Delete(&f).Error; err != nil {
		t.Fatal(err)
	}
	check("Update", "", true)
	check("Create", bob, false)
	check("Delete", "", false)
}
