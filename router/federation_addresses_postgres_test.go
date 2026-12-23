//go:build postgres_test

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresWebmentionArticleAliases(t *testing.T) {
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := body.Load().(string)
		if strings.HasPrefix(page, "<") {
			w.Header().Set("Content-Type", "text/html")
		} else {
			w.Header().Set("Content-Type", "text/plain")
		}
		fmt.Fprint(w, page)
	}))
	defer server.Close()
	const old = "https://example.test/story"
	const current = old + "."
	notify := func(target string) {
		t.Helper()
		if status, msg := postWebmention(t, app, server.URL+"/reply", target); status != 202 {
			t.Fatalf("notify %s: %d %s", target, status, msg)
		}
	}
	var id string
	check := func(content string, want int) {
		t.Helper()
		body.Store(content)
		verifyDueWebmentions(server.Client())
		var rows []model.Webmention
		if err := db.Where("article_id=?", a.ID).Find(&rows).Error; err != nil || len(rows) != want {
			t.Errorf("%q rows %v want %d: %v", content, rows, want, err)
			return
		}
		if want == 0 {
			return
		}
		row := rows[0]
		if id == "" {
			id = row.ID
		}
		if row.ID != id || row.Status != "verified" || row.NeedsCheck {
			t.Errorf("lost identity %s: %+v", id, row)
		}
	}
	notify(old)
	check(replyEntryHTML(old, "first"), 1)
	before := a
	if err := db.Model(&a).Update("slug", "story.").Error; err != nil {
		t.Fatal(err)
	}
	if err := syncArticleRedirects(db, &before, &a); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Webmention{}).Where("id=?", id).Updates(webmentionRecheck()).Error; err != nil {
		t.Fatal(err)
	}
	check(replyEntryHTML(current, "renamed"), 1)
	notify(current)
	notify(old)
	check(replyEntryHTML(current, "latest"), 1)
	notify(old)
	notify(current)
	check("Read http://example.test/story", 1)
	notify(current)
	check("Read "+current, 1)
	createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	notify(current)
	check("Read "+old, 0)
	notify(old)
	body.Store(current)
	verifyDueWebmentions(server.Client())
	var n int64
	if err := db.Model(&model.Webmention{}).Count(&n).Error; err != nil || n != 0 {
		t.Errorf("accepted another article's trailing period: %d %v", n, err)
	}
}

func TestPostgresReactionSurvivesRename(t *testing.T) {
	s, r := newGroupMessageSite(t)
	actor := r.actor("bob")
	ref := articleObjectIDOf(&s.post)
	send := func(kind, id string, object string) {
		t.Helper()
		s.inbox(t, r, "bob", map[string]any{"id": id, "type": kind, "object": object, "actor": actor, "to": []string{activitypub.PublicAudience}})
	}
	for _, kind := range []string{"Like", "Announce"} {
		id := actor + "/activity#" + kind
		send(kind, id, ref)
		var first model.Webmention
		if err := s.db.Take(&first, "source=?", id).Error; err != nil {
			t.Fatal(err)
		}
		if first.ArticleVersion != 1 || first.Target != publicBaseURL()+articlePathOf(&s.post)+"/v1" {
			t.Fatalf("reaction version: %+v", first)
		}
		if err := moderateWebmentionByID(first.ID, "hide", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.db.Model(&s.post).Update("slug", "renamed-"+kind).Error; err != nil {
			t.Fatal(err)
		}
		send(kind, id, ref)
		var rows []model.Webmention
		if err := s.db.Where("source=?", id).Find(&rows).Error; err != nil || len(rows) != 1 || !rows[0].IsSpam || rows[0].ID != first.ID {
			t.Errorf("%s replay: %+v %v", kind, rows, err)
		}
		send("Undo", id+"-undo", id)
		send(kind, id, ref)
		var n int64
		if err := s.db.Model(&model.Webmention{}).Where("source=?", id).Count(&n).Error; err != nil || n != 0 {
			t.Errorf("undo replay %d %v", n, err)
		}
	}
}

func TestPostgresAdminIPv6Purge(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	var posts []model.RemotePost
	for _, ip := range []string{"2606:4700::1111", "2606:4700::1001"} {
		actor := "https://[" + ip + "]:8443/user"
		p := model.RemotePost{Kind: "fediverse", AuthorID: actor, ObjectID: actor + "/entry", Content: "entry-" + ip, PublishedAt: time.Now()}
		f := model.FollowedSource{AccountID: s.reader.ID, Target: actor, Kind: "fediverse", State: "active", Name: "entry-" + ip}
		for _, row := range []any{&p, &f} {
			if err := s.db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := addPostOrigin(p.ID, actor, "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		posts = append(posts, p)
	}
	for _, path := range []string{"following", "posts"} {
		code, body, _ := s.page(t, "GET", "/admin/fediverse/"+path+"?host=2606:4700::1111", "author-session", nil)
		if code != 200 || !strings.Contains(body, posts[0].Content) || strings.Contains(body, posts[1].Content) {
			t.Errorf("%s host filter %d", path, code)
		}
	}
	for _, tc := range []struct {
		host string
		want int
	}{{"[2606", 400}, {"2606:4700::1111", 200}} {
		code, body, _ := s.page(t, "POST", "/admin/fediverse/posts/purge", "author-session", url.Values{"host": {tc.host}})
		if code != tc.want || code == 200 && !strings.Contains(body, `"deleted":1`) {
			t.Errorf("purge %s %d %.100s", tc.host, code, body)
		}
	}
	var rows []model.RemotePost
	if err := s.db.Where("deleted_at IS NULL").Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != posts[1].ID || rows[0].Content != posts[1].Content {
		t.Fatalf("remaining posts %+v %v", rows, err)
	}
	var n int64
	if err := s.db.Model(&model.RemotePostOrigin{}).Where("post_id=?", posts[1].ID).Count(&n).Error; err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestPostgresPublishedCommentAddresses(t *testing.T) {
	s, r := newGroupMessageSite(t)
	if err := s.db.Create(&model.ArticleHistory{ArticleID: s.post.ID, Version: 1, Title: s.post.Title, Content: s.post.Content}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).Update("version", 2).Error; err != nil {
		t.Fatal(err)
	}
	p := model.RemotePost{Kind: "feed", ObjectID: "feed:original", PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	var root string
	for _, kind := range []string{"article", "root", "focused"} {
		cm := model.Comment{AccountID: &s.reader.ID, Account: &s.reader, Content: kind}
		if kind == "article" {
			cm.ArticleID, cm.Version = &s.post.ID, 1
		} else {
			cm.RemotePostID = &p.ID
			if root != "" {
				cm.ReplyTo = &root
			}
		}
		if err := s.db.Omit("Account").Create(&cm).Error; err != nil {
			t.Fatal(err)
		}
		if kind == "root" {
			root = cm.ID
		}
		var obj map[string]any
		var err error
		if kind == "article" {
			obj, err = commentObject(&cm, &s.post)
		} else {
			obj, err = conversationCommentObject(&cm)
		}
		if err != nil {
			t.Fatal(err)
		}
		ref := obj["url"].(string)
		if kind == "article" {
			want := publicBaseURL() + articlePathOf(&s.post) + "/v1#comment-" + cm.ID
			if ref != want || obj["id"] != commentObjectID(cm.ID) || obj["inReplyTo"] != articleObjectIDOf(&s.post) {
				t.Fatalf("wrong published comment addresses: %+v", obj)
			}
		}
		n := r.note("bob", kind, "reply to "+kind, true)
		n["inReplyTo"] = ref
		s.inbox(t, r, "bob", map[string]any{"id": r.actor("bob") + "/" + kind, "type": "Create", "actor": r.actor("bob"), "object": n})
		var saved model.Comment
		if err := s.db.Take(&saved, "remote_id=?", n["id"]).Error; err != nil || saved.Version != cm.Version || derefOrEmpty(saved.ReplyTo) != cm.ID || derefOrEmpty(saved.ArticleID) != derefOrEmpty(cm.ArticleID) || derefOrEmpty(saved.RemotePostID) != derefOrEmpty(cm.RemotePostID) {
			t.Errorf("%s parent %+v %v", ref, saved, err)
		}
		if kind != "root" {
			bad := strings.Replace(ref, "#comment-"+cm.ID, "#comment-other", 1)
			if a, c, err := localObjectFor(bad); err != nil || a != nil || c != nil {
				t.Errorf("mismatched fragment %s: %v", bad, err)
			}
			invalid := r.note("bob", kind+"-invalid", "Invalid comment target", true)
			invalid["inReplyTo"] = bad
			s.inbox(t, r, "bob", map[string]any{"id": r.actor("bob") + "/" + kind + "-invalid", "type": "Create", "actor": r.actor("bob"), "object": invalid})
			var count int64
			if err := s.db.Model(&model.Comment{}).Where("remote_id=?", invalid["id"]).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("invalid target %s stored %d replies: %v", bad, count, err)
			}
		}
	}
}

func TestPostgresArticleCommentAnchorTargets(t *testing.T) {
	s := newFediverseTestSite(t)
	post := model.Article{AuthorID: &s.author.ID, Slug: "提问?%#", TemplateID: s.post.TemplateID, ObjectType: "Question", Visibility: model.VisibilityPublic}
	if err := s.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{AccountID: &s.author.ID, ArticleID: &post.ID, Content: "Original comment", FederationGeneration: 2}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	reply := model.Comment{AccountID: &s.author.ID, Account: &s.author, ArticleID: &post.ID, ReplyTo: &parent.ID, Content: "Public answer"}
	if err := s.db.Omit("Account").Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	path := "/" + url.PathEscape(post.Slug)
	articleURL := publicBaseURL() + path
	anchor := "#comment-" + reply.ID
	ref := articleURL + anchor
	obj, err := commentObject(&reply, &post)
	if err != nil || obj["url"] != ref || obj["id"] != commentObjectID(reply.ID) || obj["inReplyTo"] != commentObjectID(parent.ID)+"/g2" {
		t.Fatalf("reply addresses: %+v, %v", obj, err)
	}
	if code, _, h := s.get(t, "/ap/comments/"+reply.ID, "text/html"); code != http.StatusFound || h.Get("Location") != path+anchor {
		t.Fatalf("HTML redirect: %d %q", code, h.Get("Location"))
	}
	notificationURL := articleURL + "?thread=" + reply.ID
	for _, target := range []string{ref, notificationURL, notificationURL + anchor, publicBaseURL() + "/replies/" + reply.ID} {
		a, c, err := localObjectFor(target)
		if err != nil || a == nil || a.ID != post.ID || c == nil || c.ID != reply.ID {
			t.Errorf("failed to locate %s: article=%v comment=%v err=%v", target, a, c, err)
		}
	}
	reject := func(target string) {
		t.Helper()
		if a, c, err := localObjectFor(target); err != nil || a != nil || c != nil {
			t.Errorf("invalid target %s: article=%v comment=%v err=%v", target, a, c, err)
		}
	}
	for _, target := range []string{
		publicBaseURL() + articlePathOf(&s.post) + anchor, "https://foreign.test" + path + anchor,
		articleURL + "#comment-", articleURL + "#comment-" + s.author.ID, ref + "/other",
		articleURL + "#comment-" + strings.ReplaceAll(reply.ID, "-", ""), articleURL + "?" + anchor,
		articleURL + "?focus=" + reply.ID + anchor, notificationURL + "#comment-" + parent.ID, notificationURL + "&thread=" + reply.ID + anchor,
		publicBaseURL() + "/replies/" + parent.ID + anchor,
	} {
		reject(target)
	}
	t.Run("article lookup failure", func(t *testing.T) {
		failReadsMentioning(t, s.db, "articles", post.Slug)
		if a, c, err := localObjectFor(ref); err == nil || a != nil || c != nil {
			t.Errorf("failed article lookup should be retried: article=%v comment=%v err=%v", a, c, err)
		}
	})
	for _, change := range []struct {
		comment *model.Comment
		field   string
		hidden  any
		visible any
	}{
		{&reply, "private", true, false},
		{&reply, "is_spam", true, false},
		{&reply, "held_while_closed", true, false},
		{&reply, "local_only", true, false},
		{&reply, "private_to", "https://remote.test/actor", ""},
		{&parent, "is_spam", true, false},
		{&parent, "article_id", s.post.ID, post.ID},
		{&parent, "private_to", "https://remote.test/actor", ""},
	} {
		if err := s.db.Model(change.comment).UpdateColumn(change.field, change.hidden).Error; err != nil {
			t.Fatal(err)
		}
		reject(ref)
		if err := s.db.Model(change.comment).UpdateColumn(change.field, change.visible).Error; err != nil {
			t.Fatal(err)
		}
	}
	if a, c, err := localObjectFor(ref); err != nil || a == nil || a.ID != post.ID || c == nil || c.ID != reply.ID {
		t.Fatalf("restored reply: article=%v comment=%v err=%v", a, c, err)
	}
	if err := s.db.Model(&post).UpdateColumn("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	reject(ref)
}

func TestPostgresSentenceEndingBacklink(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, "Read https://example.test/story.")
	}))
	defer server.Close()
	for _, taken := range []bool{false, true} {
		if taken {
			createWebmentionArticle(t, db, "story.", model.VisibilityPublic, false)
		}
		found, err := inspectWebmentionSource(t.Context(), server.Client(), &model.Webmention{ArticleID: a.ID, Source: server.URL, Target: "https://example.test/story"})
		if err != nil || (found != nil) == taken {
			t.Errorf("period belongs to a slug %v: %v %v", taken, found, err)
		}
	}
}
