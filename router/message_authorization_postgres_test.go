//go:build postgres_test

package router

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/akismet"
	"gorm.io/gorm"
)

func TestPostgresInboxAudienceChanges(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	r := newFollowableServer(t)
	send := func(kind string, n map[string]any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"id": r.server.URL + "/" + uuid.NewString(), "actor": r.actor("bob"), "type": kind, "object": n})
	}
	n := r.note("bob", "reply", "Public response", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	send("Create", n)
	count := func(want int64) {
		t.Helper()
		var c int64
		var a model.Article
		if err := s.db.Model(&model.Comment{}).Where("remote_id = ?", n["id"]).Count(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Take(&a, "id=?", s.post.ID).Error; err != nil {
			t.Fatal(err)
		}
		if c != want || int64(a.CommentNum) != want {
			t.Errorf("stored %d, count %d want %d", c, a.CommentNum, want)
		}
	}
	count(1)
	delete(n, "cc")
	delete(n, "to")
	n["content"] = "still public"
	send("Update", n)
	count(1)
	n["to"] = []string{actorID(s.reader.ID)}
	n["content"] = "private now"
	send("Update", n)
	count(0)
	n = r.note("bob", "private", "both", false)
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send("Create", n)
	n["to"] = []string{actorID(s.reader.ID)}
	n["content"] = "just one"
	send("Update", n)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	n["content"] = "both"
	send("Create", n)
	if status, body, _ := s.page(t, "GET", "/following/posts/"+p.ID, "author-session", nil); status != 404 || strings.Contains(body, "just one") {
		t.Errorf("revoked reader: %d", status)
	}
	var recipients []string
	if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", p.ID).Pluck("account_id", &recipients).Error; err != nil || len(recipients) != 1 || recipients[0] != s.reader.ID {
		t.Errorf("recipients %v: %v", recipients, err)
	}
}

func TestPostgresPublicCrawlPreservesPrivateReply(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	r := newFollowableServer(t)
	root := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: r.actor("bob"), ObjectID: r.server.URL + "/notes/root", Visibility: model.AudiencePublic}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	p := receivePrivate(t, s, model.RemotePost{ObjectID: r.server.URL + "/notes/unlisted", AuthorID: r.actor("bob"), ThreadRootID: &root.ID, Content: "Secret"}, &s.reader)
	crawl := threadCrawl{root: &root, ctx: context.Background()}
	crawl.recheckMissing()
	var stored model.RemotePost
	if err := s.db.Where(privatePostCondition("remote_posts"), s.reader.ID).Take(&stored, "id=?", p.ID).Error; err != nil || stored.Content != "Secret" {
		t.Fatalf("lost private reply %v %q", err, stored.Content)
	}
}

func TestPostgresChangedMessageSubmissionKeepsDraft(t *testing.T) {
	s, r := newGroupMessageSite(t)
	v := url.Values{"submission": {uuid.NewString()}, "recipients": {r.actor("bob")}, "content": {"first"}}
	path := "/following/private/new"
	if status, _, _ := s.page(t, "POST", path, "reader-session", v); status != 303 {
		t.Fatal(status)
	}
	v.Set("content", "changed text")
	status, body, _ := s.page(t, "POST", path, "reader-session", v)
	var count int64
	if err := s.db.Model(&model.Comment{}).Where("account_id=?", s.reader.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("messages %d: %v", count, err)
	}
	if status != 200 || !strings.Contains(body, "changed text") {
		t.Fatalf("lost draft: %d", status)
	}
}

func TestEscapedSlugNavigation(t *testing.T) {
	r := httptest.NewRequest("GET", "/%E4%B8%AD", nil)
	n := countedNavigation(nil, r, "page", 2, 40, 10, "comments")
	if n.JumpAction != "/%E4%B8%AD#comments" || strings.Contains(n.Next+n.Previous, "%25") {
		t.Fatal(n)
	}
}

func TestPostgresDeliveryRechecksContentAndDestination(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	carol := r.actor("carol")
	if status, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipients": {bob + " " + carol}, "content": {"confidential"}}); status != 303 {
		t.Fatal(status)
	}
	if err := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Update("inbox", bob+"/moved").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseFollower{ActorID: carol, AccountID: s.author.ID, Inbox: carol + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	s.post.Content = "formerly visible"
	if err := federateArticle(&s.post, "Create"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).UpdateColumn("content", "today's version\n\n```access:private\nformerly visible\n```").Error; err != nil {
		t.Fatal(err)
	}
	queueRaw(t, s, s.author.ID, carol+"/inbox", map[string]any{"type": "Create", "object": map[string]any{"type": "Article", "id": "https://old.example/ap/articles/" + s.post.ID, "content": "old host"}})
	deliverDueActivities()
	if len(r.destinations) != 2 {
		t.Errorf("requests %v", r.destinations)
	}
	var articleSeen, messageSeen bool
	for i, d := range r.destinations {
		articleSeen = articleSeen || strings.Contains(string(r.bodies[i]), "version")
		messageSeen = messageSeen || strings.Contains(string(r.bodies[i]), "confidential")
		if d != r.host()+"/users/carol/inbox" || strings.Contains(string(r.bodies[i]), "formerly visible") || strings.Contains(string(r.bodies[i]), "old host") {
			t.Errorf("unsafe delivery %s %s", d, r.bodies[i])
		}
	}
	if !articleSeen || !messageSeen {
		t.Fatalf("missing article or message: %s", r.bodies)
	}
}

func TestPostgresDelayedUndoCannotRemoveReplacementFollow(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	follow := func(id string) map[string]any {
		return map[string]any{"actor": bob, "type": "Follow", "id": bob + id, "object": actorID(s.reader.ID)}
	}
	for _, id := range []string{"#first", "#next"} {
		s.inbox(t, r, "bob", follow(id))
	}
	s.inbox(t, r, "bob", map[string]any{"actor": bob, "type": "Undo", "id": bob + "#undo", "object": follow("#first")})
	var f model.FediverseFollower
	if err := s.db.Take(&f, "actor_id=? AND account_id=?", bob, s.reader.ID).Error; err != nil || f.FollowID != bob+"#next" {
		t.Errorf("lost replacement: %+v %v", f, err)
	}
	deliverDueActivities()
	if got := r.received("Accept"); len(got) != 1 || got[0].Embedded("object").String("id") != bob+"#next" {
		t.Errorf("accepted %v", got)
	}
}

func TestPostgresWithdrawalWhileUnreconciled(t *testing.T) {
	s, _ := editorSite(t)
	if _, err := actorKey(s.author.ID); err != nil {
		t.Fatal(err)
	}
	remote := newFollowableServer(t)
	if err := s.db.Model(&model.FediverseFollower{}).Where("account_id=?", s.author.ID).Updates(map[string]any{"inbox": remote.actor("bob") + "/inbox", "actor_id": remote.actor("bob")}).Error; err != nil {
		t.Fatal(err)
	}
	switchActivityPub(t, false)
	if err := s.db.Model(&s.author).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	if err := deleteArticleByID(&model.Account{Role: model.RoleAdmin}, s.post.ID, nil); err != nil {
		t.Fatal(err)
	}
	if len(queuedPayloads(t, s.db, "Delete", articleObjectIDOf(&s.post))) != 1 {
		t.Fatal("withdrawal lost")
	}
	switchActivityPub(t, true)
	syncFederationState(s.author.ID)
	if err := s.db.Model(&s.author).Update("role", model.RoleAdmin).Error; err != nil {
		t.Fatal(err)
	}
	syncFederationState(s.author.ID)
	deliverDueActivities()
	if got := remote.received("Delete"); len(got) != 1 || activitypub.ID(got[0]["object"]) != articleObjectIDOf(&s.post) || len(remote.received("Create")) != 0 {
		t.Fatalf("after reactivation: %v", got)
	}
}

func TestPostgresPrivateKeyRotationAndDeliveryVersion(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	req := httptest.NewRequest("GET", "https://example.test/ap/comments/id", nil)
	if err := activitypub.Sign(req, nil, bob+"#main-key", r.keys["bob"][1]); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Update("fetched_at", time.Now().Add(-49*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	r.keys["bob"] = r.keys["carol"]
	if who, err := signedRequesterAmong(req, []string{bob}); err != nil || who != nil {
		t.Errorf("revoked key accepted %v %v", who != nil, err)
	}
	req = httptest.NewRequest("GET", "https://example.test/ap/comments/id", nil)
	if err := activitypub.Sign(req, nil, bob+"#main-key", r.keys["bob"][1]); err != nil {
		t.Fatal(err)
	}
	if who, err := signedRequesterAmong(req, []string{bob}); err != nil || who == nil || who.ID != bob {
		t.Errorf("new key: %v %v", who, err)
	}
	d := model.FediverseDelivery{AccountID: s.reader.ID, Inbox: bob + "/inbox", Activity: "Like", Payload: "{}", NextAttemptAt: time.Now()}
	if err := s.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	next := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	if err := s.db.Model(&model.FediverseDelivery{}).Where("id=?", d.ID).Update("next_attempt_at", next).Error; err != nil {
		t.Fatal(err)
	}
	deliverActivity(r.server.Client(), &d)
	var fresh model.FediverseDelivery
	if err := s.db.Take(&fresh, "id=?", d.ID).Error; err != nil || fresh.Failed || fresh.Attempts != 0 || fresh.LastError != "" || !fresh.NextAttemptAt.Equal(next) || fresh.LocalFailureSince != nil {
		t.Errorf("lost newer reset: %v", err)
	}
}

func TestPostgresRedirectToBlockedHost(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.Create(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "localhost"}).Error; err != nil {
		t.Fatal(err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("contacted blocked destination") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1), 302)
	}))
	defer srv.Close()
	if _, err := inspectWebmentionSource(t.Context(), srv.Client(), &model.Webmention{Source: srv.URL, Target: "https://example.test/story"}); err == nil {
		t.Error("redirect treated as withdrawal")
	}
}

func TestActorRecipientPathsStayIntact(t *testing.T) {
	if got := messageRecipientTokens("https://r.example/A,b;c https://r.example/a,b;c"); len(got) != 2 || got[0] != "https://r.example/A,b;c" {
		t.Fatal(got)
	}
}

func TestPostgresFollowAndPollingStartTogether(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.Exec("ALTER TABLE feed_sources ADD CONSTRAINT stop_feed CHECK (url <> 'https://feed.example/list')").Error; err != nil {
		t.Fatal(err)
	}
	c := &followCandidate{Target: "https://feed.example/list", Kind: model.FollowKindFeed, Name: "Feed"}
	if _, err := followResolvedCandidate(&s.reader, c); err == nil {
		t.Fatal("accepted an unpollable feed")
	}
	var n int64
	if err := s.db.Model(&model.FollowedSource{}).Where("target=?", c.Target).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("orphaned follows: %d %v", n, err)
	}
}

func TestPostgresReaderOptOutBetweenQueries(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.Create(&model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, Content: "Still listed"}).Error; err != nil {
		t.Fatal(err)
	}
	before, err := activeReaders()
	if err != nil || len(before) != 2 {
		t.Fatalf("expected both contributors before opt-out, got %+v, %v", before, err)
	}
	// The ranking and visibility checks now share one query. Commit the
	// opt-out immediately before that read without matching its SQL text.
	other := otherTestConnection(t, s.db)
	changed := false
	const hook = "reader:opt-out"
	if err := s.db.Callback().Row().Before("gorm:row").Register(hook, func(tx *gorm.DB) {
		if !changed {
			changed = true
			if err := other.Model(&s.author).Update("directory_hidden", true).Error; err != nil {
				tx.AddError(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer s.db.Callback().Row().Remove(hook)
	rows, err := activeReaders()
	if err != nil || !changed {
		t.Fatalf("reader hook %v %v", changed, err)
	}
	if len(rows) != 1 || rows[0].ID != s.reader.ID || rows[0].CommentCount != 1 || rows[0].PostCount != 0 {
		t.Fatalf("expected only the visible commenter after opt-out, got %+v", rows)
	}
}

func TestPostgresNewInboxKeyWaitsOutCooldown(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	if err := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Updates(map[string]any{"key_id": bob + "#old", "fetched_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	req := r.signed(t, "bob", "/inbox", map[string]any{"id": bob + "#like", "type": "Like", "actor": bob, "object": articleObjectID(s.post.ID)})
	response := httptest.NewRecorder()
	s.app.ServeHTTP(response, req)
	if status := response.Code; status != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" {
		t.Fatalf("rotation status %d", status)
	}
}

func TestProfileDraftAfterMailFailure(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), profileDraftKey{}, shownProfileDraft{draft: &profileDraft{Version: "old", Bio: "draft"}, notice: "profile_error_email_pending_not_sent"}))
	d, _, _ := profileForm(r, profileDraft{Version: "new"})
	if d.Version != "new" || d.Bio != "draft" {
		t.Fatalf("stale draft %+v", d)
	}
}

func TestPostgresDiscussionShowsRecentReplies(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	root := model.RemotePost{ObjectID: "https://r.example/top", Kind: model.FollowKindFediverse, Visibility: model.AudiencePublic, PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	var replies []model.Comment
	for i := 0; i <= maxDiscussionEntries; i++ {
		replies = append(replies, model.Comment{AccountID: &s.reader.ID, RemotePostID: &root.ID, Nickname: "Ada", Content: "reply", CreatedAt: time.Now().Add(time.Duration(i) * time.Second)})
	}
	if err := s.db.Omit("Article", "Account", "RemotePost").Create(&replies).Error; err != nil {
		t.Fatal(err)
	}
	// The newest reply remains reachable when its parent falls outside the window.
	if err := s.db.Model(&replies[maxDiscussionEntries]).Update("reply_to", replies[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	entries, err := loadDiscussion(s.db, &root, s.reader.ID)
	if err != nil || len(entries) != maxDiscussionEntries {
		t.Fatal(len(entries), err)
	}
	found := false
	for _, e := range entries {
		if e.Anchor == "d-"+replies[0].ID {
			t.Fatal("old parent took a slot")
		}
		if e.Anchor == "d-"+replies[maxDiscussionEntries].ID {
			found = true
		}
	}
	if !found {
		t.Fatal("latest reply omitted")
	}
}

func TestPostgresFollowRechecksOutgoingQuota(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	for i := 0; i < outgoingPerHour; i++ {
		if _, err := followResolvedCandidate(&s.reader, &followCandidate{Target: "https://feed.example/" + uuid.NewString(), Kind: model.FollowKindFeed}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: model.FollowKindFeed, Target: "https://feed.example/last"}); !errors.Is(err, errOutgoingLimit) {
		t.Fatalf("quota: %v", err)
	}
	var total int64
	if err := s.db.Model(&model.FollowedSource{}).Where("account_id=?", s.reader.ID).Count(&total).Error; err != nil || total != outgoingPerHour {
		t.Fatalf("follows: %d %v", total, err)
	}
}

func TestPostgresFeedStateTracksSuccessfulWrite(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	useUnreachableProxy(t)
	source := model.FeedSource{URL: "https://feed.example/list", NextFetchAt: time.Now()}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, State: model.FollowStateActive, Target: source.URL}).Error; err != nil {
		t.Fatal(err)
	}
	source.Failures = feedFailuresUntilWarn - 1
	source.LocalFailureSince = &longFailingLocally
	attempts := failWrites(t, s.db, "feed_sources")
	pollFeed(&source)
	var followed model.FollowedSource
	if err := s.db.Take(&followed, "target=?", source.URL).Error; err != nil || attempts() != 1 || followed.State != model.FollowStateActive {
		t.Fatalf("inconsistent source %s attempts %d err %v", followed.State, attempts(), err)
	}
}

func TestPostgresCrossSiteConversationRechecksRecipients(t *testing.T) {
	s, b := newGroupMessageSite(t)
	c := newFollowableServer(t)
	bob, carol := b.actor("bob"), c.actor("carol")
	note := b.note("bob", "dinner", "Private invitation", false)
	note["to"] = []any{actorID(s.reader.ID), carol}
	delete(note, "cc")
	s.inbox(t, b, "bob", map[string]any{"id": bob + "/invite", "actor": bob, "type": "Create", "object": note})
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", note["id"]).Error; err != nil || p.Addressees != carol {
		t.Fatalf("received %s: %v", p.Addressees, err)
	}
	path := "/following/private/c/p-" + p.ID
	block := model.FediverseBlock{Kind: model.FediverseBlockActor, Target: carol}
	if err := s.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	status, page, _ := s.page(t, "GET", path, "reader-session", nil)
	audience := regexp.MustCompile(`name="audience" value="([^"]+)"`)
	extract := func(page string) url.Values {
		t.Helper()
		a, to := conversationAnswer.FindStringSubmatch(page), audience.FindStringSubmatch(page)
		if len(a) != 2 || len(to) != 2 {
			t.Fatalf("missing recipient fields %d", status)
		}
		return url.Values{"answer": {a[1]}, "audience": {to[1]}, "content": {"Friday evening"}}
	}
	draft := extract(page)
	if err := s.db.Delete(&block).Error; err != nil {
		t.Fatal(err)
	}
	status, page, _ = s.page(t, "POST", path+"/reply", "reader-session", draft)
	if status != 200 || !strings.Contains(page, "Friday evening") || extract(page).Get("audience") == draft.Get("audience") {
		t.Fatalf("did not warn on changed audience %d", status)
	}
	if status, _, _ := s.page(t, "POST", path+"/reply", "reader-session", extract(page)); status != 303 {
		t.Fatal(status)
	}
	deliverDueActivities()
	var cm model.Comment
	if err := s.db.Take(&cm, "content=?", "Friday evening").Error; err != nil {
		t.Fatal(err)
	}
	people := []string{bob, carol}
	sort.Strings(people)
	want := strings.Join(people, " ")
	for remote, name := range map[*followableServer]string{b: "bob", c: "carol"} {
		got := remote.received("Create")
		if len(got) != 1 || len(remote.destinations) != 1 || remote.destinations[0] != remote.host()+"/users/"+name+"/inbox" {
			t.Fatalf("%s received %v", name, remote.destinations)
		}
		obj := got[0].Embedded("object")
		if obj.String("id") != publishedCommentID(&cm, nil) || sortedIDs(got[0]["to"]) != want || sortedIDs(obj["to"]) != want || sortedIDs(obj["tag"]) != want || sortedIDs(got[0]["cc"])+sortedIDs(obj["cc"]) != "" || !strings.Contains(obj.String("content"), cm.Content) || obj.Embedded("source").String("content") != cm.Content {
			t.Errorf("%s received %+v", name, got[0])
		}
	}
}

func TestCommentPreparationTracksRestoration(t *testing.T) {
	cm := model.Comment{}
	before := commentFingerprint(&cm)
	cm.FederationGeneration++
	if before == commentFingerprint(&cm) {
		t.Fatal("stale withdrawal accepted")
	}
}

func TestPostgresHeldBetweenGroupingAndReading(t *testing.T) {
	s, r := newGroupMessageSite(t)
	p := receivePrivate(t, s, model.RemotePost{ObjectID: r.server.URL + "/notes/held", AuthorID: r.actor("bob"), Content: "original"}, &s.reader)
	items, err := loadPrivateItems(&s.reader)
	if err != nil || len(items) != 1 {
		t.Fatalf("items %v %v", items, err)
	}
	if err := s.db.Model(&p).Update("content", "newly held").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", p.ID).Update("held_as_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := fillPrivateItems(s.reader.ID, items); err == nil || items[0].Received.Content != "" {
		t.Fatalf("held body loaded: %v %+v", err, items)
	}
}

func TestPostgresThreadFetchCannotRefillDeletedRoot(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	note := r.note("bob", "refresh", "old body", true)
	s.inbox(t, r, "bob", map[string]any{"type": "Create", "actor": r.actor("bob"), "id": r.actor("bob") + "/activities/root", "object": note})
	var root model.RemotePost
	if err := s.db.Take(&root, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeLocking(t, s.db, "remote_posts", func(db *gorm.DB) {
		if err := db.Model(&model.RemotePost{}).Where("id=?", root.ID).Updates(map[string]any{"deleted_at": time.Now(), "content": ""}).Error; err != nil {
			t.Fatal(err)
		}
	})
	if err := fetchThread(t.Context(), &root); err != nil {
		t.Fatal(err)
	}
	var stored model.RemotePost
	if err := s.db.Take(&stored, "id=?", root.ID).Error; err != nil || stored.DeletedAt == nil || stored.Content != "" {
		t.Fatalf("tombstone: %+v %v", stored, err)
	}
}

func TestPostgresEditedMessageChecksNewRecipientUnderLock(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	note := r.note("bob", "edit", "Welcome", false)
	note["to"] = []string{actorID(s.reader.ID)}
	send := func(kind string) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"id": r.actor("bob") + "/activities/" + kind, "type": kind, "actor": r.actor("bob"), "object": note})
	}
	send("Create")
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeWriting(t, s.db, "update", "remote_posts", func(db *gorm.DB) {
		if err := db.Create(&model.RemotePostRecipient{PostID: post.ID, AccountID: s.author.ID, ReceivedAt: time.Now(), Mentioned: true}).Error; err != nil {
			t.Fatal(err)
		}
	})
	note["content"] = "Visit my casino"
	note["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send("Update")
	if len(checks.taken()) != 0 {
		t.Error("follower edit sent to Akismet")
	}
	for id, want := range map[string]bool{s.reader.ID: false, s.author.ID: true} {
		var held bool
		if err := s.db.Raw("SELECT held_as_spam FROM remote_post_recipients WHERE post_id=? AND account_id=?", post.ID, id).Row().Scan(&held); err != nil || held != want {
			t.Fatalf("held %v want %v (%v)", held, want, err)
		}
	}
}

func TestPostgresDirectEditOutlivesTimeline(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	n := r.note("bob", "retained", "initial", false)
	for _, kind := range []string{"Create", "Update"} {
		if kind == "Update" {
			n["to"] = []string{actorID(s.reader.ID)}
			n["content"] = "keep me"
		}
		s.inbox(t, r, "bob", map[string]any{"id": r.server.URL + "/" + uuid.NewString(), "actor": r.actor("bob"), "type": kind, "object": n})
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now().Add(2*model.FollowedContentRetention)); err != nil {
		t.Fatal(err)
	}
	var p model.RemotePost
	if err := s.db.Where(privatePostCondition("remote_posts"), s.reader.ID).Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Visibility != model.AudienceDirect || p.Content != "keep me" {
		t.Fatalf("direct edit %s %q %v", p.Visibility, p.Content, err)
	}
}

func TestPostgresFollowAtCapacity(t *testing.T) {
	s, remote := newGroupMessageSite(t)
	if err := s.db.Exec("INSERT INTO followed_sources(id,account_id,target,kind,state,created_at) SELECT gen_random_uuid(),?, 'https://example.test/'||i,'feed','active',now()-interval '7 days' FROM generate_series(1,?)i", s.reader.ID, model.MaxFollowsPerAccount).Error; err != nil {
		t.Fatal(err)
	}
	_, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: model.FollowKindFeed, Target: "https://example.test/next"})
	var limit *followError
	if !errors.As(err, &limit) || limit.Key != "following_error_limit" {
		t.Fatalf("limit: %v", err)
	}
	_, err = followResolvedCandidate(&s.reader, &followCandidate{Kind: model.FollowKindFediverse, Target: remote.actor("bob")})
	if !errors.As(err, &limit) || limit.Key != "following_error_limit" {
		t.Fatalf("federation limit: %v", err)
	}
	var count int64
	if err := s.db.Model(&model.FollowedSource{}).Where("account_id=?", s.reader.ID).Count(&count).Error; err != nil || count != model.MaxFollowsPerAccount {
		t.Fatalf("%d follows, %v", count, err)
	}
}

func TestPostgresPrivateDeliveryToUntrustedInbox(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	if status, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipient": {bob}, "content": {"confidential"}}); status != 303 {
		t.Fatal(status)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("sent to untrusted inbox") }))
	defer other.Close()
	if result := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Update("inbox", other.URL); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("updated %d rows: %v", result.RowsAffected, result.Error)
	}
	if result := s.db.Model(&model.FediverseDelivery{}).Where("activity=?", "Create Note").Update("inbox", other.URL); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("updated %d rows: %v", result.RowsAffected, result.Error)
	}
	if knownRemoteActor(bob) != nil {
		t.Error("trusted untrusted inbox")
	}
	deliverDueActivities()
	var remaining int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("inbox=?", other.URL).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("%d untrusted deliveries remain: %v", remaining, err)
	}
}

func TestPostgresPrivateRecipientsConsumeOneSlotPerActor(t *testing.T) {
	s, r := newGroupMessageSite(t)
	for i := 0; i < outgoingPerHour-1; i++ {
		if _, err := followResolvedCandidate(&s.reader, &followCandidate{Target: "https://example.test/" + uuid.NewString(), Kind: model.FollowKindFeed}); err != nil {
			t.Fatal(err)
		}
	}
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	if status, body, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipients": {r.actor("bob") + ", @carol@" + r.host()}, "mode": {"separate"}, "content": {"over quota"}}); status != 200 || !strings.Contains(body, "over quota") || len(checks.taken()) != 0 {
		t.Errorf("over-quota message should stay local: %d", status)
	}
	if status, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipients": {r.actor("bob") + ", @bob@" + r.host()}, "mode": {"separate"}, "content": {"hello"}}); status != 303 {
		t.Fatal(status)
	}
	var cm []model.Comment
	if err := s.db.Find(&cm, "account_id=?", s.reader.ID).Error; err != nil || len(cm) != 1 || cm[0].DirectTo != r.actor("bob") {
		t.Fatalf("copies %v %v", cm, err)
	}
}

func TestPostgresFeedNotificationDisabled(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	solitudes.System.Config().Federation.WebmentionDisabled = true
	defer func() { solitudes.System.Config().Federation.WebmentionDisabled = false }()
	id := uuid.NewString()
	send, err := prepareReplyWebmention(&model.Comment{ID: id}, &model.RemotePost{Kind: model.FollowKindFeed, URL: "https://feed.example/post"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Transaction(send); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := s.db.Model(&model.OutgoingWebmention{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("queued %d: %v", count, err)
	}
}

func TestPostgresAttachmentEditPreservesComment(t *testing.T) {
	s, r := newGroupMessageSite(t)
	n := r.note("bob", "attachment-edit", "original text", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	send := func(kind string, object any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"id": r.server.URL + "/" + uuid.NewString(), "actor": r.actor("bob"), "type": kind, "object": object})
	}
	send("Create", n)
	var original model.Comment
	if err := s.db.Take(&original, "remote_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	child := model.Comment{ArticleID: &s.post.ID, ReplyTo: &original.ID, Content: "child reply"}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		var parent, reply model.Comment
		if err := s.db.Take(&parent, "remote_id=?", n["id"]).Error; err != nil || parent.ID != original.ID || parent.Content != "original text" || parent.ArticleID == nil || *parent.ArticleID != s.post.ID || parent.ReplyTo != nil {
			t.Errorf("original comment changed: %+v %v", parent, err)
		}
		if err := s.db.Take(&reply, "id=?", child.ID).Error; err != nil || reply.ReplyTo == nil || *reply.ReplyTo != original.ID {
			t.Errorf("child detached: %+v %v", reply, err)
		}
		var article model.Article
		if err := s.db.Take(&article, "id=?", s.post.ID).Error; err != nil || article.CommentNum != 1 {
			t.Errorf("comment count %d, want 1: %v", article.CommentNum, err)
		}
	}
	check()
	send("Update", map[string]any{"id": n["id"], "type": "Note", "attachment": []any{}, "updated": time.Now().UTC().Format(time.RFC3339)})
	check()
}

func TestPostgresWithdrawnReplyStaysGone(t *testing.T) {
	s, r := newGroupMessageSite(t)
	n := r.note("bob", "gone", "body", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	send := func(kind string, obj any) {
		s.inbox(t, r, "bob", map[string]any{"id": r.server.URL + "/" + uuid.NewString(), "actor": r.actor("bob"), "type": kind, "object": obj})
	}
	count := func(want int) {
		var a model.Article
		if err := s.db.Take(&a, "id=?", s.post.ID).Error; err != nil || int(a.CommentNum) != want {
			t.Errorf("comments %d want %d: %v", a.CommentNum, want, err)
		}
	}
	send("Create", n)
	count(1)
	delete(n, "content")
	send("Update", n)
	count(1)
	n["content"] = ""
	send("Update", n)
	count(0)
	n["content"] = "body"
	send("Create", n)
	count(0)
	n["id"] = r.actor("bob") + "/explicit-delete"
	send("Create", n)
	count(1)
	send("Delete", n["id"])
	count(0)
	send("Create", n)
	count(0)
}

func TestPostgresFirstPollKeepsOlderImages(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Write([]byte("<rss version='2.0'><channel><title>Pictures</title><item><link>https://example.com/old</link><title>old</title><pubDate>Mon, 07 Dec 2020 10:00:00 GMT</pubDate></item><item><link>https://example.com/photo</link><enclosure url='https://example.com/photo.jpg' type='image/jpeg' length='123'/></item><item><link>https://example.com/inline</link><description><![CDATA[<img src='https://example.com/i.jpg'>]]></description></item></channel></rss>"))
	}))
	defer server.Close()
	source := model.FeedSource{URL: server.URL, NextFetchAt: time.Now()}
	if err := s.db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	pollFeed(&source)
	var posts []model.RemotePost
	if err := s.db.Find(&posts).Error; err != nil || len(posts) != 3 {
		t.Fatalf("imported %d: %v", len(posts), err)
	}
	if err := s.db.Take(&source, "url=?", server.URL).Error; err != nil || source.LastFetchedAt == nil {
		t.Fatalf("poll state %v", err)
	}
	for _, post := range posts {
		if post.Title == "" && !strings.Contains(post.Attachments+post.Content, ".jpg") {
			t.Errorf("empty photo: %v", post)
		}
	}
}

func TestPostgresMissingDiscussionDraft(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	id := uuid.NewString()
	status, body, _ := s.page(t, "POST", "/following/posts/"+id+"/reply", "reader-session", url.Values{"discussion": {id}, "content": {"draft preserved"}})
	if status != 200 || !strings.Contains(body, "draft preserved") || !strings.Contains(body, "readonly") || strings.Contains(body, `data-testid="following-reply-form"`) {
		t.Fatal(status)
	}
}

func TestPostgresFederatedArticleReadFailure(t *testing.T) {
	s := newFediverseTestSite(t)
	failReads(t, s.db, "articles")
	status, _, h := s.get(t, "/ap/articles/"+s.post.ID, "application/activity+json")
	if status != 503 || h.Get("Retry-After") == "" {
		t.Fatal(status)
	}
}

func TestPostgresPrivateReadSkipsUnavailablePeer(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	before := r.actorGets["bob"]
	delete(r.keys, "bob")
	if err := s.db.Exec("UPDATE remote_actors SET fetched_at=now()-interval '36 hours' WHERE id=?", bob).Error; err != nil {
		t.Fatal(err)
	}
	carol := r.actor("carol")
	if err := s.db.Exec("UPDATE remote_actors SET fetched_at=now()-interval '2 days' WHERE id=?", carol).Error; err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "https://example.test/ap/comments/id", nil)
	if err := activitypub.Sign(req, nil, carol+"#main-key", r.keys["carol"][1]); err != nil {
		t.Fatal(err)
	}
	if who, err := signedRequesterAmong(req, []string{bob, carol}); err != nil || who == nil || who.ID != carol {
		t.Errorf("valid peer rejected %v", err)
	}
	if r.actorGets["bob"] <= before {
		t.Fatal("unavailable peer never queried")
	}
}

func TestPostgresDiscussionIndependentCopies(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	root := model.RemotePost{ObjectID: bob + "/root", Kind: model.FollowKindFediverse, AuthorID: bob, PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	child := model.RemotePost{ObjectID: bob + "/child", Kind: model.FollowKindFediverse, AuthorID: bob, PublishedAt: time.Now(), ThreadRootID: &root.ID}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(child.ID, bob, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var kept model.RemotePost
	if err := s.db.Take(&kept, "id=?", child.ID).Error; err != nil || kept.ThreadRootID != nil {
		t.Fatalf("lost independent child %v", err)
	}
	parent := model.Comment{RemotePostID: &child.ID, AccountID: &s.reader.ID, Content: "answer"}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	private := receivePrivate(t, s, model.RemotePost{ObjectID: bob + "/private", AuthorID: bob, ThreadRootID: &child.ID, Content: "secret"}, &s.reader)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	note := r.note("bob", "collision", "public", true)
	note["id"] = private.ObjectID
	note["inReplyTo"] = commentObjectID(parent.ID)
	s.inbox(t, r, "bob", map[string]any{"id": bob + "/create", "actor": bob, "type": "Create", "object": note})
	if len(checks.taken()) != 0 {
		t.Error("private object resubmitted as a public comment went to Akismet")
	}
	var copy model.RemotePost
	if err := s.db.Where(privatePostCondition("remote_posts"), s.reader.ID).Take(&copy, "id=?", private.ID).Error; err != nil || copy.Content != "secret" {
		t.Errorf("lost private reply %v", err)
	}
}

func TestPostgresAudienceOnlyUpdateKeepsMessage(t *testing.T) {
	s, r := newGroupMessageSite(t)
	n := r.note("bob", "audience-only", "Keep this message", false)
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send := func(kind string) {
		s.inbox(t, r, "bob", map[string]any{"type": kind, "object": n, "actor": r.actor("bob"), "id": r.actor("bob") + "/" + kind})
	}
	send("Create")
	delete(n, "content")
	n["to"] = []string{actorID(s.reader.ID)}
	send("Update")
	var post model.RemotePost
	if err := s.db.Where(privatePostCondition("remote_posts"), s.reader.ID).Take(&post, "object_id=?", n["id"]).Error; err != nil || !strings.Contains(post.Content, "Keep this message") {
		t.Fatalf("lost message %v", err)
	}
	for session, want := range map[string]int{"reader-session": 200, "author-session": 404} {
		status, body, _ := s.page(t, "GET", "/following/posts/"+post.ID, session, nil)
		if status != want || strings.Contains(body, "Keep this message") != (want == 200) {
			t.Errorf("%s access: %d", session, status)
		}
	}
}

func TestPostgresPrivateBodyEditClosesInitialDelivery(t *testing.T) {
	s, r := newGroupMessageSite(t)
	n := r.note("bob", "body-edit", "original", false)
	n["to"] = []string{actorID(s.reader.ID)}
	send := func(kind string) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"id": r.actor("bob") + "/" + uuid.NewString(), "actor": r.actor("bob"), "type": kind, "object": n})
	}
	send("Create")
	delete(n, "to")
	delete(n, "cc")
	n["content"] = "revised for the original reader"
	send("Update")
	n["content"] = "original"
	n["to"] = []string{actorID(s.author.ID)}
	send("Create")
	var post model.RemotePost
	if err := s.db.Take(&post, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		session string
		status  int
	}{{"reader-session", 200}, {"author-session", 404}} {
		status, body, _ := s.page(t, "GET", "/following/posts/"+post.ID, test.session, nil)
		if status != test.status || strings.Contains(body, "revised for the original reader") != (test.status == 200) {
			t.Errorf("%s got %d, want %d", test.session, status, test.status)
		}
	}
}

func TestPostgresPrivateInboxLosesItsOwnerDuringPass(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	if status, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipient": {bob}, "content": {"confidential"}}); status != 303 {
		t.Fatal(status)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "activity=?", "Create Note").Error; err != nil {
		t.Fatal(err)
	}
	// The block snapshot knows the destination, but the live lookup no longer does.
	blocks := &fediverseBlockList{actors: map[string]bool{bob: true}}
	refusals, err := blocks.deliveryRefusals()
	if err != nil || !refusals.inboxes[d.Inbox] {
		t.Fatalf("missing inbox: %v", err)
	}
	if result := s.db.Delete(&model.RemoteActor{}, "id=?", bob); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("removed %d actors: %v", result.RowsAffected, result.Error)
	}
	if refusals.allowQueuedDelivery(&d) {
		t.Error("authorized a private copy with no remaining inbox owner")
	}
	var pending int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("id=?", d.ID).Count(&pending).Error; err != nil || pending != 0 {
		t.Errorf("blocked delivery: %d, %v", pending, err)
	}
}

func TestPostgresPrivateRevisionOrder(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	n := r.note("bob", "edition", "original", false)
	n["type"] = "Article"
	n["name"] = "initial"
	n["attachment"] = map[string]any{"type": "Image", "url": "https://example.org/photo.jpg"}
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID), r.actor("carol")}
	send := func(kind string) {
		s.inbox(t, r, "bob", map[string]any{"type": kind, "id": bob + "/" + uuid.NewString(), "actor": bob, "object": n})
	}
	send("Create")
	check := func() {
		t.Helper()
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Title != "revised" || !strings.Contains(p.Content, "original") || !strings.Contains(p.Attachments, "photo.jpg") || p.Addressees != "" {
			t.Errorf("%+v %v", p, err)
		}
		var grants []string
		if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", p.ID).Pluck("account_id", &grants).Error; err != nil || len(grants) != 1 || grants[0] != s.reader.ID {
			t.Errorf("grants %v %v", grants, err)
		}
	}
	n["updated"] = "2026-01-02T10:00:00Z"
	n["name"] = "revised"
	n["to"] = []string{actorID(s.reader.ID)}
	delete(n, "content")
	delete(n, "attachment")
	send("Update")
	check()
	n["updated"] = "2026-01-01T10:00:00Z"
	n["name"] = "stale"
	n["content"] = "stale"
	n["to"] = []string{actorID(s.author.ID), r.actor("carol")}
	send("Update")
	check()
	delete(n, "updated")
	n["to"] = []string{actorID(s.reader.ID), r.actor("carol")}
	send("Update")
	check()
	// All displayed fields form one moderated private revision. A delayed
	// body edit must not splice unreviewed text into the newer attachment.
	delete(n, "name")
	delete(n, "content")
	delete(n, "to")
	n["attachment"] = map[string]any{"type": "Image", "url": "https://example.org/latest.jpg"}
	n["updated"] = "2026-01-04T10:00:00Z"
	send("Update")
	delete(n, "attachment")
	n["content"] = "late body"
	n["updated"] = "2026-01-03T10:00:00Z"
	send("Update")
	var latest model.RemotePost
	if err := s.db.Take(&latest, "object_id=?", n["id"]).Error; err != nil || !strings.Contains(latest.Content, "original") || latest.Title != "revised" || !strings.Contains(latest.Attachments, "latest.jpg") {
		t.Error(latest, err)
	}
}
func TestPostgresPrivateRemovalIsPersonal(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	n := r.note("bob", "removed", "private", false)
	n["to"] = []string{actorID(s.reader.ID)}
	send := func() {
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/" + uuid.NewString(), "actor": bob, "object": n})
	}
	send()
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", "/following/private/"+p.ID+"/remove", "reader-session", nil); code != 303 {
		t.Fatal(code)
	}
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send()
	var grants []string
	if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", p.ID).Pluck("account_id", &grants).Error; err != nil || len(grants) != 1 || grants[0] != s.author.ID {
		t.Errorf("grants %v %v", grants, err)
	}
}
func TestPostgresDiscussionHonorsModeration(t *testing.T) {
	s, r := newGroupMessageSite(t)
	root := model.RemotePost{ObjectID: r.actor("bob") + "/root", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	p := model.RemotePost{ThreadRootID: &root.ID, AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/post", Content: "hidden", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	cm := model.Comment{RemotePostID: &root.ID, RemoteID: &p.ObjectID, RemoteAuthorURL: p.AuthorID, IsSpam: true, Content: "hidden"}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	if rows, err := loadDiscussion(s.db, &root, s.reader.ID); err != nil || len(rows) != 0 {
		t.Errorf("hidden reply resurfaced %v %v", rows, err)
	}
	child := model.Comment{AccountID: &s.author.ID, RemotePostID: &root.ID, ReplyTo: &cm.ID, Content: "answer below hidden comment"}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	if rows, err := discussionWindow(s.db, &root, s.reader.ID, root.ID, child.ID); err != nil || len(rows) != 0 {
		t.Errorf("hidden branch: %v %v", rows, err)
	}
	status, _, _ := s.page(t, "POST", "/following/posts/"+root.ID+"/reply", "reader-session", url.Values{"reply_to": {child.ID}, "content": {"answer to hidden branch"}})
	var count int64
	if err := s.db.Model(&model.Comment{}).Where("reply_to=?", child.ID).Count(&count).Error; err != nil || count != 0 || status != http.StatusNotFound {
		t.Errorf("accepted answer: %d %d %v", status, count, err)
	}
	if err := s.db.Model(&cm).Update("is_spam", false).Error; err != nil {
		t.Fatal(err)
	}
	if rows, err := loadDiscussion(s.db, &root, s.reader.ID); err != nil || len(rows) != 2 || rows[1].ReplyTo != child.ID {
		t.Errorf("restored branch %d %v", len(rows), err)
	}
}

func TestPostgresPrivateChildContext(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	root := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/root", Content: "secret root"}, &s.author)
	child := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/child", ThreadRootID: &root.ID, Content: "visible child"}, &s.reader)
	link := privateContextOf(&child, s.reader.ID).Link
	if code, body, _ := s.page(t, "GET", strings.Split(link, "#")[0], "reader-session", nil); code != 200 || !strings.Contains(body, "visible child") || strings.Contains(body, "secret root") {
		t.Errorf("%s returned %d", link, code)
	}
	if code, _, location := s.page(t, "POST", "/following/posts/"+child.ID+"/reply", "reader-session", url.Values{"content": {"private answer"}}); code != 303 || !strings.Contains(location, child.ID+"?") {
		t.Errorf("reply %d %s", code, location)
	}
	solitudes.System.Config().Akismet = "test-key"
	previous := akismet.Client
	t.Cleanup(func() { akismet.Client = previous; solitudes.System.Config().Akismet = "" })
	akismet.Client = func() *http.Client { return &http.Client{Transport: refusingTransport{}} }
	code, _, location := s.page(t, "POST", "/following/posts/"+child.ID+"/reply", "reader-session", url.Values{"discussion": {child.ID}, "content": {"held answer"}})
	if code != 303 || !strings.Contains(location, "notice=reply_held") || strings.Contains(location, root.ID) {
		t.Error(code, location)
	}
	code, body, _ := s.page(t, "GET", strings.Split(location, "#")[0], "reader-session", nil)
	if code != 200 || !strings.Contains(body, "visible child") || strings.Contains(body, "secret root") || !strings.Contains(body, `data-testid="following-notice"`) {
		t.Error("held redirect", code)
	}
}

func TestPostgresRemoteRevisionAcrossCopies(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	n := r.note("bob", "revision", "original", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	send := func(kind string) {
		s.inbox(t, r, "bob", map[string]any{"type": kind, "id": bob + "/" + uuid.NewString(), "actor": bob, "object": n})
	}
	send("Create")
	n["updated"] = "2026-12-01T11:00:00Z"
	n["content"] = "new version"
	send("Update")
	n["updated"] = "2026-12-01T10:00:00Z"
	n["content"] = "stale"
	send("Update")
	var reply model.Comment
	if err := s.db.Take(&reply, "remote_id=?", n["id"]).Error; err != nil || reply.Content != "new version" {
		t.Errorf("reply %q %v", reply.Content, err)
	}
	root := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: bob, ObjectID: bob + "/root", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	c := threadCrawl{ctx: t.Context(), root: &root}
	n = r.note("bob", "child", "new version", true)
	n["inReplyTo"] = root.ObjectID
	n["updated"] = "2026-12-01T11:00:00Z"
	if !c.store(n, root.ObjectID) {
		t.Fatal("initial discussion missing")
	}
	n["updated"] = "2026-12-01T10:00:00Z"
	n["content"] = "stale"
	c.store(n, root.ObjectID)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || !strings.Contains(p.Content, "new version") {
		t.Errorf("discussion %q %v", p.Content, err)
	}
}
func TestPostgresAudienceRevisionIndependentOfBody(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	a, b := actorID(s.reader.ID), actorID(s.author.ID)
	send := func(kind string, n map[string]any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"type": kind, "actor": bob, "id": bob + "/" + uuid.NewString(), "object": n})
	}
	read := func(n map[string]any) model.RemotePost {
		t.Helper()
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
			t.Fatal(err)
		}
		return p
	}
	n := r.note("bob", "partial", "original", false)
	n["to"] = []string{a, b, r.actor("carol")}
	replay := maps.Clone(n)
	send("Create", n)
	p := read(n)
	reply := model.Comment{RemotePostID: &p.ID, Private: true, AccountID: &s.reader.ID}
	if err := fixPrivateReplyRecipients(&reply); err != nil || !strings.Contains(reply.PrivateTo, "carol") {
		t.Fatal(err, reply.PrivateTo)
	}
	delete(n, "to")
	delete(n, "cc")
	n["updated"] = "2026-01-02T10:00:00Z"
	n["content"] = "revised"
	send("Update", n)
	n["to"] = []string{a}
	n["updated"] = "2026-01-01T10:00:00Z"
	n["content"] = "stale"
	send("Update", n)
	checkRestricted := func() {
		t.Helper()
		got := read(n)
		if got.ID != p.ID || got.Content != "revised" || got.Addressees != "" {
			t.Fatalf("edited body/audience %q %q", got.Content, got.Addressees)
		}
		var grants []model.RemotePostRecipient
		if err := s.db.Where("post_id=?", p.ID).Find(&grants).Error; err != nil || len(grants) != 1 || grants[0].AccountID != s.reader.ID || grants[0].HeldAsSpam {
			t.Fatalf("remaining grants %+v: %v", grants, err)
		}
		for session, want := range map[string]int{"reader-session": 200, "author-session": 404} {
			code, body, _ := s.page(t, "GET", "/following/posts/"+p.ID, session, nil)
			if code != want || strings.Contains(body, "revised") != (want == 200) {
				t.Fatalf("%s status %d, want %d, visible=%v", session, code, want, strings.Contains(body, "revised"))
			}
		}
	}
	checkRestricted()
	// Neither replaying the initial batch nor a newer audience edit can restore grants.
	send("Create", replay)
	checkRestricted()
	send("Update", map[string]any{"id": n["id"], "updated": "2026-01-03T10:00:00Z", "to": []string{a, b, r.actor("carol")}})
	checkRestricted()
	if err := s.db.Transaction(func(tx *gorm.DB) error { return confirmReplyAccess(tx, &s.reader, &reply, nil, "") }); !errors.Is(err, errChangedMeanwhile) {
		t.Errorf("stale recipient snapshot %v", err)
	}
	n = r.note("bob", "remain", "direct", false)
	n["to"] = []string{a}
	send("Create", n)
	p = read(n)
	n["to"] = []string{bob + "/followers"}
	send("Update", n)
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var grant model.RemotePostRecipient
	if err := s.db.Take(&grant, "post_id=? AND account_id=?", p.ID, s.reader.ID).Error; err != nil || !grant.Mentioned {
		t.Errorf("lost direct message %v", err)
	}
	n = r.note("bob", "public-version", "public", true)
	n["updated"] = "2026-01-02T10:00:00Z"
	send("Create", n)
	p = read(n)
	delete(n, "updated")
	delete(n, "cc")
	n["to"] = []string{a}
	send("Update", n)
	var count int64
	if err := s.db.Model(&p).Where("id=? AND deleted_at IS NULL", p.ID).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("still public %d %v", count, err)
	}
	n = r.note("bob", "dated-reply", "current", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	n["updated"] = "2026-01-02T10:00:00Z"
	send("Create", n)
	n["content"] = ""
	n["updated"] = "2026-01-01T10:00:00Z"
	send("Update", n)
	var cm model.Comment
	if err := s.db.Take(&cm, "remote_id=?", n["id"]).Error; err != nil || cm.Content != "current" {
		t.Errorf("lost comment %v", err)
	}
	if blocked, err := remoteCreateConflict(s.db, bob, n["id"].(string), false); err != nil || blocked {
		t.Errorf("false withdrawal %v %v", blocked, err)
	}
}
func TestPostgresRemovedPrivateMessageSkipsModeration(t *testing.T) {
	s, r := newGroupMessageSite(t)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	n := r.note("bob", "personal", "private", false)
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send := func() {
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": r.actor("bob") + "/" + uuid.NewString(), "actor": r.actor("bob"), "object": n})
	}
	send()
	if len(checks.taken()) != 1 {
		t.Fatal("missing first moderation")
	}
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", "/following/private/"+p.ID+"/remove", "reader-session", nil); code != 303 {
		t.Fatal(code)
	}
	send()
	if len(checks.taken()) != 0 {
		t.Error("unneeded moderation")
	}
}
func TestPostgresUnchangedThreadStillSyncs(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	n := r.note("bob", "thread", "body", true)
	n["updated"] = "2026-01-02T10:00:00Z"
	s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": r.actor("bob") + "/" + uuid.NewString(), "actor": r.actor("bob"), "object": n})
	var root model.RemotePost
	if err := s.db.Take(&root, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"child", "grandchild"} {
		child := r.note("bob", key, key, true)
		child["updated"] = n["updated"]
		child["inReplyTo"] = n["id"]
		r.selfReplies[n["id"].(string)] = []any{child["id"]}
		if err := fetchThread(t.Context(), &root); err != nil {
			t.Fatal(err)
		}
		var row model.RemotePost
		if err := s.db.Take(&row, "object_id=?", child["id"]).Error; err != nil {
			t.Fatal(key, err)
		}
		n = child
	}
}
func TestPostgresPrivateConversationGeneration(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	p := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/root", Content: "root"}, &s.reader)
	c := model.Comment{RemotePostID: &p.ID, Private: true, PrivateTo: bob, Content: "sent", AccountID: &s.reader.ID}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"/g99", "/invalid"} {
		ref := commentObjectID(c.ID) + suffix
		if root, err := discussionRootFor(ref); err != nil || root != "" {
			t.Errorf("invalid root %s %v", root, err)
		}
		child := model.RemotePost{ID: uuid.NewString(), InReplyTo: ref, AuthorID: bob}
		k := newConversationKeys([]privateItem{{Sent: &c}, {Received: &child}})
		if k.ofPost(&child, 0) != "p-"+child.ID {
			t.Error("invalid generation joined")
		}
	}
}

func TestPostgresPartialUpdateClocks(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	a, b := actorID(s.reader.ID), actorID(s.author.ID)
	send := func(kind string, n map[string]any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"type": kind, "actor": bob, "id": bob + "/" + uuid.NewString(), "object": n})
	}
	const early = "2026-01-01T10:00:00Z"
	const late = "2026-01-02T10:00:00Z"
	for _, tc := range []struct {
		name                               string
		audienceFirst, blank, typed, mixed bool
	}{
		{"blank", false, true, true, true}, {"untyped", false, false, false, false}, {"reverse", true, false, true, false}, {"reverseMixed", true, false, true, true}, {"untypedMixed", true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := r.note("bob", tc.name, "original", false)
			n["to"] = []string{a, b}
			send("Create", n)
			au := map[string]any{"id": n["id"], "to": []string{a}, "updated": early}
			body := map[string]any{"id": n["id"], "content": "revised", "updated": late}
			if tc.typed {
				au["type"] = "Note"
				body["type"] = "Note"
			}
			if tc.blank {
				au["content"] = ""
			}
			if tc.audienceFirst {
				au["updated"], body["updated"] = late, early
				if tc.mixed {
					body["to"] = []string{b}
				}
				send("Update", au)
				send("Update", body)
			} else {
				send("Update", body)
				send("Update", au)
			}
			var post model.RemotePost
			if err := s.db.Take(&post, "object_id=?", n["id"]).Error; err != nil {
				t.Fatal(err)
			}
			if post.Content != "revised" || post.RemoteUpdatedAt == nil || post.AudienceUpdatedAt == nil || post.RemoteUpdatedAt.UTC().Format(time.RFC3339) != body["updated"] || post.AudienceUpdatedAt.UTC().Format(time.RFC3339) != au["updated"] {
				t.Errorf("body %s, versions %v %v", post.Content, post.RemoteUpdatedAt, post.AudienceUpdatedAt)
			}
			var grants []string
			if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", post.ID).Pluck("account_id", &grants).Error; err != nil || len(grants) != 1 || grants[0] != s.reader.ID {
				t.Errorf("grants %v %v", grants, err)
			}
			for session, want := range map[string]int{"reader-session": 200, "author-session": 404} {
				if code, page, _ := s.page(t, "GET", "/following/posts/"+post.ID, session, nil); code != want || strings.Contains(page, "revised") != (want == 200) {
					t.Errorf("%s status %d", session, code)
				}
			}
		})
	}
	n := r.note("bob", "publicPartial", "public", true)
	send("Create", n)
	send("Update", map[string]any{"id": n["id"], "to": []string{a}})
	var count int64
	if err := s.db.Model(&model.RemotePost{}).Where("object_id=? AND deleted_at IS NULL", n["id"]).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("still public: %d %v", count, err)
	}
}

func TestPostgresPrivateCreateIdentity(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	followBob(t, s, r)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	for _, field := range []string{"content", "attachment", "updated", "summary", "same"} {
		n := r.note("bob", field, "original body", false)
		n["to"] = []string{actorID(s.reader.ID)}
		send := func() {
			s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "actor": bob, "type": "Create", "object": n})
		}
		send()
		n["to"] = []string{actorID(s.author.ID)}
		switch field {
		case "content", "summary":
			n[field] = "different"
		case "attachment":
			n[field] = map[string]any{"type": "Image", "url": "https://example.org/other.jpg"}
		case "updated":
			n[field] = "2026-01-01T00:00:00Z"
		}
		send()
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Content != "original body" || p.Attachments != "" {
			t.Fatal(p, err)
		}
		var count int64
		if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", p.ID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		want := 404
		grants := int64(1)
		checked := 0
		if field == "same" {
			want = 200
			grants = 2
			checked = 1
		}
		code, body, _ := s.page(t, "GET", "/following/posts/"+p.ID, "author-session", nil)
		if got := len(checks.taken()); got != checked || code != want || strings.Contains(body, "original body") != (want == 200) || count != grants {
			t.Errorf("%s moderation %d, status %d grants %d", field, got, code, count)
		}
	}
}

func TestPostgresFeedDoesNotGrantFederatedTrust(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	if err := s.db.Create(&model.FollowedSource{Target: bob, Kind: model.FollowKindFeed, AccountID: s.reader.ID, State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	p := model.RemotePost{ObjectID: "feed:edition", Kind: model.FollowKindFeed, PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(p.ID, bob, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	n := r.note("bob", "feedonly", "casino", false)
	n["to"] = []string{actorID(s.reader.ID)}
	for _, kind := range []string{"Create", "Update"} {
		n["content"] = kind + " casino"
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "actor": bob, "type": kind, "object": n})
		if len(checks.taken()) != 1 {
			t.Errorf("%s bypassed check", kind)
		}
	}
	if err := removeRemoteActor(bob); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := s.db.Model(&model.RemotePostOrigin{}).Where("post_id=? AND source=?", p.ID, bob).Count(&count).Error; err != nil || count != 1 {
		t.Errorf("feed origin %d %v", count, err)
	}
}

func TestPostgresUnlistedThreadMembership(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	for _, listed := range []bool{false, true} {
		n := r.note("bob", uuid.NewString(), "body", true)
		if !listed {
			n["to"], n["cc"] = n["cc"], n["to"]
		}
		n["updated"] = "2026-01-01T00:00:00Z"
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/" + uuid.NewString(), "actor": bob, "object": n})
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
			t.Fatal(err)
		}
		good, bad := r.note("bob", uuid.NewString(), "child", true), r.note("bob", uuid.NewString(), "other", true)
		good["inReplyTo"] = n["id"]
		bad["inReplyTo"] = bob + "/unrelated"
		r.selfReplies[p.ObjectID] = []any{bad["id"], good["id"]}
		if err := fetchThread(t.Context(), &p); err != nil {
			t.Fatal(err)
		}
		var ids []string
		if err := s.db.Model(&model.RemotePost{}).Where("thread_root_id=?", p.ID).Pluck("object_id", &ids).Error; err != nil || len(ids) != 1 || ids[0] != good["id"] {
			t.Errorf("listed=%v ids=%v %v", listed, ids, err)
		}
	}
}

func TestPostgresLikeAfterRevocation(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	p := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/private", Content: "original"}, &s.reader)
	if code, _, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/react", "reader-session", url.Values{"kind": {"like"}}); code != 303 {
		t.Fatal(code)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "activity='Like'").Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := newPassChecks().maySend(&d); err != nil || !ok {
		t.Fatal(ok, err)
	}
	refused, err := (&fediverseBlockList{}).deliveryRefusals()
	if err != nil || !refused.allowQueuedDelivery(&d) {
		t.Fatal(err)
	}
	if res := s.db.Where("post_id=?", p.ID).Delete(&model.RemotePostRecipient{}); res.Error != nil || res.RowsAffected != 1 {
		t.Fatal(res.Error, res.RowsAffected)
	}
	if refused.allowQueuedDelivery(&d) {
		t.Error("still allowed after revocation")
	}
}
func TestPostgresPrivateRecipientChangedDuringSend(t *testing.T) {
	for _, action := range []string{"block", "delete"} {
		t.Run(action, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			other := otherTestConnection(t, s.db)
			changed := false
			const hook = "test:withdraw-recipient"
			if err := s.db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table != "outgoing_charges" || changed {
					return
				}
				changed = true
				if action == "block" {
					tx.AddError(other.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error)
				} else {
					tx.AddError(other.Where("id=?", bob).Delete(&model.RemoteActor{}).Error)
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer s.db.Callback().Create().Remove(hook)
			code, page, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipients": {bob + " " + r.actor("carol")}, "mode": {"together"}, "content": {"unsent draft"}})
			if !changed || code != 200 || !strings.Contains(page, "unsent draft") {
				t.Errorf("changed=%t, response %d", changed, code)
			}
			for _, row := range []any{&model.Comment{}, &model.FediverseDelivery{}, &model.OutgoingCharge{}} {
				var count int64
				if err := s.db.Model(row).Count(&count).Error; err != nil || count != 0 {
					t.Errorf("%T: %d %v", row, count, err)
				}
			}
		})
	}
}

func TestPostgresDiscussionRevisionAndMembership(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	const recent = "2026-01-02T10:00:00Z"
	create := func(n map[string]any) model.RemotePost {
		t.Helper()
		n["updated"] = recent
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/" + uuid.NewString(), "actor": bob, "object": n})
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, variant := range []string{"stale", "summary", "unsupported", "same-reply", "cleared"} {
		t.Run(variant, func(t *testing.T) {
			n := r.note("bob", variant, "current", true)
			root := create(n)
			var child model.RemotePost
			switch variant {
			case "stale":
				n["content"] = ""
				n["updated"] = "2026-01-01T10:00:00Z"
			case "summary":
				delete(n, "content")
				n["summary"] = "label"
				n["updated"] = "2026-01-03T10:00:00Z"
			case "unsupported":
				n["type"] = "Collection"
			case "cleared":
				n["content"] = ""
				n["updated"] = "2026-01-03T10:00:00Z"
			case "same-reply":
				reply := r.note("bob", "existing", "answer", true)
				reply["inReplyTo"] = root.ObjectID
				child = create(reply)
				r.selfReplies[root.ObjectID] = []any{child.ObjectID}
			}
			if err := fetchThread(t.Context(), &root); err != nil {
				t.Fatal(err)
			}
			var stored model.RemotePost
			err := s.db.Take(&stored, "id=? AND deleted_at IS NULL", root.ID).Error
			revoked, e := remoteCreateConflict(s.db, bob, root.ObjectID, false)
			if e != nil || revoked != (variant == "cleared") {
				t.Errorf("revoked=%t %v", revoked, e)
			}
			if variant == "cleared" {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					t.Errorf("still live %v", err)
				}
				return
			}
			if err != nil || stored.Content != "current" || variant == "summary" && stored.Summary != "label" {
				t.Fatalf("lost current version: %q %q %v", stored.Content, stored.Summary, err)
			}
			if child.ID != "" {
				var linked model.RemotePost
				if err := s.db.Take(&linked, "id=? AND thread_root_id=?", child.ID, root.ID).Error; err != nil || linked.Content != "answer" {
					t.Fatalf("not linked %v", err)
				}
			}
		})
	}
}

func TestPostgresPartialContentRemoval(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	for _, key := range []string{"attachment", "name"} {
		n := r.note("bob", key, "old", false)
		n["to"] = []string{actorID(s.reader.ID)}
		n["type"] = "Article"
		n[key] = "Title"
		if key == "attachment" {
			n[key] = []any{map[string]any{"type": "Image", "url": bob + "/photo"}}
		}
		send := func(kind string, o map[string]any) {
			s.inbox(t, r, "bob", map[string]any{"type": kind, "id": bob + "/" + uuid.NewString(), "actor": bob, "object": o})
		}
		send("Create", n)
		send("Update", map[string]any{"id": n["id"], "content": "", "updated": "2026-01-02T10:00:00Z"})
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=? AND deleted_at IS NULL", n["id"]).Error; err != nil || p.Content != "" || p.Attachments+p.Title == "" {
			t.Errorf("%s lost %v", key, err)
			continue
		}
		if _, err := remotePostFor(s.db, &s.reader, p.ID); err != nil {
			t.Error(err)
		}
		send("Update", map[string]any{"id": n["id"], key: nil, "updated": "2026-01-03T10:00:00Z"})
		if err := s.db.Take(&p, "id=? AND deleted_at IS NULL", p.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Errorf("empty %s still live %v", key, err)
		}
	}
}

func TestPostgresReplyRecipientRace(t *testing.T) {
	for _, path := range []string{"conversation", "discussion"} {
		t.Run(path, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			p := receivePrivate(t, s, model.RemotePost{AuthorID: bob, Addressees: r.actor("carol"), ObjectID: bob + "/direct", Content: "hello"}, &s.reader)
			target := "/following/posts/" + p.ID
			if path == "conversation" {
				target = "/following/private/c/p-" + p.ID
			}
			form := url.Values{"content": {"keep this draft"}}
			if path == "conversation" {
				code, page, _ := s.page(t, "GET", target, "reader-session", nil)
				m := conversationAnswer.FindStringSubmatch(page)
				if code != 200 || m == nil {
					t.Fatal(code)
				}
				form.Set("answer", m[1])
			}
			other := otherTestConnection(t, s.db)
			changed := false
			const hook = "test:block-at-reply"
			if err := s.db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table == "outgoing_charges" && !changed {
					changed = true
					tx.AddError(other.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: r.actor("carol")}).Error)
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer s.db.Callback().Create().Remove(hook)
			code, page, _ := s.page(t, "POST", target+"/reply", "reader-session", form)
			if !changed || code != 200 || !strings.Contains(page, form.Get("content")) {
				t.Errorf("draft %t %d", changed, code)
			}
			for _, row := range []any{&model.Comment{}, &model.OutgoingCharge{}, &model.FediverseDelivery{}} {
				var n int64
				if err := s.db.Model(row).Count(&n).Error; err != nil || n != 0 {
					t.Errorf("%T count %d %v", row, n, err)
				}
			}
		})
	}
}

func TestPostgresActorInboxAndFollowBlock(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	a, err := remoteActorFromCache(bob)
	if err != nil {
		t.Fatal(err)
	}
	follow := func(account *model.Account) {
		if err := acceptFollow(activitypub.Object{"id": bob + "/" + account.ID, "object": actorID(account.ID)}, a, account); err != nil {
			t.Fatal(err)
		}
	}
	follow(&s.reader)
	shared := bob + "/shared"
	a, err = storeRemoteActorDocument(bob, activitypub.Object{"id": bob, "inbox": bob + "/new", "endpoints": map[string]any{"sharedInbox": shared}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := followerInboxes(s.reader.ID); err != nil || len(got) != 1 || got[0] != shared {
		t.Errorf("stale inbox %v %v", got, err)
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error; err != nil {
		t.Fatal(err)
	}
	follow(&s.author)
	for _, row := range []any{&model.FediverseFollower{}, &model.FediverseDelivery{}} {
		var n int64
		if err := s.db.Model(row).Where("account_id=?", s.author.ID).Count(&n).Error; err != nil || n != 0 {
			t.Errorf("%T count %d %v", row, n, err)
		}
	}
}
func TestPostgresRenewAtCapacity(t *testing.T) {
	s, r := newGroupMessageSite(t)
	f := followBob(t, s, r)
	if err := s.db.Model(&f).Update("state", model.FollowStateRefused).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("INSERT INTO followed_sources(id,account_id,target,kind,state,created_at) SELECT gen_random_uuid(),?, 'https://example.test/'||i,'feed','active',now()-interval '7 days' FROM generate_series(1,?)i", s.reader.ID, model.MaxFollowsPerAccount-1).Error; err != nil {
		t.Fatal(err)
	}
	if notice, err := followSource(t.Context(), &s.reader, r.actor("bob")); err != nil || notice != "follow_requested" {
		t.Fatal(notice, err)
	}
	var renewed model.FollowedSource
	if err := s.db.Take(&renewed, "id=?", f.ID).Error; err != nil || renewed.State != model.FollowStatePending || renewed.FollowActivityID == f.FollowActivityID {
		t.Fatalf("renewal %+v %v", renewed, err)
	}
}
func TestPostgresReactionIndexBounds(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	for _, kind := range []string{"Like", "Announce"} {
		var id strings.Builder
		id.WriteString(bob + "/")
		for range 180 {
			id.WriteString(uuid.NewString())
		}
		req := r.signed(t, "bob", "/ap/users/"+s.reader.ID+"/inbox", map[string]any{"id": id.String(), "type": kind, "to": []string{activitypub.PublicAudience}, "actor": bob, "object": articleObjectIDOf(&s.post)})
		if status, _ := s.do(t, req); status != 400 {
			t.Errorf("%s got %d", kind, status)
		}
	}
}

func TestPostgresDiscussionRefreshEditsCommentCopy(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	note := r.note("bob", "dual", "existing", true)
	note["updated"] = "2026-01-02T10:00:00Z"
	s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/dual-create", "actor": bob, "object": note})
	var root model.RemotePost
	if err := s.db.Take(&root, "object_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	cm := model.Comment{Source: "activitypub", RemoteID: &root.ObjectID, RemoteAuthorURL: bob, RemoteUpdatedAt: root.RemoteUpdatedAt, Content: "existing"}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	note["content"] = "new"
	note["updated"] = "2026-01-03T10:00:00Z"
	if err := fetchThread(t.Context(), &root); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&cm, "id=?", cm.ID).Error; err != nil || cm.Content != "new" {
		t.Errorf("comment copy: %s %v", cm.Content, err)
	}
	note["updated"] = "2026-01-04T10:00:00Z"
	note["content"] = ""
	if err := fetchThread(t.Context(), &root); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&cm, "id=?", cm.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("withdrawn comment copy remains %v", err)
	}
}

func TestPostgresExplicitAudienceFields(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	s.pages.Get("/:slug", article)
	bob := r.actor("bob")
	send := func(kind string, object any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "actor": bob, "type": kind, "object": object})
	}
	for _, key := range []string{"audience", "bto", "bcc"} {
		n := r.note("bob", key, "public text", true)
		n["inReplyTo"] = articleObjectIDOf(&s.post)
		send("Create", n)
		send("Update", map[string]any{"id": n["id"], "content": "restricted text", key: bob + "/group"})
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/like-" + key, "actor": bob, "type": "Like", "object": n["inReplyTo"], key: bob + "/group"})
		if status, page, _ := s.page(t, "GET", "/"+s.post.Slug, "", nil); status != 200 || strings.Contains(page, "restricted text") || strings.Contains(page, "Bob Remote") {
			t.Errorf("%s restricted edit or reaction exposed: %d", key, status)
		}
	}
	n := r.note("bob", "generic", "visible note", true)
	send("Create", n)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	read := func(want int) {
		t.Helper()
		if code, body, _ := s.page(t, "GET", "/following/posts/"+p.ID, "reader-session", nil); code != want || strings.Contains(body, "visible note") != (want == 200) {
			t.Errorf("generic edit: %d want %d", code, want)
		}
	}
	send("Update", map[string]any{"id": n["id"], "type": "Object", "content": "ignored"})
	read(200)
	send("Update", map[string]any{"id": n["id"], "type": "Object", "to": bob})
	read(404)
}
func TestPostgresPrivateBatchAudience(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	n := r.note("bob", "group-batches", "meeting", false)
	n["bcc"] = bob + "/hidden"
	send := func(to ...string) {
		t.Helper()
		n["to"] = to
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "actor": bob, "type": "Create", "object": n})
	}
	send(actorID(s.reader.ID), carol)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Addressees != carol {
		t.Fatalf("visible addresses %q %v", p.Addressees, err)
	}
	send(actorID(s.author.ID))
	path := "/following/private/c/p-" + p.ID
	if code, body, _ := s.page(t, "GET", path, "author-session", nil); code != 404 || strings.Contains(body, "meeting") {
		t.Errorf("inherited another batch %d", code)
	}
	send(carol, actorID(s.author.ID))
	if code, body, _ := s.page(t, "GET", path, "author-session", nil); code != 200 || !strings.Contains(body, "meeting") || strings.Contains(body, "/hidden") {
		t.Errorf("matching batch %d", code)
	}
}
func TestPostgresBlockBeforePrivateGrant(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	block := model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}
	if err := s.db.Callback().Query().Before("gorm:query").Register("block_before_grant", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.RemotePost); !ok || block.ID != "" {
			return
		}
		if err := s.db.Create(&block).Error; err != nil {
			t.Fatal(err)
		}
		if err := cleanUpAfterBlocks(); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	n := r.note("bob", "blocked", "blocked message", false)
	n["to"] = actorID(s.reader.ID)
	s.inbox(t, r, "bob", map[string]any{"id": bob + "/blocked", "actor": bob, "type": "Create", "object": n})
	if err := s.db.Take(&block, "id=?", block.ID).Error; err != nil || block.CleanedAt == nil {
		t.Fatalf("cleanup: %v", err)
	}
	var count int64
	if err := s.db.Model(&model.RemotePost{}).Where("object_id=?", n["id"]).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("after cleanup: %d %v", count, err)
	}
}
func TestPostgresMessageDisplayModeration(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	for _, field := range []string{"name", "summary", "content"} {
		n := r.note("bob", field, "", false)
		prefix := strings.Repeat("正", maxRemoteCommentRunes)
		if field == "content" {
			n[field] = prefix + "safe"
		}
		n["type"] = "Article"
		n["name"] = "invitation"
		n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
		send := func(kind string, obj any) {
			t.Helper()
			s.inbox(t, r, "bob", map[string]any{"id": r.server.URL + "/" + uuid.NewString(), "type": kind, "actor": r.actor("bob"), "object": obj})
		}
		if field == "name" {
			n[field] = "casino"
		}
		send("Create", n)
		if field == "content" {
			got := checks.taken()
			if len(got) != 1 || !strings.HasSuffix(got[0].Get("comment_content"), "safe") {
				t.Error("missing suffix")
			}
			send("Update", map[string]any{"id": n["id"], field: prefix + "casino"})
		}
		if field == "summary" {
			checks.taken()
			send("Update", map[string]any{"id": n["id"], field: "casino"})
		}
		got := checks.taken()
		if len(got) != 1 || !strings.Contains(got[0].Get("comment_content"), "casino") || field == "summary" && !strings.Contains(got[0].Get("comment_content"), "invitation") {
			t.Errorf("%s moderation: %v", field, got)
		}
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
			t.Fatal(err)
		}
		for session, want := range map[string]int{"author-session": 404, "reader-session": 200} {
			if code, _, _ := s.page(t, "GET", "/following/posts/"+p.ID, session, nil); code != want {
				t.Errorf("%s %s: %d want %d", session, field, code, want)
			}
		}
	}
}

func TestPostgresRefreshConversationBranch(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	send := func(n map[string]any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"type": "Create", "actor": bob, "id": bob + "/" + uuid.NewString(), "object": n})
	}
	root := r.note("bob", "discussion-root", "discussion", true)
	send(root)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", root["id"]).Error; err != nil {
		t.Fatal(err)
	}
	local := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "first answer"}
	if err := s.db.Create(&local).Error; err != nil {
		t.Fatal(err)
	}
	n := r.note("bob", "inbox-answer", "before", true)
	n["inReplyTo"] = publishedCommentID(&local, nil)
	send(n)
	var remote model.Comment
	if err := s.db.Take(&remote, "remote_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	n["content"] = "after refresh"
	child := r.note("carol", "further", "later response", true)
	child["inReplyTo"] = n["id"]
	r.selfReplies[p.ObjectID] = []any{n["id"]}
	r.selfReplies[n["id"].(string)] = []any{child["id"]}
	if err := fetchThread(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&remote, "id=?", remote.ID).Error; err != nil || remote.Content != n["content"] {
		t.Errorf("inbox reply %v %s", err, remote.Content)
	}
	var rows []model.RemotePost
	if err := s.db.Where("object_id IN ?", []any{child["id"], n["id"]}).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ObjectID != child["id"] || rows[0].ThreadRootID == nil || *rows[0].ThreadRootID != p.ID {
		t.Errorf("child or duplicate: %+v %v", rows, err)
	}
	n["inReplyTo"] = p.ObjectID
	if len(rows) == 1 {
		checkMixedBranch(t, s, &p, &rows[0], remote)
	}
	n["content"] = "changed parent"
	if err := fetchThread(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&remote, "id=?", remote.ID).Error; err != nil || remote.Content != "after refresh" {
		t.Errorf("changed parent applied %v %q", err, remote.Content)
	}
}

func TestPostgresBlankCommentKeepsBoostedMedia(t *testing.T) {
	for _, entry := range []string{"inbox", "discussion"} {
		t.Run(entry, func(t *testing.T) { checkBoostedCommentLifecycle(t, entry) })
	}
}

func checkBoostedCommentLifecycle(t *testing.T, entry string) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	n := r.note("carol", "illustrated", "original text", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	image := r.server.URL + "/media/drawing.png"
	n["attachment"] = []any{map[string]any{"type": "Image", "url": image}}
	send := func(kind string, object any) {
		t.Helper()
		s.inbox(t, r, "carol", map[string]any{"id": r.server.URL + "/" + uuid.NewString(), "actor": r.actor("carol"), "type": kind, "object": object})
	}
	boost := func() {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"type": "Announce", "actor": r.actor("bob"), "id": r.server.URL + "/boost/" + uuid.NewString(), "to": []string{activitypub.PublicAudience}, "object": n["id"]})
	}
	send("Create", n)
	boost()
	var original model.RemotePost
	if err := s.db.Take(&original, "object_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	edit := func(at, body string, clearMedia bool) {
		t.Helper()
		patch := map[string]any{"id": n["id"], "content": body, "updated": at}
		if clearMedia {
			patch["attachment"] = []any{}
		}
		if entry == "inbox" {
			send("Update", patch)
			return
		}
		patch["attributedTo"], patch["to"], patch["type"] = n["attributedTo"], n["to"], n["type"]
		r.mu.Lock()
		r.notes[n["id"].(string)] = patch
		r.mu.Unlock()
		var root model.RemotePost
		if err := s.db.Take(&root, "id=?", original.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := fetchThread(t.Context(), &root); err != nil {
			t.Fatal(err)
		}
	}
	check := func(body string, comments int, live bool) {
		t.Helper()
		var replies []model.Comment
		if err := s.db.Where("remote_id=?", n["id"]).Find(&replies).Error; err != nil || len(replies) != comments {
			t.Fatalf("%q comments %+v want %d: %v", body, replies, comments, err)
		}
		if comments == 1 && (replies[0].Content != body || replies[0].IsSpam || derefOrEmpty(replies[0].ArticleID) != s.post.ID) {
			t.Fatalf("wrong article reply %+v", replies[0])
		}
		var article model.Article
		if err := s.db.Take(&article, "id=?", s.post.ID).Error; err != nil || int(article.CommentNum) != comments {
			t.Fatalf("article count %d want %d: %v", article.CommentNum, comments, err)
		}
		var posts []model.RemotePost
		if err := s.db.Where("object_id=? AND deleted_at IS NULL", n["id"]).Find(&posts).Error; err != nil {
			t.Fatal(err)
		}
		if !live {
			if len(posts) != 0 {
				t.Fatalf("withdrawn post resurfaced: %+v", posts)
			}
			return
		}
		if len(posts) != 1 || posts[0].ID != original.ID || posts[0].Content != body || !strings.Contains(posts[0].Attachments, image) {
			t.Fatalf("want caption %q and original media, got %+v", body, posts)
		}
	}
	check("original text", 1, true)
	edit("2026-01-02T10:00:00Z", "revised text", false)
	check("revised text", 1, true)
	send("Create", n)
	check("revised text", 1, true)
	for _, at := range []string{"2026-01-01T10:00:00Z", "2026-01-02T10:00:00Z", "2026-01-02T11:00:00.000000999+01:00"} {
		edit(at, "", true)
		check("revised text", 1, true)
	}
	edit("2026-01-03T10:00:00Z", "", false)
	check("", 0, true)
	send("Create", n)
	check("", 0, true)
	edit("2026-01-04T10:00:00Z", "new caption", false)
	check("new caption", 0, true)
	edit("2026-01-05T10:00:00Z", "", true)
	check("", 0, false)
	// Replay the old public document through both routes, with fresh activity IDs.
	r.mu.Lock()
	r.notes[n["id"].(string)] = n
	r.mu.Unlock()
	send("Create", n)
	boost()
	check("", 0, false)
	send("Update", map[string]any{"id": n["id"], "content": "late edit", "updated": "2026-01-06T10:00:00Z"})
	check("", 0, false)
}

func TestPostgresMessageModerationAtCommit(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	send := func(kind string, n map[string]any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"type": kind, "id": bob + "/" + uuid.NewString(), "actor": bob, "object": n})
	}
	n := r.note("bob", "edit-review", "initial", false)
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send("Create", n)
	solitudes.System.Config().Akismet = "test-key"
	checks := useAkismetRecorder(t)
	changeBeforeLocking(t, s.db, "remote_posts", func(db *gorm.DB) {
		result := db.Model(&model.RemotePost{}).Where("object_id=?", n["id"]).Updates(map[string]any{"content": "newer body", "remote_updated_at": "2026-01-03T10:00:00Z"})
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatal(result.Error)
		}
	})
	n["content"] = "casino"
	n["updated"] = "2026-01-02T10:00:00Z"
	n["to"] = []string{actorID(s.reader.ID)}
	send("Update", n)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Content != "newer body" || p.AudienceUpdatedAt == nil || p.AudienceUpdatedAt.UTC().Format(time.RFC3339) != n["updated"] || len(checks.taken()) != 1 {
		t.Fatal(p, err)
	}
	var grants []model.RemotePostRecipient
	if err := s.db.Where("post_id=?", p.ID).Find(&grants).Error; err != nil || len(grants) != 1 || grants[0].AccountID != s.reader.ID || grants[0].HeldAsSpam {
		t.Errorf("old review changed current grants: %+v %v", grants, err)
	}
	follow := model.FollowedSource{Kind: "fediverse", Target: bob, State: "pending", AccountID: s.reader.ID, FollowActivityID: followActivityID(s.reader.ID)}
	if err := s.db.Create(&follow).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeLocking(t, s.db, "followed_sources", func(db *gorm.DB) {
		result := db.Model(&follow).Update("state", model.FollowStateActive)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatal(result.Error)
		}
	})
	first := r.note("bob", "grant-review", "casino", false)
	first["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send("Create", first)
	var incoming model.RemotePost
	if err := s.db.Take(&incoming, "object_id=?", first["id"]).Error; err != nil || len(checks.taken()) != 1 {
		t.Fatal(incoming, err)
	}
	for member, wantHeld := range map[string]bool{s.reader.ID: false, s.author.ID: true} {
		var grant model.RemotePostRecipient
		if err := s.db.Take(&grant, "post_id=? AND account_id=?", incoming.ID, member).Error; err != nil || grant.HeldAsSpam != wantHeld || !grant.Mentioned {
			t.Errorf("first grant %+v want held=%v: %v", grant, wantHeld, err)
		}
	}
}

func TestPostgresLargePrivateBatches(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	for _, scenario := range []string{"twenty", "reordered", "different", "deleted"} {
		n := r.note("bob", scenario, "meeting "+scenario, false)
		participants := []string{r.actor("carol")}
		for i := 1; i < 20; i++ {
			participants = append(participants, r.actor(uuid.NewString()))
		}
		if scenario != "twenty" {
			participants = append(participants, r.actor("outside"))
		}
		send := func(member string) {
			n["to"] = append([]string{actorID(member)}, participants...)
			n["cc"] = []string{participants[0]}
			s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "actor": bob, "type": "Create", "object": n})
		}
		send(s.reader.ID)
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
			t.Fatal(err)
		}
		if len(strings.Fields(p.Addressees)) != 20 || strings.Contains(p.Addressees, r.actor("outside")) || (p.BatchAddressees == r.actor("outside")) != (scenario != "twenty") {
			t.Fatalf("%s reply list %v, overflow %v", scenario, p.Addressees, p.BatchAddressees)
		}
		last := len(participants) - 1
		if scenario == "different" {
			participants[last] = r.actor("replacement")
		} else {
			participants[0], participants[last] = participants[last], participants[0]
		}
		if scenario == "deleted" {
			if err := removeRemoteActor(r.actor("carol")); err != nil {
				t.Fatal(err)
			}
		}
		send(s.author.ID)
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || strings.Contains(p.Addressees, r.actor("outside")) || scenario == "deleted" && len(strings.Fields(p.Addressees)) != 19 {
			t.Errorf("%s replies broadened: %v %s", scenario, err, p.Addressees)
		}
		var grants int64
		want := int64(2)
		status := 200
		if scenario == "different" {
			want = 1
			status = 404
		}
		if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=? AND mentioned AND NOT held_as_spam", p.ID).Count(&grants).Error; err != nil || grants != want {
			t.Errorf("%s grants %d: %v", scenario, grants, err)
		}
		if code, body, _ := s.page(t, "GET", "/following/private/c/p-"+p.ID, "author-session", nil); code != status || strings.Contains(body, "meeting "+scenario) != (status == 200) {
			t.Errorf("%s page %d", scenario, code)
		}
	}
}

func TestPostgresBatchAudienceLockBudget(t *testing.T) {
	s, r := newGroupMessageSite(t)
	var ids []string
	for range 100 {
		ids = append(ids, r.actor(uuid.NewString()))
	}
	tx := s.db.Begin()
	defer tx.Rollback()
	post := model.RemotePost{Addressees: strings.Join(ids[:20], " "), BatchAddressees: strings.Join(ids[20:], " ")}
	if err := pruneDeletedAddressees(tx, &post); err != nil {
		t.Fatal(err)
	}
	var locks int
	if err := tx.Raw("SELECT count(*) FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory' AND granted").Row().Scan(&locks); err != nil || locks != 1 {
		t.Fatalf("group audience used %d locks: %v", locks, err)
	}
}

func TestPostgresRemovedMessageUndo(t *testing.T) {
	for _, mode := range []string{"shared", "pending"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			note := r.note("bob", "message", "private", false)
			recipients := []string{actorID(s.reader.ID)}
			sessions := []string{"reader-session"}
			if mode == "shared" {
				recipients = append(recipients, actorID(s.author.ID))
				sessions = append(sessions, "author-session")
			}
			note["to"] = recipients
			s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/create", "actor": bob, "object": note})
			var p model.RemotePost
			if err := s.db.Take(&p, "object_id=?", note["id"]).Error; err != nil {
				t.Fatal(err)
			}
			for _, session := range sessions {
				if code, _, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/react", session, url.Values{"kind": {"like"}}); code != 303 {
					t.Fatal(code)
				}
			}
			var reaction model.RemoteReaction
			if err := s.db.Take(&reaction, "post_id=? AND account_id=?", p.ID, s.reader.ID).Error; err != nil {
				t.Fatal(err)
			}
			want := 0
			if mode == "shared" {
				deliverDueActivities()
				want = 2
			}
			for _, wantCode := range []int{303, 404} {
				if code, _, _ := s.page(t, "POST", "/following/private/"+p.ID+"/remove", "reader-session", nil); code != wantCode {
					t.Fatal(code)
				}
			}
			deliverDueActivities()
			undos := r.received("Undo")
			if len(r.received("Like")) != want || len(undos) != 1 || undos[0].Embedded("object").String("id") != reaction.ActivityID || undos[0].String("actor") != actorID(s.reader.ID) || undos[0].IsPublic() {
				t.Errorf("%v %v", r.destinations, undos)
			}
			var left []model.RemoteReaction
			if err := s.db.Find(&left, "post_id=?", p.ID).Error; err != nil || len(left) != len(sessions)-1 || len(left) == 1 && left[0].AccountID != s.author.ID {
				t.Error(left, err)
			}
			if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
				t.Fatal(err)
			}
			var kept int64
			if err := s.db.Model(&model.RemotePost{}).Where("id=?", p.ID).Count(&kept).Error; err != nil || int(kept) != len(sessions)-1 {
				t.Error(kept, err)
			}
		})
	}
}
