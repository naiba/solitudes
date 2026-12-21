//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresArticleLikes(t *testing.T) {
	for _, name := range []string{"indie", "folio", "cactus"} {
		t.Run(name, func(t *testing.T) {
			s := readerInteractionSite(t, name)
			themes, err := theme.LoadThemes("resource/themes")
			if err != nil {
				t.Fatal(err)
			}
			model.SyncThemeConfig(solitudes.System.Config(), themes)
			if err := s.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
				t.Fatal(err)
			}
			old := activeOIDCProvider
			t.Cleanup(func() { activeOIDCProvider = old })
			app := newApp()
			request := func(path, token string, form url.Values) *httptest.ResponseRecorder {
				method := "GET"
				if form != nil {
					method = "POST"
				}
				req := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Origin", "https://example.test")
				req.Header.Set("Accept", "text/html")
				req.Header.Set("Accept-Language", "en")
				if token != "" {
					req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
				}
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				return w
			}
			page := func(path, token string) *goquery.Document {
				t.Helper()
				w := request(path, token, nil)
				if w.Code != 200 {
					t.Fatalf("%s returned %d", path, w.Code)
				}
				doc, err := goquery.NewDocumentFromReader(w.Body)
				if err != nil {
					t.Fatal(err)
				}
				return doc
			}
			note := model.Article{AuthorID: &s.author.ID, Slug: "short-note", Content: "Welcome!", Version: 1, ObjectType: "Note", Visibility: model.VisibilityPublic, TemplateID: solitudes.ArticleTemplateID}
			if err := s.db.Create(&note).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Model(&s.author).Update("directory_hidden", false).Error; err != nil {
				t.Fatal(err)
			}
			circle := page("/readers/", "")
			for _, sel := range []string{".circle-feed-item img.reader-avatar", ".reader-card img.reader-avatar", "[data-testid=reader-count]"} {
				if circle.Find(sel).Length() == 0 {
					t.Errorf("reader circle missing %s", sel)
				}
			}
			if page("/notes/", "").Find("[data-testid=note-byline] img.note-author-avatar").Length() == 0 {
				t.Error("note author is missing their avatar")
			}
			if err := s.db.Create(&model.ArticleLike{AccountID: s.reader.ID, ArticleID: note.ID}).Error; err != nil {
				t.Fatal(err)
			}
			archive := page("/notes/", "")
			if archive.Find("h1").First().Text() != "Notes" || !strings.Contains(archive.Find("a[href='/short-note#article-like']").Text(), "1") {
				t.Errorf("wrong note heading or missing like count on archive")
			}
			if err := s.db.Where("article_id=?", note.ID).Delete(&model.ArticleLike{}).Error; err != nil {
				t.Fatal(err)
			}
			cm := model.Comment{AccountID: &s.author.ID, ArticleID: &s.post.ID, Content: "Discussion", Version: 1}
			if err := s.db.Create(&cm).Error; err != nil {
				t.Fatal(err)
			}
			{
				if err := s.db.Model(&s.post).Updates(map[string]any{"comment_num": 1, "read_num": 1}).Error; err != nil {
					t.Fatal(err)
				}
				doc := page(articlePathOf(&s.post), "")
				facts := doc.Find("[data-testid=article-reactions]")
				if got := doc.Find("#comments [data-testid=article-comment-count]").Text(); got != "1" || doc.Find("#article-like a[href='#reply'], #article-like [data-testid=article-comment-count]").Length() != 0 {
					t.Errorf("comment count should be in the discussion heading, got %q", got)
				}
				order := doc.Find("#article-body, #article-like, [data-testid=article-author-card], #comments, #reply, [data-testid=comment-entry]").Map(func(_ int, el *goquery.Selection) string { return el.AttrOr("data-testid", el.AttrOr("id", "")) })
				if strings.Join(order, ",") != "article-body,article-like,article-author-card,comments,comment-form,comment-entry" || doc.Find("#article-like [data-testid=article-share]").Length() != 1 {
					t.Errorf("wrong reading order or missing share: %v", order)
				}
				if doc.Find("[data-report-kind]").Length() != 0 || doc.Find("#report-dialog").Length() != 0 {
					t.Error("guest sees report controls")
				}
				if name == "indie" && (!strings.Contains(facts.Text(), "1 view") || strings.Contains(facts.Text(), "1 views") || doc.Find(".article-facts time:not(.dt-updated)").Length() != 0) {
					t.Errorf("expected a singular view count without a second publication date: %q", facts.Text())
				}
			}
			action := func(token, op string, want int) {
				t.Helper()
				form := url.Values{"id": {s.post.ID}, "generation": {"0"}, "action": {op}}
				if strings.HasSuffix(op, "comment") {
					form.Set("comment", cm.ID)
					form.Set("comment_generation", "0")
				}
				if op == "quote" {
					form.Set("body", "A response")
				}
				if w := request("/api/article-interaction", token, form); w.Code != want {
					t.Fatalf("%s: %d want %d", op, w.Code, want)
				} else if op == "mute" || op == "unmute" {
					if got := w.Header().Get("Location"); got != articlePathOf(&s.post)+"#discussion-tools" {
						t.Errorf("after %s the reader should see the new setting, got %q", op, got)
					}
				}
			}
			if doc := page(articlePathOf(&s.post), "reader-session"); doc.Find(".comment-actions button[value=save_comment]").Length() != 1 || doc.Find(".comment-actions button[value=announce_comment],.comment-actions button[value=quote_comment]").Length() != 0 {
				t.Error("reader should be able to save a comment without publishing it")
			}
			if doc := page(articlePathOf(&s.post), "author-session"); doc.Find(".comment-actions button[value=announce_comment],.comment-actions button[value=quote_comment]").Length() != 2 || doc.Find("[data-testid=article-author-card] .author-card-body").Children().First().AttrOr("class", "") != "author-card-name" {
				t.Error("publisher controls missing or duplicate author heading")
			}
			for _, op := range []string{"save", "mute", "like_comment", "save_comment"} {
				action("reader-session", op, 303)
				action("reader-session", op, 303)
			}
			for _, op := range []string{"announce", "quote", "announce_comment", "quote_comment"} {
				action("reader-session", op, 403)
			}
			if doc := page(articlePathOf(&s.post), "reader-session"); doc.Find("[data-testid=comment-like-count]").First().Text() != "1" || doc.Find("button[value=unsave],button[value=unmute],button[value=unlike_comment]").Length() != 3 || doc.Find("button[value=announce],button[value=quote]").Length() != 0 {
				t.Fatal("reader actions or counts are incorrect")
			}
			if hint := page(articlePathOf(&s.post), "reader-session").Find("#comment-reply-hint").Text(); !strings.Contains(hint, "muted notifications for this discussion") || strings.Contains(hint, "email you about replies") {
				t.Errorf("muted reader sees wrong notification hint: %s", hint)
			}
			if page("/following/saved", "reader-session").Find("a[href='"+articlePathOf(&s.post)+"']").Length() != 1 || page("/following/saved", "author-session").Find("a[href='"+articlePathOf(&s.post)+"']").Length() != 0 {
				t.Fatal("private save missing or exposed")
			}
			for _, item := range []struct{ path, selector, id string }{
				{articlePathOf(&s.post), "[data-testid=article-byline] [data-report-kind=article]", s.post.ID},
				{articlePathOf(&note), "[data-testid=article-byline] [data-report-kind=note]", note.ID},
				{"/notes/", "[data-testid=note-byline] [data-report-kind=note]", note.ID},
				{articlePathOf(&s.post), ".comment-actions [data-report-kind=comment]", cm.ID},
				{profilePath(&s.author), ".public-profile-header [data-report-kind=user]", s.author.ID},
			} {
				doc := page(item.path, "reader-session")
				if doc.Find(item.selector).AttrOr("data-report-id", "") != item.id || doc.Find("#report-dialog textarea[name=reason]").Length() != 1 {
					t.Errorf("missing report control for %s on %s", item.selector, item.path)
				}
				if page(item.path, "author-session").Find(item.selector).Length() != 0 {
					t.Errorf("self-report offered on %s", item.path)
				}
			}
			for _, op := range []string{"unsave", "unmute", "unlike_comment", "unsave_comment"} {
				action("reader-session", op, 303)
			}
			if hint := page(articlePathOf(&s.post), "reader-session").Find("#comment-reply-hint").Text(); !strings.Contains(hint, "email you about replies") {
				t.Errorf("unmuted reader sees wrong notification hint: %s", hint)
			}
			if page(articlePathOf(&s.post), "").Find("[data-testid=comment-like-count]").First().Text() != "0" {
				t.Fatal("comment like survives undo")
			}
			check := func(token, count, pressed string) {
				t.Helper()
				doc := page(articlePathOf(&s.post), token)
				bar := doc.Find("#article-like")
				copies := doc.Find(".remote-object-link")
				fediverse := bar.Find("details.remote-like")
				comment := bar.Find("a[href='#reply']")
				if s.post.DisableComment {
					if copies.Length()+fediverse.Length()+comment.Length() != 0 {
						t.Error("closed discussion offers to write a new comment or interact remotely")
					}
				} else if copies.Length() != 1 || fediverse.Find("code").Text() != articleObjectIDOf(&s.post) {
					t.Errorf("want one set of remote instructions after the article for %q, got %d", token, copies.Length())
				} else {
					if comment.Length() != 0 || doc.Find("#reply").Length() != 1 {
						t.Errorf("expected one form without an extra comment button for %q", token)
					}
					label := strings.ToLower(fediverse.ChildrenFiltered("summary").Text())
					if fediverse.Length() != 1 || fediverse.ParentsFiltered("details").Length() != 0 || !strings.Contains(label, "mastodon") || !strings.Contains(label, "like") || !strings.Contains(label, "comment") || fediverse.Find("button[type=button]").AttrOr("data-copy-text", "") != articleObjectIDOf(&s.post) {
						t.Errorf("remote likes and comments should be discoverable together for %q, got %q", token, label)
					}
				}
				if bar.Length() != 1 || bar.Prev().AttrOr("id", "") != "article-body" || bar.Closest("article").Length() != 1 {
					t.Errorf("interaction controls must immediately follow this article body")
				}
				if count != "0" && pressed != "" && bar.Find("button [data-testid=article-like-count]").Length() != 1 {
					t.Error("like total must stay with its action")
				}
				tools := doc.Find("#discussion-tools")
				if token != "" && (tools.Find("button[value=mute]").Length() != 1 || tools.Find("button[value=mute]").ParentsFiltered("details").Length() != 0 || tools.Find("[data-report-kind], textarea").Length() != 0 || tools.Find("button svg").Length() != 1) {
					t.Error("discussion heading should offer only a notification control")
				}
				if count != "0" && strings.Contains(doc.Find("[data-testid=article-reactions]").Text(), " likes") {
					t.Error("the article footer repeats the like count from the toolbar")
				}
				display := count
				if count == "0" {
					display = ""
				}
				if bar.Find("[data-testid=article-like-count]").Text() != display || bar.Find("form[action='/api/article-like'] button").AttrOr("aria-pressed", "") != pressed {
					t.Errorf("likes as %q: %q, expected %s and pressed %q", token, bar.Text(), count, pressed)
				}
				if token == "" && (bar.Find("form").Length() != 0 || bar.Find("a[href^='/login']").Length() != 1 || !strings.Contains(bar.Text(), articleObjectIDOf(&s.post))) {
					t.Error("missing local login or federated search, or anonymous write form")
				}
			}
			check("", "0", "")
			if err := s.db.Model(&s.author).Update("federation_paused_at", gorm.Expr("now()")).Error; err != nil {
				t.Fatal(err)
			}
			for _, token := range []string{"", "reader-session"} {
				doc := page(articlePathOf(&s.post), token)
				if doc.Find(".remote-object-link, .remote-like").Length() != 0 || doc.Find("#reply").Length() != 1 {
					t.Errorf("pausing federation must hide only the remote interaction links for %q", token)
				}
			}
			if err := s.db.Model(&s.author).Update("federation_paused_at", nil).Error; err != nil {
				t.Fatal(err)
			}
			form := url.Values{"id": {s.post.ID}, "generation": {"0"}, "action": {"like"}}
			const endpoint = "/api/article-like"
			if w := request(endpoint, "", form); w.Code != 302 {
				t.Errorf("anonymous request %d", w.Code)
			}
			for _, bad := range []url.Values{{}, {"id": {"bad"}, "action": {"like"}, "generation": {"0"}}, {"id": {s.post.ID}, "action": {"toggle"}, "generation": {"0"}}} {
				if w := request(endpoint, "reader-session", bad); w.Code != 400 {
					t.Errorf("bad request %d", w.Code)
				}
			}
			for range 2 {
				w := request(endpoint, "reader-session", form)
				if w.Code != 303 || w.Header().Get("Location") != articlePathOf(&s.post)+"#article-like" {
					t.Fatalf("local like: %d %q", w.Code, w.Header().Get("Location"))
				}
			}
			check("reader-session", "1", "true")
			check("author-session", "1", "false")
			check("", "1", "")
			if page("/account", "author-session").Find("[data-stat=likes]").Text() != "1" {
				t.Error("author dashboard missed like")
			}
			actor := model.RemoteActor{ID: "https://remote.example/users/reader"}
			like := activitypub.Object{"type": "Like", "actor": actor.ID, "id": actor.ID + "#likes/a", "object": articleObjectIDOf(&s.post)}
			for range 2 {
				if err := storeReaction(like, &actor); err != nil {
					t.Fatal(err)
				}
			}
			check("reader-session", "2", "true")
			// Different activity IDs are independently withdrawable. They still
			// represent a single favourite by the same actor on the same article.
			like["id"] = actor.ID + "#likes/b"
			if err := storeReaction(like, &actor); err != nil {
				t.Fatal(err)
			}
			check("reader-session", "2", "true")
			if doc := page("/account", "author-session"); doc.Find("[data-stat=likes]").Text() != "2" || doc.Find("[data-stat=notices]").Text() != "2" {
				t.Error("dashboard double-counted a favourite or missed a notification")
			}
			for i, key := range []string{"a", "b"} {
				undo := activitypub.Object{"type": "Undo", "actor": actor.ID, "object": actor.ID + "#likes/" + key}
				if err := undoActivity(undo, &actor); err != nil {
					t.Fatal(err)
				}
				check("reader-session", []string{"2", "1"}[i], "true")
			}
			if err := s.db.Model(&s.post).Update("disable_comment", true).Error; err != nil {
				t.Fatal(err)
			}
			if w := request(endpoint, "author-session", form); w.Code != 403 {
				t.Errorf("closed discussion accepted like: %d", w.Code)
			}
			check("reader-session", "1", "true")
			form.Set("action", "unlike")
			for range 2 {
				if w := request(endpoint, "reader-session", form); w.Code != 303 {
					t.Errorf("unlike: %d", w.Code)
				}
			}
			check("reader-session", "0", "")
			if doc := page("/account", "author-session"); doc.Find("[data-stat=likes]").Text() != "0" || doc.Find("[data-stat=notices]").Text() != "0" {
				t.Error("withdrawn likes still on dashboard")
			}
			if err := s.db.Model(&s.post).Updates(map[string]any{"visibility": model.VisibilityPrivate, "disable_comment": false}).Error; err != nil {
				t.Fatal(err)
			}
			form.Set("action", "like")
			if w := request(endpoint, "reader-session", form); w.Code != 404 {
				t.Errorf("hidden article accepted like: %d", w.Code)
			}
			if page(articlePathOf(&s.post), "author-session").Find("#article-like, .remote-object-link").Length() != 0 {
				t.Error("private article offers public likes")
			}
			form.Set("id", note.ID)
			form.Set("generation", "1")
			if w := request(endpoint, "reader-session", form); w.Code != 404 {
				t.Errorf("wrong generation accepted: %d", w.Code)
			}
			form.Set("generation", "0")
			if w := request(endpoint, "reader-session", form); w.Code != 303 || page(articlePathOf(&note), "reader-session").Find("#article-like [aria-pressed=true]").Length() != 1 {
				t.Error("public note like missing")
			}
			if err := s.db.Model(&note).Update("disable_comment", true).Error; err != nil {
				t.Fatal(err)
			}
			empty := page(articlePathOf(&note), "reader-session")
			if empty.Find("#discussion-tools button[value=mute]").Length() != 1 || empty.Find("#article-like button[value=unlike]").Length() != 1 || empty.Find("#comments, #reply, a[href='#comments'], a[href='#webmention-source']").Length() != 0 {
				t.Error("empty closed thread must keep notification and undo actions without dead discussion links")
			}
		})
	}
}

func TestPostgresConcurrentArticleLikes(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	other := otherTestConnection(t, s.db)
	like := model.ArticleLike{ArticleID: s.post.ID, AccountID: s.reader.ID}
	count := func(want int64) {
		t.Helper()
		var got int64
		if err := s.db.Model(&model.ArticleLike{}).Where("article_id=? AND account_id=?", like.ArticleID, like.AccountID).Count(&got).Error; err != nil || got != want {
			t.Fatalf("got %d likes, want %d: %v", got, want, err)
		}
	}
	for _, action := range []string{"like", "unlike"} {
		start, results := make(chan struct{}), make(chan error, 2)
		for _, db := range []*gorm.DB{s.db, other} {
			go func() {
				<-start
				_, err := saveArticleLike(db, like, 0, action)
				results <- err
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Errorf("concurrent %s: %v", action, err)
			}
		}
		if action == "like" {
			count(1)
		} else {
			count(0)
		}
	}

	// Another connection submits the public form while the author is
	// changing visibility. The locked read must see the committed change.
	tx := s.db.Begin()
	defer tx.Rollback()
	if err := tx.Model(&s.post).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	reading := make(chan struct{}, 1)
	if err := other.Callback().Query().Before("gorm:query").Register("test:article_visibility_read", func(q *gorm.DB) {
		if q.Statement.Table == "articles" {
			reading <- struct{}{}
		}
	}); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := saveArticleLike(other, like, 0, "like")
		result <- err
	}()
	select {
	case <-reading:
	case err := <-result:
		t.Fatalf("like skipped article lookup: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err, ok := (<-result).(*httpError); !ok || err.Code != http.StatusNotFound {
		t.Errorf("accepted a stale like after withdrawal: %v", err)
	}
	count(0)
}
