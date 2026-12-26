//go:build postgres_test

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/google/uuid"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/webmention"
)

func TestPostgresPublicCommentsRefreshArticleWebmentions(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	source := publicBaseURL() + articlePathOf(&s.post) + "/v1"
	now := time.Now().UTC().Truncate(time.Microsecond)
	jobs := []model.OutgoingWebmention{}
	for _, name := range []string{"active", "old-slug", "removed", "backoff", "failed", "no-endpoint", "in-flight"} {
		target := "https://blog.example/" + name
		job := model.OutgoingWebmention{Source: source, Target: target, ArticleID: &s.post.ID, Status: "sent", SentAt: &now, Attempts: 2, NextAttemptAt: now}
		switch name {
		case "old-slug":
			job.Source += "-old"
		case "backoff":
			job.Status = "pending"
			job.NextAttemptAt = now.Add(time.Hour)
			job.LocalFailureSince = &now
		case "failed":
			job.Status = "failed"
		case "no-endpoint":
			job.Status = "no_endpoint"
		case "in-flight":
			job.Status = "pending"
			job.SentAt = nil
		}
		if name != "removed" {
			if err := s.db.Create(&model.SentWebmention{ArticleID: s.post.ID, Target: target}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := s.db.Create(&job).Error; err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	if err := s.db.Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	var inFlight model.OutgoingWebmention
	if err := s.db.Take(&inFlight, "target LIKE ?", "%in-flight").Error; err != nil {
		t.Fatal(err)
	}
	read := func() model.OutgoingWebmention {
		t.Helper()
		var row model.OutgoingWebmention
		if err := s.db.Take(&row, "target=?", "https://blog.example/active").Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	if code, id := postComment(t, s, "[extra link](https://unrelated.example/)"); code != 200 || id == "" {
		t.Fatalf("comment %d", code)
	}
	pending := read()
	if pending.Status != "pending" || pending.Attempts != 0 || !pending.NextAttemptAt.After(now) || pending.NextAttemptAt.After(now.Add(5*time.Minute)) || pending.SentAt == nil {
		t.Fatalf("expected one delayed refresh of a previously sent article link: %+v", pending)
	}
	if outgoingWebmentionCurrent(&inFlight) {
		t.Error("a stale in-flight result could swallow the update")
	}
	var due model.OutgoingWebmention
	if err := s.db.Take(&due, "id=?", inFlight.ID).Error; err != nil || !due.NextAttemptAt.Equal(inFlight.NextAttemptAt) || due.Attempts != inFlight.Attempts {
		t.Fatalf("discussion traffic must not postpone a due retry: %+v %v", due, err)
	}
	if code, id := postComment(t, s, "another comment"); code != 200 || id == "" {
		t.Fatalf("second comment %d", code)
	}
	if row := read(); !row.NextAttemptAt.Equal(pending.NextAttemptAt) || !row.UpdatedAt.Equal(pending.UpdatedAt) {
		t.Fatal("another comment postponed the queued refresh")
	}
	var count int64
	if err := s.db.Model(&model.OutgoingWebmention{}).Count(&count).Error; err != nil || count != int64(len(jobs)) {
		t.Fatalf("unexpected targets: %d %v", count, err)
	}
	for _, before := range jobs {
		if before.ID == pending.ID || before.ID == inFlight.ID {
			continue
		}
		var after model.OutgoingWebmention
		if err := s.db.Take(&after, "id=?", before.ID).Error; err != nil || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("unrelated job changed: %s %v", before.Target, err)
		}
	}
	if err := s.db.Model(&pending).Update("status", "sent").Error; err != nil {
		t.Fatal(err)
	}
	solitudes.System.Config().Federation.WebmentionDisabled = true
	if code, _ := postComment(t, s, "paused"); code != 200 || read().Status != "sent" {
		t.Errorf("paused %d", code)
	}
	solitudes.System.Config().Federation.WebmentionDisabled = false
	solitudes.System.Config().Akismet = "unavailable"
	if code, id := postComment(t, s, "withheld"); code != 200 || id != "" || read().Status != "sent" {
		t.Fatalf("unreviewed comment refreshed article: %d %s", code, id)
	}
	solitudes.System.Config().Akismet = ""
	var held model.Comment
	if err := s.db.Take(&held, "content=? AND is_spam", "withheld").Error; err != nil {
		t.Fatal(err)
	}
	for _, hide := range []bool{false, true, false} {
		if changed, err := setCommentSpam(held, hide, "", nil); err != nil || !changed || read().Status != "pending" {
			t.Fatalf("moderation hide=%v: %v %v", hide, changed, err)
		}
		held.IsSpam = hide
		if err := s.db.Model(&pending).Update("status", "sent").Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteCommentAndWithdraw(held, nil); err != nil || read().Status != "pending" {
		t.Fatalf("delete: %v", err)
	}
}

func TestPostgresDirectWebmentionReply(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/{slug}", article)
	w := model.Webmention{ArticleID: s.post.ID, Source: "https://writer.example/reply?a=1&b=2", URL: "https://unrelated.example/claimed", Target: publicBaseURL() + articlePathOf(&s.post), Type: "reply", Status: "verified", AuthorName: "Robin", Content: "Remote reply", NextCheckAt: time.Now()}
	if err := s.db.Create(&w).Error; err != nil {
		t.Fatal(err)
	}
	reply := func(id string) (int, string) {
		return postArticleComment(t, s, map[string]any{"webmention_id": id, "content": "My answer [a link](https://extra.example/test)"})
	}
	doc := func(path, session string, want int) *goquery.Document {
		t.Helper()
		code, body, _ := s.page(t, http.MethodGet, path, session, nil)
		html, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if code != want || err != nil {
			t.Fatalf("GET %s: %d, want %d: %v", path, code, want, err)
		}
		return html
	}
	if got := doc(articlePathOf(&s.post), "reader-session", 200).Find("#comment-list [data-webmention-id]").AttrOr("data-webmention-id", ""); got != w.ID {
		t.Errorf("no targeted reply button: %q", got)
	}
	if code, _ := reply(uuid.NewString()); code != 404 {
		t.Fatalf("unknown reference: %d", code)
	}
	if code, _ := postArticleComment(t, s, map[string]any{"content": "ambiguous", "webmention_id": w.ID, "reply_to": uuid.NewString()}); code != 400 {
		t.Fatalf("two destinations: %d", code)
	}
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "writer.example"}
	if err := s.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	if code, _ := reply(w.ID); code != 404 {
		t.Fatalf("blocked source: %d", code)
	}
	if err := s.db.Delete(&block).Error; err != nil {
		t.Fatal(err)
	}
	other := createWebmentionArticle(t, s.db, "another-post", model.VisibilityPublic, false)
	for _, change := range []map[string]any{{"article_id": other.ID}, {"status": "pending"}, {"is_spam": true}, {"held_while_closed": true}, {"type": "like"}, {"type": "mention"}, {"remote_actor_id": "https://writer.example/user"}} {
		if err := s.db.Model(&model.Webmention{}).Where("id=?", w.ID).Updates(change).Error; err != nil {
			t.Fatal(err)
		}
		if code, _ := reply(w.ID); code != 404 {
			t.Fatalf("%v: %d", change, code)
		}
		if err := s.db.Save(&w).Error; err != nil {
			t.Fatal(err)
		}
	}
	solitudes.System.Config().Federation.WebmentionDisabled = true
	if code, _ := reply(w.ID); code != 404 {
		t.Fatalf("paused: %d", code)
	}
	solitudes.System.Config().Federation.WebmentionDisabled = false
	solitudes.System.Config().Akismet = "unavailable"
	if code, id := reply(w.ID); code != 200 || id != "" {
		t.Fatalf("held: %d %s", code, id)
	}
	solitudes.System.Config().Akismet = ""
	var cm model.Comment
	if err := s.db.Take(&cm, "article_id=? AND is_spam", s.post.ID).Error; err != nil {
		t.Fatal(err)
	}
	path := "/replies/" + cm.ID
	doc(path, "author-session", 404)
	var count int64
	if err := s.db.Model(&model.OutgoingWebmention{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unexpected jobs %d: %v", count, err)
	}
	check := func(visible bool) {
		t.Helper()
		var rows []model.OutgoingWebmention
		if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Target != w.Source || rows[0].Source != publicBaseURL()+path || derefOrEmpty(rows[0].CommentID) != cm.ID || rows[0].Status != "pending" {
			t.Fatalf("reply notification %+v %v", rows, err)
		}
		entry := doc(articlePathOf(&s.post), "author-session", 200).Find("#comment-" + cm.ID)
		if got := entry.Find("[data-testid=comment-permalink]").AttrOr("href", ""); entry.Length() != 0 && got != articlePathOf(&s.post)+"#comment-"+cm.ID {
			t.Fatalf("public human link: %q", got)
		}
		parentLink := entry.Find("[data-testid=comment-parent-link]")
		if visible != (parentLink.AttrOr("href", "") == articlePathOf(&s.post)+"#comment-"+w.ID) || visible && parentLink.Text() != "@Robin" || !visible && strings.Contains(entry.Text(), "Robin") {
			t.Fatalf("parent visibility %v: %s", visible, entry.Text())
		}
		if visible {
			html := doc(path, "", 200)
			if html.Find(".h-entry a.u-in-reply-to").AttrOr("href", "") != w.Source || html.Find(".h-entry .e-content a:not(.mention)").AttrOr("href", "") != externalLink("https://extra.example/test") || !strings.Contains(html.Find(".e-content").Text(), "My answer") {
				t.Fatal("unverifiable source or arbitrary direct link")
			}
		} else {
			doc(path, "", 404)
			doc(path, "author-session", 404)
		}
		if err := s.db.Model(&rows[0]).Updates(map[string]any{"status": "sent", "sent_at": time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, hide := range []bool{false, true, false} {
		if changed, err := setCommentSpam(cm, hide, "", nil); err != nil || !changed {
			t.Fatalf("hide=%v: %v", hide, err)
		}
		cm.IsSpam = hide
		check(!hide)
	}
	for _, action := range []string{"hide", "show"} {
		if err := moderateWebmentionByID(w.ID, action, nil); err != nil {
			t.Fatal(err)
		}
		check(action == "show")
	}
	for _, visibility := range []model.ArticleVisibility{model.VisibilityPrivate, model.VisibilityPublic} {
		if code := save(articleForm(s.post, visibility, "go,web")); code != 200 {
			t.Fatalf("visibility %s: %d", visibility, code)
		}
		check(visibility == model.VisibilityPublic)
	}
	if err := deleteCommentAndWithdraw(cm, nil); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestPostgresWebmentionReplySourceChanges(t *testing.T) {
	s, _ := editorSite(t)
	s.pages.Get("/{slug}", article)
	target := publicBaseURL() + articlePathOf(&s.post)
	parent := model.Webmention{ArticleID: s.post.ID, Source: "https://writer.example/response", Target: target, Type: "reply", Status: "verified", AuthorName: "Robin", Content: "original", NextCheckAt: time.Now()}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	code, id := postArticleComment(t, s, map[string]any{"webmention_id": parent.ID, "content": "An immediate answer."})
	if code != 200 || id == "" {
		t.Fatalf("direct reply: %d %q", code, id)
	}
	check := func(want int, queued bool) {
		t.Helper()
		status, _, _ := s.page(t, http.MethodGet, "/replies/"+id, "", nil)
		if status != want {
			t.Fatalf("public reply: got %d, want %d", status, want)
		}
		var job model.OutgoingWebmention
		if err := s.db.Take(&job, "comment_id=?", id).Error; err != nil || job.Target != parent.Source || (job.Status == "pending") != queued {
			t.Fatalf("reply job, want pending=%v: %+v %v", queued, job, err)
		}
		if err := s.db.Model(&job).Updates(map[string]any{"status": "sent", "sent_at": time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	check(200, true)
	recheck := func(status int, body string) {
		t.Helper()
		client := &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != parent.Source {
				t.Fatalf("unexpected verification address %s", r.URL)
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		var current model.Webmention
		if err := s.db.Take(&current, "id=?", parent.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := verifyWebmention(client, &current); err != nil {
			t.Fatal(err)
		}
	}
	// Rechecking the same backlink must not create a notification loop.
	reply := `<article class="h-entry"><a class="u-in-reply-to" href="` + target + `">article</a><p class="e-content">edited</p></article>`
	recheck(503, "")
	check(200, false)
	recheck(200, reply)
	check(200, false)
	recheck(200, `<a href="`+target+`">just a link</a>`)
	check(404, true)
	recheck(200, reply)
	check(200, true)
	recheck(200, "backlink removed")
	check(404, true)
	if err := s.db.Take(&model.Comment{}, "id=?", id).Error; err != nil {
		t.Fatalf("lost local answer: %v", err)
	}
}

func TestPostgresWebmentionReplyWithdrawalOnDeletion(t *testing.T) {
	s, _ := editorSite(t)
	for _, remove := range []string{"parent", "article"} {
		parent := model.Webmention{ArticleID: s.post.ID, Source: "https://writer.example/" + remove, Target: publicBaseURL() + articlePathOf(&s.post), Type: "reply", Status: "verified", AuthorName: "Robin", NextCheckAt: time.Now()}
		if err := s.db.Create(&parent).Error; err != nil {
			t.Fatal(err)
		}
		code, id := postArticleComment(t, s, map[string]any{"webmention_id": parent.ID, "content": "My answer"})
		if code != 200 || id == "" {
			t.Fatalf("post: %d", code)
		}
		res := s.db.Model(&model.OutgoingWebmention{}).Where("comment_id=?", id).Updates(map[string]any{"status": "sent", "sent_at": time.Now()})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatal("missing original notification", res.Error)
		}
		if remove == "parent" {
			if err := deleteWebmentionByID(parent.ID, nil); err != nil {
				t.Fatal(err)
			}
		} else if err := deleteArticleByID(&s.author, s.post.ID, nil); err != nil {
			t.Fatal(err)
		}
		var job model.OutgoingWebmention
		if err := s.db.Take(&job, "comment_id=?", id).Error; err != nil || job.Status != "pending" || job.Target != parent.Source {
			t.Fatalf("%s withdrawal: %+v %v", remove, job, err)
		}
		if code, _, _ := s.page(t, http.MethodGet, "/replies/"+id, "author-session", nil); code != 404 {
			t.Fatalf("%s deleted: %d", remove, code)
		}
	}
}

func TestPostgresWebmentionCommentPermalink(t *testing.T) {
	s, _ := notificationSite(t)
	endpoint := newTestRouter()
	endpoint.Post(webmentionPath, receiveWebmention)
	root := model.Comment{AccountID: &s.author.ID, ArticleID: &s.post.ID, Content: "Original reply"}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	answer := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, ReplyTo: &root.ID, Content: "A **public** response", Markdown: true}
	if err := s.db.Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	path := "/replies/" + answer.ID
	target := publicBaseURL() + path
	code, body, _ := s.page(t, "GET", path, "", nil)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if code != 200 || err != nil || doc.Find(".h-entry .e-content strong").Text() != "public" || doc.Find(".u-in-reply-to").AttrOr("href", "") != publicBaseURL()+"/replies/"+root.ID || doc.Find(`link[rel="webmention"]`).AttrOr("href", "") != webmentionEndpointURL() {
		t.Fatalf("permalink %d: %v %.500s", code, err, body)
	}
	if article, parent, err := localObjectFor(target); err != nil || parent == nil || parent.ID != answer.ID || article == nil || article.ID != s.post.ID {
		t.Fatalf("ActivityPub address: %+v %+v %v", article, parent, err)
	}
	source := &webmentionSource{pages: map[string]string{}, status: map[string]int{}}
	server := httptest.NewServer(source)
	defer server.Close()
	for _, invalid := range []string{target + "?thread=" + answer.ID, publicBaseURL() + "/replies/" + uuid.NewString(), target + "/other", "https://foreign.example" + path} {
		if status, _ := postWebmention(t, endpoint, server.URL+"/response", invalid); status != 400 {
			t.Errorf("accepted invalid target %s (%d)", invalid, status)
		}
	}
	for _, link := range []string{publicBaseURL() + articlePathOf(&s.post), target} {
		source.pages["/response"] = `<div class="h-entry"><a class="u-in-reply-to" href="` + link + `">reply</a><p class="e-content">Blog answer</p></div>`
		if status, body := postWebmention(t, endpoint, server.URL+"/response", target); status != 202 {
			t.Fatalf("queue %d: %s", status, body)
		}
		verifyDueWebmentions(server.Client())
		var mentions []model.Webmention
		if err := s.db.Where("article_id=?", s.post.ID).Find(&mentions).Error; err != nil {
			t.Fatal(err)
		}
		if link != target {
			if len(mentions) != 0 {
				t.Fatalf("article backlink verified a reply to a comment: %+v", mentions)
			}
		} else if len(mentions) != 1 || mentions[0].Target != target || derefOrEmpty(mentions[0].TargetCommentID) != answer.ID || mentions[0].Type != "reply" || mentions[0].Status != "verified" {
			t.Fatalf("reply not bound to its comment: %+v", mentions)
		}
	}
	var notice model.NotificationDelivery
	if err := s.db.Take(&notice, "recipient=? AND origin='reaction'", s.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if link, err := notificationPath(s.db, &s.reader, &notice); err != nil || !strings.HasSuffix(link, "#comment-"+notice.EventID) {
		t.Fatalf("recipient link %q %v", link, err)
	}
	if err := s.db.Model(&root).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if link, err := notificationPath(s.db, &s.reader, &notice); err != nil || link != "" {
		t.Fatalf("hidden Webmention leaked: %q %v", link, err)
	}
	if code, _, _ := s.page(t, "GET", path, "author-session", nil); code != 404 {
		t.Errorf("hidden reply leaked through permalink: %d", code)
	}
	if status, _ := postWebmention(t, endpoint, server.URL+"/again", target); status != 400 {
		t.Errorf("hidden reply accepted: %d", status)
	}
}

func TestPostgresCommentProtocolIdentity(t *testing.T) {
	s, _ := notificationSite(t)
	remote := newFollowableServer(t)
	note := remote.note("bob", "blog-answer", "Signed answer", true)
	note["inReplyTo"] = articleObjectIDOf(&s.post)
	blog := model.Webmention{ArticleID: s.post.ID, Source: note["url"].(string), Target: publicBaseURL() + articlePathOf(&s.post), Type: "reply", Status: "verified", AuthorName: "Blog author", Content: "Blog copy", NextCheckAt: time.Now()}
	if err := s.db.Create(&blog).Error; err != nil {
		t.Fatal(err)
	}
	if err := recountArticleComments(s.db, s.post.ID); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var post model.Article
		if err := s.db.Take(&post, "id=?", s.post.ID).Error; err != nil || int(post.CommentNum) != want {
			t.Fatalf("stored total: %d, want %d (%v)", post.CommentNum, want, err)
		}
		pg, err := discussionPage(s.db, &post, 1, 20, nil)
		if err != nil || pg.TotalRecord != want || len(post.Comments) != want {
			t.Fatalf("discussion: %+v, want %d (%v)", pg, want, err)
		}
		notices, err := readerNotifications(s.db, &s.author)
		if err != nil || len(notices) != want {
			t.Fatalf("notices: %+v, want %d (%v)", notices, want, err)
		}
	}
	check(1)
	s.inbox(t, remote, "bob", map[string]any{"actor": remote.actor("bob"), "id": remote.actor("bob") + "/create-blog-answer", "type": "Create", "object": note})
	check(1)
	var signed model.Comment
	if err := s.db.Take(&signed, "remote_id=?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := discussionPage(s.db, &s.post, 1, 20, &signed.ID); err != nil || len(s.post.Comments) != 1 || s.post.Comments[0].Content != "Signed answer" {
		t.Fatalf("original was not preferred: %+v %v", s.post.Comments, err)
	}
	// A non-authoritative page URL or a display name must not merge identities.
	blog.ID, blog.Source, blog.URL = "", "https://elsewhere.example/another", note["url"].(string)
	if err := s.db.Create(&blog).Error; err != nil {
		t.Fatal(err)
	}
	if err := recountArticleComments(s.db, s.post.ID); err != nil {
		t.Fatal(err)
	}
	check(2)
	if changed, err := setCommentSpam(signed, true, "", nil); err != nil || !changed {
		t.Fatalf("hold: %t %v", changed, err)
	}
	check(1)
}

func TestPostgresCommentVerificationOnArticle(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			s.pages.Get("/{slug}", article)
			posted := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			source := "https://journal.example/notes/reply?bird=small&color=blue"
			blog := model.Webmention{ArticleID: s.post.ID, Source: source, Target: publicBaseURL() + articlePathOf(&s.post), URL: "https://untrusted.example/alias", AuthorName: "林间博客", Status: "verified", Type: "reply", Content: "A blog response", NextCheckAt: posted, CreatedAt: posted.Add(-time.Hour)}
			if err := s.db.Create(&blog).Error; err != nil {
				t.Fatal(err)
			}
			comment := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, WebmentionID: &blog.ID, Markdown: true, Content: "One **particular** answer", CreatedAt: posted, Version: 1}
			if err := s.db.Create(&comment).Error; err != nil {
				t.Fatal(err)
			}
			for i := range 21 {
				if err := s.db.Create(&model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "Another reply", CreatedAt: posted.Add(-time.Minute * time.Duration(i+1)), Version: 1}).Error; err != nil {
					t.Fatal(err)
				}
			}
			path := "/replies/" + comment.ID
			original, _ := url.Parse(publicBaseURL() + path)
			for _, slug := range []string{s.post.Slug, "renamed-article"} {
				if err := s.db.Model(&s.post).Updates(map[string]any{"slug": slug, "content": "Original article text\n\n```access:private\nHidden paragraph\n```"}).Error; err != nil {
					t.Fatal(err)
				}
				code, body, location := s.page(t, "GET", path+"?thread="+blog.ID+"&comment_page=1", "", nil)
				doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
				if code != 200 || location != "" || err != nil {
					t.Fatalf("GET site verification: %d %s %v", code, location, err)
				}
				canonical := doc.Find("link[rel=canonical]").AttrOr("href", "")
				if canonical != publicBaseURL()+"/"+slug || strings.Contains(doc.Find(`meta[name="robots"]`).AttrOr("content", ""), "noindex") || !strings.Contains(doc.Find("#article-body").Text(), "Original article text") || strings.Contains(body, "Hidden paragraph") {
					t.Fatalf("canonical=%s or content visibility incorrect for %s", canonical, slug)
				}
				if doc.Find(".h-entry").Length() != 1 || doc.Find(".h-entry").AttrOr("id", "") != "comment-"+comment.ID || doc.Find(".h-entry .e-content strong").Text() != "particular" || doc.Find("#comment-list").AttrOr("data-comment-focus", "") != comment.ID || doc.Find("[data-testid=comment-entry]").Length() != 3 {
					t.Fatalf("wrong comment page or h-entry: %d entries, %s", doc.Find("[data-testid=comment-entry]").Length(), doc.Find(".h-entry").Text())
				}
				response := webmention.Inspect([]byte(body), original, source)
				if response == nil || response.Type != webmention.TypeReply || response.URL != original.String() || response.AuthorName != s.reader.Nickname || response.Published == nil || !response.Published.Equal(posted) || !strings.Contains(response.Content, "One particular answer") || strings.Contains(response.Content, "Original article") || strings.Contains(response.Content, "Another reply") {
					t.Fatalf("microformats parser picked the wrong entry: %+v", response)
				}
				if got := webmention.Inspect([]byte(body), original, blog.URL); got != nil {
					t.Fatalf("unverified claimed URL exposed as a backlink: %+v", got)
				}
				if code, body, _ := s.page(t, "GET", "/"+slug, "", nil); code != 200 || !strings.Contains(body, "h-entry") || strings.Contains(body, "One particular answer") {
					t.Fatalf("regular first page no longer independent: %d", code)
				}
			}
		})
	}
}

func TestPostgresArticleCommentFragmentBacklink(t *testing.T) {
	s := newFollowingTestSite(t, "cactus")
	endpoint := newTestRouter()
	endpoint.Post(webmentionPath, receiveWebmention)
	cm := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "Local comment"}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	another := createWebmentionArticle(t, s.db, "elsewhere", model.VisibilityPublic, false)
	address := publicBaseURL() + articlePathOf(&s.post)
	anchor := "#comment-" + cm.ID
	source := &webmentionSource{pages: map[string]string{}, status: map[string]int{}}
	server := httptest.NewServer(source)
	defer server.Close()
	for _, target := range []string{address + "#comment-invalid", address + "#comment-" + uuid.NewString(), publicBaseURL() + articlePathOf(&another) + anchor, publicBaseURL() + "/replies/" + cm.ID + anchor} {
		if status, _ := postWebmention(t, endpoint, server.URL+"/entry", target); status != 400 {
			t.Fatalf("unverified target %q: %d", target, status)
		}
	}
	for _, link := range []string{address, address + "#comment-" + uuid.NewString(), address + anchor} {
		source.pages["/entry"] = `<article class="h-entry"><a class="u-in-reply-to" href="` + link + `">Original</a><p class="e-content">Reply from the blog</p></article>`
		if code, body := postWebmention(t, endpoint, server.URL+"/entry", address+anchor); code != 202 {
			t.Fatalf("POST: %d %s", code, body)
		}
		verifyDueWebmentions(server.Client())
		var verified []model.Webmention
		if err := s.db.Where("status='verified'").Find(&verified).Error; err != nil {
			t.Fatal(err)
		}
		if link != address+anchor {
			if len(verified) != 0 {
				t.Fatalf("wrong fragment verified: %+v", verified)
			}
		} else if len(verified) != 1 || derefOrEmpty(verified[0].TargetCommentID) != cm.ID || verified[0].Target != link || verified[0].Type != "reply" {
			t.Fatalf("wrong target: %+v", verified)
		}
	}
	if err := s.db.Model(&cm).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if code, _ := postWebmention(t, endpoint, server.URL+"/new", address+anchor); code != 400 {
		t.Fatal("hidden target still accepts backlinks")
	}
}
