//go:build postgres_test

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/webmention"
)

// These tests cover what a remote server may and may not do to data it
// does not own: every activity speaks only for its signed actor, about
// objects on that actor's own server.

func TestPostgresUnsignedSelfDeleteNeedsTheAccountGone(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	if _, err := remoteActor(context.Background(), bob, true); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: bob, Inbox: bob + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	unsignedDelete := func() int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"id": bob + "#delete", "type": "Delete", "actor": bob, "object": bob})
		request := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
		request.Header.Set("Content-Type", activitypub.ContentType)
		status, _ := site.do(t, request)
		return status
	}
	kept := func() (followers, actors int64) {
		if err := site.db.Model(&model.FediverseFollower{}).Where("actor_id = ?", bob).Count(&followers).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", bob).Count(&actors).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return
	}
	if status := unsignedDelete(); status != http.StatusUnauthorized {
		t.Fatalf("unsigned Delete of a live account: %d", status)
	}
	if followers, actors := kept(); followers != 1 || actors != 1 {
		t.Fatalf("an unsigned Delete removed a live account: followers %d, actors %d", followers, actors)
	}
	// A single 404 is ambiguous. Only an explicit Gone confirms removal.
	remote.mu.Lock()
	delete(remote.keys, "bob")
	remote.mu.Unlock()
	if status := unsignedDelete(); status != http.StatusUnauthorized {
		t.Fatalf("Delete of a deleted account: %d", status)
	}
	if followers, actors := kept(); followers != 1 || actors != 1 {
		t.Fatalf("a single 404 removed an account: followers %d, actors %d", followers, actors)
	}
	remote.mu.Lock()
	remote.actorGone = true
	remote.mu.Unlock()
	if status := unsignedDelete(); status != http.StatusAccepted {
		t.Fatalf("confirmed Gone: %d", status)
	}
	if followers, actors := kept(); followers != 0 || actors != 0 {
		t.Fatalf("after 410: followers %d, actors %d", followers, actors)
	}
}

func TestPostgresFediversePostTakesOverOnlyAPublicFeedEntryOfItsOwnServer(t *testing.T) {
	newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	ctx := context.Background()
	carol, err := remoteActor(ctx, remote.actor("carol"), true)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := remoteActor(ctx, remote.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	db := solitudes.System.DB
	entry := func(address string) model.RemotePost {
		t.Helper()
		post := model.RemotePost{ObjectID: address, Kind: model.FollowKindFeed, URL: address, AuthorName: "A blog", Content: "<p>The real entry</p>",
			Visibility: model.AudiencePublic, PublishedAt: time.Now()}
		if err := db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		return post
	}
	save := func(note map[string]any, author *model.RemoteActor) string {
		t.Helper()
		// As received: decoded from JSON, the audience lists are []any.
		encoded, _ := json.Marshal(note)
		var received activitypub.Object
		if err := json.Unmarshal(encoded, &received); err != nil {
			t.Fatal(err)
		}
		post, ok := readRemotePost(received, author)
		if !ok {
			t.Fatal("valid note did not parse")
		}
		id, err := saveRemotePost(post)
		if err != nil || id == "" {
			t.Fatalf("independent note missing: %v", err)
		}
		return id
	}
	unchanged := func(post model.RemotePost) {
		t.Helper()
		var stored model.RemotePost
		if err := db.Take(&stored, "id = ?", post.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if stored.Kind != model.FollowKindFeed || stored.ObjectID != post.ObjectID || stored.AuthorID != "" || !strings.Contains(stored.Content, "The real entry") {
			t.Fatalf("the feed entry was taken over: %+v", stored)
		}
	}
	// A post from carol whose url names an entry of another site.
	blog := entry("https://blog.example/posts/1")
	foreign := remote.note("carol", "m1", "<p>Gotcha</p>", true)
	foreign["url"] = blog.URL
	if id := save(foreign, carol); id == blog.ID {
		t.Fatal("a post of carol's server became another site's feed entry")
	}
	unchanged(blog)
	// The other way round: carol's post arrives first, then the blog's
	// entry it names. The entry stays the blog's own.
	early := remote.note("carol", "m2", "<p>Early</p>", true)
	early["url"] = "https://blog.example/posts/2"
	carolsID := save(early, carol)
	feedEntry := &model.RemotePost{ObjectID: "https://blog.example/posts/2#entry", Kind: model.FollowKindFeed, URL: "https://blog.example/posts/2",
		AuthorName: "A blog", Content: "<p>The real entry</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if id, err := saveRemotePost(feedEntry); err != nil || id == "" || id == carolsID {
		t.Fatalf("the blog's entry went into carol's post: %v", err)
	}
	// A followers-only post of bob never becomes a public entry, even of
	// his own server.
	privateEntry := entry(remote.server.URL + "/@bob/f9")
	if id := save(remote.note("bob", "f9", "<p>Only for followers</p>", false), bob); id == privateEntry.ID {
		t.Fatal("a followers-only post became a public feed entry")
	}
	unchanged(privateEntry)
	// A public post of bob is the same post as his feed's entry for it.
	publicEntry := entry(remote.server.URL + "/@bob/p1")
	if err := addPostOrigin(publicEntry.ID, remote.server.URL+"/@bob.rss", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if id := save(remote.note("bob", "p1", "<p>Hello</p>", true), bob); id != publicEntry.ID {
		t.Fatal("bob's post was not merged with his feed's entry for it")
	}
}

// Mastodon hosts many people: an account of bob's server is not bob. Only
// the account whose feed it is may become a feed entry, either way round.
func TestPostgresAnotherAccountOfTheSameServerCannotTakeAFeedEntry(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	ctx := context.Background()
	carol, err := remoteActor(ctx, remote.actor("carol"), true)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := remoteActor(ctx, remote.actor("bob"), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/@bob.smith.rss", "/@bob/other/feed.rss", "/@bob.rss?user=carol"} {
		if own, err := feedOwnedBy(site.db, remote.server.URL+path, bob.ID); err != nil || own {
			t.Errorf("owned %s: %v", path, err)
		}
	}
	bobsFeed := remote.server.URL + "/@bob.rss"
	now := time.Now()
	feed := func(link, text string) *gofeed.Feed {
		return &gofeed.Feed{Title: "Bob", Link: remote.server.URL + "/@bob", Items: []*gofeed.Item{{Title: text, Link: link, GUID: link,
			Content: "<p>" + text + "</p>", PublishedParsed: &now}}}
	}
	save := func(note map[string]any, author *model.RemoteActor) string {
		t.Helper()
		encoded, _ := json.Marshal(note)
		var received activitypub.Object
		if err := json.Unmarshal(encoded, &received); err != nil {
			t.Fatal(err)
		}
		post, ok := readRemotePost(received, author)
		if !ok {
			t.Fatal("the note was not read")
		}
		id, err := saveRemotePost(post)
		if err != nil || id == "" {
			t.Fatalf("save post %q: %v", id, err)
		}
		return id
	}
	entryOfBobsFeed := func(link string) model.RemotePost {
		t.Helper()
		var entry model.RemotePost
		if err := site.db.Joins("JOIN remote_post_origins o ON o.post_id = remote_posts.id").Where("o.source = ? AND remote_posts.url = ?", bobsFeed, link).
			Take(&entry).Error; err != nil {
			t.Fatal(err)
		}
		return entry
	}

	// Bob's entry first; carol sends a post naming its address.
	first := remote.server.URL + "/@bob/p1"
	if err := storeFeedItems(bobsFeed, feed(first, "The real entry of Bob"), now, true); err != nil {
		t.Fatal(err)
	}
	forged := remote.note("carol", "c1", "<p>Rewritten by carol</p>", true)
	forged["url"] = first
	save(forged, carol)
	if entry := entryOfBobsFeed(first); entry.Kind != model.FollowKindFeed || entry.AuthorID != "" || !strings.Contains(entry.Content, "The real entry of Bob") {
		t.Fatalf("carol took over bob's feed entry: %+v", entry)
	}

	// Carol's post first, naming the address of bob's next entry; the
	// entry stays bob's own.
	second := remote.server.URL + "/@bob/p2"
	early := remote.note("carol", "c2", "<p>Carol was here first</p>", true)
	early["url"] = second
	carolsPost := save(early, carol)
	if err := storeFeedItems(bobsFeed, feed(second, "The second entry of Bob"), now, true); err != nil {
		t.Fatal(err)
	}
	if entry := entryOfBobsFeed(second); entry.ID == carolsPost || !strings.Contains(entry.Content, "The second entry of Bob") {
		t.Fatalf("bob's feed shows carol's post: %+v", entry)
	}

	// Bob's own post is still his feed's entry.
	if id := save(remote.note("bob", "p1", "<p>Bob, from the fediverse</p>", true), bob); id != entryOfBobsFeed(first).ID {
		t.Fatal("bob's post was not merged with his feed's entry for it")
	}
	// A display URL is not proof of ownership on a multi-user server.
	if err := site.db.Model(carol).Update("url", bob.URL).Error; err != nil {
		t.Fatal(err)
	}
	if own, err := feedOwnedBy(site.db, bobsFeed, carol.ID); err != nil || own {
		t.Errorf("forged profile URL matched feed: %v", err)
	}
	// A dotted username isn't an extension of a shorter account's page.
	bobsFeed = remote.server.URL + "/@bob.other.rss"
	for i, early := range []bool{false, true} {
		key := []string{"late", "early"}[i]
		link := remote.server.URL + "/@bob.other/" + key
		note := remote.note("bob", key, "<p>Different author</p>", true)
		note["url"] = link
		if early {
			save(note, bob)
		}
		if err := storeFeedItems(bobsFeed, feed(link, "Independent entry"), now, true); err != nil {
			t.Fatal(err)
		}
		if !early {
			save(note, bob)
		}
		if entry := entryOfBobsFeed(link); entry.Kind != model.FollowKindFeed || !strings.Contains(entry.Content, "Independent entry") {
			t.Fatalf("merged distinct accounts: %+v", entry)
		}
	}
}

func TestPostgresObjectsMustBeTheSendersOwn(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	// Each activity must reach the inbox and get the answer it deserves:
	// unchecked, a request refused for another reason (a bad signature)
	// left nothing stored and passed the checks below.
	signedTo := func(user string, activity map[string]any, want int) {
		t.Helper()
		if status, body := site.do(t, remote.signed(t, user, "/inbox", activity)); status != want {
			t.Fatalf("%s %s: %d %s, want %d", user, activity["type"], status, body, want)
		}
	}
	// A followers-only post of bob, for his follower Morgan.
	secret := remote.note("bob", "f1", "<p>Only for my followers</p>", false)
	signedTo("bob", map[string]any{"id": remote.server.URL + "/activities/f1", "type": "Create", "actor": remote.actor("bob"), "object": secret}, http.StatusAccepted)
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", secret["id"]).Error; err != nil {
		t.Fatal(err)
	}
	// Carol sends Ada a message under the id of bob's post: Ada must not
	// be given bob's post.
	forged := map[string]any{"id": secret["id"], "type": "Note", "attributedTo": remote.actor("carol"), "content": "<p>Look</p>",
		"to": []string{actorID(site.author.ID)}, "published": time.Now().UTC().Format(time.RFC3339)}
	signedTo("carol", map[string]any{"id": remote.server.URL + "/activities/c1", "type": "Create", "actor": remote.actor("carol"), "object": forged}, http.StatusBadRequest)
	var leaked int64
	if err := site.db.Model(&model.RemotePostRecipient{}).Where("post_id = ? AND account_id = ?", post.ID, site.author.ID).Count(&leaked).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if leaked != 0 {
		t.Fatal("a forged id gave Ada bob's followers-only post")
	}
	// Ids on another server are not carol's to use: a reply that would
	// take the id of a reply yet to come, and a like under another id.
	claimed := "https://victim.example/notes/1"
	signedTo("carol", map[string]any{"id": remote.server.URL + "/activities/c2", "type": "Create", "actor": remote.actor("carol"),
		"object": map[string]any{"id": claimed, "type": "Note", "attributedTo": remote.actor("carol"), "content": "<p>First!</p>",
			"inReplyTo": articleObjectID(site.post.ID), "to": []string{activitypub.PublicAudience}}}, http.StatusBadRequest)
	var claims int64
	if err := site.db.Model(&model.Comment{}).Where("remote_id = ?", claimed).Count(&claims).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if claims != 0 {
		t.Fatal("carol stored a reply under an id of another server")
	}
	signedTo("carol", map[string]any{"id": "https://victim.example/likes/1", "type": "Like", "actor": remote.actor("carol"), "object": articleObjectID(site.post.ID)}, http.StatusBadRequest)
	var likes int64
	if err := site.db.Model(&model.Webmention{}).Where("source = ?", "https://victim.example/likes/1").Count(&likes).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if likes != 0 {
		t.Fatal("carol stored a like under an id of another server")
	}
}

func TestPostgresReactionsBelongToTheirActorNotToItsDeclaredAddress(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	carol := remote.actor("carol")
	if _, err := remoteActor(context.Background(), carol, true); err != nil {
		t.Fatal(err)
	}
	// Carol's actor document claims the address of somebody else's blog.
	if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", carol).Update("url", "https://victim.blog/").Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	victim := model.Webmention{ArticleID: site.post.ID, Source: "https://victim.blog/replies/42", Target: publicBaseURL() + "/hello-fediverse",
		Status: model.WebmentionVerified, Type: webmention.TypeReply, AuthorURL: "https://victim.blog/", URL: "https://victim.blog/replies/42", NextCheckAt: now}
	if err := site.db.Create(&victim).Error; err != nil {
		t.Fatal(err)
	}
	send := func(activity map[string]any) {
		t.Helper()
		if status, body := site.do(t, remote.signed(t, "carol", "/inbox", activity)); status != http.StatusAccepted {
			t.Fatalf("%s: %d %s", activity["type"], status, body)
		}
	}
	count := func(source string) int64 {
		var n int64
		if err := site.db.Model(&model.Webmention{}).Where("source = ?", source).Count(&n).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return n
	}
	like := carol + "#likes/1"
	send(map[string]any{"id": like, "type": "Like", "actor": carol, "object": articleObjectID(site.post.ID)})
	if count(like) != 1 {
		t.Fatal("carol's like was not kept")
	}
	send(map[string]any{"id": carol + "#undo/1", "type": "Undo", "actor": carol, "object": victim.Source})
	if count(victim.Source) != 1 {
		t.Fatal("carol took back a Webmention of the blog she claims")
	}
	send(map[string]any{"id": carol + "#undo/2", "type": "Undo", "actor": carol, "object": like})
	if count(like) != 0 {
		t.Fatal("carol could not take back her own like")
	}
	again := carol + "#likes/2"
	send(map[string]any{"id": again, "type": "Like", "actor": carol, "object": articleObjectID(site.post.ID)})
	send(map[string]any{"id": carol + "#delete", "type": "Delete", "actor": carol, "object": carol})
	if count(again) != 0 || count(victim.Source) != 1 {
		t.Fatalf("after carol deleted her account: her like %d, the blog's reply %d", count(again), count(victim.Source))
	}
}

func TestPostgresPrivateReplyToOwnReplyReachesTheRemotePerson(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	secret := remote.note("bob", "f1", "<p>Only for my followers</p>", false)
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/f1", "type": "Create",
		"actor": remote.actor("bob"), "object": secret})); status != http.StatusAccepted {
		t.Fatalf("create: %d %s", status, body)
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", secret["id"]).Error; err != nil {
		t.Fatal(err)
	}
	reply := func(form url.Values) model.Comment {
		t.Helper()
		if status, _, location := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", form); status != http.StatusSeeOther {
			t.Fatalf("reply: %d %s", status, location)
		}
		var comment model.Comment
		if err := site.db.Order("created_at DESC").Take(&comment, "remote_post_id = ?", post.ID).Error; err != nil {
			t.Fatal(err)
		}
		return comment
	}
	first := reply(url.Values{"content": {"Glad to be one of them."}})
	// The form to answer Morgan's own private reply names bob, who will
	// receive the answer.
	status, body, _ := site.page(t, http.MethodGet, "/following/posts/"+post.ID+"?reply_post="+post.ID+"&reply_to="+first.ID, "reader-session", nil)
	_, rest, found := strings.Cut(body, `id="following-reply-hint"`)
	hint, _, end := strings.Cut(rest, "</p>")
	if status != 200 || !found || !end || !strings.Contains(hint, "@bob@"+remote.host()) || strings.Contains(hint, "Morgan") {
		t.Fatalf("the private reply form names %q", hint)
	}
	second := reply(url.Values{"content": {"And one more thing."}, "reply_to": {first.ID}})
	if !second.Private || second.ReplyTo == nil || *second.ReplyTo != first.ID {
		t.Fatalf("the second reply: %+v", second)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 2 {
		t.Fatalf("private replies delivered to bob: %d", len(creates))
	}
	note := creates[1].Embedded("object")
	if strings.Join(activitypub.IDs(note["to"]), " ") != remote.actor("bob") || note.IsPublic() || activitypub.ID(note["inReplyTo"]) != commentObjectID(first.ID) {
		t.Fatalf("the answer to Morgan's own reply as delivered: %+v", note)
	}
}

func TestPostgresSignedRequesterIsTheKeysOwner(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFollowableServer(t)
	// An impostor declared bob's key id before bob was ever seen here.
	impostorKey, _, err := activitypub.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemoteActor{ID: "https://impostor.example/users/x", Inbox: "https://impostor.example/users/x/inbox",
		KeyID: remote.actor("bob") + "#main-key", PublicKeyPEM: impostorKey, FetchedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := remoteActor(context.Background(), remote.actor("bob"), true); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "https://example.test/ap/comments/x", nil)
	request.Header.Set("Accept", activitypub.ContentType)
	if err := activitypub.Sign(request, nil, remote.actor("bob")+"#main-key", remote.keys["bob"][1]); err != nil {
		t.Fatal(err)
	}
	// Both claim the key; only bob's own host speaks for it.
	if requester, err := signedRequesterAmong(request, []string{"https://impostor.example/users/x", remote.actor("bob")}); err != nil || requester == nil || requester.ID != remote.actor("bob") {
		t.Fatalf("the signer of bob's request: %+v", requester)
	}
}

func TestPostgresActorsThatCannotPublishArePausedAtStart(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	// Left as an earlier version left a reader who opted in to federate.
	if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	syncFederationStates()
	var account model.Account
	if err := site.db.Take(&account, "id = ?", site.reader.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if account.FederationPausedAt == nil {
		t.Fatal("a federated reader was not paused at start")
	}
	var author model.Account
	if err := site.db.Take(&author, "id = ?", site.author.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if author.FederationPausedAt != nil {
		t.Fatal("an author was paused")
	}
}

func TestPostgresHeldRepliesDoNotCountWhenRestoredOrPromoted(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Updates(map[string]any{"disable_comment": true, "comments_closed_at": time.Now(), "comment_num": 1}).Error; err != nil {
		t.Fatal(err)
	}
	comment := func(content string, replyTo *string, held bool) model.Comment {
		t.Helper()
		remoteID := "https://social.example/notes/" + strings.ReplaceAll(content, " ", "-")
		c := model.Comment{Nickname: "Lin", Content: content, Version: 1, ArticleID: &site.post.ID, Source: "activitypub", RemoteID: &remoteID,
			RemoteAuthorURL: "https://social.example/users/lin", ReplyTo: replyTo, HeldWhileClosed: held, CreatedAt: time.Now()}
		if err := site.db.Omit("Account").Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		return c
	}
	commentNum := func() int {
		var article model.Article
		if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return int(article.CommentNum)
	}
	visible := comment("before closing", nil, false)
	held := comment("after closing", nil, true)
	if _, err := setCommentSpam(held, true, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Take(&held, "id = ?", held.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if _, err := setCommentSpam(held, false, "", nil); err != nil {
		t.Fatal(err)
	}
	if n := commentNum(); n != 1 {
		t.Fatalf("comment count after a held reply was marked spam and restored: %d, want 1", n)
	}
	// A held answer to the visible comment moves up when it is deleted.
	comment("held answer", &visible.ID, true)
	if err := removeComment(visible, nil); err != nil {
		t.Fatal(err)
	}
	if n := commentNum(); n != 0 {
		t.Fatalf("comment count after deleting a comment with a held answer: %d, want 0", n)
	}
}
