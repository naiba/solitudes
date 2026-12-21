//go:build postgres_test

package router

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/google/uuid"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresPublicCommentsRefreshArticleWebmentions(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	source := publicBaseURL() + articlePathOf(&s.post)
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
	if got := doc(articlePathOf(&s.post), "reader-session", 200).Find("#webmentions [data-webmention-id]").AttrOr("data-webmention-id", ""); got != w.ID {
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
		answer := doc(articlePathOf(&s.post), "author-session", 200).Find("#comment-" + cm.ID + " .comment-reply-context a")
		if visible != (answer.AttrOr("href", "") == path) {
			t.Fatalf("article reply context: visible=%v, got %q", visible, answer.Text())
		}
		if visible {
			html := doc(path, "", 200)
			if html.Find(".h-entry a.u-in-reply-to").AttrOr("href", "") != w.Source || html.Find(".e-content a").AttrOr("href", "") != externalLink("https://extra.example/test") || !strings.Contains(html.Find(".e-content").Text(), "My answer") {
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
