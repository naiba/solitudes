//go:build postgres_test

package router

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

// followBob makes the reader follow bob (accepted) and returns the follow.
func followBob(t *testing.T, site *followingTestSite, remote *followableServer) model.FollowedSource {
	t.Helper()
	if status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}}); status != http.StatusSeeOther {
		t.Fatalf("follow: %d %s", status, location)
	}
	var source model.FollowedSource
	if err := site.db.Take(&source, "account_id = ?", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	site.inbox(t, remote, "bob", map[string]any{"type": "Accept", "actor": remote.actor("bob"), "id": remote.server.URL + "/accept/1",
		"object": map[string]any{"id": source.FollowActivityID, "type": "Follow", "actor": actorID(site.reader.ID), "object": remote.actor("bob")}})
	return source
}

func publishedAt(note map[string]any, minutesAgo int) map[string]any {
	note["published"] = time.Now().Add(-time.Duration(minutesAgo) * time.Minute).UTC().Format(time.RFC3339)
	return note
}

// A feed entry whose fediverse copy's author cannot be read waits for the
// next fetch: taken for "not the feed's owner", the entry was stored a
// second time beside the fediverse copy.
func TestPostgresAFeedEntryWhoseOwnerCannotBeReadWaits(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	feedURL := remote.server.URL + "/@bob.rss"
	note := remote.note("bob", "both", "<p>From the fediverse.</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/both", "type": "Create", "actor": remote.actor("bob"), "object": note})
	published := time.Now().Add(-time.Hour)
	link := note["url"].(string)
	feed := &gofeed.Feed{Title: "Bob", Link: remote.server.URL + "/@bob", Items: []*gofeed.Item{{Link: link, GUID: link + "#entry", Title: "Both",
		Description: "<p>Both</p>", PublishedParsed: &published}}}
	failReads(t, site.db, "remote_actors")
	if err := storeFeedItems(feedURL, feed, time.Now(), false); err == nil {
		t.Fatal("a feed entry whose owner could not be read was stored")
	}
	var copies int64
	if err := site.db.Model(&model.RemotePost{}).Where("url = ?", link).Count(&copies).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if copies != 1 {
		t.Fatalf("%d copies of the post, want the fediverse one only", copies)
	}
}

// Saving what a discussion fetch read is this site's work: a write that
// failed is this site's failure, and the request stays queued (see
// takeLocalFailure). Returned bare, it was taken for the other server's
// and the request was answered, the edit or deletion lost until a member
// opened the post after the cooldown.
func TestPostgresADiscussionFetchThatCannotSaveIsThisSitesFailure(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	root := remote.note("bob", "kept", "<p>Kept here</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/kept", "type": "Create", "actor": remote.actor("bob"), "object": root})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", root["id"]).Error; err != nil {
		t.Fatal(err)
	}
	t.Run("the post read again", func(t *testing.T) {
		failWrites(t, site.db, "remote_posts")
		if err := fetchThread(context.Background(), &post); !egress.IsLocal(err) {
			t.Fatalf("a fetch that could not save: %v", err)
		}
	})
	t.Run("the post gone", func(t *testing.T) {
		delete(remote.notes, root["id"].(string))
		failWrites(t, site.db, "remote_posts")
		if err := fetchThread(context.Background(), &post); !egress.IsLocal(err) {
			t.Fatalf("a fetch that could not withdraw the post: %v", err)
		}
	})
}

// The discussion of a followed post is read from its server's replies
// collections (Mastodon's shape), shown as a thread on the post's page, and
// kept, refreshed and removed with the post.
func TestPostgresFollowedPostDiscussion(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	other := newFollowableServer(t)
	previousImages := imageCacheDir
	imageCacheDir = t.TempDir()
	t.Cleanup(func() { imageCacheDir = previousImages })
	followBob(t, site, remote)

	root := publishedAt(remote.note("bob", "1", "<p>What do you grow?</p>", true), 60)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/1", "type": "Create", "actor": remote.actor("bob"), "object": root})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", root["id"]).Error; err != nil {
		t.Fatal(err)
	}
	rootID := root["id"].(string)
	selfReply := publishedAt(remote.note("bob", "1a", "<p>Tomatoes, for a start.</p>", true), 50)
	selfReply["inReplyTo"] = rootID
	carolReply := publishedAt(remote.note("carol", "1b", "<p>Beans here.</p>", true), 40)
	carolReply["inReplyTo"] = rootID
	nested := publishedAt(remote.note("bob", "1c", "<p>Beans are easy.</p>", true), 30)
	nested["inReplyTo"] = carolReply["id"]
	nested["attachment"] = []any{map[string]any{"type": "Document", "mediaType": "image/png", "url": remote.server.URL + "/media/beans.png"}}
	elsewhere := publishedAt(other.note("carol", "x1", "<p>Potatoes, from another server.</p>", true), 20)
	elsewhere["inReplyTo"] = rootID
	private := remote.note("carol", "1d", "<p>followers only answer</p>", false)
	private["inReplyTo"] = rootID
	remote.selfReplies[rootID] = []any{selfReply["id"]}
	remote.otherReplies[rootID] = []any{
		carolReply, elsewhere["id"], private["id"],
		// An object claimed for another server is fetched there, not trusted.
		map[string]any{"id": other.server.URL + "/notes/forged", "type": "Note", "attributedTo": other.actor("bob"), "content": "forged words",
			"inReplyTo": rootID, "to": []any{activitypub.PublicAudience}},
		// This site's own objects are its comments.
		commentObjectID("00000000-0000-0000-0000-000000000001"),
	}
	remote.otherReplies[carolReply["id"].(string)] = []any{nested}

	if err := fetchThread(context.Background(), &post); err != nil {
		t.Fatal(err)
	}
	var stored []model.RemotePost
	site.db.Where("thread_root_id = ?", post.ID).Order("published_at").Find(&stored)
	var storedIDs []string
	for _, reply := range stored {
		storedIDs = append(storedIDs, reply.ObjectID)
	}
	want := []string{selfReply["id"].(string), carolReply["id"].(string), nested["id"].(string), elsewhere["id"].(string)}
	if strings.Join(storedIDs, " ") != strings.Join(want, " ") {
		t.Fatalf("discussion stored %v, want %v", storedIDs, want)
	}
	byObject := map[string]model.RemotePost{}
	for _, reply := range stored {
		byObject[reply.ObjectID] = reply
	}
	if reply := byObject[elsewhere["id"].(string)]; reply.AuthorID != other.actor("carol") || !strings.Contains(reply.Content, "another server") {
		t.Fatalf("reply from another server stored as %+v", reply)
	}

	// The post's page shows the thread, each answer under what it answers.
	status, body, _ := site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	if status != http.StatusOK || strings.Contains(body, "forged words") || strings.Contains(body, "followers only answer") {
		t.Fatalf("post page %d: %s", status, body)
	}
	order := []string{"Tomatoes, for a start.", "Beans here.", "Beans are easy.", "Potatoes, from another server."}
	last := -1
	for _, text := range order {
		at := strings.Index(body, text)
		if at <= last {
			t.Fatalf("discussion order: %q at %d after %d\n%s", text, at, last, body)
		}
		last = at
	}
	nestedEntry := byObject[nested["id"].(string)]
	carolEntry := byObject[carolReply["id"].(string)]
	if !strings.Contains(body, `id="d-`+nestedEntry.ID+`" class="discussion-entry"`) || !strings.Contains(body, `data-testid="comment-parent-link" href="#d-`+carolEntry.ID+`"`) ||
		strings.Count(body, `data-testid="discussion-entry"`) != 4 {
		t.Fatalf("discussion entries: %s", body)
	}

	// A discussion reply opens in its discussion, for those who may see it.
	if status, _, location := site.page(t, http.MethodGet, "/following/posts/"+nestedEntry.ID, "reader-session", nil); status != http.StatusFound ||
		location != "/following/posts/"+post.ID+"?focus_post="+nestedEntry.ID+"#d-"+nestedEntry.ID {
		t.Fatalf("discussion reply opened: %d %s", status, location)
	}
	if status, _, _ := site.page(t, http.MethodGet, "/following/posts/"+nestedEntry.ID, "author-session", nil); status != http.StatusNotFound {
		t.Fatalf("a member who does not follow bob opened a discussion reply: %d", status)
	}

	// Answering an entry: the form names it, the reply goes to it, and the
	// member returns to the discussion.
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID+"?reply_post="+carolEntry.ID, "reader-session", nil)
	if !strings.Contains(body, `action="/following/posts/`+carolEntry.ID+`/reply"`) || !strings.Contains(body, `data-testid="following-reply-cancel"`) {
		t.Fatalf("reply form for an entry: %s", body)
	}
	status, _, location := site.page(t, http.MethodPost, "/following/posts/"+carolEntry.ID+"/reply", "reader-session",
		url.Values{"content": {"Which beans?"}, "discussion": {post.ID}})
	var answer model.Comment
	if err := site.db.Take(&answer, "remote_post_id = ?", carolEntry.ID).Error; err != nil {
		t.Fatal(err)
	}
	if status != http.StatusSeeOther || location != "/following/posts/"+post.ID+"?focus_post="+carolEntry.ID+"&focus="+answer.ID+"#d-"+answer.ID {
		t.Fatalf("reply in the discussion: %d %s", status, location)
	}
	for _, target := range []string{answer.ID, site.reader.ID} {
		code, _, dest := site.page(t, "GET", "/following/posts/"+carolEntry.ID+"?reply_post="+carolEntry.ID+"&reply_to="+target, "reader-session", nil)
		if code != 302 || !strings.Contains(dest, "reply_to="+target) {
			t.Errorf("lost target %s %d %s", target, code, dest)
			continue
		}
		code, page, _ := site.page(t, "GET", strings.Split(dest, "#")[0], "reader-session", nil)
		if code != 200 || strings.Contains(page, `name="reply_to" value="`+target+`"`) != (target == answer.ID) || target != answer.ID && strings.Contains(page, `action="/following/posts/`+carolEntry.ID+`/reply"`) {
			t.Errorf("invalid reply form for %s", target)
		}
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 1 || activitypub.ID(creates[0].Embedded("object")["inReplyTo"]) != carolReply["id"] {
		t.Fatalf("reply delivered as %+v", creates)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/following/posts/"+carolEntry.ID+"/react", "reader-session",
		url.Values{"kind": {"like"}, "return_to": {"/following/posts/" + post.ID + "#d-" + carolEntry.ID}}); status != http.StatusSeeOther {
		t.Fatalf("like in the discussion: %d", status)
	}
	deliverDueActivities()
	if likes := remote.received("Like"); len(likes) != 1 || activitypub.ID(likes[0]["object"]) != carolReply["id"] {
		t.Fatalf("Like delivered as %+v", likes)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	if !strings.Contains(body, `id="d-`+answer.ID+`" class="discussion-entry"`) || !strings.Contains(body, `data-testid="comment-parent-link" href="#d-`+carolEntry.ID+`"`) || !strings.Contains(body, "Which beans?") ||
		!strings.Contains(body, `aria-pressed="true" data-testid="discussion-like"`) {
		t.Fatalf("the member's answer or like is not in the discussion: %s", body)
	}

	// An answer to the member that the fetcher kept first is shown once, as
	// the member's conversation.
	bobAnswer := remote.note("bob", "1e", "<p>Runner beans.</p>", true)
	bobAnswer["inReplyTo"] = commentObjectID(answer.ID)
	early := model.RemotePost{ObjectID: bobAnswer["id"].(string), Kind: model.FollowKindFediverse, AuthorID: remote.actor("bob"), AuthorName: "Bob",
		Attachments: `[{"url":"https://example.org/beans.jpg","name":"Green beans"}]`, Content: "<p>Runner beans.</p>", InReplyTo: commentObjectID(answer.ID), ThreadRootID: &post.ID, PublishedAt: time.Now().Add(-2 * time.Hour)}
	if err := site.db.Create(&early).Error; err != nil {
		t.Fatal(err)
	}
	// Someone liked the fetched copy already: that copy has to stay.
	if err := site.db.Create(&model.RemoteReaction{AccountID: site.author.ID, PostID: early.ID, Kind: model.ReactionLike, ActivityID: newActivityID(site.author.ID), CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	liked := model.RemoteReaction{AccountID: site.reader.ID, PostID: early.ID, Kind: model.ReactionLike, ActivityID: "https://example.test/like-early", CreatedAt: time.Now()}
	if err := site.db.Create(&liked).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemoteReaction{AccountID: site.reader.ID, PostID: early.ID, Kind: model.ReactionAnnounce, ActivityID: newActivityID(site.reader.ID), CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/1e", "type": "Create", "actor": remote.actor("bob"), "object": bobAnswer})
	var duplicates int64
	if err := site.db.Model(&model.RemotePost{}).Where("object_id = ?", bobAnswer["id"]).Count(&duplicates).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	var bobComment model.Comment
	if err := site.db.Take(&bobComment, "remote_id = ?", bobAnswer["id"]).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if duplicates != 1 || strings.Count(body, "Runner beans.") != 1 || !strings.Contains(body, `id="d-`+bobComment.ID+`" class="discussion-entry"`) || !strings.Contains(body, `data-testid="comment-parent-link" href="#d-`+answer.ID+`"`) ||
		strings.Contains(body, `id="d-`+early.ID+`"`) {
		t.Fatalf("the answer is kept %d times as a post, %d times on the page: %s", duplicates, strings.Count(body, "Runner beans."), body)
	}

	if !strings.Contains(body, "Green beans") || strings.Count(body, `action="/following/posts/`+early.ID+`/react"`) != 2 || !strings.Contains(body, `aria-pressed="true" data-testid="discussion-boost"`) {
		t.Error("missing reaction controls on merged comment")
	}
	for _, kind := range []string{"like", "announce"} {
		if code, _, _ := site.page(t, "POST", "/following/posts/"+early.ID+"/react", "reader-session", url.Values{"kind": {kind}, "undo": {"1"}}); code != 303 {
			t.Fatal(kind, code)
		}
	}
	var remaining int64
	if err := site.db.Model(&model.RemoteReaction{}).Where("post_id=? AND account_id=?", early.ID, site.reader.ID).Count(&remaining).Error; err != nil || remaining != 0 || countDeliveries(t, site.db, "Undo", early.ObjectID) != 2 {
		t.Error(remaining, err)
	}
	if err := site.db.Take(&model.RemoteReaction{}, "post_id=? AND account_id=? AND kind='like'", early.ID, site.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	// Administrators see discussion replies marked, reaching those who see the post.
	status, body, _ = site.page(t, http.MethodGet, "/admin/fediverse/posts?view=list&account="+site.reader.ID, "author-session", nil)
	for _, marker := range []string{`data-testid="remote-post-discussion-reply"`, "Potatoes, from another server."} {
		if status != http.StatusOK || !strings.Contains(body, marker) {
			t.Fatalf("admin list of what reaches the member: %d, missing %s", status, marker)
		}
	}
	// Its row counts the member who sees its post.
	at := strings.Index(body, "Potatoes, from another server.")
	row := body[at:]
	if next := strings.Index(row, `data-testid="admin-remote-post"`); next > 0 {
		row = row[:next]
	}
	if !strings.Contains(row, "1 位会员关注") && !strings.Contains(row, "1 members follow") {
		t.Fatalf("the discussion reply's row does not count the member: %s", row)
	}

	// Fetched again: an edit applies, and a reply deleted at its server goes
	// with its cached picture.
	picture := remote.server.URL + "/media/beans.png"
	if err := writeImageEntry(&imageCacheEntry{Name: imageCacheName(picture), URL: picture, Type: "image/png", Size: 3, FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(imageDataPath(imageCacheName(picture)), []byte("png"), 0o600)
	remote.mu.Lock()
	remote.notes[rootID]["content"] = "<p>What do you grow this year?</p>"
	remote.mu.Unlock()
	delete(remote.notes, bobAnswer["id"].(string))
	delete(remote.notes, nested["id"].(string))
	remote.otherReplies[carolReply["id"].(string)] = []any{nested["id"]}
	if err := fetchThread(context.Background(), &post); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Take(&model.Comment{}, "remote_id=?", bobAnswer["id"]).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("public duplicate of withdrawn discussion reply stayed: %v", err)
	}
	var nestedLeft int64
	if err := site.db.Model(&model.RemotePost{}).Where("object_id = ?", nested["id"]).Count(&nestedLeft).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !strings.Contains(post.Content, "this year") || nestedLeft != 0 {
		t.Fatalf("after fetching again: content %q, deleted reply kept %d", post.Content, nestedLeft)
	}
	if _, err := readImageEntry(imageCacheName(picture)); !os.IsNotExist(err) {
		t.Fatalf("the deleted reply's picture stayed cached: %v", err)
	}

	// Cleanup keeps old discussion replies while the post stays, then
	// removes them with it; one a member answered or liked stands alone.
	old := time.Now().Add(-2 * model.FollowedContentRetention)
	if err := site.db.Model(&model.RemotePost{}).Where("thread_root_id = ?", post.ID).Updates(map[string]any{"published_at": old, "created_at": old}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), site.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var kept int64
	if err := site.db.Model(&model.RemotePost{}).Where("thread_root_id = ?", post.ID).Count(&kept).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if kept != 4 {
		t.Fatalf("cleanup left %d discussion replies of a kept post, want 4", kept)
	}
	if err := withdrawRemotePost(&post); err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), site.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var left []model.RemotePost
	// Both were aged to the same time above: the object id breaks the tie
	// (the order of equal rows changed with the table's indexes).
	site.db.Where("object_id <> ?", rootID).Order("published_at, object_id").Find(&left)
	if len(left) != 2 || left[0].ID != carolEntry.ID || left[1].ID != early.ID || left[0].ThreadRootID != nil || left[1].ThreadRootID != nil {
		t.Fatalf("after the post went, the answered and the liked reply should stand alone: %+v", left)
	}
}

// Opening a post asks for its discussion once per cooldown, and only with
// the outgoing proxy set.
func TestPostgresFollowedPostRequestsItsDiscussion(t *testing.T) {
	site := newFollowingTestSite(t, "folio")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	root := remote.note("bob", "1", "<p>Hello.</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/1", "type": "Create", "actor": remote.actor("bob"), "object": root})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", root["id"]).Error; err != nil {
		t.Errorf("query: %v", err)
	}

	_, body, _ := site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if post.ThreadFetchPending || strings.Contains(body, `data-testid="following-discussion-pending"`) || !strings.Contains(body, `data-testid="following-discussion-empty"`) {
		t.Fatalf("without a proxy: pending %v, page %s", post.ThreadFetchPending, body)
	}
	egresstest.Use(t, nil, nil)
	_, body, _ = site.page(t, http.MethodGet, "/following/posts/"+post.ID, "reader-session", nil)
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !post.ThreadFetchPending || !strings.Contains(body, `data-testid="following-discussion-pending"`) {
		t.Fatalf("with a proxy: pending %v, page %s", post.ThreadFetchPending, body)
	}
	fetchPendingThreads()
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if post.ThreadFetchPending || post.ThreadFetchedAt == nil {
		t.Fatalf("after the fetch: %+v", post)
	}
	if requestThreadFetch(site.db, &post) {
		t.Fatal("asked again within the cooldown")
	}
}

// Someone followed both by fediverse account and by feed has each post
// once, whichever copy arrives first; the fediverse copy wins.
func TestPostgresFollowingKeepsOneCopyOfAPostFromFeedAndFediverse(t *testing.T) {
	site := newFollowingTestSite(t, "cactus")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	feedURL := remote.server.URL + "/@bob.rss"
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFeed, Target: feedURL, Name: "Bob's feed",
		State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	feedWith := func(link, title string) *gofeed.Feed {
		published := time.Now().Add(-time.Hour)
		return &gofeed.Feed{Title: "Bob", Link: remote.server.URL + "/@bob", Items: []*gofeed.Item{{Link: link, GUID: link, Title: title,
			Description: "<p>" + title + "</p>", PublishedParsed: &published}}}
	}

	// The feed entry first; then the fediverse post takes its place.
	early := remote.note("bob", "7", "<p>Seven, from the fediverse.</p>", true)
	if err := storeFeedItems(feedURL, feedWith(early["url"].(string), "Seven"), time.Now(), false); err != nil {
		t.Fatal(err)
	}
	var feedEntry model.RemotePost
	if err := site.db.Take(&feedEntry, "url = ?", early["url"]).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Create(&model.Comment{Nickname: "morgan", AccountID: &site.reader.ID, Content: "kept", Markdown: true, RemotePostID: &feedEntry.ID}).Error; err != nil {
		t.Fatal(err)
	}
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/7", "type": "Create", "actor": remote.actor("bob"), "object": early})
	var copies []model.RemotePost
	site.db.Where("url = ?", early["url"]).Find(&copies)
	if len(copies) != 1 || copies[0].ID != feedEntry.ID || copies[0].Kind != model.FollowKindFediverse || copies[0].ObjectID != early["id"] ||
		copies[0].AuthorID != remote.actor("bob") || !strings.Contains(copies[0].Content, "from the fediverse") {
		t.Fatalf("copies after the fediverse post arrived: %+v", copies)
	}
	var origins int64
	if err := site.db.Model(&model.RemotePostOrigin{}).Where("post_id = ?", feedEntry.ID).Count(&origins).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var comments int64
	if err := site.db.Model(&model.Comment{}).Where("remote_post_id = ?", feedEntry.ID).Count(&comments).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if origins != 2 || comments != 1 {
		t.Fatalf("the post keeps %d origins and %d replies, want 2 and 1", origins, comments)
	}

	// The fediverse post first; the feed entry joins it.
	later := remote.note("bob", "8", "<p>Eight.</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/8", "type": "Create", "actor": remote.actor("bob"), "object": later})
	if err := storeFeedItems(feedURL, feedWith(later["url"].(string), "Eight"), time.Now(), false); err != nil {
		t.Fatal(err)
	}
	copies = nil
	site.db.Where("url = ? OR object_id = ?", later["url"], later["url"]).Find(&copies)
	if len(copies) != 1 || copies[0].Kind != model.FollowKindFediverse {
		t.Fatalf("copies after the feed entry arrived: %+v", copies)
	}
	if err := site.db.Model(&model.RemotePostOrigin{}).Where("post_id = ?", copies[0].ID).Count(&origins).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	_, body, _ := site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if origins != 2 || strings.Count(body, "Eight.") != 1 || strings.Count(body, "from the fediverse") != 1 {
		t.Fatalf("reading page lists a post twice (origins %d): %s", origins, body)
	}

	// A withdrawal is durable even when cleanup has not removed the row yet.
	if err := markRemoteWithdrawal(remote.actor("bob"), later["id"].(string)); err != nil {
		t.Fatal(err)
	}
	otherFeed := remote.server.URL + "/@bob/feed.rss"
	if err := storeFeedItems(otherFeed, feedWith(later["url"].(string), "Eight"), time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&model.RemotePostOrigin{}).Where("source = ?", otherFeed).Count(&origins).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Where("url = ?", later["url"]).Find(&copies).Error; err != nil {
		t.Fatal(err)
	}
	if origins != 0 || len(copies) != 1 {
		t.Fatalf("withdrawn post has %d new origins and %d copies", origins, len(copies))
	}
}

// A collection may retain a stale link to a reply after a visibility change.
// Only the reply's own origin and author can withdraw the cached copy.
func TestPostgresListedReplyBecomesPrivate(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	root := remote.note("bob", "discussion", "note", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.actor("bob") + "/note", "actor": remote.actor("bob"), "type": "Create", "object": root})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id=?", root["id"]).Error; err != nil {
		t.Fatal(err)
	}
	answer := remote.note("bob", "listed", "first version", true)
	answer["inReplyTo"] = root["id"]
	id := answer["id"].(string)
	remote.selfReplies[post.ObjectID] = []any{id}
	check := func(want int) {
		t.Helper()
		if err := fetchThread(t.Context(), &post); err != nil {
			t.Fatal(err)
		}
		var replies []model.RemotePost
		if err := site.db.Where("object_id=?", id).Find(&replies).Error; err != nil || len(replies) != want || want == 1 && replies[0].Content != "first version" {
			t.Fatalf("got %+v, want %d public replies: %v", replies, want, err)
		}
	}
	check(1)
	answer["to"] = []string{remote.actor("bob") + "/followers"}
	answer["content"] = "private revision"
	answer["id"] = id + "-different"
	check(1)
	answer["id"] = id
	answer["attributedTo"] = remote.actor("carol")
	check(1)
	answer["attributedTo"] = remote.actor("bob")
	check(0)
	answer["to"] = []string{activitypub.PublicAudience}
	answer["content"] = "first version"
	site.inbox(t, remote, "bob", map[string]any{"id": remote.actor("bob") + "/stale", "actor": remote.actor("bob"), "type": "Create", "object": answer})
	check(0)
}
func TestPostgresEmbeddedReplyRefresh(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	root := r.note("bob", "parent", "discussion", true)
	id := root["id"].(string)
	s.inbox(t, r, "bob", map[string]any{"id": id + "/create", "type": "Create", "actor": r.actor("bob"), "object": root})
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	fresh := r.note("carol", "child", "detail revision", true)
	fresh["inReplyTo"], fresh["updated"] = id, "2026-02-02T00:00:00Z"
	snapshot := map[string]any{}
	for k, v := range fresh {
		snapshot[k] = v
	}
	snapshot["content"], snapshot["updated"] = "collection revision", "2026-01-01T00:00:00Z"
	r.otherReplies[id] = []any{snapshot}
	for range 2 {
		if err := fetchThread(context.Background(), &post); err != nil {
			t.Fatal(err)
		}
		if code, body, _ := s.page(t, "GET", "/following/posts/"+post.ID, "reader-session", nil); code != 200 || !strings.Contains(body, "detail revision") || strings.Contains(body, "collection revision") {
			t.Error("stale discussion", code)
		}
		fresh["updated"], fresh["content"] = "2025-10-01T00:00:00Z", "late revision"
	}
}
