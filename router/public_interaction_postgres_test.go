//go:build postgres_test

package router

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresFederatedInteractionTotals(t *testing.T) {
	s := newFediverseTestSite(t)
	read := outboxReader(t, s)
	remote := model.RemoteActor{ID: "https://social.example/users/friend"}
	target := articleObjectIDOf(&s.post)
	for _, kind := range []string{"Like", "Announce"} {
		for _, suffix := range []string{"first", "second"} {
			activity := activitypub.Object{"actor": remote.ID, "id": remote.ID + "/" + kind + "/" + suffix, "object": target, "type": kind, "to": []string{activitypub.PublicAudience}}
			if err := storeReaction(activity, &remote); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(want float64) {
		t.Helper()
		doc := read(target)
		for _, name := range []string{"likes", "shares"} {
			coll := doc.Embedded(name)
			if coll == nil || coll["totalItems"] != want || coll["items"] != nil || coll["orderedItems"] != nil {
				t.Errorf("public %s %v, want %v without identities", name, coll, want)
			}
		}
	}
	check(1)
	for i, suffix := range []string{"first", "second"} {
		for _, kind := range []string{"Like", "Announce"} {
			if err := undoActivity(activitypub.Object{"type": "Undo", "actor": remote.ID, "object": remote.ID + "/" + kind + "/" + suffix}, &remote); err != nil {
				t.Fatal(err)
			}
		}
		check(float64(1 - i))
	}
}

func TestRemoteInteractionCounters(t *testing.T) {
	actor := model.RemoteActor{ID: "https://remote.example/actor"}
	doc := activitypub.Object{"id": actor.ID + "/post", "attributedTo": actor.ID, "type": "Note", "to": []string{activitypub.PublicAudience}, "content": "post", "updated": "2025-05-02T00:00:00Z"}
	totals := func(n any) map[string]any { return map[string]any{"type": "Collection", "totalItems": n} }
	doc["likes"], doc["shares"] = totals(float64(23)), totals(float64(0))
	stored, ok := readRemotePost(doc, &actor)
	if !ok {
		t.Fatal("valid public note rejected")
	}
	check := func(value any, rev string, want int64) {
		t.Helper()
		doc["updated"], doc["likes"] = rev, totals(value)
		delete(doc, "shares")
		incoming, _ := readRemotePost(doc, &actor)
		changes := remotePostChanges(doc, stored, incoming)
		if _, ok := changes["share_count"]; ok {
			t.Error("omitted total overwritten")
		}
		n, exists := changes["like_count"]
		if want < 0 && exists || want >= 0 && (!exists || n != want) {
			t.Errorf("count update %v at %s: %v, want %v", value, rev, n, want)
		}
	}
	check(float64(9), "2025-05-02T00:00:00Z", 9)
	check(float64(0), "2025-05-03T00:00:00Z", 0)
	check(float64(90), "2025-05-01T00:00:00Z", -1)
	newer := stored.RemoteUpdatedAt.Add(48 * time.Hour)
	stored.DisplayRevisions = map[string]*time.Time{"like_count": &newer}
	check(float64(90), "2025-05-03T00:00:00Z", -1)
	check(float64(90), "2025-05-04T00:00:00Z", 90)
	stored.DisplayRevisions = nil
	for _, v := range []any{nil, "2", false, 1.5, -1.0, 1e50} {
		check(v, "2025-05-03T00:00:00Z", -1)
	}
}

func TestPostgresLocalPublicationInteractions(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	post := func(action string, want int) {
		t.Helper()
		code, body, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", url.Values{"id": {s.post.ID}, "generation": {"0"}, "action": {action}, "body": {"My thoughts"}})
		if code != want {
			t.Fatalf("%s returned %d, want %d: %.140s", action, code, want, body)
		}
	}
	read := outboxReader(t, s.fediverseTestSite)
	ref := articleObjectIDOf(&s.post)
	for range 2 {
		post("announce", 303)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "account_id=? AND activity LIKE 'Announce%'", s.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := interactionStillAllowed(&d); err != nil || !ok || d.ObjectID != ref || read(ref).Embedded("shares")["totalItems"] != float64(1) {
		t.Fatalf("lost boost: %v %v", ok, err)
	}
	for _, role := range []model.Role{model.RoleUser, model.RoleEditor} {
		if err := s.db.Model(&s.reader).Update("role", role).Error; err != nil {
			t.Fatal(err)
		}
		if ok, err := interactionStillAllowed(&d); err != nil || ok != (role == model.RoleEditor) {
			t.Errorf("queued boost eligibility after role %v: %t %v", role, ok, err)
		}
	}
	for range 2 {
		post("unannounce", 303)
	}
	if ok, err := interactionStillAllowed(&d); err != nil || ok || read(ref).Embedded("shares")["totalItems"] != float64(0) {
		t.Fatalf("undo still delivered: %v %v", ok, err)
	}
	var deliveries []model.FediverseDelivery
	if err := s.db.Where("account_id=? AND object_id=?", s.reader.ID, ref).Find(&deliveries).Error; err != nil || len(deliveries) != 1 || !strings.HasPrefix(deliveries[0].Activity, "Undo") {
		t.Fatalf("wrong withdrawal queue: %v %+v", err, deliveries)
	}
	policy := func(value string) {
		if err := s.db.Model(&s.author).Update("quote_policy", value).Error; err != nil {
			t.Fatal(err)
		}
	}
	policy("none")
	post("quote", 403)
	policy("manual")
	post("quote", 303)
	var g model.QuoteGrant
	if err := s.db.Take(&g, "state='pending' AND target=?", ref).Error; err != nil {
		t.Fatal(err)
	}
	check := func(want int, stamp string) {
		t.Helper()
		a, err := quotedArticle(s.db, ref, false)
		if err != nil {
			t.Fatal(err)
		}
		l, err := loadArticleLikes(s.db, a, &s.reader, articleWebmentions{})
		if err != nil || l.QuoteCount != want {
			t.Fatalf("quote count=%d want %d: %v", l.QuoteCount, want, err)
		}
		q, err := loadQuote(s.db, g.Quote, false)
		if err != nil || q.QuoteAuthorization != stamp || q.article.ObjectType != "Note" || q.article.Content != "My thoughts" {
			t.Fatalf("wrong quote state: %v %+v", err, q.OutgoingQuote)
		}
		if want == 1 && (len(l.Quotes) != 1 || l.Quotes[0].Link != articlePathOf(q.article) || l.Quotes[0].Label == "") {
			t.Errorf("public quote should link to the current web page: %v", l.Quotes)
		}
		card, err := localQuotedPost(s.db, *q.OutgoingQuote)
		if err != nil || (card != nil) != (want == 1) || card != nil && (!strings.Contains(card.Text, "Body text") || card.QuoteURL() != articlePathOf(a) || card.QuoteAuthorURL() != profilePath(&a.Author)) {
			t.Fatalf("wrong quote card %v: %v", card, err)
		}
	}
	check(0, "")
	if err := decideQuote(&s.author, g.ID, "quote_approve"); err != nil {
		t.Fatal(err)
	}
	check(1, quoteStamp(g.ID))
	if err := decideQuote(&s.author, g.ID, "quote_revoke"); err != nil {
		t.Fatal(err)
	}
	check(0, "")
	post("announce", 303)
	if code := save(articleForm(s.post, model.VisibilityPrivate, "")); code != 200 {
		t.Fatalf("withdraw: %d", code)
	}
	post("announce", 404)
	post("quote", 404)
	var n int64
	if err := s.db.Model(&model.ArticleAction{}).Where("target=?", ref).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("share survived withdrawal: %d %v", n, err)
	}
}

func TestPostgresAutomaticLocalQuoteWithdrawal(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Post("/api/article-interaction", requireAccount, changeArticleInteraction)
	if err := s.db.Model(&s.author).Update("quote_policy", "public").Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {s.post.ID}, "generation": {"0"}, "action": {"quote"}, "body": {"Keep this commentary"}}
	if code, _, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", form); code != 303 {
		t.Fatalf("publish quote: %d", code)
	}
	var g model.QuoteGrant
	if err := s.db.Take(&g, "target=? AND public AND state='approved'", articleObjectIDOf(&s.post)).Error; err != nil {
		t.Fatal(err)
	}
	check := func(approved bool) {
		t.Helper()
		q, err := loadQuote(s.db, g.Quote, false)
		if err != nil || q.article == nil || q.article.Content != "Keep this commentary" || q.Rejected == approved || (q.QuoteAuthorization == quoteStamp(g.ID)) != approved {
			t.Fatalf("posted commentary/approval: %v %+v", err, q.OutgoingQuote)
		}
		notices, err := readerNotifications(s.db, &s.author)
		quotes := 0
		for _, n := range notices {
			if n.Kind == "quote" {
				quotes++
				if n.Key != "quote:"+g.ID || g.ArticleVersion != 1 || n.Link != articlePathOf(&s.post)+"/v1#article-like" {
					t.Fatalf("wrong quote notice: %+v", n)
				}
			}
		}
		if err != nil || approved && quotes != 1 || !approved && quotes != 0 {
			t.Fatalf("quote visibility: %+v %v", notices, err)
		}
		var queued int64
		if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=? AND (activity='QuoteRequest' OR payload LIKE ?)", g.Quote, "%"+quoteStamp(g.ID)+"%").Count(&queued).Error; err != nil || approved && queued != 1 || !approved && queued != 0 {
			t.Fatalf("stale authorization queued: %d %v", queued, err)
		}
	}
	check(true)
	if code := save(articleForm(s.post, model.VisibilityPrivate, "")); code != 200 {
		t.Fatalf("withdraw original: %d", code)
	}
	check(false)
	if code := save(articleForm(s.post, model.VisibilityPublic, "")); code != 200 {
		t.Fatalf("republish original: %d", code)
	}
	check(false)
	if code, _, _ := s.page(t, "POST", "/api/article-interaction", "reader-session", form); code != 404 {
		t.Fatalf("stale quote form: %d", code)
	}
}

func TestPostgresQuotePublicationVisibility(t *testing.T) {
	s := newFediverseTestSite(t)
	actor := model.RemoteActor{ID: "https://social.example/users/reader"}
	id := actor.ID + "/posts/hello"
	grant := model.QuoteGrant{AccountID: s.author.ID, State: "approved", Target: articleObjectIDOf(&s.post), Actor: actor.ID, Quote: id, QuoteKey: remoteObjectKey(actor.ID, id)}
	if err := s.db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}
	obj := map[string]any{"id": id, "attributedTo": actor.ID, "type": "Note", "quote": grant.Target, "content": "response", "to": []string{activitypub.PublicAudience}}
	check := func(at string, want bool) {
		t.Helper()
		obj["updated"] = at
		if err := observePublicQuote(activitypub.Object{"type": "Update", "object": obj}, &actor); err != nil {
			t.Fatal(err)
		}
		var got model.QuoteGrant
		if err := s.db.Take(&got, "id=?", grant.ID).Error; err != nil || got.Public != want {
			t.Fatalf("%s got public=%t, want %t: %v", at, got.Public, want, err)
		}
	}
	check("2025-06-01T00:00:00Z", false)
	obj["quoteAuthorization"] = quoteStamp(grant.ID)
	check("2025-06-02T00:00:00Z", true)
	var detail articleLikes
	original, err := quotedArticle(s.db, grant.Target, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := detail.quotePage(s.db, original, 0, outboxPageSize); err != nil || detail.QuoteCount != 1 || len(detail.Quotes) != 1 || detail.Quotes[0].Link != externalLink(id) {
		t.Errorf("external quote link=%+v err=%v", detail.Quotes, err)
	}
	obj["cc"], obj["to"] = obj["to"], []string{actor.ID + "/followers"}
	check("2025-06-03T00:00:00Z", false)
	obj["to"] = obj["cc"]
	check("2025-06-02T00:00:00Z", false)
	check("2025-06-04T00:00:00Z", true)
	obj["to"] = []string{actor.ID + "/followers"}
	check("", false)
	obj["to"] = obj["cc"]
	check("2025-06-04T00:00:00Z", false)
	check("2025-06-04T12:00:00Z", true)
	delete(obj, "quote")
	check("2025-06-05T00:00:00Z", false)
}

func TestPostgresCommentFavouriteLifecycle(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	cm := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "Public reply", Version: 1}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	remote := model.RemoteActor{ID: "https://remote.example/users/friend"}
	target := publishedCommentID(&cm, &s.post)
	read := outboxReader(t, s.fediverseTestSite)
	check := func(want int) {
		t.Helper()
		obj := read(target)
		if obj.Embedded("likes")["totalItems"] != float64(want) {
			t.Fatalf("likes %v want %d", obj["likes"], want)
		}
		notices, err := readerNotifications(s.db, &s.reader)
		if err != nil || len(notices) != want || want == 1 && (!strings.Contains(notices[0].Link, cm.ID) || notices[0].Kind != "comment_like") {
			t.Errorf("comment like notices=%+v, want %d: %v", notices, want, err)
		}
	}
	post := func(id string) {
		t.Helper()
		if err := storeReaction(activitypub.Object{"type": "Like", "actor": remote.ID, "id": remote.ID + id, "object": target}, &remote); err != nil {
			t.Fatal(err)
		}
	}
	check(0)
	if err := s.db.Model(&s.post).Update("disable_comment", true).Error; err != nil {
		t.Fatal(err)
	}
	post("/first")
	check(0)
	if err := s.db.Model(&s.post).Update("disable_comment", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := reopenArticleComments(s.db, s.post.ID); err != nil {
		t.Fatal(err)
	}
	post("/second")
	check(1)
	for i, id := range []string{"/first", "/second"} {
		if err := undoActivity(activitypub.Object{"type": "Undo", "object": remote.ID + id, "actor": remote.ID}, &remote); err != nil {
			t.Fatal(err)
		}
		post(id)
		check(1 - i)
	}
	post("/last")
	if known, err := remoteActorHasDataHere(remote.ID); err != nil || !known {
		t.Errorf("actor with a comment favourite missing: %v", err)
	}
	if err := removeRemoteActor(remote.ID); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestPostgresQuestionOptionSearch(t *testing.T) {
	s, save := editorSite(t)
	s.pages.Get("/search", search)
	p := publishNotePoll(t, s, save, notePollForm("morning-drinks"))
	check := func(term string, want bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", "/search?w="+term, "", nil)
		if code != 200 || strings.Contains(body, "href=\"/morning-drinks\"") != want {
			t.Errorf("search %q: status %d, wanted post=%v", term, code, want)
		}
	}
	check("coffee", true)
	check("forbidden", false)
	if err := s.db.Model(&p).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	check("coffee", false)
}
