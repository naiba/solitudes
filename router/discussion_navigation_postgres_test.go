//go:build postgres_test

package router

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresDiscussionCopyWindow(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	now := time.Now()
	root := model.RemotePost{AuthorID: bob, ObjectID: bob + "/root", Kind: model.FollowKindFediverse, PublishedAt: now}
	save := func(v any) {
		t.Helper()
		if err := s.db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	save(&root)
	post := model.RemotePost{AuthorID: bob, ObjectID: bob + "/copy", Kind: model.FollowKindFediverse, ThreadRootID: &root.ID, PublishedAt: now, Attachments: `[{"url":"https://example.org/beans.jpg","name":"Green beans"}]`, Content: "unmoderated copy", Title: "Article headline"}
	save(&post)
	cm := model.Comment{RemotePostID: &root.ID, RemoteID: &post.ObjectID, RemoteAuthorURL: bob, Source: "activitypub", Content: "specific answer", CreatedAt: now}
	save(&cm)
	for _, kind := range []string{"like", "announce"} {
		save(&model.RemoteReaction{AccountID: s.reader.ID, PostID: post.ID, Kind: kind, ActivityID: newActivityID(s.reader.ID), CreatedAt: now})
	}
	save(&model.RemoteReaction{AccountID: s.author.ID, PostID: post.ID, Kind: "like", ActivityID: newActivityID(s.author.ID), CreatedAt: now})
	var posts []model.RemotePost
	var comments []model.Comment
	for i := 0; i <= maxDiscussionEntries; i++ {
		at := now.Add(time.Duration(i+1) * time.Second)
		posts = append(posts, model.RemotePost{AuthorID: bob, ObjectID: fmt.Sprintf("%s/post/%d", bob, i), Kind: model.FollowKindFediverse, ThreadRootID: &root.ID, PublishedAt: at})
		comments = append(comments, model.Comment{AccountID: &s.reader.ID, RemotePostID: &root.ID, CreatedAt: at, Content: "other answer"})
	}
	check := func(label, postID, commentID string) {
		t.Helper()
		entries, err := discussionWindow(s.db, &root, s.reader.ID, postID, commentID)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, e := range entries {
			if e.Anchor == "d-"+cm.ID && e.Title == post.Title && e.ReactPost == post.ID && e.Liked && e.Boosted && len(e.Attachments) == 1 {
				found++
			}
			if e.Anchor == "d-"+post.ID {
				t.Error(label, "unmerged post")
			}
		}
		if found != 1 {
			t.Error(label, "merged entries", found)
		}
	}
	save(posts[:499])
	save(comments[:499])
	check("boundary", "", "")
	save(posts[499:])
	check("comment only", "", "")
	save(comments[499:])
	check("post only", post.ID, "")
	code, _, back := s.page(t, "GET", "/following/posts/"+post.ID, "reader-session", nil)
	if code != 302 || !strings.HasSuffix(back, "#d-"+cm.ID) {
		t.Fatal(code, back)
	}
	action := "/following/posts/" + post.ID + "/react"
	for _, kind := range []string{"like", "announce", ""} {
		code, body, _ := s.page(t, "GET", strings.Split(back, "#")[0], "reader-session", nil)
		if code != 200 || strings.Count(body, post.Title) != 1 || strings.Count(body, "specific answer") != 1 || strings.Contains(body, "unmoderated copy") || !strings.Contains(body, "Green beans") {
			t.Fatal("merged content", code, back)
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		forms := doc.Find(`#d-` + cm.ID + ` form[action="` + action + `"]`)
		if forms.Length() != 2 {
			t.Fatal("forms", forms.Length())
		}
		if kind == "" {
			if forms.Find(`button[aria-pressed=true]`).Length() != 0 {
				t.Error("still pressed")
			}
			break
		}
		form := forms.Has(`input[value="` + kind + `"]`)
		values := url.Values{}
		form.Find("input").Each(func(_ int, x *goquery.Selection) { values.Set(x.AttrOr("name", ""), x.AttrOr("value", "")) })
		if values.Get("undo") != "1" || form.Find("button").AttrOr("aria-pressed", "") != "true" {
			t.Fatal(kind, values)
		}
		code, _, back = s.page(t, "POST", action, "reader-session", values)
		if code != 303 || !strings.HasSuffix(back, "#d-"+cm.ID) {
			t.Fatal(code, back)
		}
	}
	var left []model.RemoteReaction
	if err := s.db.Where("post_id=?", post.ID).Find(&left).Error; err != nil || len(left) != 1 || left[0].AccountID != s.author.ID || countDeliveries(t, s.db, "Undo", post.ObjectID) != 2 {
		t.Error(err, left)
	}
}

func TestPostgresDiscussionGeneration(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	root := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/root"}, &s.reader)
	cm := sendPrivate(t, s, &s.reader, model.Comment{RemotePostID: &root.ID, FederationGeneration: 2})
	want := map[string]string{"d-" + cm.ID: ""}
	for _, suffix := range []string{"", "/g1", "/g2", "/g3", "/g0", "/bad"} {
		child := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/answer" + suffix, ThreadRootID: &root.ID, InReplyTo: commentObjectID(cm.ID) + suffix}, &s.reader)
		parent := ""
		if suffix == "" || suffix == "/g1" || suffix == "/g2" {
			parent = "d-" + cm.ID
		}
		want["d-"+child.ID] = parent
	}
	entries, err := loadDiscussion(s.db, &root, s.reader.ID)
	if err != nil || len(entries) != len(want) {
		t.Fatal(err, len(entries))
	}
	for _, entry := range entries {
		if parent, ok := want[entry.Anchor]; !ok || entry.ParentAnchor != parent {
			t.Error(entry.Anchor, entry.ParentAnchor, parent)
		}
		delete(want, entry.Anchor)
	}
	if len(want) > 0 {
		t.Fatal("missing entries", want)
	}
}

func TestPostgresDeletedDiscussionRoot(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	now := time.Now()
	root := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/root", DeletedAt: &now}, &s.reader)
	sendPrivate(t, s, &s.reader, model.Comment{RemotePostID: &root.ID, Content: "history preserved"})
	if err := s.db.Create(&model.RemoteReaction{AccountID: s.reader.ID, PostID: root.ID, Kind: "like", ActivityID: newActivityID(s.reader.ID), CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	child := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/child", ThreadRootID: &root.ID, Content: "live child"}, &s.reader)
	path := "/following/posts/" + child.ID
	code, body, _ := s.page(t, "GET", "/following/posts/"+root.ID, "reader-session", nil)
	if code != 200 || !strings.Contains(body, "history preserved") || !strings.Contains(body, "discussion-deleted") || strings.Contains(body, root.ID+"/react") || strings.Contains(body, `data-testid="following-reply-form"`) || !strings.Contains(body, path+"?reply_post="+child.ID) {
		t.Error("deleted root actions", code)
	}
	code, body, _ = s.page(t, "GET", path, "reader-session", nil)
	if code != 200 || !strings.Contains(body, `name="discussion" value="`+child.ID+`"`) {
		t.Fatal("child form", code)
	}
	code, _, back := s.page(t, "POST", path+"/reply", "reader-session", url.Values{"discussion": {child.ID}, "content": {"still valid"}})
	if code != 303 {
		t.Fatal(code)
	}
	if code, body, _ := s.page(t, "GET", strings.Split(back, "#")[0], "reader-session", nil); code != 200 || !strings.Contains(body, "still valid") {
		t.Error("missing child answer", code)
	}
}

func TestPostgresHeldConversationForm(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	cm := sendPrivate(t, s, &s.reader, model.Comment{DirectTo: bob, Content: "held", IsSpam: true})
	path := "/following/private/c/c-" + cm.ID
	values := url.Values{"content": {"keep draft"}, "answer": {cm.ID}}
	for _, method := range []string{"GET", "POST"} {
		var data url.Values
		if method == "POST" {
			data = values
		}
		code, body, _ := s.page(t, method, path+map[string]string{"POST": "/reply"}[method], "reader-session", data)
		if code != 200 || !strings.Contains(body, "private-sent-held") || strings.Contains(body, "private-conversation-form") || method == "POST" && (!strings.Contains(body, "keep draft") || !strings.Contains(body, "readonly")) {
			t.Error(method, code)
		}
	}
	if changed, err := setConversationCommentSpam(cm, false, nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if code, body, _ := s.page(t, "GET", path, "reader-session", nil); code != 200 || !strings.Contains(body, "private-conversation-form") {
		t.Error(code)
	}
	if code, _, _ := s.page(t, "POST", path+"/reply", "reader-session", values); code != 303 {
		t.Error(code)
	}
}

func TestPostgresMergedReplyAfterRootWithdrawal(t *testing.T) {
	for _, theme := range []string{"indie", "cactus", "folio"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			r := newFollowableServer(t)
			followBob(t, s, r)
			bob := r.actor("bob")
			root := model.RemotePost{AuthorID: bob, ObjectID: bob + "/root", Kind: "fediverse", PublishedAt: time.Now()}
			if err := s.db.Create(&root).Error; err != nil {
				t.Fatal(err)
			}
			child := model.RemotePost{AuthorID: bob, ObjectID: bob + "/copy", Kind: "fediverse", ThreadRootID: &root.ID, PublishedAt: time.Now(), Content: "Surviving answer"}
			if err := s.db.Create(&child).Error; err != nil {
				t.Fatal(err)
			}
			for _, row := range []any{&model.RemotePostOrigin{PostID: child.ID, Source: bob, ReceivedAt: time.Now()}, &model.Comment{RemotePostID: &root.ID, RemoteID: &child.ObjectID, RemoteAuthorURL: bob, Source: "activitypub", Content: "Surviving answer"}, &model.Comment{RemotePostID: &root.ID, AccountID: &s.reader.ID, Content: "My earlier comment"}} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := withdrawRemoteObject(root.ObjectID, &model.RemoteActor{ID: bob}); err != nil {
				t.Fatal(err)
			}
			path := "/following/posts/" + child.ID
			link := path + "?reply_post=" + child.ID
			code, body, _ := s.page(t, "GET", "/following/posts/"+root.ID, "reader-session", nil)
			if code != 200 || !strings.Contains(body, link) || strings.Count(body, "Surviving answer") != 1 || strings.Contains(body, "reply_post="+root.ID) {
				t.Errorf("merged discussion %d live=%t", code, strings.Contains(body, link))
			}
			code, body, _ = s.page(t, "GET", link, "reader-session", nil)
			if code != 200 || !strings.Contains(body, `data-testid="following-reply-form"`) {
				t.Fatal("child form", code)
			}
			code, _, _ = s.page(t, "POST", path+"/reply", "reader-session", url.Values{"discussion": {child.ID}, "content": {"new child reply"}})
			if code != 303 {
				t.Fatal(code)
			}
			var c model.Comment
			if err := s.db.Take(&c, "content=?", "new child reply").Error; err != nil || derefOrEmpty(c.RemotePostID) != child.ID || c.ReplyTo != nil {
				t.Fatal(err, c.ID)
			}
		})
	}
}

func TestPostgresSentReplyAfterMessageLoss(t *testing.T) {
	for _, action := range []string{"remove", "withdraw"} {
		t.Run(action, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			n := r.note("bob", "request", "Private request", false)
			n["to"] = []string{actorID(s.reader.ID)}
			s.inbox(t, r, "bob", map[string]any{"id": bob + "/create", "actor": bob, "type": "Create", "object": n})
			var p model.RemotePost
			if err := s.db.Take(&p, "object_id=?", n["id"]).Error; err != nil {
				t.Fatal(err)
			}
			path := "/following/private/c/p-" + p.ID
			if code, _, _ := replyFromConversationPage(t, s, path, "Sent history"); code != 303 {
				t.Fatal(code)
			}
			deliverDueActivities()
			_, body, _ := s.page(t, "GET", path, "reader-session", nil)
			answer := conversationAnswer.FindStringSubmatch(body)
			if answer == nil || answer[1] == p.ID {
				t.Fatal("not answering sent reply")
			}
			if action == "remove" {
				if code, _, _ := s.page(t, "POST", "/following/private/"+p.ID+"/remove", "reader-session", url.Values{}); code != 303 {
					t.Fatal(code)
				}
			} else {
				s.inbox(t, r, "bob", map[string]any{"id": bob + "/delete", "actor": bob, "type": "Delete", "object": p.ObjectID})
			}
			for _, method := range []string{"GET", "POST"} {
				var values url.Values
				target := path
				if method == "POST" {
					values = url.Values{"answer": {answer[1]}, "content": {"Preserve this draft"}}
					target += "/reply"
				}
				code, body, _ := s.page(t, method, target, "reader-session", values)
				if code != 200 || !strings.Contains(body, "Sent history") || strings.Contains(body, "private-conversation-form") || strings.Contains(body, "/following/posts/"+p.ID) || method == "POST" && (!strings.Contains(body, "Preserve this draft") || !strings.Contains(body, "readonly")) {
					t.Error(method, code, strings.Contains(body, "private-conversation-form"), strings.Contains(body, "/following/posts/"+p.ID))
				}
			}
			deliverDueActivities()
			if len(r.received("Create")) != 1 {
				t.Fatal(r.destinations)
			}
		})
	}
}

func TestPostgresMultilineMessageLimits(t *testing.T) {
	for _, mode := range []string{"discussion", "direct", "conversation"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			bob := r.actor("bob")
			p := receivePrivate(t, s, model.RemotePost{AuthorID: bob, ObjectID: bob + "/question", Content: "Question"}, &s.reader)
			for _, ending := range []string{"\r\n", "\n"} {
				for _, size := range []int{4999, 5000, 5001, 0} {
					content := " \r\n "
					if size > 0 {
						content = strings.Repeat("文", size-5) + "a" + ending + ending + "bc"
					}
					want := strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
					values := url.Values{"content": {content}}
					path := "/following/posts/" + p.ID + "/reply"
					switch mode {
					case "direct":
						path = "/following/private/new"
						values.Set("recipients", bob)
					case "conversation":
						path = "/following/private/c/p-" + p.ID + "/reply"
						values.Set("answer", p.ID)
					}
					var before int64
					if err := s.db.Model(&model.Comment{}).Count(&before).Error; err != nil {
						t.Fatal(err)
					}
					code, body, _ := s.page(t, "POST", path, "reader-session", values)
					var saved []model.Comment
					if err := s.db.Order("created_at").Find(&saved).Error; err != nil {
						t.Fatal(err)
					}
					if size == 0 || size > 5000 {
						if len(saved) != int(before) || code == 303 || size > 5000 && !strings.Contains(body, want) {
							t.Errorf("invalid %q %d status %d draft=%t", ending, size, code, strings.Contains(body, want))
						}
						continue
					}
					if code != 303 || len(saved) != int(before)+1 || saved[len(saved)-1].Content != want {
						t.Errorf("%q %d status %d saved %d", ending, size, code, len(saved))
					}
				}
			}
		})
	}
}

func TestPostgresDiscussionTitleEdits(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	bob := r.actor("bob")
	for _, kind := range []string{"Article", "Page"} {
		t.Run(kind, func(t *testing.T) {
			rootNote := r.note("bob", kind+"-root", "Discussion root", true)
			s.inbox(t, r, "bob", map[string]any{"type": "Create", "id": bob + "/create/" + kind, "actor": bob, "object": rootNote})
			var root model.RemotePost
			if err := s.db.Take(&root, "object_id=?", rootNote["id"]).Error; err != nil {
				t.Fatal(err)
			}
			note := r.note("bob", kind, "Original text", true)
			note["type"], note["name"], note["inReplyTo"] = kind, "First title", root.ObjectID
			send := func(action, revision string, object map[string]any) {
				t.Helper()
				object["updated"] = revision
				s.inbox(t, r, "bob", map[string]any{"type": action, "id": bob + "/" + kind + "/" + revision, "actor": bob, "object": object})
			}
			send("Create", "2026-01-01T00:00:00Z", note)
			var post model.RemotePost
			if err := s.db.Take(&post, "object_id=?", note["id"]).Error; err != nil {
				t.Fatal(err)
			}
			// A thread fetch attaches an existing timeline object to this discussion.
			r.selfReplies[root.ObjectID] = []any{post.ObjectID}
			if err := fetchThread(t.Context(), &root); err != nil {
				t.Fatal(err)
			}
			cm := model.Comment{RemotePostID: &root.ID, RemoteID: &post.ObjectID, RemoteAuthorURL: bob, Source: "activitypub", Content: "Original text", RemoteUpdatedAt: post.RemoteUpdatedAt}
			if err := s.db.Create(&cm).Error; err != nil {
				t.Fatal(err)
			}
			check := func(title, text string) {
				t.Helper()
				if err := s.db.Take(&model.RemotePost{}, "id=? AND title=? AND content=?", post.ID, title, text).Error; err != nil {
					t.Fatalf("expected timeline copy with title %q and body %q: %v", title, text, err)
				}
				entries, err := loadDiscussion(s.db, &root, s.reader.ID)
				if err != nil || len(entries) != 1 {
					t.Fatalf("merged entries %d: %v", len(entries), err)
				}
				entry := entries[0]
				if entry.Anchor != "d-"+cm.ID || entry.ReactPost != post.ID || entry.Title != title || strings.Count(string(entry.HTML), text) != 1 {
					t.Fatalf("want %q and %q on original comment, got %+v", title, text, entry)
				}
			}
			check("First title", "Original text")
			send("Update", "2026-01-03T00:00:00Z", map[string]any{"id": post.ObjectID, "name": "Edited title"})
			check("Edited title", "Original text")
			send("Update", "2026-01-02T00:00:00Z", map[string]any{"id": post.ObjectID, "type": kind, "name": "Late title", "content": "Late text"})
			// Only the title is stale. The body is newer than the original body.
			check("Edited title", "Late text")
			send("Update", "2026-01-04T00:00:00Z", map[string]any{"id": post.ObjectID, "type": kind, "content": "Edited text"})
			check("Edited title", "Edited text")
			send("Update", "2026-01-05T00:00:00Z", map[string]any{"id": post.ObjectID, "type": kind, "name": ""})
			check("", "Edited text")
			send("Update", "2026-01-03T12:00:00Z", map[string]any{"id": post.ObjectID, "type": kind, "name": "Stale title", "content": "Stale text"})
			check("", "Edited text")
		})
	}
}
