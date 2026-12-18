//go:build postgres_test

package router

import (
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresSharedObjectEdit(t *testing.T) {
	for _, mode := range []string{"rollback", "deleted", "interleaved"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			n := r.note("bob", "shared", "original", true)
			n["inReplyTo"] = articleObjectIDOf(&s.post)
			send := func(kind string) {
				s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "type": kind, "actor": bob, "object": n})
			}
			send("Create")
			var c model.Comment
			if err := s.db.Take(&c, "remote_id=?", n["id"]).Error; err != nil {
				t.Fatal(err)
			}
			p := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: *c.RemoteID, PublishedAt: time.Now(), Content: "original"}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			sender, err := remoteActorFromCache(bob)
			if err != nil {
				t.Fatal(err)
			}
			n["content"] = "outer"
			want := "outer"
			if mode == "rollback" {
				failure := errors.New("post update failed")
				if err := s.db.Callback().Update().Before("gorm:update").Register("fail_post_edit", func(tx *gorm.DB) {
					if tx.Statement.Table == "remote_posts" {
						tx.AddError(failure)
					}
				}); err != nil {
					t.Fatal(err)
				}
				if err := applyRemotePostEdit(n, sender); !errors.Is(err, failure) {
					t.Fatal(err)
				}
				want = "original"
			} else {
				old := remoteEditChecked
				defer func() { remoteEditChecked = old }()
				called := false
				remoteEditChecked = func(id string) {
					if id != c.ID {
						t.Fatal(id)
					}
					called = true
					remoteEditChecked = old
					if mode == "deleted" {
						if err := deleteCommentAndWithdraw(c, nil); err != nil {
							t.Fatal(err)
						}
					} else if err := applyRemotePostEdit(activitypub.Object{"id": p.ObjectID, "content": "inner"}, sender); err != nil {
						t.Fatal(err)
					}
				}
				send("Update")
				if !called {
					t.Fatal("edit check missing")
				}
			}
			var rows []model.Comment
			if err := s.db.Where("id=?", c.ID).Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if mode == "deleted" {
				if len(rows) != 0 {
					t.Fatal(rows)
				}
			} else if len(rows) != 1 || rows[0].Content != want {
				t.Errorf("comment %+v want %s", rows, want)
			}
			if err := s.db.Take(&p, "id=?", p.ID).Error; err != nil || !strings.Contains(p.Content, want) {
				t.Errorf("post %q %v", p.Content, err)
			}
		})
	}
}

func TestPostgresDeletedGroupRecipient(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	p := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/mail", Content: "Dinner", Addressees: carol}, &s.reader)
	other := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/other", Content: "other", Addressees: carol + "2 " + carol}, &s.reader)
	if err := s.db.Delete(&model.RemoteActor{}, "id=?", carol).Error; err != nil {
		t.Fatal(err)
	}
	if known, err := remoteActorHasDataHere(carol); err != nil || !known {
		t.Error(known, err)
	}
	if err := removeRemoteActor(carol); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{p.ID: "", other.ID: carol + "2"} {
		var row model.RemotePost
		if err := s.db.Take(&row, "id=?", id).Error; err != nil || row.Addressees != want {
			t.Error(row.Addressees, err)
		}
	}
	if known, err := remoteActorHasDataHere(carol); err != nil || known {
		t.Error(known, err)
	}
	if status, _, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/reply", "reader-session", url.Values{"content": {"Yes"}}); status != 303 {
		t.Error(status)
	}
	var sent model.Comment
	if err := s.db.Take(&sent, "remote_post_id=?", p.ID).Error; err != nil || !sent.Private || sent.PrivateTo != bob {
		t.Error(sent.PrivateTo, err)
	}
}

func TestPostgresConversationListWithdrawal(t *testing.T) {
	for _, mode := range []string{"held", "unnamed", "withdrawn", "sent"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			other := otherTestConnection(t, s.db)
			keep := receivePrivate(t, s, model.RemotePost{ObjectID: bob + "/keep", AuthorID: bob, Content: "keep this"}, &s.reader)
			var id string
			if mode == "sent" {
				id = sendPrivate(t, s, &s.reader, model.Comment{Content: "gone", DirectTo: r.actor("carol")}).ID
			} else {
				id = receivePrivate(t, s, model.RemotePost{ObjectID: bob + "/gone", AuthorID: bob, Content: "gone"}, &s.reader).ID
			}
			called := false
			if err := s.db.Callback().Query().Before("gorm:query").Register("withdraw_before_body", func(tx *gorm.DB) {
				if called {
					return
				}
				_, sent := tx.Statement.Dest.(*[]model.Comment)
				_, received := tx.Statement.Dest.(*[]model.RemotePost)
				if mode == "sent" && !sent || mode != "sent" && !received {
					return
				}
				called = true
				var err error
				switch mode {
				case "sent":
					err = other.Delete(&model.Comment{}, "id=?", id).Error
				case "withdrawn":
					err = other.Model(&model.RemotePost{}).Where("id=?", id).Update("deleted_at", time.Now()).Error
				default:
					err = other.Model(&model.RemotePostRecipient{}).Where("post_id=?", id).Update(map[string]string{"held": "held_as_spam", "unnamed": "mentioned"}[mode], mode == "held").Error
				}
				if err != nil {
					tx.AddError(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			code, page, _ := s.page(t, "GET", "/following/private", "reader-session", nil)
			if !called || code != 200 || strings.Contains(page, id) || !strings.Contains(page, keep.ID) || !strings.Contains(page, "keep this") {
				t.Errorf("callback %v list %d links %v", called, code, conversationLink.FindAllString(page, -1))
			}
		})
	}
}

type failedMessageView struct{}

func (failedMessageView) Render(io.Writer, string, interface{}, ...string) error {
	return errors.New("message render failed")
}
func TestPostgresReadAfterRender(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	pages := s.pages
	failing := newTestRouter(testHTTPOptions{Views: failedMessageView{}})
	failing.Use(trans, auth, csrfGuard)
	failing.Get("/following/posts/{id}", requireAccount, followedPostPage)
	failing.Get("/following/private/c/{key}", requireAccount, privateConversationPage)
	failWrite := false
	if err := s.db.Callback().Update().Before("gorm:update").Register("fail_read_receipt", func(tx *gorm.DB) {
		if failWrite && tx.Statement.Table == "remote_post_recipients" {
			tx.AddError(errors.New("read receipt failed"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/following/posts/", "/following/private/c/p-"} {
		if i == 1 {
			receivePrivate(t, s, model.RemotePost{ObjectID: bob + "/other", AuthorID: bob, Content: "other conversation"}, &s.reader)
		}
		p := receivePrivate(t, s, model.RemotePost{ObjectID: bob + path, AuthorID: bob, Content: "unread body"}, &s.reader)
		for _, phase := range []string{"render", "write", "success"} {
			s.pages = pages
			if phase == "render" {
				s.pages = failing
			}
			failWrite = phase == "write"
			code, body, _ := s.page(t, "GET", path+p.ID, "reader-session", nil)
			var x model.RemotePostRecipient
			if err := s.db.Take(&x, "post_id=?", p.ID).Error; err != nil {
				t.Fatal(err)
			}
			if phase == "success" {
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				badge := doc.Find(`[data-testid="following-private-unread"]`)
				if code != 200 || x.ReadAt == nil || !strings.Contains(body, "unread body") || badge.Length() != i || i == 1 && badge.Text() != "1" {
					t.Error(path, phase, code, x.ReadAt)
				}
			} else if code != 500 || x.ReadAt != nil {
				t.Error(path, phase, code, x.ReadAt)
			}
		}
	}
}

func TestPostgresSharedRevisionOrder(t *testing.T) {
	const first, middle, latest = "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z", "2026-01-03T00:00:00Z"
	for _, mode := range []string{"boost first", "comment first", "post ahead", "comment ahead", "attachment first", "moderated", "marker", "delete rollback", "private rollback"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			followBob(t, s, r)
			author := r.actor("carol")
			n := r.note("carol", "shared-reply", "early", true)
			n["updated"], n["inReplyTo"] = first, articleObjectIDOf(&s.post)
			id := n["id"].(string)
			send := func(kind string, obj any) {
				t.Helper()
				s.inbox(t, r, "carol", map[string]any{"id": author + "/" + uuid.NewString(), "actor": author, "type": kind, "object": obj})
			}
			boost := func() {
				t.Helper()
				s.inbox(t, r, "bob", map[string]any{"id": r.actor("bob") + "/" + uuid.NewString(), "actor": r.actor("bob"), "type": "Announce", "to": []string{activitypub.PublicAudience}, "object": id})
			}
			if mode != "boost first" {
				send("Create", n)
			}
			if mode == "comment first" || mode == "boost first" {
				n["content"], n["updated"] = "latest", latest
			}
			boost()
			n["content"], n["updated"] = "early", first
			if mode == "boost first" {
				send("Create", n)
			}
			var c model.Comment
			var p model.RemotePost
			if err := s.db.Take(&c, "remote_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Take(&p, "object_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			if mode == "comment first" && (p.RemoteUpdatedAt == nil || c.RemoteUpdatedAt == nil || !c.RemoteUpdatedAt.Equal(*p.RemoteUpdatedAt) || p.RemoteUpdatedAt.UTC().Format(time.RFC3339) != latest || c.Content != "latest" || p.Content != "latest") {
				t.Fatal("first boost did not commit the origin revision to both copies")
			}
			child := model.Comment{ReplyTo: &c.ID, ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "answer"}
			if err := s.db.Create(&child).Error; err != nil {
				t.Fatal(err)
			}
			check := func(want string) {
				t.Helper()
				var row model.Comment
				var a model.Article
				if err := s.db.Take(&row, "id=?", c.ID).Error; err != nil || row.Content != want || row.IsSpam || row.HeldWhileClosed {
					t.Errorf("comment %q want %q, %v", row.Content, want, err)
				}
				if err := s.db.Take(&a, "id=?", s.post.ID).Error; err != nil || a.CommentNum != 1 {
					t.Error(a.CommentNum, err)
				}
				if err := s.db.Take(&model.Comment{}, "id=? AND reply_to=?", child.ID, c.ID).Error; err != nil {
					t.Error(err)
				}
				var count int64
				// A verified withdrawal must keep its replay barrier even if local cleanup fails.
				wantBarriers := int64(0)
				if strings.HasSuffix(mode, "rollback") {
					wantBarriers = 1
					if err := s.db.Take(&model.RemoteObjectRevocation{}, "key=?", remoteObjectKey(author, id)).Error; err != nil {
						t.Error("missing object withdrawal", err)
					}
				}
				if err := s.db.Model(&model.RemoteObjectRevocation{}).Where("key IN ?", []string{remoteObjectKey(author, id), remoteObjectKey(author, "comment:"+id)}).Count(&count).Error; err != nil || count != wantBarriers {
					t.Error("unexpected withdrawal", count, err)
				}
			}
			edit := func(body string) { send("Update", map[string]any{"id": id, "updated": middle, "content": body}) }
			want := "latest"
			switch mode {
			case "post ahead", "comment ahead":
				var row any = &p
				if mode == "comment ahead" {
					row = &c
				}
				if err := s.db.Model(row).Updates(map[string]any{"remote_updated_at": latest, "content": "latest"}).Error; err != nil {
					t.Fatal(err)
				}
			case "attachment first":
				send("Update", map[string]any{"id": id, "updated": latest, "attachment": []any{map[string]any{"type": "Image", "url": r.server.URL + "/photo"}}})
				edit("middle")
				want = "middle"
			case "moderated", "marker":
				if mode == "marker" {
					if err := s.db.Create(&model.Comment{RemotePostID: &p.ID, Content: "keep marker"}).Error; err != nil {
						t.Fatal(err)
					}
				}
				var removal error
				if mode == "marker" {
					removal = batchOperations["remote-posts"]["delete"].run(&s.author, p.ID, func(string, string) moderationRecord { return nil })
				} else {
					removal = deleteRemotePostByID(p.ID, func(*model.RemotePost) moderationRecord { return nil })
				}
				if err := removal; err != nil {
					t.Fatal(err)
				}
				send("Update", n)
				check("early")
				edit("middle")
				check("middle")
				boost()
				send("Create", n)
				check("middle")
				var count int64
				if err := s.db.Model(&model.RemotePost{}).Where("object_id=? AND deleted_at IS NULL", id).Count(&count).Error; err != nil || count != 0 {
					t.Error(count, err)
				}
				send("Delete", id)
				if err := s.db.Take(&model.Comment{}, "id=?", c.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
					t.Error(err)
				}
				return
			case "delete rollback", "private rollback":
				sender, err := remoteActorFromCache(author)
				if err != nil {
					t.Fatal(err)
				}
				withdraw := func() error {
					if mode == "delete rollback" {
						return withdrawRemoteObject(id, sender)
					}
					return applyRemotePostEdit(activitypub.Object{"id": id, "to": []string{author}}, sender)
				}
				failure := errors.New("post withdrawal failed")
				fail := true
				if err := s.db.Callback().Delete().Before("gorm:delete").Register("fail_post_withdrawal", func(tx *gorm.DB) {
					if fail && tx.Statement.Table == "remote_posts" {
						tx.AddError(failure)
					}
				}); err != nil {
					t.Fatal(err)
				}
				if err := withdraw(); !errors.Is(err, failure) {
					t.Fatal(err)
				}
				check("early")
				if err := s.db.Where("post_id=?", p.ID).Delete(&model.RemotePostOrigin{}).Error; err != nil {
					t.Fatal(err)
				}
				boost()
				var grants int64
				if err := s.db.Model(&model.RemotePostOrigin{}).Where("post_id=?", p.ID).Count(&grants).Error; err != nil || grants != 0 {
					t.Error("late boost restored reading access", grants, err)
				}
				if _, err := remotePostFor(s.db, &s.reader, p.ID); err == nil {
					t.Error("withdrawn post visible to new audience")
				}
				fail = false
				if err := withdraw(); err != nil {
					t.Fatal(err)
				}
				send("Create", n)
				boost()
				for _, row := range []any{&p, &c} {
					if err := s.db.Take(row).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
						t.Errorf("withdrawn %T %v", row, err)
					}
				}
				return
			}
			if mode != "attachment first" {
				edit("")
				edit("stale")
			}
			send("Create", n)
			if mode == "post ahead" {
				check("early")
			} else {
				check(want)
			}
			if mode == "comment ahead" {
				want = "early"
			}
			if err := s.db.Take(&p, "id=? AND deleted_at IS NULL", p.ID).Error; err != nil || p.Content != want || mode == "attachment first" && !strings.Contains(p.Attachments, "/photo") {
				t.Error("post", p.Content, p.Attachments, err)
			}
		})
	}
}

func TestPostgresPrivateBatchAfterDeletion(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	n := r.note("bob", "batches", "agenda", false)
	send := func(account, guest string) {
		n["to"] = []string{actorID(account), guest}
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "type": "Create", "actor": bob, "object": n})
	}
	send(s.reader.ID, carol)
	if err := removeRemoteActor(carol); err != nil {
		t.Fatal(err)
	}
	for _, guest := range []string{carol + "-other", carol, carol} {
		send(s.author.ID, guest)
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Addressees != "" {
			t.Fatal(p.Addressees, err)
		}
		want := 404
		if guest == carol {
			want = 200
		}
		if code, body, _ := s.page(t, "GET", "/following/private/c/p-"+p.ID, "author-session", nil); code != want || strings.Contains(body, "agenda") != (want == 200) {
			t.Errorf("batch %s: %d", guest, code)
		}
	}
}

func TestPostgresSharedDiscussionBranch(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	root := model.RemotePost{ObjectID: bob + "/root", Kind: "fediverse", AuthorID: bob, Content: "root", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(root.ID, bob, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	local := model.Comment{AccountID: &s.reader.ID, RemotePostID: &root.ID, Content: "parent"}
	if err := s.db.Create(&local).Error; err != nil {
		t.Fatal(err)
	}
	n := r.note("bob", "shared", "reply", true)
	n["inReplyTo"] = publishedCommentID(&local, nil)
	n["updated"] = "2026-01-03T00:00:00Z"
	copy, _ := remotePostFromObject(n, &model.RemoteActor{ID: bob})
	copy.ThreadRootID = &root.ID
	if err := s.db.Create(copy).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(copy.ID, bob, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	n["updated"], n["content"] = "2026-01-01T00:00:00Z", "old"
	s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/create", "actor": bob, "object": n})
	var remote model.Comment
	if err := s.db.Take(&remote, "remote_id=?", copy.ObjectID).Error; err != nil {
		t.Fatal(err)
	}
	if remote.Content != "reply" {
		t.Error(remote.Content)
	}
	path := "/following/posts/" + copy.ID
	if code, body, _ := s.page(t, "GET", "/following", "reader-session", nil); code != 200 || !strings.Contains(body, path+"?reply_post="+copy.ID+"#reply-form") {
		t.Fatal("missing entry", code)
	}
	for _, suffix := range []string{"", "?reply_post=" + copy.ID} {
		code, _, loc := s.page(t, "GET", path+suffix, "reader-session", nil)
		if code != 302 {
			t.Fatal(code)
		}
		target, fragment, _ := strings.Cut(loc, "#")
		code, page, _ := s.page(t, "GET", target, "reader-session", nil)
		if code != 200 || !strings.Contains(page, `id="d-`+remote.ID+`"`) || suffix == "" && fragment != "d-"+remote.ID || suffix != "" && (fragment != "reply-form" || !strings.Contains(page, `action="/following/posts/`+root.ID+`/reply"`) || !strings.Contains(page, `name="reply_to" value="`+remote.ID+`"`)) {
			t.Error("lost target", loc, code)
		}
	}
	checkMixedBranch(t, s, &root, copy, remote)
}

func TestPostgresConcurrentBranchRestore(t *testing.T) {
	s, _ := editorSite(t)
	parent := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "parent", IsSpam: true}
	child := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "child", ReplyTo: &parent.ID, IsSpam: true}
	for _, c := range []*model.Comment{&parent, &child} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	work, err := spamChangeWork(child.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := commentState(&child)
	if err != nil {
		t.Fatal(err)
	}
	work.dependsOn(state)
	if ok, err := setCommentSpam(parent, false, "", nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := work.confirm(tx); err != nil {
			return err
		}
		return work.storeIn(tx)
	})
	if !errors.Is(err, errChangedMeanwhile) {
		t.Error("prepared while parent hidden", err)
	}
	if ok, err := setCommentSpam(child, false, "", nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	parent.FederationGeneration++
	child.FederationGeneration++
	rows := queuedPayloads(t, s.db, "Create", publishedCommentID(&child, &s.post))
	if len(rows) != 1 || rows[0]["object"].(map[string]any)["inReplyTo"] != publishedCommentID(&parent, &s.post) {
		t.Error(rows)
	}
}

func TestPostgresPrivateDiscussionTitle(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	root := model.RemotePost{ObjectID: bob + "/root", Kind: "fediverse", AuthorID: bob, Content: "root", PublishedAt: time.Now()}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(root.ID, bob, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	p := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/title", Title: "Evening <event>", AuthorName: "Guest", ThreadRootID: &root.ID, InReplyTo: root.ObjectID}, &s.author)
	for _, a := range []*model.Account{&s.reader, &s.author} {
		code, body, _ := s.page(t, "GET", "/admin/fediverse/posts?view=list&account="+a.ID, "author-session", nil)
		if code != 200 || strings.Contains(body, p.ID) != (a.ID == s.author.ID) {
			t.Errorf("membership %s %d %t", a.ID, code, strings.Contains(body, p.ID))
		}
	}
	{
		const path = "/following/private"
		code, body, _ := s.page(t, "GET", path, "author-session", nil)
		if code != 200 || !strings.Contains(body, "Evening &lt;event&gt;") {
			t.Errorf("title missing %s %d", path, code)
		}
	}
	if err := s.db.Create(&model.FollowedSource{AccountID: s.author.ID, Target: bob, Kind: "fediverse", State: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&model.RemotePostRecipient{}, "post_id=? AND read_at IS NULL", p.ID).Error; err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"reader-session", "author-session"} {
		code, body, _ := s.page(t, "GET", "/following/posts/"+root.ID, session, nil)
		if code != 200 || strings.Contains(body, "Evening &lt;event&gt;") != (session == "author-session") {
			t.Errorf("discussion title %s %d", session, code)
		}
	}
	if err := s.db.Take(&model.RemotePostRecipient{}, "post_id=? AND read_at IS NOT NULL", p.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestPostgresDiscussionRefreshSources(t *testing.T) {
	s, r := newGroupMessageSite(t)
	r.noteFetches = &fetchTracker{}
	author := r.actor("bob")
	n := r.note("bob", "story", "root", true)
	root, _ := remotePostFromObject(n, &model.RemoteActor{ID: author})
	if err := s.db.Create(root).Error; err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		t.Helper()
		if err := fetchThread(t.Context(), root); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	if got := r.noteFetches.started(); got != 1 {
		t.Error("unnecessary second root fetch", got)
	}
	member := model.Comment{RemotePostID: &root.ID, AccountID: &s.reader.ID, Content: "local", FederationGeneration: 1}
	if err := s.db.Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	reply := r.note("bob", "reply", "edited", true)
	id := reply["id"].(string)
	cm := model.Comment{RemotePostID: &root.ID, RemoteID: &id, RemoteAuthorURL: author, Content: "old", ReplyTo: &member.ID, Source: "activitypub"}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	next := r.note("bob", "next", "second page", true)
	next["inReplyTo"] = root.ObjectID
	n["replies"] = map[string]any{"type": "OrderedCollectionPage", "orderedItems": []any{id}, "next": map[string]any{"type": "OrderedCollectionPage", "orderedItems": []any{next["id"]}, "id": root.ObjectID + "/next", "next": root.ObjectID + "/next"}}
	for _, ref := range []string{commentObjectID(member.ID), publicBaseURL() + replyPagePath(&member), publishedCommentID(&member, nil)} {
		reply["inReplyTo"], reply["content"] = ref, ref
		if ref == publishedCommentID(&member, nil) {
			delete(n, "replies")
			next["content"] = "rechecked"
		}
		refresh()
		if err := s.db.Take(&cm, "id=?", cm.ID).Error; err != nil || cm.Content != ref {
			t.Error(ref, cm.Content, err)
		}
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", next["id"]).Error; err != nil || p.Content != next["content"] {
			t.Error(p.Content, err)
		}
	}
}

// Use literal expectations independent of the whole-mailbox comparison helper.
func TestPostgresConversationSummaryContent(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct{ title, attachments, body, want string }{
		{"", "", `<p><img src="https://photo.example/x" alt="Blue sky"></p>`, "Blue sky"}, {"", "", `<img src="https://photo.example/y">`, "📎"},
		{"", "[]", "", ""}, {"Title", "", "", "Title"}, {"", `[{"url":"https://example.org/a","name":"Moon"}]`, "", "Moon"}, {"", `[{"url":"https://example.org/a"}]`, "", "📎"}, {"Title", "", "<p>Body</p>", "Body"},
	}
	var parent string
	for i, c := range cases {
		id := "00000000-0000-4000-8000-00000000000" + string(rune('1'+i))
		p := receivePrivate(t, s, model.RemotePost{ID: id, ObjectID: "https://example.org/" + id, AuthorID: "https://example.org/guest", AuthorName: "Guest", InReplyTo: parent, Title: c.title, Attachments: c.attachments, Content: c.body}, &s.reader)
		parent = p.ObjectID
		if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=?", p.ID).Update("received_at", at).Error; err != nil {
			t.Fatal(err)
		}
	}
	for n := len(cases); n >= 0; n-- {
		items, err := loadPrivateItems(&s.reader)
		if err != nil || len(items) != n {
			t.Fatal(len(items), err)
		}
		groups := groupConversations(items)
		if n == 0 {
			if len(groups) != 0 {
				t.Fatal(groups)
			}
			break
		}
		if len(groups) != 1 {
			t.Fatal(groups)
		}
		last := groups[0].last()
		if err := fillPrivateItems(s.reader.ID, []privateItem{last}); err != nil {
			t.Fatal(err)
		}
		got := summarizeConversation(groups[0], s.reader.ID)
		if got.LastText != cases[n-1].want || got.LastAuthor != "Guest" || got.LastSent || got.Count != n || got.Unread != n || !got.LastAt.Equal(at) {
			t.Errorf("summary at %d = %+v, want %q", n, got, cases[n-1].want)
		}
		if err := s.db.Model(&model.RemotePost{}).Where("id=?", last.id()).Update("deleted_at", time.Now()).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresOriginMediaRevision(t *testing.T) {
	for _, mode := range []string{"omitted", "cleared", "same revision"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			author := r.actor("carol")
			n := r.note("carol", "illustrated-reply", "original", true)
			n["updated"], n["inReplyTo"] = "2026-01-01T00:00:00Z", articleObjectIDOf(&s.post)
			s.inbox(t, r, "carol", map[string]any{"id": author + "/" + uuid.NewString(), "actor": author, "type": "Create", "object": n})
			actor, err := remoteActorFromCache(author)
			if err != nil {
				t.Fatal(err)
			}
			n["attachment"] = map[string]any{"type": "Image", "url": "https://example.org/image.jpg"}
			if mode == "same revision" {
				n["content"] = "conflict"
			} else {
				n["updated"] = "2026-01-03T00:00:00Z"
				if mode == "omitted" {
					delete(n, "content")
				} else {
					n["content"] = ""
				}
			}
			post, ok := remotePostFromObject(n, actor)
			if !ok {
				t.Fatal("unreadable origin")
			}
			id, err := saveOriginPost(post, n, actor)
			if err != nil || id == "" {
				t.Fatalf("missing media post %q, %v", id, err)
			}
			check := func(body string) {
				t.Helper()
				var p model.RemotePost
				var c model.Comment
				if err := s.db.Take(&p, "id=? AND deleted_at IS NULL", id).Error; err != nil || !strings.Contains(p.Attachments, "image.jpg") || p.Content != body {
					t.Errorf("post %q, attachments %q, %v", p.Content, p.Attachments, err)
				}
				err := s.db.Take(&c, "remote_id=?", n["id"]).Error
				if body == "" {
					if !errors.Is(err, gorm.ErrRecordNotFound) {
						t.Fatal("comment survived", err)
					}
				} else if err != nil || c.Content != body {
					t.Fatal(c.Content, err)
				}
			}
			if mode == "cleared" {
				check("")
				return
			}
			check("original")
			if mode == "omitted" {
				if err := applyRemotePostEdit(activitypub.Object{"id": n["id"], "updated": "2026-01-02T00:00:00Z", "content": "middle", "attachment": nil}, actor); err != nil {
					t.Fatal(err)
				}
				check("middle")
			}
		})
	}
}
func TestPostgresPrivateBatchDuringActorCleanup(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	n := r.note("bob", "cleanup", "message", false)
	send := func(account string) {
		n["to"] = []string{actorID(account), carol}
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "type": "Create", "actor": bob, "object": n})
	}
	send(s.reader.ID)
	// The durable actor marker precedes cleanup of saved group audiences.
	if err := revokeRemoteCreate(s.db, carol, deletedActorKey); err != nil {
		t.Fatal(err)
	}
	send(s.author.ID)
	var p model.RemotePost
	if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil || p.Addressees != "" {
		t.Errorf("stale recipients %q %v", p.Addressees, err)
	}
	var grants int64
	if err := s.db.Model(&model.RemotePostRecipient{}).Where("post_id=? AND account_id IN ? AND mentioned", p.ID, []string{s.reader.ID, s.author.ID}).Count(&grants).Error; err != nil || grants != 2 {
		t.Fatal(grants, err)
	}
}

func TestPostgresLargeConversationReceipts(t *testing.T) {
	s, r := newGroupMessageSite(t)
	db := s.db.Session(&gorm.Session{Logger: logger.Discard})
	ids := make([]string, 65536)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	for _, i := range []int{0, len(ids) - 1} {
		p := receivePrivate(t, s, model.RemotePost{ID: ids[i], ObjectID: r.actor("bob") + "/" + ids[i], AuthorID: r.actor("bob"), Content: "message"}, &s.reader)
		if err := db.Create(&model.RemoteReaction{AccountID: s.reader.ID, PostID: p.ID, Kind: model.ReactionLike, ActivityID: newActivityID(s.reader.ID)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	other := receivePrivate(t, s, model.RemotePost{ObjectID: r.actor("carol") + "/other", AuthorID: r.actor("carol"), Content: `<img src="https://example.net/sky.png" alt="Blue sky">`}, &s.reader)
	if code, body, _ := s.page(t, "GET", "/following/private", "reader-session", nil); code != 200 || !strings.Contains(body, "Blue sky") {
		t.Error("blank preview", code)
	}
	if reactions, err := accountReactions(db, s.reader.ID, ids); err != nil || len(reactions) != 2 || !reactions[ids[0]][model.ReactionLike] || !reactions[ids[len(ids)-1]][model.ReactionLike] {
		t.Error(len(reactions), err)
	}
	if err := markPrivateRead(db, s.reader.ID, ids); err != nil || privateUnreadCount(&s.reader) != 1 {
		t.Error("receipts", err)
	}
	if err := db.Take(&model.RemotePostRecipient{}, "post_id=? AND read_at IS NULL", other.ID).Error; err != nil {
		t.Fatal(err)
	}
}
