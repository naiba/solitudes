//go:build postgres_test

package router

import (
	"context"
	"errors"
	"gorm.io/gorm/logger"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"gorm.io/gorm"
)

func TestPostgresRevocationsPrecedeDelivery(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	send := func(kind string, obj any) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"type": kind, "actor": bob, "object": obj, "id": bob + "/" + uuid.NewString()})
	}
	n := r.note("bob", "late", "old", false)
	n["to"] = []string{actorID(s.reader.ID)}
	send("Update", n)
	n["to"] = []string{actorID(s.reader.ID), actorID(s.author.ID)}
	send("Create", n)
	checkMissing := func() {
		var count int64
		if err := s.db.Model(&model.RemotePost{}).Where("object_id=?", n["id"]).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("unexpected private post %v: %d %v", n["id"], count, err)
		}
	}
	checkMissing()
	n = r.note("bob", "different", "public", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	send("Create", n)
	var public model.Comment
	if err := s.db.Take(&public, "remote_id=?", n["id"]).Error; err != nil {
		t.Fatal(err)
	}
	solitudes.System.Config().Akismet = "test-key"
	t.Cleanup(func() { solitudes.System.Config().Akismet = "" })
	checks := useAkismetRecorder(t)
	n["content"] = "normal public edit"
	send("Update", n)
	if len(checks.taken()) != 1 {
		t.Fatal("public edit did not reach recorder")
	}
	n["to"] = []string{actorID(s.reader.ID)}
	delete(n, "cc")
	send("Create", n)
	checkMissing()
	delete(n, "to")
	n["content"] = "confidential edit"
	send("Update", n)
	if len(checks.taken()) != 0 {
		t.Error("private edit went to Akismet")
	}
	var leaked int64
	if err := s.db.Model(&model.Comment{}).Where("remote_id=? AND content LIKE ?", n["id"], "%confidential edit%").Count(&leaked).Error; err != nil || leaked != 0 {
		t.Errorf("private edit published as a comment: %d %v", leaked, err)
	}
	n = r.note("bob", "external-only", "public", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	send("Create", n)
	checks.taken()
	n["to"] = []string{r.actor("carol")}
	delete(n, "cc")
	send("Create", n)
	delete(n, "to")
	n["content"] = "external secret"
	send("Update", n)
	if len(checks.taken()) != 0 {
		t.Error("private edit sent for review")
	}
	if err := s.db.Model(&model.Comment{}).Where("remote_id=? AND content LIKE ?", n["id"], "%external secret%").Count(&leaked).Error; err != nil || leaked != 0 {
		t.Errorf("external edit published %d %v", leaked, err)
	}
	follow := model.FollowedSource{AccountID: s.reader.ID, Target: bob, Kind: model.FollowKindFediverse, State: model.FollowStatePending, FollowActivityID: actorID(s.reader.ID) + "#current"}
	if err := s.db.Create(&follow).Error; err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []map[string]any{
		{"type": "Follow", "actor": actorID(s.reader.ID), "object": bob},
		{"type": "Like", "actor": actorID(s.reader.ID), "object": bob, "id": follow.FollowActivityID},
	} {
		send("Accept", invalid)
		if err := s.db.Take(&follow).Error; err != nil || follow.State != model.FollowStatePending {
			t.Fatalf("invalid Accept activated follow: %s %v", follow.State, err)
		}
	}
	send("Reject", follow.FollowActivityID)
	send("Accept", follow.FollowActivityID)
	if err := s.db.Take(&follow).Error; err != nil || follow.State != model.FollowStateRefused {
		t.Errorf("stale accept: %s %v", follow.State, err)
	}
	request := func(id string) {
		s.inbox(t, r, "bob", map[string]any{"actor": bob, "id": bob + id, "type": "Follow", "object": actorID(s.reader.ID)})
	}
	request("/first")
	send("Undo", bob+"/first")
	request("/second")
	request("/first")
	send("Undo", bob+"/second")
	var count int64
	if err := s.db.Model(&model.FediverseFollower{}).Where("actor_id=?", bob).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("resurrected follow %d %v", count, err)
	}
}

func requireRejectedWrite(t *testing.T, err error, constraint string) {
	t.Helper()
	var failure *pgconn.PgError
	if !errors.As(err, &failure) || failure.Code != "23514" || failure.ConstraintName != constraint {
		t.Fatalf("expected check violation from %s, got %v", constraint, err)
	}
}

func TestPostgresPrivateGrantRollback(t *testing.T) {
	s, r := newGroupMessageSite(t)
	if err := s.db.Exec("ALTER TABLE remote_post_recipients ADD CONSTRAINT reject_grant CHECK (false) NOT VALID").Error; err != nil {
		t.Fatal(err)
	}
	n := r.note("bob", "rollback", "rollback message", false)
	n["to"] = []string{actorID(s.reader.ID)}
	deliver := func() error {
		return storePrivateNote(t.Context(), map[string]any{"object": n}, &model.RemoteActor{ID: r.actor("bob")})
	}
	requireRejectedWrite(t, deliver(), "reject_grant")
	for _, table := range []any{&model.RemotePost{}, &model.RemotePostRecipient{}} {
		var count int64
		if err := s.db.Model(table).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("rollback left %d rows in %T: %v", count, table, err)
		}
	}
	if err := s.db.Exec("ALTER TABLE remote_post_recipients DROP CONSTRAINT reject_grant").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := deliver(); err != nil {
			t.Fatal(err)
		}
		var posts []model.RemotePost
		if err := s.db.Where("object_id=?", n["id"]).Find(&posts).Error; err != nil || len(posts) != 1 || posts[0].Content != "rollback message" {
			t.Fatalf("recovered posts %+v: %v", posts, err)
		}
		var grants []model.RemotePostRecipient
		if err := s.db.Find(&grants).Error; err != nil || len(grants) != 1 || grants[0].PostID != posts[0].ID || grants[0].AccountID != s.reader.ID || grants[0].HeldAsSpam {
			t.Fatalf("recovered grants %+v: %v", grants, err)
		}
		for session, want := range map[string]int{"reader-session": 200, "author-session": 404} {
			code, page, _ := s.page(t, "GET", "/following/posts/"+posts[0].ID, session, nil)
			if code != want || strings.Contains(page, "rollback message") != (want == 200) {
				t.Errorf("%s after recovery: status %d, want %d and matching visibility", session, code, want)
			}
		}
	}
}

// A Reject committed while the message was being prepared must win over
// the initial follower list, including when spam checking is disabled.
func TestPostgresFirstGrantAfterReject(t *testing.T) {
	s, r := newGroupMessageSite(t)
	source := followBob(t, s, r)
	other := otherTestConnection(t, s.db)
	changed := false
	if err := s.db.Callback().Query().Before("gorm:query").Register("reject_before_grant", func(tx *gorm.DB) {
		// Match the object read independently of its column projection.
		if _, reading := tx.Statement.Dest.(*model.RemotePost); changed || !reading || tx.Statement.Table != "remote_posts" {
			return
		}
		changed = true
		if result := other.Model(&source).Update("state", model.FollowStateRefused); result.Error != nil || result.RowsAffected != 1 {
			t.Errorf("reject: %v", result.Error)
		}
	}); err != nil {
		t.Fatal(err)
	}
	n := r.note("bob", "first-grant", "followers", false)
	n["to"] = []string{r.actor("bob") + "/followers"}
	s.inbox(t, r, "bob", map[string]any{"type": "Create", "actor": r.actor("bob"), "id": r.actor("bob") + "#first", "object": n})
	var count int64
	if err := s.db.Model(&model.RemotePost{}).Where("object_id=?", n["id"]).Count(&count).Error; err != nil || count != 0 || !changed {
		t.Errorf("reject committed=%v, granted posts=%d: %v", changed, count, err)
	}
	if err := s.db.Take(&source, "id=?", source.ID).Error; err != nil || source.State != model.FollowStateRefused {
		t.Errorf("reject not stored: %s %v", source.State, err)
	}
	if err := s.db.Model(&model.RemotePostRecipient{}).Where("account_id=?", s.reader.ID).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("grants %d %v", count, err)
	}
}

func TestPostgresInvalidFederatedObjectIDs(t *testing.T) {
	site := newFediverseTestSite(t)
	// The shared fixture calls handlers directly. Production checks the
	// federation switch before resolving an article or comment ID.
	site.app = newTestRouter()
	site.app.Get("/ap/articles/:id", requireActivityPub, fediverseArticle)
	site.app.Get("/ap/comments/:id", requireActivityPub, fediverseComment)
	for _, path := range []string{"/ap/articles/not-a-uuid", "/ap/comments/not-a-uuid"} {
		if status, _, _ := site.get(t, path, activitypub.ContentType); status != 404 {
			t.Errorf("%s: %d", path, status)
		}
	}
	switchActivityPub(t, false)
	if status, _, _ := site.get(t, "/ap/articles/"+site.post.ID, activitypub.ContentType); status != 503 {
		t.Errorf("disabled: %d", status)
	}
}

func TestInboxTransportOrigin(t *testing.T) {
	if trustedInboxes(&model.RemoteActor{ID: "https://example.org/user", Inbox: "http://example.org/inbox"}) {
		t.Error("downgrade")
	}
}

func TestPostgresObjectHistoryBoundaries(t *testing.T) {
	s, r := newGroupMessageSite(t)
	if a, _, err := localObjectFor(articleObjectID(s.post.ID) + "/g99"); err != nil || a != nil {
		t.Errorf("future article: %v %v", a != nil, err)
	}
	if _, err := publicFederatedArticle("bad"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("bad id: %v", err)
	}
	p := model.RemotePost{AuthorID: r.actor("bob"), Addressees: r.actor("carol")}
	got, err := privateReplyRecipientsOf(&model.Comment{Private: true}, &p)
	if err != nil || len(got) > 0 {
		t.Errorf("reconstructed recipients: %v %v", got, err)
	}
	if got := mentionNames([]fediverseMention{{name: "alice", handle: "@alice@example.org"}}, ","); got != "@alice@example.org" {
		t.Errorf("ambiguous: %s", got)
	}
}

func TestPostgresMovedPrivateInbox(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	if code, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", map[string][]string{"recipient": {bob}, "content": {"message"}}); code != 303 {
		t.Fatal(code)
	}
	if err := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Update("inbox", bob+"/moved").Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var row model.FediverseDelivery
	if err := s.db.Take(&row, "activity='Create Note'").Error; err != nil || !row.Failed || row.LastError == "" {
		t.Errorf("no retryable record %v %+v", err, row)
	}
	if row.Inbox != bob+"/moved" || len(r.received("Create")) != 0 {
		t.Errorf("unsafe retry target %s", row.Inbox)
	}
	if err := s.db.Model(&row).Updates(map[string]any{"failed": false, "next_attempt_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if len(r.received("Create")) != 1 || len(r.destinations) != 1 || r.destinations[0] != r.host()+"/users/bob/moved" {
		t.Error("retry did not reach the moved inbox")
	}
	if err := removeRemoteActor(bob); err != nil {
		t.Fatal(err)
	}
	delete(r.keys, "bob")
	var msg model.Comment
	if err := s.db.Take(&msg, "private").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "POST", "/replies/"+msg.ID+"/delete", "reader-session", nil); code != 303 {
		t.Errorf("delete %d", code)
	}
	var count int64
	if err := s.db.Model(&msg).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("undeletable %d %v", count, err)
	}
}

func TestPostgresFollowReplacementAndWithdrawalQuota(t *testing.T) {
	s, r := newGroupMessageSite(t)
	candidate := &followCandidate{Kind: model.FollowKindFediverse, Target: r.actor("bob"), Name: "Bob"}
	if _, err := remoteActor(t.Context(), candidate.Target, true); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := followResolvedCandidate(&s.reader, candidate); err != nil {
			t.Fatal(err)
		}
	}
	var source model.FollowedSource
	if err := s.db.Take(&source).Error; err != nil {
		t.Fatal(err)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Where("activity='Follow'").Find(&rows).Error; err != nil || len(rows) != 1 || !strings.Contains(rows[0].Payload, source.FollowActivityID) {
		t.Errorf("%d queued follows %v", len(rows), err)
	}
	if err := unfollowSource(&source, nil); err != nil {
		t.Fatal(err)
	}
	if err := checkOutgoingQuotaFor(s.db, &s.reader, time.Now(), outgoingPerHour); !errors.Is(err, errOutgoingLimit) {
		t.Error("unfollow refunded quota", err)
	}
}

func TestPostgresConversationDraftAfterRevocation(t *testing.T) {
	s, r := newGroupMessageSite(t)
	p := receivePrivate(t, s, model.RemotePost{AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/message", Content: "prior message"}, &s.reader)
	path := "/following/private/c/p-" + p.ID
	if err := withdrawRemotePost(&p); err != nil {
		t.Fatal(err)
	}
	status, body, _ := s.page(t, "POST", path+"/reply", "reader-session", map[string][]string{"submission": {uuid.NewString()}, "answer": {p.ID}, "content": {"keep my draft"}})
	if status != 200 || !strings.Contains(body, "keep my draft") || !strings.Contains(body, "readonly") || strings.Contains(body, "prior message") {
		t.Error("lost draft", status)
	}
}

func TestPostgresFeedAvatarAndChildReplyLink(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	feed := "https://blog.example/secret-address/rss"
	if err := s.db.Create(&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFeed, Target: feed, Name: "Test blog", State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	if status, body, _ := s.page(t, "GET", "/following/sources?group=all", "reader-session", nil); status != 200 || strings.Contains(body, "seed=https%3A%2F%2Fblog.example%2Fsecret-address") {
		t.Error("avatar disclosed subscription", status)
	}
	root := model.RemotePost{ObjectID: "https://blog.example/root", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	child := model.RemotePost{ThreadRootID: &root.ID, ObjectID: "https://blog.example/child", PublishedAt: time.Now()}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(child.ID, feed, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if status, body, _ := s.page(t, "GET", "/following", "reader-session", nil); status != 200 || !strings.Contains(body, "/following/posts/"+child.ID+"?reply_post="+child.ID+"#reply-form") {
		t.Error("link unavailable", status)
	}
}

func TestPostgresReplyLosesAccessBeforeCommit(t *testing.T) {
	s, r := newGroupMessageSite(t)
	p := receivePrivate(t, s, model.RemotePost{AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/message", Content: "prior message"}, &s.reader)
	revoked := false
	if err := s.db.Callback().Create().Before("gorm:create").Register("withdraw_at_submission", func(tx *gorm.DB) {
		if tx.Statement.Table != "form_submissions" || revoked {
			return
		}
		revoked = true
		if result := tx.Session(&gorm.Session{NewDB: true}).Where("post_id=?", p.ID).Delete(&model.RemotePostRecipient{}); result.Error != nil || result.RowsAffected != 1 {
			t.Errorf("revoke %v", result.Error)
		}
	}); err != nil {
		t.Fatal(err)
	}
	status, body, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/reply", "reader-session", map[string][]string{"submission": {uuid.NewString()}, "content": {"unsent reply"}})
	var count int64
	if err := s.db.Model(&model.Comment{}).Where("remote_post_id=?", p.ID).Count(&count).Error; err != nil || count != 0 || !revoked || status != 200 || !strings.Contains(body, "unsent reply") {
		t.Errorf("%v count=%d revoked=%v status=%d", err, count, revoked, status)
	}
}

type recheckReadLog struct {
	logger.Interface
	rows []int64
}

func (l *recheckReadLog) Trace(_ context.Context, _ time.Time, statement func() (string, int64), _ error) {
	sql, count := statement()
	if strings.Contains(sql, "thread_fetched_at") && strings.Contains(sql, "UNION ALL") {
		l.rows = append(l.rows, count)
	}
}

func TestPostgresThreadChecksRotate(t *testing.T) {
	s, r := newGroupMessageSite(t)
	root := model.RemotePost{ObjectID: r.actor("bob") + "/story", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	c := threadCrawl{root: &root, ctx: t.Context(), seen: map[string]bool{}, fetched: maxThreadReplies}
	c.items(activitypub.Object{"items": []any{r.actor("bob") + "/unseen"}}, root.ObjectID)
	if len(c.seen) != 0 {
		t.Error("unfetched item counted")
	}
	var last string
	for i := 0; i <= maxThreadRechecks; i++ {
		n := r.note("bob", uuid.NewString(), "public", true)
		last = n["id"].(string)
		p := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: r.actor("bob"), ObjectID: last, ThreadRootID: &root.ID, PublishedAt: time.Now(), UpdatedAt: time.Now().Add(time.Duration(i-100) * time.Minute)}
		if err := s.db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
	}
	r.forget(last)
	// A comment alone shares the same budget, including the oldest slot.
	listed := r.note("bob", "kept-comment", "still public", true)
	keptID := listed["id"].(string)
	missingID := r.server.URL + "/notes/no-longer-listed"
	kept := model.Comment{RemotePostID: &root.ID, RemoteAuthorURL: r.actor("bob"), RemoteID: &keptID, CreatedAt: time.Now().Add(-3 * time.Hour)}
	missing := model.Comment{RemotePostID: &root.ID, RemoteAuthorURL: r.actor("bob"), RemoteID: &missingID, CreatedAt: time.Now()}
	for _, reply := range []*model.Comment{&kept, &missing} {
		if err := s.db.Create(reply).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A full page of cross-origin IDs must advance the cursor without
	// consuming any of the network budget.
	for range maxThreadRechecks {
		id := r.actor("bob") + "/" + uuid.NewString()
		skipped := model.Comment{RemotePostID: &root.ID, RemoteAuthorURL: "https://other.example/actor", RemoteID: &id, CreatedAt: time.Now().Add(-4 * time.Hour)}
		if err := s.db.Create(&skipped).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Explicit deletions beyond the fetch budget must still take effect.
	gone := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/withdrawn", ThreadRootID: &root.ID, PublishedAt: time.Now()}
	if err := s.db.Create(&gone).Error; err != nil {
		t.Fatal(err)
	}
	c.withdrawn = map[string]string{gone.ObjectID: gone.AuthorID}
	readLog := &recheckReadLog{Interface: s.db.Logger}
	previous := solitudes.System.DB
	solitudes.System.DB = s.db.Session(&gorm.Session{Logger: readLog})
	defer func() { solitudes.System.DB = previous }()
	c.recheckMissing()
	var total int64
	for _, n := range readLog.rows {
		total += n
		if n > maxThreadRechecks {
			t.Errorf("loaded %d history rows", n)
		}
	}
	if total != 1+2*maxThreadRechecks {
		t.Fatalf("unexpected history pages: %v", readLog.rows)
	}
	if err := s.db.Take(&model.RemotePost{}, "id=?", gone.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal("withdrawal", err)
	}

	var checked int64
	if err := s.db.Model(&model.RemotePost{}).Where("thread_root_id=? AND thread_fetched_at IS NOT NULL", root.ID).Count(&checked).Error; err != nil || checked != maxThreadRechecks-1 {
		t.Fatalf("first pass checked %d posts: %v", checked, err)
	}
	if err := s.db.Take(&kept, "id=?", kept.ID).Error; err != nil || kept.ThreadFetchedAt == nil {
		t.Fatalf("oldest comment: %v %v", kept.ThreadFetchedAt, err)
	}
	if err := s.db.Take(&missing, "id=?", missing.ID).Error; err != nil || missing.ThreadFetchedAt != nil {
		t.Fatalf("comment past budget: %v %v", missing.ThreadFetchedAt, err)
	}
	c.recheckMissing()
	if err := s.db.Take(&missing, "id=?", missing.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("missing comment did not rotate: %v", err)
	}
	var left int64
	if err := s.db.Model(&model.RemotePost{}).Where("thread_root_id=?", root.ID).Count(&left).Error; err != nil || left != maxThreadRechecks || c.localErr != nil {
		t.Errorf("kept %d %v %v", left, err, c.localErr)
	}
}

func TestPostgresWithdrawnReactionDelivery(t *testing.T) {
	s, r := newGroupMessageSite(t)
	p := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/post", Content: "original", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Like", "Announce"} {
		reaction := model.RemoteReaction{Kind: strings.ToLower(kind), AccountID: s.reader.ID, PostID: p.ID, ActivityID: newActivityID(s.reader.ID)}
		if err := s.db.Create(&reaction).Error; err != nil {
			t.Fatal(err)
		}
		if err := enqueueDelivery(s.reader.ID, []string{r.server.URL + "/inbox"}, reactionActivity(&reaction, &p)); err != nil {
			t.Fatal(err)
		}
	}
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatal(err, len(rows))
	}
	if err := withdrawRemotePost(&p); err != nil {
		t.Fatal(err)
	}
	// Even without replies, the member's reactions still refer to this post.
	var marker model.RemotePost
	if err := s.db.Take(&marker, "id=?", p.ID).Error; err != nil || marker.DeletedAt == nil || marker.Content != "" {
		t.Fatalf("reaction target after withdrawal: %+v, %v", marker, err)
	}
	var reactions int64
	if err := s.db.Model(&model.RemoteReaction{}).Where("post_id=?", p.ID).Count(&reactions).Error; err != nil || reactions != 2 {
		t.Fatalf("reactions after withdrawal: %d, %v", reactions, err)
	}
	for i := range rows {
		if allowed, err := newPassChecks().maySend(&rows[i]); err != nil || allowed {
			t.Errorf("stale delivery %s %v", rows[i].Activity, err)
		}
	}
	var count int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("kept %d %v", count, err)
	}
}

func TestPostgresReactionAudienceAndRevocation(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	send := func(id, kind string, obj any, audience string) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"actor": bob, "id": bob + "/" + id, "type": kind, "object": obj, "to": []string{audience}})
	}
	target := articleObjectIDOf(&s.post)
	pub := activitypub.PublicAudience
	send("private", "Announce", target, bob+"/followers")
	send("restricted", "Like", target, bob+"/followers")
	s.pages.Get("/:slug", article)
	if code, body, _ := s.page(t, "GET", "/"+s.post.Slug, "", nil); code != 200 || strings.Contains(body, "Bob Remote") {
		t.Errorf("anonymous reaction exposed (status %d)", code)
	}
	for _, kind := range []string{"Announce", "Like"} {
		send("undo"+kind, "Undo", bob+"/"+kind, pub)
		send(kind, kind, target, pub)
	}
	s.inbox(t, r, "bob", map[string]any{"actor": bob, "id": bob + "/like-without-audience", "type": "Like", "object": target})
	if list, err := loadArticleWebmentions(s.db, s.post.ID); err != nil || list.Count() != 1 || len(list.Likes) != 1 || list.Likes[0].Source != bob+"/like-without-audience" {
		t.Fatalf("Like without recipients %v %v", list, err)
	}
	send("undo-like-without-audience", "Undo", bob+"/like-without-audience", pub)
	send("visible", "Announce", target, pub)
	if list, err := loadArticleWebmentions(s.db, s.post.ID); err != nil || list.Count() != 1 || len(list.Reposts) != 1 || list.Reposts[0].Source != bob+"/visible" {
		t.Errorf("public reactions %+v %v", list, err)
	}
	followBob(t, s, r)
	p := model.RemotePost{AuthorID: r.actor("carol"), ObjectID: r.actor("carol") + "/post", Kind: model.FollowKindFediverse, PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	send("early", "Undo", bob+"/late", pub)
	send("late", "Announce", p.ObjectID, pub)
	send("first", "Announce", p.ObjectID, pub)
	send("second", "Announce", p.ObjectID, pub)
	send("withdraw", "Undo", bob+"/first", pub)
	var ids []string
	if err := s.db.Model(&model.RemotePostOrigin{}).Where("post_id=?", p.ID).Pluck("announce_id", &ids).Error; err != nil || len(ids) != 1 || ids[0] != bob+"/second" {
		t.Errorf("remaining boosts %v %v", ids, err)
	}
}
func TestPostgresReplyRequiresCurrentAuthor(t *testing.T) {
	for _, key := range []string{"role", "disabled_at"} {
		t.Run(key, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			p := receivePrivate(t, s, model.RemotePost{AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/message", Content: "prior message"}, &s.reader)
			changed := false
			if err := s.db.Callback().Create().Before("gorm:create").Register("revoke_author_at_submission", func(tx *gorm.DB) {
				if changed || tx.Statement.Table != "form_submissions" {
					return
				}
				changed = true
				var value any = model.RoleUser
				if key == "disabled_at" {
					value = time.Now()
				}
				if res := tx.Session(&gorm.Session{NewDB: true}).Model(&model.Account{}).Where("id=?", s.reader.ID).Update(key, value); res.Error != nil || res.RowsAffected != 1 {
					t.Error(res.Error)
				}
			}); err != nil {
				t.Fatal(err)
			}
			status, body, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/reply", "reader-session", map[string][]string{"submission": {uuid.NewString()}, "content": {"author draft"}})
			var n int64
			if err := s.db.Model(&model.Comment{}).Where("remote_post_id=?", p.ID).Count(&n).Error; err != nil || n != 0 || !changed || status != 200 || !strings.Contains(body, "author draft") {
				t.Errorf("comments %d changed %t status %d %v", n, changed, status, err)
			}
		})
	}
}
func TestPostgresIncomingFollowExtensions(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	id := bob + "/follow"
	s.inbox(t, r, "bob", map[string]any{"actor": bob, "id": id, "type": "Follow", "object": actorID(s.reader.ID), "extension": "\x00"})
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "activity='Accept Follow'").Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d.Payload, "extension") || d.ObjectID != id || d.Inbox != bob+"/inbox" {
		t.Fatal("unexpected Follow acknowledgement", d)
	}
	// A current failed Accept remains retryable, but an Undo cancels even
	// an administrator's pending retry. Another actor's copy must survive.
	s.pages.Post("/admin/fediverse/deliveries/{id}/retry", requireAdmin, retryDeliveries)
	retry := func(d model.FediverseDelivery) {
		t.Helper()
		if res := s.db.Model(&d).Updates(map[string]any{"failed": true, "attempts": 8}); res.Error != nil || res.RowsAffected != 1 {
			t.Fatal(res.Error, res.RowsAffected)
		}
		if code, _, _ := s.page(t, "POST", "/admin/fediverse/deliveries/"+d.ID+"/retry", "author-session", nil); code != 204 {
			t.Fatal(code)
		}
		if err := s.db.Take(&model.FediverseDelivery{}, "id=? AND NOT failed AND attempts=0 AND payload=?", d.ID, d.Payload).Error; err != nil {
			t.Fatal(err)
		}
	}
	retry(d)
	carol := r.actor("carol")
	s.inbox(t, r, "carol", map[string]any{"actor": carol, "id": id, "type": "Follow", "object": actorID(s.reader.ID)})
	var other model.FediverseDelivery
	if err := s.db.Take(&other, "activity='Accept Follow' AND object_id=? AND inbox=?", id, carol+"/inbox").Error; err != nil {
		t.Fatal(err)
	}
	retry(other)
	s.inbox(t, r, "bob", map[string]any{"actor": bob, "id": bob + "/undo", "type": "Undo", "object": id})
	var n int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("id=?", d.ID).Count(&n).Error; err != nil || n != 0 {
		t.Errorf("withdrawn Accept survived %d %v", n, err)
	}
	deliverDueActivities()
	got := r.received("Accept")
	if len(got) != 1 || got[0].Embedded("object").String("actor") != carol || got[0].Embedded("object").String("id") != id || got[0].Embedded("object").String("object") != actorID(s.reader.ID) {
		t.Fatal(got)
	}
	if err := s.db.Model(&model.FediverseDelivery{}).Where("activity='Accept Follow'").Count(&n).Error; err != nil || n != 0 {
		t.Fatal(err, n)
	}
}
func TestPostgresPrivateRetryNeedsSavedAudience(t *testing.T) {
	s, r := newGroupMessageSite(t)
	p := receivePrivate(t, s, model.RemotePost{AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/original", Content: "prior"}, &s.reader)
	if code, _, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/reply", "reader-session", map[string][]string{"content": {"private message"}}); code != 303 {
		t.Fatal(code)
	}
	if result := s.db.Model(&model.Comment{}).Where("private AND remote_post_id=?", p.ID).Update("private_to", ""); result.Error != nil || result.RowsAffected != 1 {
		t.Fatal(result.Error)
	}
	deliverDueActivities()
	if len(r.received("Create")) != 0 {
		t.Error("sent without audience snapshot")
	}
}

func TestPostgresDiscussionCommentWithdrawalRetry(t *testing.T) {
	s, r := newGroupMessageSite(t)
	r.noteFetches = &fetchTracker{}
	note := r.note("bob", "story", "root", true)
	root := model.RemotePost{ObjectID: note["id"].(string), AuthorID: r.actor("bob"), Content: "root", Kind: "fediverse", Visibility: "public", PublishedAt: time.Now(), ThreadFetchPending: true}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	add := func(name string, private bool) model.Comment {
		t.Helper()
		id := r.server.URL + "/notes/" + name
		cm := model.Comment{RemotePostID: &root.ID, RemoteAuthorURL: r.actor("bob"), RemoteID: &id, Private: private, Source: "activitypub", Content: name}
		if err := s.db.Create(&cm).Error; err != nil {
			t.Fatal(err)
		}
		return cm
	}
	private := add("private", true)
	retry := add("retry", false)
	// The first pass sees a listed 404. On retry the reply has also left the collection.
	r.mu.Lock()
	r.selfReplies[root.ObjectID] = []any{*retry.RemoteID}
	r.mu.Unlock()
	failures := 0
	if err := s.db.Callback().Delete().Before("gorm:delete").Register("fail_discussion_withdrawal", func(tx *gorm.DB) {
		if failures < 2 && tx.Statement.Table == "comments" {
			failures++
			tx.AddError(errors.New("database unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Callback().Delete().Remove("fail_discussion_withdrawal") })
	state := func(pending bool) model.RemotePost {
		t.Helper()
		var saved model.RemotePost
		if err := s.db.Take(&saved, "id=?", root.ID).Error; err != nil || saved.ThreadFetchPending != pending || (saved.ThreadFetchLocalFailureSince != nil) != pending || (saved.ThreadFetchedAt == nil) != pending {
			t.Fatalf("discussion pending=%v: %+v %v", pending, saved, err)
		}
		return saved
	}
	fetchPendingThreads()
	if failures != 1 {
		t.Fatal("deletion failure was not exercised")
	}
	deferred := state(true)
	requests := r.noteFetches.started()
	fetchPendingThreads()
	if saved := state(true); !saved.UpdatedAt.Equal(deferred.UpdatedAt) || requests != r.noteFetches.started() {
		t.Fatal("retried before the local delay elapsed")
	}
	if blocked, err := remoteCreateConflict(s.db, retry.RemoteAuthorURL, *retry.RemoteID, false); err != nil || !blocked {
		t.Fatalf("missing replay barrier: %v %v", blocked, err)
	}
	if err := s.db.Take(&model.Comment{}, "id=?", retry.ID).Error; err != nil {
		t.Fatal(err)
	}
	r.forget(*retry.RemoteID)
	advance := func(age time.Duration) {
		t.Helper()
		result := s.db.Model(&root).UpdateColumn("updated_at", time.Now().Add(-age))
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("setting retry age: %d %v", result.RowsAffected, result.Error)
		}
		fetchPendingThreads()
	}
	advance(4 * time.Minute)
	if failures != 1 || requests != r.noteFetches.started() {
		t.Fatal("retried before five minutes")
	}
	advance(5 * time.Minute)
	second := state(true)
	if failures != 2 || !second.ThreadFetchLocalFailureSince.Equal(*deferred.ThreadFetchLocalFailureSince) || !second.UpdatedAt.After(deferred.UpdatedAt) {
		t.Fatalf("second failure reset grace or failed to defer: %+v", second)
	}
	for _, cm := range []model.Comment{retry, private} {
		var saved model.Comment
		if err := s.db.Take(&saved, "id=?", cm.ID).Error; err != nil || saved.Content != cm.Content || saved.Private != cm.Private {
			t.Fatalf("comment changed on failed retry: %+v %v", saved, err)
		}
	}
	requests = r.noteFetches.started()
	fetchPendingThreads()
	if requests != r.noteFetches.started() {
		t.Fatal("second failure retried immediately")
	}
	advance(6 * time.Minute)
	state(false)
	if err := s.db.Take(&model.Comment{}, "id=?", retry.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("withdrawal retry left comment: %v", err)
	}
	if blocked, err := remoteCreateConflict(s.db, retry.RemoteAuthorURL, *retry.RemoteID, false); err != nil || !blocked {
		t.Fatalf("retry lost replay barrier: %v %v", blocked, err)
	}
	completed := r.noteFetches.started()
	fetchPendingThreads()
	if completed <= requests || completed != r.noteFetches.started() {
		t.Fatalf("fetch count before/after retry and idle pass: %d/%d/%d", requests, completed, r.noteFetches.started())
	}
	if err := s.db.Take(&model.Comment{}, "id=?", private.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresModeratedPostWithdrawsReactions(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	p := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: bob + "/post", Content: "original", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "discussion"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: carol, Inbox: carol + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	path := "/following/posts/" + p.ID + "/react"
	for _, kind := range []string{"like", "announce"} {
		if status, _, location := s.page(t, "POST", path, "reader-session", url.Values{"kind": {kind}}); status != 303 {
			t.Fatal(status, location)
		}
	}
	deliverDueActivities()
	ids := map[string]string{}
	for kind, want := range map[string]int{"Like": 1, "Announce": 2} {
		got := r.received(kind)
		if len(got) != want || got[0].String("id") == "" {
			t.Fatalf("%s %v %v", kind, got, r.destinations)
		}
		ids[kind] = got[0].String("id")
	}
	for range 2 {
		if err := deleteRemotePostByID(p.ID, func(*model.RemotePost) moderationRecord { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	// After moderation only the reply keeps the empty original in place.
	var marker model.RemotePost
	if err := s.db.Take(&marker, "id=?", p.ID).Error; err != nil || marker.DeletedAt == nil || marker.Content != "" {
		t.Fatalf("reply target after moderation: %+v, %v", marker, err)
	}
	if code, _, _ := s.page(t, "POST", path, "reader-session", url.Values{"kind": {"like"}, "undo": {"1"}}); code != 400 {
		t.Error(code)
	}
	deliverDueActivities()
	var left int64
	if err := s.db.Model(&model.RemoteReaction{}).Where("post_id=?", p.ID).Count(&left).Error; err != nil || left != 0 {
		t.Error(left, err)
	}
	seen := map[string]int{}
	for _, undo := range r.received("Undo") {
		original := undo.Embedded("object")
		if original.String("id") != ids[original.Type()] || original.String("object") != p.ObjectID || undo.String("actor") != actorID(s.reader.ID) {
			t.Errorf("wrong Undo %v", undo)
		}
		seen[original.Type()]++
	}
	if seen["Like"] != 1 || seen["Announce"] != 2 || len(r.destinations) != 6 || strings.Count(strings.Join(r.destinations[3:], " "), "/users/bob/inbox") != 2 {
		t.Errorf("undo %v %v", seen, r.destinations)
	}
}

func TestPostgresInterruptedHistoryRotation(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, req.URL.Path)
		if req.URL.Path == "/interrupted" && len(seen) == 3 {
			cancel()
		}
		w.WriteHeader(503)
	}))
	defer server.Close()
	root := model.RemotePost{ObjectID: server.URL + "/root", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	// Both halves of the history query must save progress on cancellation.
	before := time.Now().Add(-5 * time.Hour)
	for i, name := range []string{"first", "comment", "interrupted", "last"} {
		at := before.Add(time.Duration(i) * time.Hour)
		if name == "comment" {
			id := server.URL + "/comment"
			c := model.Comment{RemotePostID: &root.ID, RemoteID: &id, RemoteAuthorURL: server.URL + "/author", Source: "activitypub", Content: "remote answer", CreatedAt: at}
			if err := s.db.Create(&c).Error; err != nil {
				t.Fatal(err)
			}
			continue
		}
		p := model.RemotePost{AuthorID: server.URL + "/author", ObjectID: server.URL + "/" + name, ThreadRootID: &root.ID, UpdatedAt: at, PublishedAt: time.Now()}
		if err := s.db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
	}
	first := threadCrawl{root: &root, ctx: ctx}
	first.recheckMissing()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("the first pass was not interrupted")
	}
	var posts []string
	if err := s.db.Model(&model.RemotePost{}).Where("thread_root_id=? AND thread_fetched_at IS NOT NULL", root.ID).Pluck("object_id", &posts).Error; err != nil || !slices.Equal(posts, []string{server.URL + "/first"}) {
		t.Fatal(posts, err)
	}
	if err := s.db.Take(&model.Comment{}, "remote_id=? AND thread_fetched_at IS NOT NULL", server.URL+"/comment").Error; err != nil {
		t.Fatal(err)
	}
	next := threadCrawl{root: &root, ctx: t.Context()}
	next.recheckMissing()
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"/first", "/comment", "/interrupted", "/interrupted", "/last", "/first", "/comment"}) {
		t.Error(seen)
	}
}

func TestPostgresBlockedPostUndo(t *testing.T) {
	for _, kind := range []string{"actor", "domain"} {
		t.Run(kind, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			carol := strings.Replace(r.actor("carol"), "127.0.0.1", "localhost", 1)
			p := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: bob + "/post", PublishedAt: time.Now()}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: carol, Inbox: carol + "/inbox"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Create(&model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "discussion"}).Error; err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"like", "announce"} {
				if code, _, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/react", "reader-session", url.Values{"kind": {action}}); code != 303 {
					t.Fatal(code)
				}
			}
			deliverDueActivities()
			sent := r.received("Announce")
			if len(sent) != 2 || len(r.received("Like")) != 1 {
				t.Fatal(r.destinations)
			}
			b := model.FediverseBlock{Kind: kind, Target: bob}
			if kind == "domain" {
				b.Target = "127.0.0.1"
			}
			if err := s.db.Create(&b).Error; err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := applyFediverseBlock(&b); err != nil {
					t.Fatal(err)
				}
			}
			deliverDueActivities()
			undos := r.received("Undo")
			if len(undos) != 1 || undos[0].Embedded("object").String("id") != sent[0].String("id") || len(r.destinations) != 4 || r.destinations[3] != strings.TrimPrefix(carol, "http://")+"/inbox" {
				t.Errorf("withdrawals %v %v", undos, r.destinations)
			}
			var count int64
			if err := s.db.Model(&model.RemoteReaction{}).Where("post_id=?", p.ID).Count(&count).Error; err != nil || count != 0 {
				t.Error(count, err)
			}
		})
	}
}
