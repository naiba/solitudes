//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
	"github.com/naiba/solitudes/pkg/egress"
)

// refusingTransport fails every request the way a site without an
// outgoing proxy does.
type refusingTransport struct{}

func (refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, egress.ErrNoProxy
}

func TestPostgresCommentIsHeldWhenAkismetCannotBeReached(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/api/comment", requireAccount, commentHandler)
	solitudes.System.Config().Akismet = "test-key"
	previousEndpoint, previousClient := akismet.Endpoint, akismet.Client
	t.Cleanup(func() { akismet.Endpoint, akismet.Client = previousEndpoint, previousClient })
	akismet.Client = func() *http.Client { return &http.Client{Transport: refusingTransport{}} }
	body, _ := json.Marshal(map[string]any{"content": "A thoughtful comment.", "slug": site.post.Slug, "version": 1})
	request := httptest.NewRequest(http.MethodPost, "https://example.test/api/comment", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://example.test")
	request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
	recorder := httptest.NewRecorder()
	site.pages.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "pending") {
		t.Fatalf("comment while Akismet is unreachable: %d %s", recorder.Code, recorder.Body.String())
	}
	var comment model.Comment
	if err := site.db.Take(&comment, "article_id = ? AND account_id = ?", site.post.ID, site.reader.ID).Error; err != nil || !comment.IsSpam {
		t.Fatalf("the comment was not kept for review: %+v %v", comment, err)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if article.CommentNum != 0 {
		t.Fatalf("a held comment was counted: %d", article.CommentNum)
	}
}

func TestPostgresWebmentionsCannotTouchFediverseReactions(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.app.Post("/webmention", receiveWebmention)
	// The like's id names a page that does not link to the article, as a
	// Mastodon like id names the account's profile.
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html><body>A profile</body></html>")
	}))
	t.Cleanup(page.Close)
	now := time.Now()
	reaction := model.Webmention{ArticleID: site.post.ID, Source: page.URL + "/users/carol#likes/1", Target: publicBaseURL() + "/" + site.post.Slug,
		Status: model.WebmentionVerified, Type: "like", AuthorURL: page.URL + "/@carol", URL: page.URL + "/@carol", PublishedAt: &now, NextCheckAt: now,
		RemoteActorID: page.URL + "/users/carol"}
	if err := site.db.Create(&reaction).Error; err != nil {
		t.Fatal(err)
	}
	unchanged := func(step string) {
		t.Helper()
		var stored model.Webmention
		if err := site.db.Take(&stored, "id = ?", reaction.ID).Error; err != nil {
			t.Fatalf("%s: the like was removed", step)
		}
		if stored.NeedsCheck || stored.Type != "like" || stored.RemoteActorID != reaction.RemoteActorID {
			t.Fatalf("%s: the like was changed: %+v", step, stored)
		}
	}
	// Taken as any notification (the receiver does not tell what it holds),
	// and left alone.
	if status, body := postWebmention(t, site.app, reaction.Source, reaction.Target); status != http.StatusAccepted {
		t.Fatalf("a Webmention naming the like's id: %d %s", status, body)
	}
	unchanged("a Webmention naming the like's id")
	var missing *httpError
	if err := moderateWebmentionByID(reaction.ID, "recheck", nil); !errors.As(err, &missing) || missing.Code != http.StatusNotFound {
		t.Fatalf("recheck of a like in the admin: %v, want 404 (a like has no page to check)", err)
	}
	unchanged("recheck in the admin")
	// Even when queued, verification leaves it alone.
	if err := site.db.Model(&model.Webmention{}).Where("id = ?", reaction.ID).Update("needs_check", true).Error; err != nil {
		t.Fatal(err)
	}
	verifyDueWebmentions(page.Client())
	if err := site.db.Model(&model.Webmention{}).Where("id = ?", reaction.ID).Update("needs_check", false).Error; err != nil {
		t.Fatal(err)
	}
	unchanged("verification")
}

func TestPostgresRemoteEditsAreCheckedLikeNewText(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	solitudes.System.Config().Akismet = "test-key"
	useAkismetRecorder(t)
	send := func(user string, activity map[string]any) {
		t.Helper()
		if status, body := site.do(t, remote.signed(t, user, "/inbox", activity)); status != http.StatusAccepted {
			t.Fatalf("%s: %d %s", activity["type"], status, body)
		}
	}
	note := func(user, id, content string, to []string, inReplyTo string) map[string]any {
		object := map[string]any{"id": remote.server.URL + "/notes/" + id, "type": "Note", "attributedTo": remote.actor(user), "content": content,
			"to": to, "published": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}
		if inReplyTo != "" {
			object["inReplyTo"] = inReplyTo
		}
		return object
	}
	// A public reply that passes, then is edited into spam.
	reply := note("bob", "r1", "<p>Nice post</p>", []string{activitypub.PublicAudience}, articleObjectID(site.post.ID))
	send("bob", map[string]any{"id": remote.server.URL + "/activities/r1", "type": "Create", "actor": remote.actor("bob"), "object": reply})
	commentNum := func() int64 {
		var article model.Article
		if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return int64(article.CommentNum)
	}
	if commentNum() != 1 {
		t.Fatalf("the reply was not counted: %d", commentNum())
	}
	reply["content"] = "<p>Cheap casino deals</p>"
	send("bob", map[string]any{"id": remote.server.URL + "/activities/r1-edit", "type": "Update", "actor": remote.actor("bob"), "object": reply})
	var comment model.Comment
	if err := site.db.Take(&comment, "remote_id = ?", reply["id"]).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !comment.IsSpam || commentNum() != 0 {
		t.Fatalf("an edit into spam is shown: spam %v, count %d", comment.IsSpam, commentNum())
	}
	// A private message that passes, then is edited, to Ada, a stranger to
	// Carol, and Morgan, who follows her: held for Ada only.
	if err := site.db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFediverse, Target: remote.actor("carol"), Name: "Carol",
		State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	message := note("carol", "m1", "<p>Hello Ada</p>", []string{actorID(site.author.ID), actorID(site.reader.ID)}, "")
	send("carol", map[string]any{"id": remote.server.URL + "/activities/m1", "type": "Create", "actor": remote.actor("carol"), "object": message})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", message["id"]).Error; err != nil {
		t.Fatalf("the message as received: %+v %v", post, err)
	}
	heldFor := func() map[string]bool {
		t.Helper()
		var rows []model.RemotePostRecipient
		if err := site.db.Where("post_id = ?", post.ID).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		held := map[string]bool{}
		for _, row := range rows {
			held[row.AccountID] = row.HeldAsSpam
		}
		return held
	}
	if held := heldFor(); len(held) != 2 || held[site.author.ID] || held[site.reader.ID] {
		t.Fatalf("the message as received is held for %v", held)
	}
	message["content"] = "<p>Cheap casino deals</p>"
	send("carol", map[string]any{"id": remote.server.URL + "/activities/m1-edit", "type": "Update", "actor": remote.actor("carol"), "object": message})
	if held := heldFor(); !held[site.author.ID] || held[site.reader.ID] {
		t.Fatalf("a private message edited into spam is held for %v, want Ada only", held)
	}
}

// failWrites makes updates and deletes of one table fail, as under a lock
// timeout, while reads still work, for its first few attempts. It returns
// the number of attempts so far.
func failWrites(t *testing.T, db *gorm.DB, table string) func() int {
	t.Helper()
	var mu sync.Mutex
	attempts := 0
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table != table {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		attempts++
		// Past a few attempts the write succeeds, so a worker that repeats
		// it ends instead of hanging the test.
		if attempts <= 5 {
			tx.AddError(errors.New("simulated lock timeout"))
		}
	}
	name := "test:fail-writes-" + table
	if err := db.Callback().Update().Before("gorm:update").Register(name, fail); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Delete().Before("gorm:delete").Register(name, fail); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Callback().Update().Remove(name)
		db.Callback().Delete().Remove(name)
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
}

func TestPostgresQueuesDoNotRepeatAWriteThatFailed(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
		case strings.HasPrefix(r.URL.Path, "/unavailable"):
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html><body>No endpoint here</body></html>")
		}
	}))
	t.Cleanup(server.Close)
	db := site.db

	if err := enqueueDelivery(site.author.ID, []string{server.URL + "/inbox"}, map[string]any{"id": actorID(site.author.ID) + "#a1", "type": "Create",
		"actor": actorID(site.author.ID), "object": map[string]any{"id": actorID(site.author.ID) + "#n1", "type": "Note"}}); err != nil {
		t.Fatal(err)
	}
	deliveries := failWrites(t, db, "fediverse_deliveries")
	deliverDueActivities()
	if n := deliveries(); n != 1 {
		t.Errorf("delivery: the failed write was tried %d times in one pass", n)
	}

	if err := db.Create(&model.OutgoingWebmention{Source: publicBaseURL() + "/" + site.post.Slug, Target: server.URL + "/post", NextAttemptAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	sends := failWrites(t, db, "outgoing_webmentions")
	sendDueWebmentions(server.Client())
	if n := sends(); n != 1 {
		t.Errorf("outgoing Webmention: the failed write was tried %d times in one pass", n)
	}

	queueWebmention(t, db, site.post, server.URL+"/unavailable")
	checks := failWrites(t, db, "webmentions")
	verifyDueWebmentions(server.Client())
	if n := checks(); n != 1 {
		t.Errorf("Webmention verification: the failed write was tried %d times in one pass", n)
	}

	feed := server.URL + "/unavailable/feed.xml"
	if err := db.Create(&model.FeedSource{URL: feed, NextFetchAt: time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.FollowedSource{AccountID: site.reader.ID, Kind: model.FollowKindFeed, Target: feed, Name: "Feed", State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	polls := failWrites(t, db, "feed_sources")
	pollDueFeeds(time.Now())
	if n := polls(); n != 1 {
		t.Errorf("feed polling: the failed write was tried %d times in one pass", n)
	}
}

func TestPostgresArticlesMovedOffSystemPathsAreAnnounced(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	movedArticle := model.Article{Title: "Following", Slug: "following", Content: "See [this](https://linked.example/post).", TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID}
	if err := site.db.Create(&movedArticle).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.SentWebmention{ArticleID: movedArticle.ID, Target: "https://linked.example/post"}).Error; err != nil {
		t.Fatal(err)
	}
	before := movedArticle.UpdatedAt
	if err := site.db.AutoMigrate(&model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RedirectRule{SourcePath: "/article-following", TargetPath: "/other"}).Error; err != nil {
		t.Fatal(err)
	}
	moveArticlesOffSystemPaths()
	if err := site.db.Take(&movedArticle, "id = ?", movedArticle.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if movedArticle.Slug != "article-following-2" {
		t.Fatalf("slug %q", movedArticle.Slug)
	}
	site.pages.Use(registeredRedirect)
	site.pages.Get("/{slug}", article)
	if code, body, loc := site.page(t, "GET", "/"+movedArticle.Slug, "", nil); code != 200 || loc != "" || !strings.Contains(body, "linked.example/post") {
		t.Errorf("moved article: status=%d location=%q", code, loc)
	}
	var deliveries []model.FediverseDelivery
	if err := site.db.Find(&deliveries, "account_id = ?", site.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 1 || !strings.Contains(deliveries[0].Payload, "\"Update\"") || !strings.Contains(deliveries[0].Payload, "/article-following") {
		t.Fatalf("followers were not told the new address: %+v", deliveries)
	}
	updates := queuedPayloads(t, site.db, "Update", articleObjectID(movedArticle.ID))
	if len(updates) != 1 || !movedArticle.UpdatedAt.After(before) || updatedOf(t, updates[0]).Unix() != movedArticle.UpdatedAt.Unix() {
		t.Fatalf("edit time %v before %v updates %v", movedArticle.UpdatedAt, before, updates)
	}
	for _, source := range []string{publicBaseURL() + "/following", publicBaseURL() + "/article-following-2"} {
		var queued int64
		if err := site.db.Model(&model.OutgoingWebmention{}).Where("source = ? AND target = ?", source, "https://linked.example/post").Count(&queued).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if queued != 1 {
			t.Errorf("no Webmention from %s to the linked site", source)
		}
	}
}

func TestPostgresAuthorsDemotedWhileActivityPubWasOffArePausedWhenItIsBack(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var mu sync.Mutex
	var received []string
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var activity activitypub.Object
		json.NewDecoder(r.Body).Decode(&activity)
		mu.Lock()
		received = append(received, activity.Type())
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(inbox.Close)
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	// Use an eligible follower so only the demotion can suppress the public Create.
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: inbox.URL + "/users/x", Inbox: inbox.URL + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := enqueueDelivery(site.reader.ID, []string{inbox.URL + "/inbox"}, map[string]any{"id": actorID(site.reader.ID) + "#a1", "type": "Create",
		"actor": actorID(site.reader.ID), "object": map[string]any{"id": actorID(site.reader.ID) + "#n1", "type": "Note", "to": []string{activitypub.PublicAudience}}}); err != nil {
		t.Fatal(err)
	}
	demote := func(account string) {
		t.Helper()
		solitudes.System.Config().Federation.ActivityPubDisabled = true
		if err := site.db.Model(&model.Account{}).Where("id = ?", account).Update("role", model.RoleUser).Error; err != nil {
			t.Fatal(err)
		}
		syncFederationState(account)
		solitudes.System.Config().Federation.ActivityPubDisabled = false
	}
	paused := func(account string) bool {
		var stored model.Account
		if err := site.db.Take(&stored, "id = ?", account).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return stored.FederationPausedAt != nil
	}
	// Morgan is made a reader while ActivityPub is off. What was queued
	// under his name is not sent once it is back; he is paused instead.
	demote(site.reader.ID)
	deliverDueActivities()
	mu.Lock()
	got := strings.Join(received, " ")
	mu.Unlock()
	if strings.Contains(got, "Create") || got != "Update" || !paused(site.reader.ID) {
		t.Fatalf("sent for a demoted author: %q, paused %v", got, paused(site.reader.ID))
	}
	// Ada too, with nothing queued: turning ActivityPub back on pauses her.
	if _, err := actorKey(site.author.ID); err != nil {
		t.Fatal(err)
	}
	demote(site.author.ID)
	previous := *solitudes.System.Config()
	previous.Federation.ActivityPubDisabled = true
	federationSettingsChanged(&previous, solitudes.System.Config())
	if !paused(site.author.ID) {
		t.Fatal("an author demoted while ActivityPub was off was not paused when it came back")
	}
}

func TestPostgresFailedSignaturesFetchTheActorOnce(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	// Signed with bob's key, in carol's name: the signature fails.
	forged := func() int {
		t.Helper()
		status, _ := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.actor("carol") + "#x", "type": "Like",
			"actor": remote.actor("carol"), "object": articleObjectID(site.post.ID)}))
		return status
	}
	fetches := func() int {
		remote.mu.Lock()
		defer remote.mu.Unlock()
		return remote.actorGets["carol"]
	}
	if status := forged(); status != http.StatusUnauthorized || fetches() != 1 {
		t.Fatalf("first forged request: %d, carol fetched %d times", status, fetches())
	}
	if status := forged(); status != http.StatusUnauthorized || fetches() != 1 {
		t.Fatalf("second forged request: %d, carol fetched %d times in all", status, fetches())
	}
}

// An edit judged spam hides the reply once: the article's count was taken
// down again when an administrator had hidden the reply meanwhile (the
// edit used the state read before), and by each of two copies of the same
// Update handled together.
func TestPostgresRemoteEditCountsAHiddenReplyOnce(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	solitudes.System.Config().Akismet = "test-key"
	useAkismetRecorder(t)
	sender := &model.RemoteActor{ID: "https://remote.example/users/bob", URL: "https://remote.example/@bob"}
	reply := func(id string) model.Comment {
		t.Helper()
		remoteID := "https://remote.example/notes/" + id
		comment := model.Comment{Nickname: "Bob", Content: "Nice post", Source: "activitypub", RemoteID: &remoteID,
			RemoteAuthorURL: sender.ID, ArticleID: &site.post.ID}
		if err := site.db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		return comment
	}
	hidden, twice, other := reply("hidden"), reply("twice"), reply("other")
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("comment_num", 3).Error; err != nil {
		t.Fatal(err)
	}
	commentNum := func() uint {
		var article model.Article
		if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return article.CommentNum
	}
	// An administrator hides the first reply while its edit is handled
	// with the reply as read before.
	if changed, err := setCommentSpam(hidden, true, "", nil); err != nil || !changed {
		t.Fatalf("hide: %v %v", changed, err)
	}
	if err := editRemoteComment(&hidden, "Cheap casino deals", sender, nil); err != nil {
		t.Fatal(err)
	}
	if n := commentNum(); n != 2 {
		t.Fatalf("after hiding and an edit of the same reply, the count is %d, want 2", n)
	}
	// The same Update of the second reply, handled twice at once.
	var wait sync.WaitGroup
	for range 2 {
		copyOf := twice
		wait.Add(1)
		go func() {
			defer wait.Done()
			if err := editRemoteComment(&copyOf, "Cheap casino deals", sender, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wait.Wait()
	if n := commentNum(); n != 1 {
		t.Fatalf("after one reply edited into spam twice at once, the count is %d, want 1", n)
	}
	var stored model.Comment
	if err := site.db.Take(&stored, "id = ?", other.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.IsSpam {
		t.Fatal("another reply was hidden")
	}
}

// An edit of a hidden reply is not checked; restored by an administrator
// before the edit was saved, the reply was shown with text nobody checked.
// Found shown when it is saved, the edit is checked first.
func TestPostgresARemoteEditOfAReplyRestoredMeanwhileIsChecked(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	solitudes.System.Config().Akismet = "test-key"
	useAkismetRecorder(t)
	sender := &model.RemoteActor{ID: "https://remote.example/users/bob", URL: "https://remote.example/@bob"}
	remoteID := "https://remote.example/notes/held"
	reply := model.Comment{Nickname: "Bob", Content: "Nice post", Source: "activitypub", RemoteID: &remoteID,
		RemoteAuthorURL: sender.ID, ArticleID: &site.post.ID, IsSpam: true}
	if err := site.db.Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	restored := false
	previous := remoteEditChecked
	t.Cleanup(func() { remoteEditChecked = previous })
	remoteEditChecked = func(string) {
		if !restored {
			restored = true
			if changed, err := setCommentSpam(reply, false, "", nil); err != nil || !changed {
				t.Errorf("restore: %v %v", changed, err)
			}
		}
	}
	if err := editRemoteComment(&reply, "Cheap casino deals", sender, nil); err != nil {
		t.Fatal(err)
	}
	var stored model.Comment
	if err := site.db.Take(&stored, "id = ?", reply.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if !stored.IsSpam || article.CommentNum != 0 {
		t.Fatalf("an unchecked edit of a reply restored meanwhile: hidden %v, count %d", stored.IsSpam, article.CommentNum)
	}
}

func TestPostgresInboxActorLookupBoundaries(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	request := func() *http.Request {
		return remote.signed(t, "bob", "/inbox", map[string]any{"actor": bob, "type": "Like", "id": bob + "#like", "object": articleObjectID(site.post.ID)})
	}
	invalid := request()
	invalid.Header.Del("Digest")
	if status, _ := site.do(t, invalid); status != 401 {
		t.Errorf("invalid digest: %d", status)
	}
	remote.mu.Lock()
	n := remote.actorGets["bob"]
	remote.mu.Unlock()
	if n != 0 {
		t.Errorf("%d actor fetches before checking digest", n)
	}
	id := "https://social.example/alice"
	doc := activitypub.Object{"id": id, "inbox": "https://other.example/inbox"}
	if _, err := storeRemoteActorDocument(id, doc); err == nil {
		t.Error("accepted cross-host inbox")
	}
	doc["inbox"] = id + "/inbox"
	doc["endpoints"] = map[string]any{"sharedInbox": "https://other.example/shared"}
	if actor, err := storeRemoteActorDocument(id, doc); err != nil || actor.SharedInbox != "" {
		t.Errorf("unsafe shared inbox: %+v %v", actor, err)
	}
	if status, _ := site.do(t, request()); status != 202 {
		t.Fatalf("valid request: %d", status)
	}
	if err := site.db.Model(&model.RemoteActor{}).Where("id = ?", bob).Update("fetched_at", time.Now().Add(-25*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	remote.server.Close()
	if status, _ := site.do(t, request()); status != 202 {
		t.Errorf("recent known key while remote offline: %d", status)
	}
}

func TestPostgresStaleInboxKeyDoesNotFetchTwiceOnOutage(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	id := server.URL + "/actor"
	pub, matching, err := activitypub.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, unrelated, err := activitypub.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	actor := model.RemoteActor{ID: id, Inbox: id + "/inbox", KeyID: id + "#key", PublicKeyPEM: pub, FetchedAt: time.Now().Add(-25 * time.Hour)}
	if err := site.db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"id": id + "#like", "actor": id, "type": "Like", "object": articleObjectID(site.post.ID)})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		key  string
		want int
	}{{unrelated, 401}, {matching, 202}} {
		gets.Store(0)
		req := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", activitypub.ContentType)
		if err := activitypub.Sign(req, body, actor.KeyID, test.key); err != nil {
			t.Fatal(err)
		}
		if status, _ := site.do(t, req); status != test.want || gets.Load() != 1 {
			t.Fatalf("expired cache: status %d, %d GETs, want %d and one GET", status, gets.Load(), test.want)
		}
	}
}
