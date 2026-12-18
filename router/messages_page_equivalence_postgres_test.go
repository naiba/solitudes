//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// referencePrivateItems reads a member's messages whole, as the messages
// page did before it read only what sorts them.
func referencePrivateItems(t *testing.T, account *model.Account) []privateItem {
	t.Helper()
	db := solitudes.System.DB
	type row struct {
		model.RemotePost
		ReadAt     *time.Time
		ReceivedAt time.Time
	}
	var rows []row
	if err := db.Table("remote_post_recipients AS x").Joins("JOIN remote_posts p ON p.id = x.post_id").
		Where("x.account_id = ? AND x.mentioned AND NOT x.held_as_spam AND p.deleted_at IS NULL", account.ID).
		Select("p.*, x.read_at, x.received_at").Order("x.received_at DESC").Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var sent []model.Comment
	if err := db.Table("comments AS c").Preload("Account").Where(sentPrivateCondition, account.ID).
		Order("c.created_at DESC").Find(&sent).Error; err != nil {
		t.Fatal(err)
	}
	var items []privateItem
	for i := range rows {
		post := rows[i].RemotePost
		items = append(items, privateItem{At: rows[i].ReceivedAt, Received: &post, Unread: rows[i].ReadAt == nil})
	}
	for i := range sent {
		items = append(items, privateItem{At: sent[i].CreatedAt, Sent: &sent[i]})
	}
	sort.SliceStable(items, func(a, b int) bool {
		if !items[a].At.Equal(items[b].At) {
			return items[a].At.Before(items[b].At)
		}
		return items[a].id() < items[b].id()
	})
	return items
}

// The messages page lists and shows conversations as when every message
// was read whole: replies across both sides, a new message and its answer,
// a private reply in a followed post's discussion, and enough single
// messages for two pages.
func TestPostgresMessagesPageMatchesMessagesReadWhole(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	db := site.db
	member := &site.author
	at := time.Now().Add(-24 * time.Hour)
	next := func() time.Time {
		at = at.Add(time.Minute)
		return at
	}
	receive := func(post model.RemotePost) model.RemotePost {
		t.Helper()
		post.Kind, post.Visibility, post.PublishedAt = model.FollowKindFediverse, model.AudienceDirect, at
		if post.Content == "" {
			post.Content = "<p>" + post.ObjectID + "</p>"
		}
		if err := db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: member.ID, Mentioned: true, ReceivedAt: next()}).Error; err != nil {
			t.Fatal(err)
		}
		return post
	}
	send := func(comment model.Comment) model.Comment {
		t.Helper()
		comment.Nickname, comment.AccountID, comment.Private, comment.Markdown = member.Nickname, &member.ID, true, true
		comment.CreatedAt = next()
		if err := db.Omit("Account", "Article", "RemotePost").Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		return comment
	}
	alice, bob := "https://social.example/users/alice", "https://social.example/users/bob"
	first := receive(model.RemotePost{ObjectID: "https://social.example/notes/a1", AuthorID: alice, AuthorName: "Alice"})
	answer := send(model.Comment{RemotePostID: &first.ID, PrivateTo: alice, Content: "Hello **Alice**"})
	last := receive(model.RemotePost{ObjectID: "https://social.example/notes/a2", AuthorID: alice, AuthorName: "Alice", InReplyTo: commentObjectID(answer.ID)})
	direct := send(model.Comment{DirectTo: bob, Content: "Hi Bob"})
	receive(model.RemotePost{ObjectID: "https://social.example/notes/b1", AuthorID: bob, AuthorName: "Bob", InReplyTo: commentObjectID(direct.ID),
		Addressees: "https://other.example/users/carol"})
	// A message held for the member, and one held for another member only.
	heldHere := receive(model.RemotePost{ObjectID: "https://spam.example/notes/held", AuthorID: "https://spam.example/users/x", AuthorName: "X"})
	if err := db.Model(&model.RemotePostRecipient{}).Where("post_id = ?", heldHere.ID).Update("held_as_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	heldElsewhere := receive(model.RemotePost{ObjectID: "https://social.example/notes/held-elsewhere", AuthorID: bob, AuthorName: "Bob"})
	if err := db.Create(&model.RemotePostRecipient{PostID: heldElsewhere.ID, AccountID: site.reader.ID, Mentioned: true, ReceivedAt: next(), HeldAsSpam: true}).Error; err != nil {
		t.Fatal(err)
	}
	root := model.RemotePost{ObjectID: "https://social.example/notes/root", Kind: model.FollowKindFediverse, AuthorID: alice,
		Content: "<p>Root</p>", Visibility: model.AudiencePublic, PublishedAt: at}
	if err := db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	receive(model.RemotePost{ObjectID: "https://social.example/notes/t1", AuthorID: bob, AuthorName: "Bob", ThreadRootID: &root.ID, InReplyTo: root.ObjectID})
	for i := 0; i < 30; i++ {
		receive(model.RemotePost{ObjectID: fmt.Sprintf("https://social.example/notes/single-%d", i), AuthorID: fmt.Sprintf("https://social.example/users/u%d", i),
			AuthorName: fmt.Sprintf("Sender %d", i), Summary: map[bool]string{true: "a warning"}[i%7 == 0]})
	}

	// Rows written before these columns had defaults, or by hand, hold
	// NULL: read as empty, as gorm reads them.
	if err := db.Exec("UPDATE remote_posts SET in_reply_to = NULL, author_handle = NULL, author_url = NULL WHERE object_id LIKE ?", "%/notes/single-1%").Error; err != nil {
		t.Fatal(err)
	}
	send(model.Comment{DirectTo: alice, Content: "pending review", IsSpam: true})
	reference := groupConversations(referencePrivateItems(t, member))
	// The message held for another member is the member's 34th; the one
	// held for the member is not listed.
	if len(reference) != 35 {
		t.Fatalf("%d conversations, want 35", len(reference))
	}
	joined := false
	for _, thread := range reference {
		if thread.Key == "p-"+first.ID {
			joined = len(thread.Items) == 3 && thread.Items[0].id() == first.ID && thread.Items[1].id() == answer.ID && thread.Items[2].id() == last.ID
		}
	}
	if !joined {
		t.Fatal("Alice's reply was separated from the message sent to her")
	}
	for page := 1; page <= 2; page++ {
		data := viewData{}
		request := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/following/private?page=%d", page), nil)
		if err := listConversations(httptest.NewRecorder(), request, member, data); err != nil {
			t.Fatal(err)
		}
		from, to := (page-1)*conversationsPerPage, min(page*conversationsPerPage, len(reference))
		var want []conversationSummary
		for _, conversation := range reference[from:to] {
			want = append(want, summarizeConversation(conversation, member.ID))
		}
		got := data["conversations"].([]conversationSummary)
		if page == 1 && (len(got) == 0 || !got[0].Held || !got[0].LastSent || got[0].LastText != "pending review") {
			t.Fatalf("missing held message summary: %+v", got)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("page %d lists\n%+v\nwant\n%+v", page, got, want)
		}
	}
	for _, wanted := range reference {
		got, err := findConversation(member, wanted.Key)
		if err != nil {
			t.Fatalf("conversation %s: %v", wanted.Key, err)
		}
		if len(got.Items) != len(wanted.Items) {
			t.Fatalf("conversation %s has %d messages, want %d", wanted.Key, len(got.Items), len(wanted.Items))
		}
		for i := range wanted.Items {
			g, w := got.Items[i], wanted.Items[i]
			if !g.At.Equal(w.At) || g.Unread != w.Unread || !reflect.DeepEqual(g.Received, w.Received) || !reflect.DeepEqual(g.Sent, w.Sent) {
				t.Fatalf("conversation %s message %d is\n%+v %+v\nwant\n%+v %+v", wanted.Key, i, g.Received, g.Sent, w.Received, w.Sent)
			}
		}
	}
}

func TestPostgresOlderUnreadConversationsAreReachable(t *testing.T) {
	site := newFollowingTestSite(t, "folio")
	db := site.db
	if err := db.Exec(`WITH messages AS (INSERT INTO remote_posts(id,kind,object_id,author_id,visibility,published_at,in_reply_to) SELECT gen_random_uuid(),'fediverse','https://sender.test/'||i,'https://sender.test/bob','direct',now(),CASE WHEN i>2000 THEN 'https://sender.test/2' ELSE '' END FROM generate_series(1,2001)i RETURNING id,object_id) INSERT INTO remote_post_recipients(post_id,account_id,mentioned,received_at,read_at) SELECT id,?,true,now()+substring(object_id from '[0-9]+$')::int *interval '1 second',CASE WHEN object_id<>'https://sender.test/1' THEN now() END FROM messages`, site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	items, err := loadPrivateItems(&site.reader)
	if err != nil {
		t.Fatal(err)
	}
	reads := countReads(t, db)
	conversations := groupConversations(items)
	if n := reads(); n != 0 {
		t.Errorf("grouping re-read %d parents", n)
	}
	if len(items) != 2001 || len(conversations) != 2000 || !items[0].Unread {
		t.Fatalf("messages %d conversations %d", len(items), len(conversations))
	}
	if code, _, _ := site.page(t, "GET", "/following/private/c/p-"+items[0].id(), "reader-session", nil); code != 200 || privateUnreadCount(&site.reader) != 0 {
		t.Fatalf("opening oldest: %d", code)
	}
}
