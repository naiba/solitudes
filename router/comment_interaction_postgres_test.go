//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresCommentInteractions(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	root := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "Question", Version: 1}
	if err := s.db.Create(&root).Error; err != nil {
		t.Fatal(err)
	}
	c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, ReplyTo: &root.ID, Content: "An answer worth keeping", Version: 1}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	ref := publishedCommentID(&c, &s.post)
	post := func(action string, want int) {
		t.Helper()
		f := url.Values{"id": {s.post.ID}, "generation": {"0"}, "comment": {c.ID}, "comment_generation": {"0"}, "action": {action}, "body": {"My response"}}
		if code, body, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", f); code != want {
			t.Fatalf("%s = %d, want %d: %.160s", action, code, want, body)
		}
	}
	checkSaved := func(token string, visible bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", savedPostsPath, token, nil)
		if code != 200 || strings.Contains(body, c.Content) != visible || strings.Contains(body, articlePathOf(&s.post)+"#comment-"+c.ID) != visible {
			t.Fatalf("saved comment visibility for %s, want %v, status %d", token, visible, code)
		}
	}
	checkNotice := func(kind string, want int) {
		t.Helper()
		notices, err := readerNotifications(s.db, &s.author)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, item := range notices {
			if item.Kind == kind && strings.Contains(item.Link, "#comment-"+c.ID) {
				n++
			}
		}
		if n != want {
			t.Fatalf("wanted %d %s notices, got %+v", want, kind, notices)
		}
	}
	for range 2 {
		post("save_comment", 303)
	}
	checkNotice("comment_like", 0)
	checkSaved("reader-session", true)
	checkSaved("author-session", false)
	post("like_comment", 303)
	for range 2 {
		post("announce_comment", 303)
	}
	post("unlike_comment", 303)
	checkSaved("reader-session", true)
	checkNotice("comment_like", 0)
	checkNotice("repost", 1)
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "account_id=? AND activity LIKE 'Announce%' AND object_id=?", s.reader.ID, ref).Error; err != nil {
		t.Fatal(err)
	}
	checkBoost := func(want bool) {
		t.Helper()
		ok, err := interactionStillAllowed(&d)
		var n int64
		if err != nil || ok != want {
			t.Fatalf("queued boost: %t %v", ok, err)
		}
		if err := outboxEvents(s.db, &s.reader).Where("kind='announce' AND target=?", ref).Count(&n).Error; err != nil || (n == 1) != want || n > 1 {
			t.Fatalf("outbox: %d %v", n, err)
		}
	}
	checkBoost(true)
	for range 2 {
		post("unannounce_comment", 303)
	}
	checkBoost(false)
	checkNotice("repost", 0)
	post("announce_comment", 303)
	if ok, err := interactionStillAllowed(&d); err != nil || ok {
		t.Fatalf("revived previous activity: %v %v", ok, err)
	}
	if err := s.db.Model(&s.author).Update("quote_policy", "manual").Error; err != nil {
		t.Fatal(err)
	}
	post("quote_comment", 303)
	var g model.QuoteGrant
	if err := s.db.Take(&g, "target=? AND account_id=? AND state='pending'", ref, s.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	checkCard := func(visible bool) {
		t.Helper()
		q, err := loadQuote(s.db, g.Quote, false)
		if err != nil || q.article.Content != "My response" {
			t.Fatalf("lost quoting post: %v", err)
		}
		card, err := localQuotedPost(s.db, *q.OutgoingQuote)
		if err != nil || (card != nil) != visible || card != nil && (card.Text != c.Content || card.QuoteURL() != articlePathOf(&s.post)+"#comment-"+c.ID) {
			t.Fatalf("wrong quote card: %+v %v", card, err)
		}
	}
	checkCard(false)
	if err := decideQuote(&s.author, g.ID, "quote_approve"); err != nil {
		t.Fatal(err)
	}
	checkCard(true)
	checkNotice("quote", 1)
	// Two remote activities by one account and one local boost count twice.
	// A private save survives unlike, but must not enter any public counter.
	for _, source := range []string{"https://social.example/boost", "https://social.example/again"} {
		if err := s.db.Create(&model.CommentReaction{Kind: "announce", CommentID: c.ID, RemoteActorID: "https://social.example/writer", Source: &source}).Error; err != nil {
			t.Fatal(err)
		}
	}
	app := newTestRouter()
	app.Get("/api/v1/statuses/{id}", publicStatus)
	app.Get("/api/v1/statuses/{id}/{list}", publicStatus)
	read := func(path string, dest any) {
		t.Helper()
		r := httptest.NewRequest("GET", "https://example.test/api/v1/statuses/"+c.ID+path, nil)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), dest) != nil || strings.Contains(w.Body.String(), "saved") {
			t.Fatalf("comment status %s: %d %s", path, w.Code, w.Body)
		}
	}
	var status map[string]any
	read("", &status)
	if status["favourites_count"] != float64(0) || status["reblogs_count"] != float64(2) || status["quotes_count"] != float64(1) || status["uri"] != ref {
		t.Fatalf("wrong public figures: %v", status)
	}
	var quotes, boosts []interactionMember
	read("/quotes", &quotes)
	read("/reblogged_by", &boosts)
	if len(quotes) != 1 || articleObjectID(quotes[0].ID) != g.Quote || len(boosts) != 2 || boosts[0].URL != "https://social.example/writer" || boosts[1].ID != s.reader.ID {
		t.Fatalf("quotes %+v boosts %+v", quotes, boosts)
	}
	if ok, err := setCommentSpam(root, true, "", nil); !ok || err != nil {
		t.Fatalf("moderate: %v", err)
	}
	checkCard(false)
	checkBoost(false)
	checkSaved("reader-session", false)
	checkNotice("quote", 0)
	post("announce_comment", 404)
	post("quote_comment", 404)
	if ok, err := setCommentSpam(root, false, "", nil); !ok || err != nil {
		t.Fatalf("restore: %v", err)
	}
	post("announce_comment", 404)
	post("quote_comment", 404)
	checkBoost(false)
	checkCard(false)
	read("", &status)
	if status["reblogs_count"] != float64(0) || status["quotes_count"] != float64(0) || status["uri"] == ref {
		t.Fatalf("old interactions after restoration: %v", status)
	}
	// An explicit undo and a subsequent moderation withdrawal each
	// address their own Announce. Neither can cancel the other one.
	var undos []string
	if err := s.db.Model(&model.FediverseDelivery{}).Where("account_id=? AND object_id=? AND activity LIKE 'Undo%'", s.reader.ID, ref).Pluck("payload::jsonb->'object'->>'id'", &undos).Error; err != nil || len(undos) != 2 || undos[0] == undos[1] || undos[0] == "" || undos[1] == "" {
		t.Fatalf("wrong withdrawn activities: %v %v", undos, err)
	}
	if code := save(articleForm(s.post, model.VisibilityPrivate, "")); code != 200 {
		t.Fatalf("withdraw: %d", code)
	}
	checkSaved("reader-session", false)
}

func TestPostgresReaderCommentQuoteConsent(t *testing.T) {
	s := readerInteractionSite(t, "indie")
	verifyReader(t, s)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	c := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, ReaderReply: true, Content: "Reader contribution", Version: 1}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	ref := publishedCommentID(&c, &s.post)
	f := newFollowableServer(t)
	note := f.note("bob", "quote", "My thoughts on the answer", true)
	note["quote"] = ref
	req := map[string]any{"type": "QuoteRequest", "actor": f.actor("bob"), "id": f.actor("bob") + "/quote-request", "instrument": note, "object": ref}
	s.inbox(t, f, "bob", req)
	var g model.QuoteGrant
	if err := s.db.Take(&g, "target=?", ref).Error; err != nil || g.State != "pending" || g.AccountID != s.reader.ID {
		t.Fatalf("reader consent required: %v %+v", err, g)
	}
	obj := outboxReader(t, s.fediverseTestSite)(ref)
	if obj.Embedded("interactionPolicy").Embedded("canQuote")["manualApproval"] == nil {
		t.Fatal("reader policy does not require approval")
	}
	checkControls := func(action string) {
		t.Helper()
		if code, body, _ := s.page(t, "GET", "/account", "reader-session", nil); code != 200 || !strings.Contains(body, g.ID) || !strings.Contains(body, `value="`+action+`"`) {
			t.Fatalf("missing %s on dashboard: %d", action, code)
		}
	}
	checkControls("quote_approve")
	act := func(token, action string, want int) {
		t.Helper()
		code, _, loc := s.page(t, "POST", libraryPath, token, url.Values{"id": {g.ID}, "action": {action}})
		if code != want || code == 303 && loc != "/account#quotes" {
			t.Fatalf("%s: status %d, destination %s", action, code, loc)
		}
	}
	act("author-session", "quote_approve", 404)
	act("reader-session", "quote_policy", 403)
	act("reader-session", "quote_approve", 303)
	checkControls("quote_revoke")
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "account_id=? AND object_id=? AND activity='Accept QuoteRequest'", s.reader.ID, quoteStamp(g.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := newPassChecks().maySend(&d); err != nil || !ok {
		t.Fatalf("cannot deliver consent: %v %v", ok, err)
	}
	forged := d
	forged.Payload = strings.ReplaceAll(d.Payload, g.RequestID, g.RequestID+"/different")
	if ok, err := newPassChecks().maySend(&forged); err != nil || ok {
		t.Fatalf("reader accepted a different request: %v %v", ok, err)
	}
	forged = d
	forged.Activity = "Accept Follow"
	if ok, err := newPassChecks().maySend(&forged); err != nil || ok {
		t.Fatalf("reader accepted a follow: %v %v", ok, err)
	}
	act("reader-session", "quote_revoke", 303)
	if ok, err := newPassChecks().maySend(&d); err != nil || ok {
		t.Fatalf("revoked consent queued: %v %v", ok, err)
	}
	if code, _, _ := s.get(t, strings.TrimPrefix(quoteStamp(g.ID), publicBaseURL()), ""); code != 404 {
		t.Fatalf("revoked stamp %d", code)
	}
	if code, _, _ := s.page(t, "GET", libraryPath, "reader-session", nil); code != 403 {
		t.Fatalf("reader library access %d", code)
	}
}

func TestPostgresCommentInteractionBoundaries(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	c := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, Content: "Original answer", Version: 1}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	ref := publishedCommentID(&c, &s.post)
	post := func(op, generation string, want int) {
		t.Helper()
		f := url.Values{"action": {op}, "id": {s.post.ID}, "comment": {c.ID}, "comment_generation": {generation}, "generation": {"0"}, "body": {"Public response"}}
		if code, _, _ := s.page(t, "POST", "/api/article-interaction", "author-session", f); code != want {
			t.Fatalf("%s %q %d want %d", op, generation, code, want)
		}
	}
	for _, v := range []string{"", "-1", "bad"} {
		post("save_comment", v, 400)
	}
	post("quote", "0", 400)
	post("announce_comment", "1", 404)
	for _, field := range []string{"private", "held_while_closed", "is_spam", "local_only"} {
		if err := s.db.Model(&c).Update(field, true).Error; err != nil {
			t.Fatal(err)
		}
		if field == "local_only" {
			post("save_comment", "0", 303)
			post("announce_comment", "0", 403)
		} else {
			post("save_comment", "0", 404)
			post("announce_comment", "0", 404)
		}
		post("quote_comment", "0", 404)
		if err := s.db.Model(&c).Update(field, false).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Model(&s.reader).Update("quote_policy", "none").Error; err != nil {
		t.Fatal(err)
	}
	post("quote_comment", "0", 403)
	if err := s.db.Model(&s.reader).Update("quote_policy", "public").Error; err != nil {
		t.Fatal(err)
	}
	post("announce_comment", "0", 303)
	post("quote_comment", "0", 303)
	var g model.QuoteGrant
	if err := s.db.Take(&g, "target=? AND state='approved' AND account_id=?", ref, s.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).Update("disable_comment", true).Error; err != nil {
		t.Fatal(err)
	}
	post("unannounce_comment", "0", 303)
	post("announce_comment", "0", 403)
	post("quote_comment", "0", 403)
	post("unsave_comment", "0", 303)
	if err := s.db.Model(&s.post).Update("disable_comment", false).Error; err != nil {
		t.Fatal(err)
	}
	post("announce_comment", "0", 303)
	if code := save(articleForm(s.post, model.VisibilityPrivate, "")); code != 200 {
		t.Fatalf("withdraw %d", code)
	}
	var n int64
	if err := s.db.Model(&model.CommentReaction{}).Where("comment_id=?", c.ID).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("share survived: %d %v", n, err)
	}
	if err := s.db.Take(&g, "id=?", g.ID).Error; err != nil || g.State != "revoked" {
		t.Fatalf("grant after withdrawal %v %s", err, g.State)
	}
}

func TestPostgresConcurrentCommentActions(t *testing.T) {
	s, _ := editorSite(t)
	other := otherTestConnection(t, s.db)
	c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Version: 1, Content: "Public reply"}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	ref := publishedCommentID(&c, &s.post)
	for _, op := range []string{"save", "announce", "unannounce", "announce"} {
		start, results := make(chan struct{}), make(chan error, 2)
		for _, conn := range []*gorm.DB{s.db, other} {
			go func() {
				<-start
				results <- conn.Transaction(func(tx *gorm.DB) error {
					a, err := readPreparedArticle(tx, s.post.ID, true)
					if err != nil {
						return err
					}
					work := &outgoingWork{}
					if err := changeCommentInteraction(tx, work, a, &s.reader, c.ID, 0, op); err != nil {
						return err
					}
					return work.storeIn(tx)
				})
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Errorf("concurrent %s: %v", op, err)
			}
		}
		var saved, announced int
		if err := s.db.Model(&model.CommentReaction{}).Where("comment_id=?", c.ID).Select("count(*) FILTER (WHERE kind='save'),count(*) FILTER (WHERE kind='announce')").Row().Scan(&saved, &announced); err != nil || saved != 1 || announced > 1 || (announced == 1) != (op == "announce") {
			t.Fatalf("%s saved %d boosted %d: %v", op, saved, announced, err)
		}
	}
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	form := url.Values{"action": {"quote_comment"}, "id": {s.post.ID}, "generation": {"0"}, "comment": {c.ID}, "comment_generation": {"0"}, "body": {"I agree"}}
	if code, _, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", form); code != 303 {
		t.Fatalf("quote %d", code)
	}
	var grant model.QuoteGrant
	if err := s.db.Take(&grant, "target=? AND state='approved'", ref).Error; err != nil {
		t.Fatal(err)
	}
	if err := deleteCommentAndWithdraw(c, nil); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := s.db.Model(&model.CommentReaction{}).Where("comment_id=?", c.ID).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("orphaned reactions %d %v", n, err)
	}
	if err := s.db.Take(&grant, "id=?", grant.ID).Error; err != nil || grant.State != "revoked" {
		t.Fatalf("consent after delete %s %v", grant.State, err)
	}
	if err := s.db.Model(&model.FediverseDelivery{}).Where("account_id=? AND object_id=? AND activity LIKE 'Undo%'", s.reader.ID, ref).Count(&n).Error; err != nil || n != 2 {
		t.Fatalf("expected one Undo per boost, got %d %v", n, err)
	}
}

func TestPostgresLocalQuoteOfReaderReply(t *testing.T) {
	s, _ := editorSite(t)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	if err := s.db.Model(&s.reader).Updates(map[string]any{"role": model.RoleUser, "username": nil}).Error; err != nil {
		t.Fatal(err)
	}
	verifyReader(t, s)
	c := model.Comment{AccountID: &s.reader.ID, ArticleID: &s.post.ID, ReaderReply: true, Version: 1,
		Content: "@ada Reader's public reply", MentionTargets: map[string]string{"@ada": s.author.ID}}
	if err := s.db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	ref := publishedCommentID(&c, &s.post)
	form := url.Values{"action": {"quote_comment"}, "id": {s.post.ID}, "generation": {"0"}, "comment": {c.ID}, "comment_generation": {"0"}, "body": {"A new public note"}}
	for _, action := range []string{"announce_comment", "quote_comment"} {
		form.Set("action", action)
		if code, _, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", form); code != 403 {
			t.Fatalf("reader published %s: %d", action, code)
		}
	}
	if code, _, _ := s.page(t, "POST", "/api/article-interaction", "author-session", form); code != 303 {
		t.Fatalf("request %d", code)
	}
	var grant model.QuoteGrant
	if err := s.db.Take(&grant, "target=? AND state='pending' AND account_id=?", ref, s.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	check := func(visible bool) {
		t.Helper()
		post, err := loadQuote(s.db, grant.Quote, false)
		if err != nil || post.article == nil || post.article.Content != "A new public note" || !post.article.Public() {
			t.Fatalf("unavailable quoting note %v", err)
		}
		card, err := localQuotedPost(s.db, *post.OutgoingQuote)
		if err != nil || (card != nil) != visible || card != nil && card.Text != "@Ada Reader's public reply" {
			t.Fatalf("quote visible=%v, card=%+v %v", visible, card, err)
		}
		article := s.post
		article.Author = s.author
		article.Comments = []*model.Comment{&c}
		if err := loadCommentInteractions(s.db, &article, &s.author); err != nil || c.QuoteMode != "manual" || (c.QuoteCount == 1) != visible || c.QuoteCount > 1 {
			t.Fatalf("mode=%s total=%d want visible=%v err=%v", c.QuoteMode, c.QuoteCount, visible, err)
		}
	}
	check(false)
	for _, step := range []struct {
		action  string
		status  int
		visible bool
	}{
		{"quote_approve", 303, true}, {"quote_reject", 409, true}, {"quote_revoke", 303, false}, {"quote_approve", 409, false},
	} {
		code, _, _ := s.page(t, "POST", libraryPath, "reader-session", url.Values{"id": {grant.ID}, "action": {step.action}})
		if code != step.status {
			t.Fatalf("%s status %d", step.action, code)
		}
		check(step.visible)
	}
}
