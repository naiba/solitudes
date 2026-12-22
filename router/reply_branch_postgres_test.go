//go:build postgres_test

package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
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

func duringReplyCheck(t *testing.T, change func() error) {
	t.Helper()
	useAkismetRecorder(t)
	solitudes.System.Config().Akismet = "check"
	original := akismet.Client
	akismet.Client = func() *http.Client {
		akismet.Client = original
		if err := change(); err != nil {
			t.Fatal(err)
		}
		return original()
	}
}

func TestPostgresReplyAdmission(t *testing.T) {
	for _, mode := range []string{"article", "conversation", "form", "hide during review", "delete actor"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			actor := r.actor("bob")
			parentID := actor + "/parent"
			root := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, Content: "ancestor"}
			if mode == "conversation" {
				p := model.RemotePost{Kind: "feed", ObjectID: "feed:discussion", PublishedAt: time.Now()}
				if err := s.db.Create(&p).Error; err != nil {
					t.Fatal(err)
				}
				root.ArticleID = nil
				root.RemotePostID = &p.ID
			}
			parent := model.Comment{ArticleID: root.ArticleID, RemotePostID: root.RemotePostID, ReplyTo: &root.ID, Source: "activitypub", RemoteID: &parentID, RemoteAuthorURL: r.actor("carol"), Content: "parent"}
			for _, row := range []any{&root, &parent} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			hide := func() error { return s.db.Model(&root).Update("is_spam", true).Error }
			switch mode {
			case "delete actor":
				duringReplyCheck(t, func() error { return removeRemoteActor(actor) })
			case "hide during review":
				duringReplyCheck(t, hide)
			default:
				if err := hide(); err != nil {
					t.Fatal(err)
				}
			}
			const body = "reply after change"
			if mode == "form" {
				s.pages.Post("/api/comment", commentHandler)
				data, _ := json.Marshal(map[string]any{"slug": s.post.Slug, "content": body, "reply_to": parent.ID, "version": s.post.Version})
				req := httptest.NewRequest("POST", "https://example.test/api/comment", strings.NewReader(string(data)))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", publicBaseURL())
				req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
				rec := httptest.NewRecorder()
				s.pages.ServeHTTP(rec, req)
				if rec.Code != 404 {
					t.Errorf("form %d %.100s", rec.Code, rec.Body.String())
				}
			} else {
				n := r.note("bob", "reply", body, true)
				n["inReplyTo"] = parentID
				s.inbox(t, r, "bob", map[string]any{"type": "Create", "actor": actor, "id": actor + "/reply", "object": n})
			}
			var n int64
			var a model.Article
			if err := s.db.Model(&model.Comment{}).Where("reply_to=?", parent.ID).Count(&n).Error; err != nil || n != 0 {
				t.Errorf("new replies %d %v", n, err)
			}
			if err := s.db.Take(&a, "id=?", s.post.ID).Error; err != nil || a.CommentNum != s.post.CommentNum {
				t.Error(a.CommentNum, err)
			}
			if err := s.db.Model(&model.FediverseDelivery{}).Count(&n).Error; err != nil || n != 0 {
				t.Error(n, err)
			}
			if mode == "delete actor" {
				if known, err := remoteActorHasDataHere(actor); err != nil || known {
					t.Errorf("actor data %v %v", known, err)
				}
			} else if err := s.db.Take(&model.Comment{}, "id=? AND is_spam", root.ID).Error; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresPromotedFeedReplies(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		t.Run(map[bool]string{false: "visible", true: "hidden"}[hidden], func(t *testing.T) {
			s, _ := editorSite(t)
			p := model.RemotePost{Kind: "feed", ObjectID: "feed:journal", URL: "https://journal.example/entry", PublishedAt: time.Now()}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			root := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "root", IsSpam: hidden}
			child := model.Comment{RemotePostID: &p.ID, ReplyTo: &root.ID, AccountID: &s.reader.ID, Content: "child"}
			leaf := model.Comment{RemotePostID: &p.ID, ReplyTo: &child.ID, AccountID: &s.reader.ID, Content: "leaf"}
			for _, c := range []*model.Comment{&root, &child, &leaf} {
				if err := s.db.Create(c).Error; err != nil {
					t.Fatal(err)
				}
			}
			if !hidden {
				for _, cm := range []*model.Comment{&child, &leaf} {
					if err := federateComment(cm.ID, "Create"); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=?", publishedCommentID(&leaf, nil)).Updates(map[string]any{"failed": true, "attempts": 4}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := deleteCommentAndWithdraw(root, nil); err != nil {
				t.Fatal(err)
			}
			var notices []model.OutgoingWebmention
			if err := s.db.Find(&notices).Error; err != nil || len(notices) != 1 || derefOrEmpty(notices[0].CommentID) != child.ID || notices[0].Source != publicBaseURL()+"/replies/"+child.ID || notices[0].Target != p.URL || notices[0].Status != "pending" {
				t.Errorf("notices %v %v", notices, err)
			}
			var promoted, deep model.Comment
			for _, pair := range []struct {
				c  *model.Comment
				id string
			}{{&promoted, child.ID}, {&deep, leaf.ID}} {
				if err := s.db.Take(pair.c, "id=?", pair.id).Error; err != nil {
					t.Fatal(err)
				}
			}
			if promoted.ReplyTo != nil || derefOrEmpty(deep.ReplyTo) != child.ID || promoted.FederationGeneration != deep.FederationGeneration || promoted.FederationGeneration != map[bool]int{true: 1}[hidden] {
				t.Fatal("incorrect promoted tree or generation")
			}
			if !hidden {
				payloads := queuedPayloads(t, s.db, "Create", publishedCommentID(&promoted, nil))
				if len(payloads) != 1 {
					t.Fatal(payloads)
				}
				note := payloads[0]["object"].(map[string]any)
				if note["url"] != publicBaseURL()+replyPagePath(&promoted) || note["inReplyTo"] != p.URL {
					t.Error(note)
				}
				if err := s.db.Take(&model.FediverseDelivery{}, "object_id=? AND failed AND attempts=4", publishedCommentID(&deep, nil)).Error; err != nil {
					t.Error(err)
				}
			}
			payloads := queuedPayloads(t, s.db, "Create", publishedCommentID(&deep, nil))
			if len(payloads) != 1 {
				t.Fatal(payloads)
			}
			note := payloads[0]["object"].(map[string]any)
			link := note["url"].(string)
			if note["inReplyTo"] != publishedCommentID(&promoted, nil) || link != publicBaseURL()+replyPagePath(&deep) {
				t.Errorf("restored note %v", note)
			}
			path, _, _ := strings.Cut(strings.TrimPrefix(link, publicBaseURL()), "#")
			if code, page, _ := s.page(t, "GET", path, "", nil); code != 200 || !strings.Contains(page, leaf.Content) {
				t.Errorf("restored URL %s %d", path, code)
			}
		})
	}
}

func TestPostgresModeratedRemoteReplay(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	for _, mode := range []string{"single", "batch"} {
		n := r.note("bob", mode, "original", true)
		n["inReplyTo"] = articleObjectIDOf(&s.post)
		send := func(kind string) {
			s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + uuid.NewString(), "actor": bob, "object": n, "type": kind})
		}
		send("Create")
		var c model.Comment
		if err := s.db.Take(&c, "remote_id=?", n["id"]).Error; err != nil {
			t.Fatal(err)
		}
		p := model.RemotePost{Kind: "fediverse", ObjectID: *c.RemoteID, AuthorID: bob, Content: "original", PublishedAt: time.Now()}
		if err := s.db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
		if err := addPostOrigin(p.ID, bob, "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		var err error
		if mode == "single" {
			err = deleteCommentAndWithdraw(c, nil)
		} else {
			err = batchComment(nil)(&s.author, c.ID, func(string, string) moderationRecord { return nil })
		}
		if err != nil {
			t.Fatal(err)
		}
		send("Create")
		n["content"] = "updated"
		send("Update")
		var count int64
		if err := s.db.Model(&model.Comment{}).Where("remote_id=?", p.ObjectID).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("%s resurrected %d %v", mode, count, err)
		}
		if err := s.db.Take(&p, "id=?", p.ID).Error; err != nil || !strings.Contains(p.Content, "updated") {
			t.Error(p.Content, err)
		}
	}
}

func checkMixedBranch(t *testing.T, s *followingTestSite, p, child *model.RemotePost, remote model.Comment) {
	t.Helper()
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: "https://social.example/a", Inbox: "https://social.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	d := model.Comment{AccountID: &s.reader.ID, RemotePostID: &child.ID, Content: "member descendant"}
	if err := s.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(d.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	// Together with the existing parent these older comments fill one page.
	// Only the visible descendant should trigger a second page.
	for range profilePageSize - 1 {
		older := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, Content: "earlier contribution", CreatedAt: time.Now().Add(-time.Hour)}
		if err := s.db.Create(&older).Error; err != nil {
			t.Fatal(err)
		}
	}
	profile := func(visible bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", "/@morgan", "", nil)
		if code != 200 || strings.Contains(body, d.Content) != visible || strings.Contains(body, "/replies/"+d.ID) != visible || strings.Contains(body, "comments_page=2") != visible {
			t.Errorf("profile %d want visible %t", code, visible)
		}
	}
	profile(true)
	old := publishedCommentID(&d, nil)
	if changed, err := setCommentSpam(remote, true, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	profile(false)
	if rows, err := discussionWindow(s.db, p, s.reader.ID, child.ID, d.ID); err != nil || len(rows) != 1 {
		t.Errorf("hidden discussion length %d %v", len(rows), err)
	}
	if len(queuedPayloads(t, s.db, "Delete", old)) == 0 || len(queuedPayloads(t, s.db, "Create", old)) != 0 {
		t.Error("missing mixed withdrawal")
	}
	if code, _, _ := s.page(t, "GET", "/replies/"+d.ID, "", nil); code != 404 {
		t.Errorf("hidden page %d", code)
	}
	if code, draft, _ := s.page(t, "POST", "/following/posts/"+child.ID+"/reply", "reader-session", url.Values{"discussion": {p.ID}, "content": {"stale response"}}); code != 200 || !strings.Contains(draft, "stale response") {
		t.Errorf("missing draft %d", code)
	}
	var count int64
	if err := s.db.Model(&model.Comment{}).Where("remote_post_id=?", child.ID).Count(&count).Error; err != nil || count != 1 {
		t.Error(count, err)
	}
	if err := s.db.Take(&remote, "id=?", remote.ID).Error; err != nil {
		t.Fatal(err)
	}
	if changed, err := setCommentSpam(remote, false, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if err := s.db.Take(&d, "id=?", d.ID).Error; err != nil || d.FederationGeneration != 1 || len(queuedPayloads(t, s.db, "Create", publishedCommentID(&d, nil))) == 0 {
		t.Errorf("generation %d %v", d.FederationGeneration, err)
	}
	profile(true)
	want := 4
	if derefOrEmpty(remote.RemoteID) == child.ObjectID {
		want = 3
	}
	if rows, err := loadDiscussion(s.db, p, s.reader.ID); err != nil || len(rows) != want {
		t.Errorf("restored rows %d %v", len(rows), err)
	}
}

func TestPostgresRestoredNestedConversationAddress(t *testing.T) {
	s, _ := editorSite(t)
	post := model.RemotePost{Kind: "feed", ObjectID: "feed:discussion", PublishedAt: time.Now()}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	var chain []model.Comment
	for _, body := range []string{"first", "second", "third", "hidden", "child", "leaf"} {
		c := model.Comment{RemotePostID: &post.ID, AccountID: &s.reader.ID, Content: body, IsSpam: body == "hidden"}
		if len(chain) > 0 {
			c.ReplyTo = &chain[len(chain)-1].ID
		}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		chain = append(chain, c)
	}
	if err := deleteCommentAndWithdraw(chain[3], nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range chain[4:] {
		c.FederationGeneration++
		payloads := queuedPayloads(t, s.db, "Create", publishedCommentID(&c, nil))
		if len(payloads) != 1 {
			t.Fatal(payloads)
		}
		note := payloads[0]["object"].(map[string]any)
		if got, want := note["url"], publicBaseURL()+replyPagePathAt(&c, chain[0].ID); got != want {
			t.Errorf("%s URL %s want %s", c.Content, got, want)
		}
	}
}

// A top-level answer changes the article count. A delayed actor refresh
// must not recreate the deleted account while that answer is being checked.
func TestPostgresActorDeletionDuringTopLevelReply(t *testing.T) {
	s, r := newGroupMessageSite(t)
	actor := r.actor("bob")
	checked := false
	duringReplyCheck(t, func() error {
		checked = true
		s.inbox(t, r, "bob", map[string]any{"id": actor + "#delete", "type": "Delete", "actor": actor, "object": actor})
		if known, err := remoteActorHasDataHere(actor); err != nil || known {
			t.Fatal(known, err)
		}
		_, err := storeRemoteActorDocument(actor, map[string]any{"id": actor, "inbox": actor + "/inbox"})
		return err
	})
	n := r.note("bob", "reply", "delayed answer", true)
	n["inReplyTo"] = articleObjectIDOf(&s.post)
	s.inbox(t, r, "bob", map[string]any{"id": actor + "/delayed", "type": "Create", "actor": actor, "object": n})
	if !checked {
		t.Fatal("review did not run")
	}
	var count int64
	if err := s.db.Model(&model.Comment{}).Where("remote_id=?", n["id"]).Count(&count).Error; err != nil || count != 0 {
		t.Errorf("comment count %d %v", count, err)
	}
	var article model.Article
	if err := s.db.Take(&article, "id=?", s.post.ID).Error; err != nil || article.CommentNum != s.post.CommentNum {
		t.Errorf("article count %d %v", article.CommentNum, err)
	}
	if known, err := remoteActorHasDataHere(actor); err != nil || known {
		t.Errorf("account recreated after confirmed deletion %v %v", known, err)
	}
}
func TestPostgresPromotedUpdateVersion(t *testing.T) {
	s, _ := editorSite(t)
	p := model.RemotePost{Kind: "feed", ObjectID: "feed:promoted", URL: "https://journal.example/post", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "root"}
	child := model.Comment{RemotePostID: &p.ID, ReplyTo: &root.ID, AccountID: &s.reader.ID, Content: "edited"}
	for _, cm := range []*model.Comment{&root, &child} {
		if err := s.db.Create(cm).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := federateComment(child.ID, "Update"); err != nil {
		t.Fatal(err)
	}
	var before, after model.FediverseDelivery
	if err := s.db.Take(&before, "object_id=? AND activity='Update Note'", publishedCommentID(&child, nil)).Error; err != nil || !strings.Contains(before.Payload, root.ID) {
		t.Fatal(before.Payload, err)
	}
	if err := deleteCommentAndWithdraw(root, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&after, "id=?", before.ID).Error; err != nil {
		t.Fatal(err)
	}
	var original, updated struct {
		ID     string
		Object struct{ URL, InReplyTo string }
	}
	if err := json.Unmarshal([]byte(before.Payload), &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(after.Payload), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.ID == "" || original.ID != updated.ID || updated.Object.InReplyTo != p.URL || !strings.Contains(updated.Object.URL, "/replies/"+child.ID) || strings.Contains(after.Payload, root.ID) || !after.UpdatedAt.After(before.UpdatedAt) || after.Attempts != before.Attempts || after.Failed || !after.NextAttemptAt.Equal(before.NextAttemptAt) {
		t.Fatal(after.Payload)
	}
	if result := s.db.Where("updated_at=?", before.UpdatedAt).Delete(&before); result.Error != nil || result.RowsAffected != 0 {
		t.Fatal("old delivery result accepted", result.Error)
	}
}

func TestPostgresWithdrawnPublicDraftTarget(t *testing.T) {
	for _, mode := range []string{"post", "comment"} {
		t.Run(mode, func(t *testing.T) {
			s := newFollowingTestSite(t, "indie")
			p := model.RemotePost{Kind: "feed", ObjectID: "feed:parent", PublishedAt: time.Now()}
			r := model.Comment{RemotePostID: &p.ID, AccountID: &s.author.ID, Content: "original"}
			child := model.Comment{RemotePostID: &p.ID, ReplyTo: &r.ID, AccountID: &s.author.ID, Content: "selected"}
			for _, row := range []any{&p, &r, &child} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			duringReplyCheck(t, func() error {
				if mode == "post" {
					return withdrawRemotePost(&p)
				}
				return deleteCommentAndWithdraw(child, nil)
			})
			code, body, _ := s.page(t, "POST", "/following/posts/"+p.ID+"/reply", "reader-session", url.Values{"submission": {uuid.NewString()}, "content": {"unsent message"}, "reply_to": {child.ID}})
			if code != 200 || !strings.Contains(body, "unsent message") || !strings.Contains(body, "readonly") || strings.Contains(body, `name="reply_to"`) {
				t.Error("lost or retargeted draft", code)
			}
			var n int64
			if err := s.db.Model(&model.Comment{}).Where("account_id=?", s.reader.ID).Count(&n).Error; err != nil || n != 0 {
				t.Error(n, err)
			}
		})
	}
}
func TestPostgresSurvivingReplyDeliveries(t *testing.T) {
	for _, paused := range []bool{false, true} {
		for _, kind := range []string{"article", "conversation"} {
			t.Run(kind+strconv.FormatBool(paused), func(t *testing.T) {
				s, _ := editorSite(t)
				p := model.RemotePost{Kind: "feed", ObjectID: "feed:chain", URL: "https://example.org/entry", PublishedAt: time.Now()}
				if err := s.db.Create(&p).Error; err != nil {
					t.Fatal(err)
				}
				var article *model.Article
				chain := make([]model.Comment, 3)
				for i := range chain {
					c := &chain[i]
					c.AccountID = &s.reader.ID
					c.Content = uuid.NewString()
					if i > 0 {
						c.ReplyTo = &chain[i-1].ID
					}
					if kind == "article" {
						article = &s.post
						c.ArticleID = &s.post.ID
					} else {
						c.RemotePostID = &p.ID
					}
					if err := s.db.Create(c).Error; err != nil {
						t.Fatal(err)
					}
				}
				for _, act := range []string{"Create", "Update"} {
					if err := federateComment(chain[2].ID, act); err != nil {
						t.Fatal(err)
					}
				}
				child := publishedCommentID(&chain[2], article)
				if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=? AND activity='Update Note'", child).Updates(map[string]any{"failed": true, "attempts": 5}).Error; err != nil {
					t.Fatal(err)
				}
				var before []model.FediverseDelivery
				if err := s.db.Where("object_id=?", child).Find(&before).Error; err != nil || len(before) != 2 {
					t.Fatal(err, len(before))
				}
				switchActivityPub(t, !paused)
				if err := deleteCommentAndWithdraw(chain[1], nil); err != nil {
					t.Fatal(err)
				}
				var current model.Comment
				if err := s.db.Take(&current, "id=?", chain[2].ID).Error; err != nil || derefOrEmpty(current.ReplyTo) != chain[0].ID {
					t.Fatal(err)
				}
				for _, old := range before {
					var d model.FediverseDelivery
					if err := s.db.Take(&d, "id=?", old.ID).Error; err != nil {
						t.Fatal(err)
					}
					var original, now struct {
						ID     string
						Object struct{ InReplyTo string }
					}
					if json.Unmarshal([]byte(old.Payload), &original) != nil || json.Unmarshal([]byte(d.Payload), &now) != nil || original.Object.InReplyTo != publishedCommentID(&chain[1], article) {
						t.Fatal(old.Payload)
					}
					if now.ID != original.ID || now.Object.InReplyTo != publishedCommentID(&chain[0], article) || old.UpdatedAt.Equal(d.UpdatedAt) || old.Attempts != d.Attempts || old.Failed != d.Failed || !old.NextAttemptAt.Equal(d.NextAttemptAt) {
						t.Error(d.Activity, now)
					}
				}
			})
		}
	}
}

func TestPostgresPromotedNoteRecipients(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	follower := r.actor("ann")
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: follower, Inbox: follower + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	p := model.RemotePost{Kind: "fediverse", AuthorID: bob, AuthorHandle: "@bob@" + r.host(), ObjectID: bob + "/post", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	id := carol + "/note"
	parent := model.Comment{RemotePostID: &p.ID, RemoteID: &id, Source: "activitypub", RemoteAuthorURL: carol, Content: "parent"}
	child := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, ReplyTo: &parent.ID, Content: "answer"}
	for _, c := range []*model.Comment{&parent, &child} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := federateComment(child.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	object := publishedCommentID(&child, nil)
	var old model.FediverseDelivery
	if err := s.db.Take(&old, "inbox=? AND object_id=?", carol+"/inbox", object).Error; err != nil {
		t.Fatal(err)
	}
	if err := deleteCommentAndWithdraw(parent, nil); err != nil {
		t.Fatal(err)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Find(&rows, "object_id=?", object).Error; err != nil || len(rows) != 2 {
		t.Fatal(err, len(rows))
	}
	want := map[string]bool{bob + "/inbox": true, follower + "/inbox": true}
	for _, d := range rows {
		var payload struct {
			ID     string
			CC     []string
			Object struct {
				CC        []string
				InReplyTo string
			}
		}
		if err := json.Unmarshal([]byte(d.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if !want[d.Inbox] || !strings.Contains(old.Payload, payload.ID) || strings.Contains(d.Payload, carol) || !strings.Contains(strings.Join(payload.CC, " "), bob) || strings.Join(payload.CC, " ") != strings.Join(payload.Object.CC, " ") || payload.Object.InReplyTo != p.ObjectID {
			t.Error(d.Inbox, payload)
		}
		delete(want, d.Inbox)
	}
	deliverDueActivities()
	if got := len(r.received("Create")); got != 2 {
		t.Error("sent", got)
	}
}

func TestPostgresPrivateFollowUpAcrossModeration(t *testing.T) {
	for _, action := range []string{"restore", "delete"} {
		t.Run(action, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			code, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipients": {bob}, "content": {"first"}})
			var root, child model.Comment
			if err := s.db.Take(&root, "content='first'").Error; err != nil || code != 303 {
				t.Fatal(code, err)
			}
			deliverDueActivities()
			code, _, _ = replyFromConversationPage(t, s, "/following/private/c/c-"+root.ID, "next")
			if err := s.db.Take(&child, "content='next'").Error; err != nil || code != 303 || derefOrEmpty(child.ReplyTo) != root.ID {
				t.Fatal(code, err)
			}
			id := publishedCommentID(&child, nil)
			var before model.FediverseDelivery
			if err := s.db.Take(&before, "object_id=?", id).Error; err != nil {
				t.Fatal(err)
			}
			if ok, err := setConversationCommentSpam(root, true, nil); err != nil || !ok {
				t.Fatal(ok, err)
			}
			// Neither a stale acknowledgement nor exhausting the same server's budget can discard it.
			if result := s.db.Where("updated_at=?", before.UpdatedAt).Delete(&before); result.Error != nil || result.RowsAffected != 0 {
				t.Fatal(result.Error, result.RowsAffected)
			}
			putOffServer(queueHost(before.Inbox), &model.FediverseDelivery{ID: uuid.NewString(), Inbox: before.Inbox}, time.Now(), time.Time{})
			deliverDueActivities()
			var pending model.FediverseDelivery
			if err := s.db.Take(&pending, "id=?", before.ID).Error; err != nil || !pending.HeldForParent || pending.Failed || pending.Attempts != 0 || pending.UpdatedAt.Equal(before.UpdatedAt) || len(r.received("Create")) != 1 {
				t.Error("pending follow-up", err)
			}
			var hidden model.Comment
			if err := s.db.Take(&hidden, "id=?", root.ID).Error; err != nil {
				t.Fatal(err)
			}
			target := ""
			if action == "restore" {
				if ok, err := setConversationCommentSpam(hidden, false, nil); err != nil || !ok {
					t.Fatal(ok, err)
				}
				hidden.FederationGeneration++
				target = publishedCommentID(&hidden, nil)
			} else if err := deleteCommentAndWithdraw(hidden, nil); err != nil {
				t.Fatal(err)
			}
			deliverDueActivities()
			deliverDueActivities()
			sent := 0
			for _, act := range r.received("Create") {
				note := act.Embedded("object")
				if note.String("id") == id {
					sent++
					if note.String("inReplyTo") != target || sortedIDs(note["to"]) != bob || sortedIDs(act["to"]) != bob {
						t.Error(note)
					}
				}
			}
			if sent != 1 {
				t.Error("follow-ups sent", sent)
			}
		})
	}
}

func TestPostgresPromotionKeepsFailuresAtTheirOwnInbox(t *testing.T) {
	for _, local := range []bool{true, false} {
		name := "remote parent"
		if local {
			name = "local parent"
		}
		t.Run(name, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob, carol, ann := r.actor("bob"), r.actor("carol"), r.actor("ann")
			p := model.RemotePost{Kind: "fediverse", AuthorID: bob, AuthorHandle: "@bob@" + r.host(), ObjectID: bob + "/post", PublishedAt: time.Now()}
			id := carol + "/note"
			parent := model.Comment{RemotePostID: &p.ID, Content: "parent", AccountID: &s.reader.ID}
			if !local {
				parent.AccountID = nil
				parent.RemoteID = &id
				parent.Source = "activitypub"
				parent.RemoteAuthorURL = carol
			}
			child := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, ReplyTo: &parent.ID, Content: "answer"}
			for _, row := range []any{&model.FediverseFollower{AccountID: s.reader.ID, ActorID: ann, Inbox: ann + "/inbox"}, &p, &parent, &child} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := federateComment(child.ID, "Create"); err != nil {
				t.Fatal(err)
			}
			object := publishedCommentID(&child, nil)
			result := s.db.Model(&model.FediverseDelivery{}).Where("object_id=?", object).Updates(map[string]any{"failed": true, "attempts": maxDeliveryAttempts, "last_error": "old failure", "last_status": 410})
			if result.Error != nil || result.RowsAffected != map[bool]int64{true: 1, false: 2}[local] {
				t.Fatal(result.Error, result.RowsAffected)
			}
			if err := deleteCommentAndWithdraw(parent, nil); err != nil {
				t.Fatal(err)
			}
			var rows []model.FediverseDelivery
			if err := s.db.Find(&rows, "object_id=?", object).Error; err != nil || len(rows) != 2 {
				t.Fatal(err, len(rows))
			}
			for _, d := range rows {
				switch d.Inbox {
				case bob + "/inbox":
					if d.Failed || d.Attempts != 0 || d.LastStatus != 0 || d.LastError != "" || d.NextAttemptAt.After(time.Now()) {
						t.Error("new inbox inherited failure", d.LastError, d.Attempts)
					}
				case ann + "/inbox":
					if !d.Failed || d.Attempts != maxDeliveryAttempts || d.LastStatus != 410 || d.LastError != "old failure" {
						t.Error("lost existing failure")
					}
				default:
					t.Fatal(d.Inbox)
				}
			}
			deliverDueActivities()
			if got := r.received("Create"); len(got) != 1 || got[0].Embedded("object").String("id") != object {
				t.Error("new recipient deliveries", len(got))
			}
		})
	}
}
func TestPostgresPromotedFeedNotificationWhilePaused(t *testing.T) {
	s, _ := editorSite(t)
	switchActivityPub(t, false)
	p := model.RemotePost{Kind: "feed", ObjectID: "feed:public", URL: "https://journal.example/article", PublishedAt: time.Now()}
	root := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "hidden", IsSpam: true}
	child := model.Comment{RemotePostID: &p.ID, ReplyTo: &root.ID, AccountID: &s.reader.ID, Content: "response"}
	for _, row := range []any{&p, &root, &child} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteCommentAndWithdraw(root, nil); err != nil {
		t.Fatal(err)
	}
	var notices []model.OutgoingWebmention
	if err := s.db.Find(&notices).Error; err != nil || len(notices) != 1 || notices[0].Target != p.URL || notices[0].Source != publicBaseURL()+"/replies/"+child.ID || notices[0].Status != "pending" {
		t.Error(notices, err)
	}
	if countDeliveries(t, s.db, "Create", publishedCommentID(&child, nil)) != 0 {
		t.Error("published while paused")
	}
}
func TestPostgresNamedReplyDestination(t *testing.T) {
	for _, paused := range []bool{false, true} {
		for _, mode := range []string{"no handle", "moved", "shared", "failed", "completed"} {
			if paused && mode == "no handle" {
				continue
			}
			t.Run(mode+strconv.FormatBool(paused), func(t *testing.T) {
				s, r := newGroupMessageSite(t)
				bob := r.actor("bob")
				id := bob + "/note"
				p := model.RemotePost{Kind: "fediverse", AuthorID: bob, AuthorHandle: "@bob@" + r.host(), ObjectID: bob + "/post", PublishedAt: time.Now()}
				parent := model.Comment{RemotePostID: &p.ID, RemoteID: &id, RemoteAuthorURL: bob, Source: "activitypub", Content: "parent"}
				child := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, ReplyTo: &parent.ID, Content: "answer"}
				if mode == "no handle" {
					child.ReplyTo = nil
					p.AuthorHandle = ""
					if err := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Update("preferred_username", "").Error; err != nil {
						t.Fatal(err)
					}
				}
				if mode == "shared" || mode == "completed" {
					followerInbox := r.actor("carol") + "/inbox"
					if mode == "shared" {
						followerInbox = bob + "/inbox"
					}
					if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: r.actor("carol"), Inbox: followerInbox}).Error; err != nil {
						t.Fatal(err)
					}
				}
				for _, row := range []any{&p, &parent, &child} {
					if err := s.db.Create(row).Error; err != nil {
						t.Fatal(err)
					}
				}
				if err := federateComment(child.ID, "Create"); err != nil {
					t.Fatal(err)
				}
				object := publishedCommentID(&child, nil)
				var old model.FediverseDelivery
				if err := s.db.Take(&old, "object_id=? AND inbox=?", object, bob+"/inbox").Error; err != nil {
					t.Fatal("missing named delivery", err)
				}
				dest := bob + "/inbox"
				if mode != "no handle" {
					dest = bob + "/moved"
					if err := s.db.Model(&model.RemoteActor{}).Where("id=?", bob).Update("inbox", dest).Error; err != nil {
						t.Fatal(err)
					}
					if mode == "failed" {
						if err := s.db.Model(&old).Updates(map[string]any{"failed": true, "attempts": 8}).Error; err != nil {
							t.Fatal(err)
						}
					}
					if mode == "completed" {
						if err := s.db.Delete(&old).Error; err != nil {
							t.Fatal(err)
						}
						dest = r.actor("carol") + "/inbox"
					}
					switchActivityPub(t, !paused)
					if err := deleteCommentAndWithdraw(parent, nil); err != nil {
						t.Fatal(err)
					}
					switchActivityPub(t, true)
				}
				want := 1
				if mode == "shared" {
					want = 2
				}
				var rows []model.FediverseDelivery
				if err := s.db.Find(&rows, "object_id=?", object).Error; err != nil || len(rows) != want {
					t.Fatalf("%d queued, want %d: %v", len(rows), want, err)
				}
				destinations := map[string]bool{dest: true}
				if mode == "shared" {
					destinations[old.Inbox] = true
				}
				for _, row := range rows {
					named := row.Inbox == dest && mode != "completed"
					if !destinations[row.Inbox] || row.Failed || row.Attempts != 0 || !row.CreatedAt.Equal(old.CreatedAt) || named && (len(row.NamedRecipients) != 1 || row.NamedRecipients[0] != bob) || !named && len(row.NamedRecipients) != 0 {
						t.Fatalf("unexpected delivery: %+v", row)
					}
				}
				deliverDueActivities()
				got := r.received("Create")
				if len(got) != want {
					t.Fatalf("%d POSTs, want %d", len(got), want)
				}
				for _, activity := range got {
					if activity.Embedded("object").String("inReplyTo") != p.ObjectID || !strings.Contains(sortedIDs(activity["cc"]), bob) || sortedIDs(activity["cc"]) != sortedIDs(activity.Embedded("object")["cc"]) || activity.String("id") == "" || !strings.Contains(old.Payload, activity.String("id")) {
						t.Fatal(activity)
					}
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				for _, target := range r.destinations {
					delete(destinations, "http://"+target)
				}
				if len(destinations) > 0 {
					t.Fatal("missing destinations", destinations, r.destinations)
				}
			})
		}
	}
}

func TestPostgresActorRefreshReroutesDeliveries(t *testing.T) {
	for _, mode := range []string{"named", "followers", "private", "split", "combine", "shared follower", "failed"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob, carol := r.actor("bob"), r.actor("carol")
			old, dest := bob+"/inbox", bob+"/moved"
			want := map[string]bool{dest: true}
			switch mode {
			case "followers":
				if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: bob, Inbox: old}).Error; err != nil {
					t.Fatal(err)
				}
				if err := federateArticle(&s.post, "Create"); err != nil {
					t.Fatal(err)
				}
			case "private", "split", "combine":
				want[carol+"/inbox"] = true
				if mode == "split" {
					if err := s.db.Model(&model.RemoteActor{}).Where("id=?", carol).Update("inbox", old).Error; err != nil {
						t.Fatal(err)
					}
					delete(want, carol+"/inbox")
					want[old] = true
				}
				if mode == "combine" {
					delete(want, dest)
					dest = carol + "/inbox"
				}
				if code, _, _ := s.page(t, "POST", "/following/private/new", "reader-session", url.Values{"recipients": {bob + ", " + carol}, "mode": {"together"}, "content": {"hello"}}); code != 303 {
					t.Fatal(code)
				}
			default:
				if mode == "shared follower" {
					want[old] = true
					if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: carol, Inbox: old}).Error; err != nil {
						t.Fatal(err)
					}
				}
				p := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: bob + "/post", PublishedAt: time.Now()}
				if err := s.db.Create(&p).Error; err != nil {
					t.Fatal(err)
				}
				c := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "answer"}
				if err := s.db.Create(&c).Error; err != nil {
					t.Fatal(err)
				}
				if err := federateComment(c.ID, "Create"); err != nil {
					t.Fatal(err)
				}
			}
			var original model.FediverseDelivery
			if err := s.db.Take(&original, "inbox=?", old).Error; err != nil {
				t.Fatal(err)
			}
			if mode == "failed" {
				if err := s.db.Model(&original).Updates(map[string]any{"failed": true, "attempts": 8}).Error; err != nil {
					t.Fatal(err)
				}
			}
			r.mu.Lock()
			r.inboxByUser = map[string]string{"bob": dest}
			r.mu.Unlock()
			s.inbox(t, r, "bob", map[string]any{"id": bob + "/update", "type": "Update", "actor": bob, "object": map[string]any{"id": bob, "type": "Person"}})
			var actor model.RemoteActor
			if err := s.db.Take(&actor, "id=?", bob).Error; err != nil || actor.Inbox != dest {
				t.Fatal(err, actor.Inbox)
			}
			if mode == "failed" {
				var moved model.FediverseDelivery
				if err := s.db.Take(&moved, "inbox=?", dest).Error; err != nil || !moved.Failed || moved.Attempts != 8 {
					t.Fatal("lost failure", err)
				}
				s.pages.Post("/admin/fediverse/deliveries/{id}/retry", requireAdmin, retryDeliveries)
				if code, _, _ := s.page(t, "POST", "/admin/fediverse/deliveries/"+moved.ID+"/retry", "author-session", nil); code != 204 {
					t.Fatal(code)
				}
			}
			switchActivityPub(t, false)
			deliverDueActivities()
			if len(r.received("Create")) != 0 {
				t.Fatal("sent during pause")
			}
			switchActivityPub(t, true)
			deliverDueActivities()
			deliverDueActivities()
			var remaining int64
			if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=?", original.ObjectID).Count(&remaining).Error; err != nil || remaining != 0 {
				t.Error("unfinished", remaining, err)
			}
			got := r.received("Create")
			if len(got) != len(want) {
				t.Fatalf("%d POSTs, expected %v", len(got), want)
			}
			for i, act := range got {
				target := "http://" + r.destinations[i]
				if !want[target] || act.String("id") == "" || !strings.Contains(original.Payload, act.String("id")) {
					t.Fatal(target, act)
				}
				delete(want, target)
			}
		})
	}
}

func TestPostgresReplyToPublishedMemberComment(t *testing.T) {
	s, r := newGroupMessageSite(t)
	t.Cleanup(workAfterResponse.wait)
	if err := s.db.Model(&s.author).Update("username", nil).Error; err != nil {
		t.Fatal(err)
	}
	bob := r.actor("bob")
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: bob, Inbox: bob + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "member post", Nickname: "Morgan"}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).UpdateColumn("comment_num", 1).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(parent.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	got := r.received("Create")
	if len(got) != 1 {
		t.Fatal(len(got))
	}
	for key, ref := range map[string]string{"direct": articleObjectIDOf(&s.post), "child": got[0].Embedded("object").String("id")} {
		n := r.note("bob", key, "response-"+key, true)
		n["inReplyTo"] = ref
		s.inbox(t, r, "bob", map[string]any{"id": bob + "/" + key, "type": "Create", "actor": bob, "object": n})
	}
	var replies []model.Comment
	if err := s.db.Where("source='activitypub'").Find(&replies).Error; err != nil || len(replies) != 1 || derefOrEmpty(replies[0].ReplyTo) != parent.ID {
		t.Fatal("incoming replies", replies, err)
	}
	var a model.Article
	if err := s.db.Take(&a, "id=?", s.post.ID).Error; err != nil || a.CommentNum != 2 {
		t.Fatal(a.CommentNum, err)
	}
	s.pages.Get("/{slug}", article)
	code, body, _ := s.page(t, "GET", "/"+a.Slug, "", nil)
	if code != 200 || !strings.Contains(body, "response-child") || strings.Contains(body, "response-direct") {
		t.Errorf("reply missing from article %d", code)
	}
}

func TestPostgresPrivateChildApproval(t *testing.T) {
	for _, mode := range []string{"restore", "delete", "withdrawn", "concurrent hide", "concurrent restore"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			parent := model.Comment{AccountID: &s.reader.ID, DirectTo: bob, Private: true, Content: "parent", IsSpam: !strings.HasPrefix(mode, "concurrent")}
			child := model.Comment{AccountID: &s.reader.ID, DirectTo: bob, Private: true, Content: "child", ReplyTo: &parent.ID, IsSpam: mode != "withdrawn"}
			for _, cm := range []*model.Comment{&parent, &child} {
				if err := s.db.Create(cm).Error; err != nil {
					t.Fatal(err)
				}
			}
			if mode == "withdrawn" {
				if ok, err := setConversationCommentSpam(child, true, nil); err != nil || !ok {
					t.Fatal(ok, err)
				}
				child.IsSpam = true
			}
			if strings.HasPrefix(mode, "concurrent") {
				changeBeforeLocking(t, s.db, "comments", func(db *gorm.DB) {
					parent.IsSpam = mode == "concurrent hide"
					parent.FederationGeneration++
					if result := db.Model(&parent).Updates(map[string]any{"is_spam": parent.IsSpam, "federation_generation": parent.FederationGeneration}); result.Error != nil || result.RowsAffected != 1 {
						t.Error(result.Error)
					}
				})
			}
			if ok, err := setConversationCommentSpam(child, false, nil); err != nil || !ok {
				t.Fatal(ok, err)
			}
			child.FederationGeneration++
			id := publishedCommentID(&child, nil)
			var queued model.FediverseDelivery
			if err := s.db.Take(&queued, "object_id=?", id).Error; err != nil || queued.HeldForParent != parent.IsSpam {
				t.Fatal("queued child", err, queued.HeldForParent)
			}
			target := publishedCommentID(&parent, nil)
			if parent.IsSpam {
				deliverDueActivities()
				if len(r.received("Create")) != 0 {
					t.Fatal("sent while hidden")
				}
				if mode == "delete" {
					target = ""
					if err := deleteCommentAndWithdraw(parent, nil); err != nil {
						t.Fatal(err)
					}
				} else {
					if ok, err := setConversationCommentSpam(parent, false, nil); err != nil || !ok {
						t.Fatal(ok, err)
					}
					parent.FederationGeneration++
					target = publishedCommentID(&parent, nil)
				}
			}
			deliverDueActivities()
			deliverDueActivities()
			sent := 0
			for _, act := range r.received("Create") {
				obj := act.Embedded("object")
				if obj.String("id") == id {
					sent++
					if obj.String("inReplyTo") != target || sortedIDs(obj["to"]) != bob {
						t.Error(obj, target)
					}
				}
			}
			if sent != 1 {
				t.Error(sent)
			}
		})
	}
}

// A refresh can commit between recipient discovery and the local save.
func TestPostgresInboxChangedBeforeQueueCommit(t *testing.T) {
	for _, kind := range []string{"named", "broadcast", "follow", "shared"} {
		t.Run(kind, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			old, dest := bob+"/inbox", bob+"/moved"
			var prepared *preparedDelivery
			var err error
			activity := "Create"
			switch kind {
			case "named":
				p := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: bob + "/post", PublishedAt: time.Now()}
				if err := s.db.Create(&p).Error; err != nil {
					t.Fatal(err)
				}
				c := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "answer"}
				if err := s.db.Create(&c).Error; err != nil {
					t.Fatal(err)
				}
				pending, e := commentActivity(c.ID, "Create")
				if e != nil {
					t.Fatal(e)
				}
				prepared, err = pending.prepare()
			case "follow":
				activity = "Follow"
				source := model.FollowedSource{AccountID: s.reader.ID, Target: bob, FollowActivityID: newActivityID(s.reader.ID), Kind: model.FollowKindFediverse, State: model.FollowStatePending}
				if err := s.db.Create(&source).Error; err != nil {
					t.Fatal(err)
				}
				prepared, err = followDelivery(&source, old)
			default:
				f := model.FediverseFollower{AccountID: s.author.ID, ActorID: bob, Inbox: old}
				if kind == "shared" {
					f.SharedInbox = bob + "/previous-shared"
				}
				if err := s.db.Create(&f).Error; err != nil {
					t.Fatal(err)
				}
				prepared, err = articleDelivery(&s.post, "Create")
			}
			if err != nil || prepared == nil || len(prepared.rows) != 1 {
				t.Fatal(err, prepared)
			}
			doc := map[string]any{"id": bob, "inbox": dest}
			if kind == "shared" {
				dest = bob + "/moved-shared"
				doc["endpoints"] = map[string]any{"sharedInbox": dest}
			}
			if _, err := storeRemoteActorDocument(bob, doc); err != nil {
				t.Fatal(err)
			}
			if err := s.db.Transaction(prepared.storeIn); err != nil {
				t.Fatal(err)
			}
			deliverDueActivities()
			if got := r.received(activity); len(got) != 1 || "http://"+r.destinations[0] != dest {
				t.Errorf("%s delivered to %v, want %s", activity, r.destinations, dest)
			}
		})
	}
}

func TestPostgresDeliveredNoteWithdrawal(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	follower := r.actor("ann")
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: follower, Inbox: follower + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	p := model.RemotePost{Kind: "fediverse", AuthorID: bob, AuthorHandle: "@bob@" + r.host(), ObjectID: bob + "/post", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	id := carol + "/note"
	parent := model.Comment{RemotePostID: &p.ID, RemoteID: &id, Source: "activitypub", RemoteAuthorURL: carol, Content: "parent"}
	child := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, ReplyTo: &parent.ID, Content: "answer"}
	for _, c := range []*model.Comment{&parent, &child} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := federateComment(child.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	object := publishedCommentID(&child, nil)
	deliverDueActivities()
	if len(r.received("Create")) != 2 {
		t.Fatal(r.destinations)
	}
	if err := deleteCommentAndWithdraw(parent, nil); err != nil {
		t.Fatal(err)
	}
	var promoted model.Comment
	if err := s.db.Take(&promoted, "id=?", child.ID).Error; err != nil || promoted.ReplyTo != nil {
		t.Fatal(err)
	}
	if _, err := model.PruneUnusedRemoteActors(t.Context(), s.db, time.Now().Add(60*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	result := s.db.Model(&model.RemoteActor{}).Where("id=?", carol).Update("inbox", carol+"/moved")
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatal("lost withdrawal address", result.Error)
	}
	// Even an earlier successful delivery cannot override a later block.
	blocked := r.actor("blocked")
	if err := s.db.Create(&model.RemoteActor{ID: blocked, Inbox: blocked + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.DeliveredNote{DeliveryID: uuid.NewString(), AccountID: s.reader.ID, ObjectID: object, Recipients: []string{blocked}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: blocked}).Error; err != nil {
		t.Fatal(err)
	}
	if err := deleteCommentAndWithdraw(promoted, nil); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var left int64
	if err := s.db.Model(&model.DeliveredNote{}).Count(&left).Error; err != nil || left != 0 {
		t.Fatal(left, err)
	}
	deletes := r.received("Delete")
	if len(deletes) != 3 || len(r.destinations) != 5 {
		t.Fatalf("withdrawal %s: %v", object, r.destinations)
	}
	for _, d := range deletes {
		if activitypub.ID(d["object"]) != object {
			t.Fatalf("wrong tombstone: %v", d)
		}
	}
	for _, path := range []string{"/users/ann/inbox", "/users/bob/inbox", "/users/carol/moved"} {
		if !slices.Contains(r.destinations[2:], r.host()+path) {
			t.Fatalf("missing %s: %v", path, r.destinations)
		}
	}
}

func TestPostgresInFlightNoteWithdrawal(t *testing.T) {
	for _, timing := range []string{"before acknowledgment", "after acknowledgment", "refused", "lost response", "not written"} {
		t.Run(timing, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob, carol := r.actor("bob"), r.actor("carol")
			p := model.RemotePost{Kind: "fediverse", AuthorID: bob, ObjectID: bob + "/post", PublishedAt: time.Now()}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			id := carol + "/note"
			parent := model.Comment{RemotePostID: &p.ID, RemoteID: &id, Source: "activitypub", RemoteAuthorURL: carol, Content: "parent"}
			child := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, ReplyTo: &parent.ID, Content: "answer"}
			for _, c := range []*model.Comment{&parent, &child} {
				if err := s.db.Create(c).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := federateComment(child.ID, "Create"); err != nil {
				t.Fatal(err)
			}
			object := publishedCommentID(&child, nil)
			var row model.FediverseDelivery
			if err := s.db.Take(&row, "object_id=? AND inbox=?", object, carol+"/inbox").Error; err != nil {
				t.Fatal(err)
			}
			withdraw := func() {
				t.Helper()
				var promoted model.Comment
				if err := s.db.Take(&promoted, "id=?", child.ID).Error; err != nil || promoted.ReplyTo != nil {
					t.Fatal(err, promoted.ReplyTo)
				}
				if err := deleteCommentAndWithdraw(promoted, nil); err != nil {
					t.Fatal(err)
				}
			}
			client := &http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
				// The same error before writing anything and after delivery
				// requires different withdrawal recipients.
				if timing == "not written" {
					if err := deleteCommentAndWithdraw(parent, nil); err != nil {
						t.Fatal(err)
					}
					return nil, io.ErrUnexpectedEOF
				}
				resp, err := http.DefaultTransport.RoundTrip(req)
				if err != nil {
					return resp, err
				}
				if err := deleteCommentAndWithdraw(parent, nil); err != nil {
					t.Fatal(err)
				}
				if timing == "before acknowledgment" {
					withdraw()
				}
				if timing == "lost response" {
					resp.Body.Close()
					return nil, io.ErrUnexpectedEOF
				}
				if timing == "refused" {
					resp.StatusCode = 403
				}
				return resp, nil
			})}
			deliverActivity(client, &row)
			created := 1
			if timing == "not written" {
				created = 0
			}
			if len(r.received("Create")) != created || len(r.destinations) != created || created == 1 && r.destinations[0] != r.host()+"/users/carol/inbox" {
				t.Fatal(r.destinations)
			}
			if timing != "before acknowledgment" {
				var pending []model.FediverseDelivery
				if err := s.db.Find(&pending, "object_id=?", object).Error; err != nil || len(pending) != 1 || pending[0].Inbox != bob+"/inbox" || pending[0].Failed || pending[0].Attempts != 0 {
					t.Fatalf("replacement %v %+v", err, pending)
				}
				withdraw()
			}
			deliverDueActivities()
			deletes := r.received("Delete")
			want := 2
			if timing == "refused" || timing == "not written" {
				want = 1
			}
			recipients := r.destinations[created:]
			if len(deletes) != want || !slices.Contains(recipients, r.host()+"/users/bob/inbox") || slices.Contains(recipients, r.host()+"/users/carol/inbox") != (want == 2) {
				t.Errorf("withdrawals %v", r.destinations)
			}
			for _, d := range deletes {
				if activitypub.ID(d["object"]) != object {
					t.Errorf("wrong generation %v", d)
				}
			}
			var left int64
			if err := s.db.Model(&model.DeliveredNote{}).Count(&left).Error; err != nil || left != 0 {
				t.Error(left, err)
			}
		})
	}
}

func TestPostgresRestoredRemoteRootPage(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	p := model.RemotePost{ObjectID: bob + "/note", AuthorID: bob, Kind: model.FollowKindFediverse, Visibility: model.AudiencePublic, Content: "post", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	root := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "deleted root"}
	id := carol + "/answer"
	remote := model.Comment{RemotePostID: &p.ID, RemoteID: &id, RemoteAuthorURL: carol, ReplyTo: &root.ID, Source: "activitypub", Content: "remote"}
	local := model.Comment{RemotePostID: &p.ID, AccountID: &s.author.ID, ReplyTo: &remote.ID, Content: "surviving answer"}
	for _, c := range []*model.Comment{&root, &remote, &local} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteCommentAndWithdraw(root, nil); err != nil {
		t.Fatal(err)
	}

	deliverDueActivities()
	for _, spam := range []bool{true, false} {
		var current model.Comment
		if err := s.db.Take(&current, "id=?", remote.ID).Error; err != nil {
			t.Fatal(err)
		}
		if ok, err := setCommentSpam(current, spam, "", nil); err != nil || !ok {
			t.Fatal(spam, err)
		}
		deliverDueActivities()
	}
	acts := r.received("Create")
	if len(acts) == 0 {
		t.Fatal(r.destinations)
	}
	note := acts[len(acts)-1].Embedded("object")
	path, _, _ := strings.Cut(strings.TrimPrefix(note.String("url"), publicBaseURL()), "#")
	if !strings.Contains(note.String("content"), local.Content) {
		t.Fatal(note)
	}
	code, body, _ := s.page(t, "GET", path, "", nil)
	if path != "/replies/"+local.ID || code != 200 || !strings.Contains(body, local.Content) {
		t.Fatalf("delivered %s status %d want member page %s", path, code, local.ID)
	}
}

func TestPostgresMigratedParentOrder(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob, carol := r.actor("bob"), r.actor("carol")
	x, y := bob+"/inbox", carol+"/inbox"
	for _, actor := range []string{bob, carol} {
		if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: actor, Inbox: actor + "/inbox"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := federateArticle(&s.post, "Create"); err != nil {
		t.Fatal(err)
	}
	var row model.FediverseDelivery
	if err := s.db.Take(&row, "inbox=?", x).Error; err != nil {
		t.Fatal(err)
	}
	if err := discardDelivery(row.ID); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.inboxByUser = map[string]string{"carol": x}
	r.mu.Unlock()
	s.inbox(t, r, "carol", map[string]any{"id": carol + "/update", "type": "Update", "actor": carol, "object": map[string]any{"id": carol, "type": "Person"}})
	deliverDueActivities()
	if len(r.received("Create")) != 1 || r.destinations[0] != strings.TrimPrefix(x, "http://") {
		t.Fatal(r.destinations, y)
	}
	c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "after parent"}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(c.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var pending int64
	if err := s.db.Model(&model.FediverseDelivery{}).Where("parent_object_id=?", row.ObjectID).Count(&pending).Error; err != nil || pending != 0 || len(r.received("Create")) != 2 {
		t.Errorf("parent then child: %v, %d pending: %v", r.destinations, pending, err)
	}
}

func TestPostgresPrunedMixedModeration(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	save := func(record any) {
		t.Helper()
		if err := s.db.Create(record).Error; err != nil {
			t.Fatal(err)
		}
	}
	post := func(name, parent string, root *string) model.RemotePost {
		p := model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: bob, ObjectID: bob + "/" + name, ThreadRootID: root, InReplyTo: parent, PublishedAt: time.Now()}
		save(&p)
		return p
	}
	root := post("root", "", nil)
	p := post("parent", root.ObjectID, &root.ID)
	first := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "first response"}
	save(&first)
	id := bob + "/remote"
	remote := model.Comment{RemotePostID: &p.ID, RemoteID: &id, RemoteAuthorURL: bob, Source: "activitypub", ReplyTo: &first.ID, Content: "moderated remote"}
	save(&remote)
	middle := post("middle", id, &root.ID)
	child := post("child", middle.ObjectID, &root.ID)
	// Only the moderated branch needs the old discussion ID. Unrelated
	// replies should still expire or become independent discussions.
	sibling := post("unrelated", root.ObjectID, &root.ID)
	independent := post("independent", root.ObjectID, &root.ID)
	save(&model.Comment{AccountID: &s.reader.ID, RemotePostID: &independent.ID, Content: "independent response"})
	answer := model.Comment{AccountID: &s.reader.ID, RemotePostID: &child.ID, Content: "moderated descendant"}
	save(&answer)
	if err := federateComment(answer.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	original := publishedCommentID(&answer, nil)
	check := func(visible bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", "/@morgan", "", nil)
		if code != 200 || strings.Contains(body, answer.Content) != visible {
			t.Errorf("profile %d want visible %t", code, visible)
		}
		want := 404
		if visible {
			want = 200
		}
		if code, _, _ := s.get(t, strings.TrimPrefix(publishedCommentID(&answer, nil), publicBaseURL()), activitypub.ContentType); code != want {
			t.Errorf("object %d want %d", code, want)
		}
		if code, _, _ := s.page(t, "GET", "/replies/"+answer.ID, "", nil); code != want {
			t.Errorf("reply page %d want %d", code, want)
		}
	}
	s.app.Get("/ap/comments/:id/:generation", fediverseComment)
	check(true)
	if ok, err := setCommentSpam(remote, true, "", nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	check(false)
	for range 2 {
		if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
			t.Fatal(err)
		}
		var expired, retained int64
		if err := s.db.Model(&model.RemotePost{}).Where("id IN ?", []string{root.ID, sibling.ID}).Count(&expired).Error; err != nil || expired != 0 {
			t.Fatalf("root or unrelated sibling still present: %d, %v", expired, err)
		}
		if err := s.db.Take(&model.RemotePost{}, "id=? AND thread_root_id IS NULL", independent.ID).Error; err != nil {
			t.Fatalf("independent discussion: %v", err)
		}
		if err := s.db.Model(&model.RemotePost{}).Where("id IN ? AND thread_root_id=?", []string{p.ID, middle.ID, child.ID}, root.ID).Count(&retained).Error; err != nil || retained != 3 {
			t.Fatalf("retained %d of 3 posts in the moderated branch: %v", retained, err)
		}
		check(false)
	}
	if err := s.db.Take(&remote, "id=?", remote.ID).Error; err != nil || !remote.IsSpam {
		t.Fatal(remote.IsSpam, err)
	}
	if ok, err := setCommentSpam(remote, false, "", nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.db.Take(&answer, "id=?", answer.ID).Error; err != nil || answer.FederationGeneration != 1 || len(queuedPayloads(t, s.db, "Create", publishedCommentID(&answer, nil))) == 0 || len(queuedPayloads(t, s.db, "Delete", original)) == 0 {
		t.Errorf("generation %d %v", answer.FederationGeneration, err)
	}
	check(true)
}
