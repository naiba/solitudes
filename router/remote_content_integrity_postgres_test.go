//go:build postgres_test

package router

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/mmcdole/gofeed"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
)

// These tests cover what other servers send, and what this site sends
// them, staying true to where it came from and who may see it.

func TestPostgresActivityPubDocumentsStayOnTheirHost(t *testing.T) {
	newFediverseTestSite(t)
	var target string
	impostor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", activitypub.ContentType)
		json.NewEncoder(w).Encode(map[string]any{"id": target, "type": "Person", "inbox": target + "/inbox"})
	}))
	t.Cleanup(impostor.Close)
	// An open redirect on another host sends the fetch to the impostor,
	// whose document claims the redirecting address as its id.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, impostor.URL+"/doc", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	target = redirector.URL + "/go"
	if document, _, err := signedFetch(context.Background(), target); err == nil {
		t.Fatalf("a document served by another host was taken as %s: %+v", target, document)
	}
}

func TestPostgresSiteCommentsKeepTheirAddressAndBrowser(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/api/comment", requireAccount, commentHandler)
	body, _ := json.Marshal(map[string]any{"content": "A thoughtful comment.", "slug": site.post.Slug, "version": 1})
	request := httptest.NewRequest(http.MethodPost, "https://example.test/api/comment", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://example.test")
	request.Header.Set("User-Agent", "CommentBrowser/1.0")
	request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
	recorder := httptest.NewRecorder()
	site.pages.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("comment: %d %s", recorder.Code, recorder.Body.String())
	}
	var comment model.Comment
	if err := site.db.Take(&comment, "article_id = ? AND account_id = ?", site.post.ID, site.reader.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	// Akismet's spam and ham reports need them, as its checks do.
	if comment.IP != "192.0.2.1" || comment.UserAgent != "CommentBrowser/1.0" {
		t.Fatalf("stored address %q and browser %q", comment.IP, comment.UserAgent)
	}
}

func TestPostgresReplyToAFollowedPostIsHeldWhenAkismetCannotBeReached(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	note := remote.note("bob", "p1", "<p>Hello</p>", true)
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/p1", "type": "Create",
		"actor": remote.actor("bob"), "object": note})); status != http.StatusAccepted {
		t.Fatalf("create: %d %s", status, body)
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	solitudes.System.Config().Akismet = "test-key"
	previousClient := akismet.Client
	t.Cleanup(func() { akismet.Client = previousClient })
	akismet.Client = func() *http.Client { return &http.Client{Transport: refusingTransport{}} }
	status, _, location := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Nice one."}})
	if status != http.StatusSeeOther || !strings.Contains(location, "reply_held") {
		t.Fatalf("reply while Akismet is unreachable: %d %s", status, location)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "remote_post_id = ?", post.ID).Error; err != nil || !reply.IsSpam {
		t.Fatalf("the reply was not kept for review: %+v %v", reply, err)
	}
	child := model.RemotePost{ObjectID: post.ObjectID + "/child", Kind: "fediverse", AuthorID: post.AuthorID, Content: "child", ThreadRootID: &post.ID, InReplyTo: post.ObjectID, PublishedAt: time.Now()}
	private := model.Comment{RemotePostID: &post.ID, AccountID: &site.reader.ID, Private: true, PrivateTo: post.AuthorID, Content: "private"}
	for _, row := range []any{&child, &private} {
		if err := site.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{child.ID, post.ID} {
		form := url.Values{"content": {"held-" + id}, "discussion": {post.ID}}
		if id == post.ID {
			form.Set("reply_to", private.ID)
		}
		status, body, next := site.page(t, "POST", "/following/posts/"+id+"/reply", "reader-session", form)
		if status != 303 {
			t.Errorf("submit %s: %d %.100s", id, status, body)
			continue
		}
		var last string
		for hops := 0; hops < 4 && next != ""; hops++ {
			last, _, _ = strings.Cut(next, "#")
			status, body, next = site.page(t, "GET", last, "reader-session", nil)
		}
		if status != 200 || !strings.Contains(last, post.ID) || !strings.Contains(last, "notice=reply_held") || (!strings.Contains(body, "administrator to review") && !strings.Contains(body, "回复要等管理员审核")) {
			t.Errorf("final page %s: %d %s", id, status, last)
		}
		if err := site.db.Take(&model.Comment{}, "content=? AND is_spam", form.Get("content")).Error; err != nil {
			t.Error(err)
		}
	}
}

// Both addresses may be long. Only the source-scoped digest belongs in the unique index.
func TestPostgresALongForeignEntryLeavesTheRestOfTheFeed(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	randomPath := func(length int) string {
		// Random, so PostgreSQL cannot compress the index entry below its
		// size limit.
		raw := make([]byte, length/2)
		rand.Read(raw)
		return hex.EncodeToString(raw)
	}
	feedURL := "https://blog.example/" + randomPath(1500) + "/feed.xml"
	longLink := "https://elsewhere.example/" + randomPath(2000)
	now := time.Now()
	feed := &gofeed.Feed{Title: "A blog", Items: []*gofeed.Item{
		{Title: "Elsewhere", Link: longLink, Content: "<p>Linked elsewhere</p>", PublishedParsed: &now},
		{Title: "At home", Link: "https://blog.example/posts/1", Content: "<p>At home</p>", PublishedParsed: &now},
	}}
	if err := storeFeedItems(feedURL, feed, now, true); err != nil {
		t.Fatalf("one long entry failed the feed: %v", err)
	}
	var entries []model.RemotePost
	if err := site.db.Find(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("stored entries: %d", len(entries))
	}
	for _, entry := range entries {
		if len(entry.ObjectID) != len("feed:")+64 || !strings.HasPrefix(entry.ObjectID, "feed:") {
			t.Fatalf("an entry id of %d bytes", len(entry.ObjectID))
		}
	}
}

func TestPostgresFeedEntriesKeepToTheirOwnSite(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	now := time.Now()
	feed := func(link, text string) *gofeed.Feed {
		return &gofeed.Feed{Title: "A feed", Items: []*gofeed.Item{{Title: text, Link: link, Content: "<p>" + text + "</p>", PublishedParsed: &now}}}
	}
	// Another site's feed names the blog's entry before the blog's own.
	if err := storeFeedItems("https://evil.example/feed.xml", feed("https://blog.example/posts/1", "Fake"), now, true); err != nil {
		t.Fatal(err)
	}
	if err := storeFeedItems("https://blog.example/feed.xml", feed("https://blog.example/posts/1", "Real"), now, true); err != nil {
		t.Fatal(err)
	}
	var shown model.RemotePost
	if err := site.db.Joins("JOIN remote_post_origins o ON o.post_id = remote_posts.id").Where("o.source = ?", "https://blog.example/feed.xml").Take(&shown).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shown.Content, "Real") {
		t.Fatalf("the blog's followers read %q", shown.Content)
	}
	// A feed names bob's followers-only post before it arrives.
	secret := remote.note("bob", "f1", "<p>Only for my followers</p>", false)
	if err := storeFeedItems("https://evil.example/feed.xml", feed(secret["id"].(string), "Claimed"), now, false); err != nil {
		t.Fatal(err)
	}
	site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/f1", "type": "Create", "actor": remote.actor("bob"), "object": secret}))
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", secret["id"]).Error; err != nil {
		t.Fatal(err)
	}
	var recipients int64
	if err := site.db.Model(&model.RemotePostRecipient{}).Where("post_id = ? AND account_id = ?", post.ID, site.reader.ID).Count(&recipients).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if post.Kind != model.FollowKindFediverse || post.AuthorID != remote.actor("bob") || !strings.Contains(post.Content, "Only for my followers") || recipients != 1 {
		t.Fatalf("bob's post as stored: %+v, recipients %d", post, recipients)
	}
}

func TestPostgresCommentsOfAnArticleLeavingAreWithdrawn(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	// Deleting an article also removes it from the search index.
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previousSearch := solitudes.System.Search
	solitudes.System.Search = index
	t.Cleanup(func() { solitudes.System.Search = previousSearch })
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	comment := func(article model.Article) model.Comment {
		t.Helper()
		c := model.Comment{Nickname: "Ada", Content: "My own note", Markdown: true, AccountID: &site.author.ID, ArticleID: &article.ID, Version: 1}
		if err := site.db.Omit("Account", "Article", "RemotePost").Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		return c
	}
	withdrawals := func(c model.Comment) int {
		var deliveries []model.FediverseDelivery
		site.db.Find(&deliveries, "account_id = ?", site.author.ID)
		n := 0
		for _, delivery := range deliveries {
			if strings.Contains(delivery.Payload, "\"Delete\"") && strings.Contains(delivery.Payload, commentObjectID(c.ID)) {
				n++
			}
		}
		return n
	}
	// The article is made private.
	unpublished := comment(site.post)
	before := site.post
	after := site.post
	after.Visibility = model.VisibilityPrivate
	if err := site.db.Model(&model.Article{}).Where("id = ?", after.ID).Update("visibility", after.Visibility).Error; err != nil {
		t.Fatal(err)
	}
	announceArticleChange(before, after)
	if n := withdrawals(unpublished); n != 1 {
		t.Fatalf("withdrawals of a comment under an article made private: %d", n)
	}
	// Another article is deleted.
	other := model.Article{Title: "Gone soon", Slug: "gone-soon", Content: "Body.", TemplateID: solitudes.ArticleTemplateID, Version: 1,
		Visibility: model.VisibilityPublic, AuthorID: &site.author.ID}
	if err := site.db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	deleted := comment(other)
	if err := deleteArticleByID(&site.author, other.ID, nil); err != nil {
		t.Fatal(err)
	}
	if n := withdrawals(deleted); n != 1 {
		t.Fatalf("withdrawals of a comment under a deleted article: %d", n)
	}
}

// recordingInbox answers deliveries with a status and records their types.
type recordingInbox struct {
	mu       sync.Mutex
	status   int
	received []string
	server   *httptest.Server
}

func newRecordingInbox(t *testing.T, status int) *recordingInbox {
	t.Helper()
	inbox := &recordingInbox{status: status}
	inbox.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var activity activitypub.Object
		json.NewDecoder(r.Body).Decode(&activity)
		inbox.mu.Lock()
		inbox.received = append(inbox.received, activity.Type())
		inbox.mu.Unlock()
		w.WriteHeader(inbox.status)
	}))
	t.Cleanup(inbox.server.Close)
	return inbox
}

func (i *recordingInbox) types() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return strings.Join(i.received, " ")
}

func TestPostgresNothingQueuedGoesOutForAnAuthorPausedInThePass(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	inbox := newRecordingInbox(t, http.StatusAccepted)
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: inbox.server.URL + "/users/x", Inbox: inbox.server.URL + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a1", "a2"} {
		if err := enqueueDelivery(site.reader.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": actorID(site.reader.ID) + "#" + id, "type": "Create",
			"actor": actorID(site.reader.ID), "object": map[string]any{"id": actorID(site.reader.ID) + "#n-" + id, "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
	}
	// Made a reader while ActivityPub was off: nobody paused him then.
	if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if got := inbox.types(); got != "Update" {
		t.Fatalf("sent for an author paused in the pass: %q", got)
	}
}

func TestPostgresDeliveriesRefusedForAMomentAreRetried(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	for _, status := range []int{http.StatusUnauthorized, http.StatusRequestTimeout} {
		inbox := newRecordingInbox(t, status)
		if err := enqueueDelivery(site.author.ID, []string{inbox.server.URL + "/inbox"}, map[string]any{"id": actorID(site.author.ID) + "#retry", "type": "Create",
			"actor": actorID(site.author.ID), "object": map[string]any{"id": actorID(site.author.ID) + "#n", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
			t.Fatal(err)
		}
		deliverDueActivities()
		var delivery model.FediverseDelivery
		if err := site.db.Take(&delivery, "inbox = ?", inbox.server.URL+"/inbox").Error; err != nil {
			t.Fatal(err)
		}
		// A server answers 401 while it cannot fetch this site's key yet.
		if delivery.Failed || delivery.Attempts != 1 || !delivery.NextAttemptAt.After(time.Now()) {
			t.Errorf("a delivery answered %d: %+v", status, delivery)
		}
	}
}

// A block lookup that fails knows nothing: a cleanup stops without removing
// anything, and a server knocking is asked to come back later.
func TestPostgresAFailedBlockLookupNeitherRemovesNorAdmits(t *testing.T) {
	site := newFediverseTestSite(t)
	friend := "https://friendly.example/users/sam"
	rows := []any{
		&model.FediverseFollower{AccountID: site.author.ID, ActorID: friend, Inbox: friend + "/inbox"},
		&model.FediverseDelivery{AccountID: site.author.ID, Inbox: friend + "/inbox", Payload: "{}", NextAttemptAt: time.Now()},
		&model.FollowedSource{AccountID: site.author.ID, Kind: model.FollowKindFediverse, Target: friend, State: model.FollowStateActive},
		&model.RemotePost{ObjectID: "https://friendly.example/notes/1", Kind: model.FollowKindFediverse, AuthorID: friend,
			URL: "https://friendly.example/@sam/1", Content: "<p>Hello</p>", Visibility: model.AudiencePublic, PublishedAt: time.Now()},
	}
	for _, row := range rows {
		if err := site.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := site.db.Migrator().DropTable(&model.FediverseBlock{}); err != nil {
		t.Fatal(err)
	}
	for name, lookup := range map[string]func() (bool, error){
		"host":  func() (bool, error) { return lookupBlockedHost("friendly.example") },
		"actor": func() (bool, error) { return lookupBlockedActor(friend) },
		"url":   func() (bool, error) { return lookupBlockedURL(friend) },
	} {
		if _, err := lookup(); err == nil {
			t.Errorf("a failed %s lookup reported no error", name)
		}
	}

	if err := applyFediverseBlock(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "evil.example"}); err == nil {
		t.Fatal("blocking went on without knowing what is blocked")
	}
	// The cleanups check against the blocks read once; failing to read
	// them stops a cleanup before it removes anything.
	if _, err := loadFediverseBlockList(); err == nil {
		t.Fatal("reading the blocks for a cleanup reported no error")
	}
	for _, table := range []any{&model.FediverseFollower{}, &model.FediverseDelivery{}, &model.FollowedSource{}} {
		var count int64
		if err := site.db.Model(table).Count(&count).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if count != 1 {
			t.Fatalf("a failed lookup removed %T", table)
		}
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", "https://friendly.example/notes/1").Error; err != nil || post.DeletedAt != nil || post.Content == "" {
		t.Fatalf("a failed lookup withdrew a post: %+v %v", post, err)
	}

	// The inbox and the Webmention endpoint answer 503, so the sender
	// tries again; neither refuses (403) nor takes it.
	body, _ := json.Marshal(map[string]any{"id": "https://friendly.example/activities/1", "type": "Like", "actor": friend, "object": articleObjectID(site.post.ID)})
	request := httptest.NewRequest(http.MethodPost, "/inbox", bytes.NewReader(body))
	request.Header.Set("Content-Type", activitypub.ContentType)
	if status, _ := site.do(t, request); status != http.StatusServiceUnavailable {
		t.Fatalf("the inbox answered %d", status)
	}
	site.app.Post("/webmention", receiveWebmention)
	if status := postWebmentionFrom(t, site.app, "203.0.113.9", "https://friendly.example/p", "https://example.test/"+site.post.Slug); status != http.StatusServiceUnavailable {
		t.Fatalf("the Webmention endpoint answered %d", status)
	}
}

func TestPostgresSignerOfAPrivateFetchIsOnTheKeysHost(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFollowableServer(t)
	// An impostor copied bob's key id and his public key, which anyone can
	// read, before bob was seen here.
	if err := site.db.Create(&model.RemoteActor{ID: "https://impostor.example/users/x", Inbox: "https://impostor.example/users/x/inbox",
		KeyID: remote.actor("bob") + "#main-key", PublicKeyPEM: remote.keys["bob"][0], FetchedAt: time.Now()}).Error; err != nil {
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

func TestPostgresAQueuePassHandsOverABoundedNumberOfRows(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	previous := maxQueueRowsPerPass
	t.Cleanup(func() { maxQueueRowsPerPass = previous })
	maxQueueRowsPerPass = 2
	inbox := newRecordingInbox(t, http.StatusAccepted)
	var inboxes []string
	for _, path := range []string{"/a", "/b", "/c"} {
		inboxes = append(inboxes, inbox.server.URL+path)
	}
	if err := enqueueDelivery(site.author.ID, inboxes, map[string]any{"id": actorID(site.author.ID) + "#many", "type": "Create",
		"actor": actorID(site.author.ID), "object": map[string]any{"id": actorID(site.author.ID) + "#n", "type": "Note", "to": []string{"https://www.w3.org/ns/activitystreams#Public"}}}); err != nil {
		t.Fatal(err)
	}
	// The rows stay due (their results cannot be written), so the list of
	// rows already tried grows with each one: it is bounded per pass.
	attempts := failWrites(t, site.db, "fediverse_deliveries")
	deliverDueActivities()
	if n := attempts(); n != 2 {
		t.Fatalf("rows tried in one pass: %d, want 2", n)
	}
}
