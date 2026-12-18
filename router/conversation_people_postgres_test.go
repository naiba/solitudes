//go:build postgres_test

package router

import (
	"fmt"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
)

// The people of a conversation are looked up once each. Every message was
// looked up again, its author and each addressee (this site's own member
// too), and only then compared with the people already found: a long
// conversation between two people took two lookups per message.
func TestPostgresConversationPeopleAreLookedUpOnceEach(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	alice := "https://social.example/users/alice"
	// Cached profiles are usable only with a trusted same-origin inbox.
	if err := site.db.Create(&model.RemoteActor{ID: alice, Inbox: alice + "/inbox", PreferredUsername: "alice", Name: "Alice", URL: "https://social.example/@alice"}).Error; err != nil {
		t.Fatal(err)
	}
	var conversation privateConversation
	for i := 0; i < 20; i++ {
		post := model.RemotePost{ID: fmt.Sprintf("post-%d", i), AuthorID: alice, Addressees: actorID(site.author.ID)}
		conversation.Items = append(conversation.Items, privateItem{At: time.Now(), Received: &post})
	}
	reads := countReads(t, site.db)
	people := conversation.people()
	if len(people) != 1 || people[0].actor != alice || people[0].name != "Alice" || people[0].handle != "@alice@social.example" {
		t.Fatalf("people %+v, want Alice", people)
	}
	if got := reads(); got != 1 {
		t.Fatalf("%d lookups for one person, want one", got)
	}
}
