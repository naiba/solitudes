//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"gorm.io/gorm"
)

// Keep the signed HTTP requests intact across two isolated site databases.
func TestPostgresShortPostImageExchange(t *testing.T) {
	const image = "https://cdn.example/media?photo=sea"
	var requests []*http.Request
	var sender model.RemoteActor
	var object string
	t.Run("publish", func(t *testing.T) {
		s := newFediverseTestSite(t)
		key, err := actorKey(s.author.ID)
		if err != nil {
			t.Fatal(err)
		}
		sender = model.RemoteActor{ID: actorID(s.author.ID), KeyID: actorKeyID(s.author.ID), PublicKeyPEM: key.PublicKeyPEM, Inbox: actorID(s.author.ID) + "/inbox", FetchedAt: time.Now()}
		if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: "https://reader.test/users/reader", Inbox: "https://reader.test/inbox"}).Error; err != nil {
			t.Fatal(err)
		}
		newFediverseClient = func() *http.Client {
			return &http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
				b, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				copy := req.Clone(t.Context())
				copy.Body = io.NopCloser(bytes.NewReader(b))
				requests = append(requests, copy)
				return &http.Response{StatusCode: 202, Body: http.NoBody, Header: http.Header{}}, nil
			})}
		}
		object = articleObjectIDOf(&s.post)
		s.post.ObjectType = "Note"
		start := s.post.CreatedAt.Add(time.Second)
		for i, kind := range []string{"Create", "Update", "Update"} {
			s.post.Content = []string{"![sea](" + image + ")", "Coast\n\n![waves](" + image + ")", "![sunset](" + image + ")"}[i]
			if err := s.db.Session(&gorm.Session{NowFunc: func() time.Time { return start.Add(time.Duration(i) * time.Second) }}).Save(&s.post).Error; err != nil {
				t.Fatal(err)
			}
			if err := federateArticle(&s.post, kind); err != nil {
				t.Fatal(err)
			}
			deliverDueActivities()
			if len(requests) != i+1 {
				t.Fatalf("%s: %d requests", kind, len(requests))
			}
		}
	})
	if len(requests) != 3 {
		t.FailNow()
	}
	t.Run("receive", func(t *testing.T) {
		s := newFollowingTestSite(t, "indie")
		solitudes.System.Config().Site.Domain = "reader.test"
		if err := s.db.Create(&sender).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Create(&model.FollowedSource{AccountID: s.reader.ID, Kind: model.FollowKindFediverse, Target: sender.ID, State: model.FollowStateActive}).Error; err != nil {
			t.Fatal(err)
		}
		for i, req := range requests {
			if req.Header.Get("Signature") == "" {
				t.Fatal("missing signature")
			}
			req = req.WithContext(t.Context())
			if status, b := s.do(t, req); status != 202 {
				t.Fatalf("%d: %s", status, b)
			}
			var saved model.RemotePost
			if err := s.db.Take(&saved, "object_id=?", object).Error; err != nil {
				t.Errorf("image %d: %v", i, err)
				continue
			}
			v := newRemotePostView(saved)
			if saved.DeletedAt != nil || len(v.Attachments) != 1 || v.Attachments[0].Name != []string{"sea", "waves", "sunset"}[i] || v.Attachments[0].URL != proxiedImageURL(image) || strings.Contains(v.Text, "Coast") != (i == 1) {
				t.Errorf("image %d: %+v %q deleted=%v", i, v.Attachments, v.Text, saved.DeletedAt)
			}
		}
	})
}

func TestPostgresRestoredReplyDeliveryOrder(t *testing.T) {
	s := newFediverseTestSite(t)
	var got []string
	var accepted []activitypub.Object
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a activitypub.Object
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			t.Error(err)
		}
		if a.String("type") == "Create" {
			o := a.Embedded("object")
			got = append(got, o.String("id"))
			if len(got) == 1 {
				w.WriteHeader(503)
				return
			}
			accepted = append(accepted, a)
		}
		w.WriteHeader(202)
	}))
	defer remote.Close()
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: remote.URL + "/reader", Inbox: remote.URL + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	var parent *string
	var root model.Comment
	var want []string
	for _, body := range []string{"parent", "child", "grandchild"} {
		c := model.Comment{AccountID: &s.author.ID, ArticleID: &s.post.ID, Version: 1, ReplyTo: parent, Content: body}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if parent == nil {
			root = c
		}
		parent = &c.ID
		c.FederationGeneration++
		want = append(want, publishedCommentID(&c, &s.post))
	}
	for _, spam := range []bool{true, false} {
		if ok, err := setCommentSpam(root, spam, "", nil); !ok || err != nil {
			t.Fatal(ok, err)
		}
		deliverDueActivities()
		if err := s.db.Take(&root, "id=?", root.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("before retry %v want only %s", got, want[0])
	}
	var waiting []model.FediverseDelivery
	if err := s.db.Find(&waiting, "object_id IN ? AND attempts=0", want[1:]).Error; err != nil || len(waiting) != 2 {
		t.Fatal(err, len(waiting))
	}
	if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=?", want[0]).Updates(map[string]any{"failed": true, "next_attempt_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if len(got) != 1 {
		t.Fatal("overtook failed parent", got)
	}
	if err := s.db.Model(&model.FediverseDelivery{}).Where("object_id=?", want[0]).Update("failed", false).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if strings.Join(got[1:], ",") != strings.Join(want, ",") {
		t.Fatalf("after retry %v want %v", got, want)
	}
	sender := model.RemoteActor{ID: actorID(s.author.ID)}
	article := articleObjectIDOf(&s.post)
	solitudes.System.Config().Site.Domain = "reader.test"
	if err := s.db.Create(&model.RemotePost{Kind: model.FollowKindFediverse, AuthorID: sender.ID, ObjectID: article, PublishedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FollowedSource{AccountID: s.author.ID, Kind: model.FollowKindFediverse, Target: sender.ID, State: model.FollowStateActive}).Error; err != nil {
		t.Fatal(err)
	}
	for i, a := range accepted {
		if err := storeFollowedPost(a, &sender); err != nil {
			t.Fatal(err)
		}
		var reply model.RemotePost
		if err := s.db.Take(&reply, "object_id=?", want[i]).Error; err != nil || reply.InReplyTo != article {
			t.Fatal(i, reply.InReplyTo, article, err)
		}
		article = reply.ObjectID
	}
}

func TestPostgresApprovedEmptyPrivateAudience(t *testing.T) {
	s, r := newGroupMessageSite(t)
	for _, to := range []string{r.actor("bob"), r.actor("bob") + " " + r.actor("carol")} {
		c := sendPrivate(t, s, &s.reader, model.Comment{DirectTo: to, IsSpam: true, Content: "held"})
		if err := forgetPrivateRecipients(s.db, func(string) bool { return true }); err != nil {
			t.Fatal(err)
		}
		records := 0
		for _, want := range []bool{true, false} {
			if err := s.db.Take(&c, "id=?", c.ID).Error; err != nil {
				t.Fatal(err)
			}
			if ok, err := setConversationCommentSpam(c, false, func(*gorm.DB) error { records++; return nil }); err != nil || ok != want || records != 1 {
				t.Fatal(ok, records, err)
			}
		}
		if c.IsSpam || c.DirectTo != " " {
			t.Error(c.IsSpam, c.DirectTo)
		}
	}
	var count int64
	if err := s.db.Model(&model.FediverseDelivery{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal(err, count)
	}
}

func TestPostgresRepublishAfterPromotion(t *testing.T) {
	s, save := editorSite(t)
	s.app.Get("/ap/comments/:id/:generation", fediverseComment)
	if code := save(articleForm(s.post, model.VisibilityPrivate, "go")); code != 200 {
		t.Fatal(code)
	}
	id := "https://remote.example/note"
	p := model.Comment{ArticleID: &s.post.ID, Source: "activitypub", RemoteID: &id, RemoteAuthorURL: "https://remote.example/actor", Content: "parent"}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	child := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, ReplyTo: &p.ID, Content: "answer"}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeLocking(t, s.db, "articles", func(db *gorm.DB) {
		if err := db.Model(&child).UpdateColumn("reply_to", nil).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(&p).Error; err != nil {
			t.Fatal(err)
		}
	})
	form := articleForm(s.post, model.VisibilityPublic, "go")
	if code := save(form); code != 409 {
		t.Fatalf("stale tree accepted: %d", code)
	}
	if code := save(form); code != 200 {
		t.Fatal(code)
	}
	if err := s.db.Take(&s.post, "id=?", s.post.ID).Error; err != nil {
		t.Fatal(err)
	}
	assertReplyParent(t, s, child.ID, &s.post, articleObjectIDOf(&s.post))
}

func assertReplyParent(t *testing.T, s *followingTestSite, id string, a *model.Article, want string) {
	t.Helper()
	var c model.Comment
	if err := s.db.Take(&c, "id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	object := publishedCommentID(&c, a)
	rows := queuedPayloads(t, s.db, "Create", object)
	if len(rows) != 1 || rows[0]["object"].(map[string]any)["inReplyTo"] != want {
		t.Fatalf("queued reply %v want %s", rows, want)
	}
	status, b, _ := s.get(t, strings.TrimPrefix(object, publicBaseURL()), activitypub.ContentType)
	var o activitypub.Object
	if status != 200 || json.Unmarshal(b, &o) != nil || o.String("inReplyTo") != want {
		t.Fatalf("GET %d %s", status, b)
	}
}

func TestPostgresReplyParentGeneration(t *testing.T) {
	for _, mode := range []string{"article", "discussion", "conversation"} {
		t.Run(mode, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			p := model.Comment{Content: "parent", AccountID: &s.reader.ID, Version: 1}
			var post model.RemotePost
			switch mode {
			case "article":
				p.ArticleID = &s.post.ID
				s.pages.Post("/api/comment", commentHandler)
			case "discussion":
				post = model.RemotePost{Kind: "fediverse", AuthorID: r.actor("bob"), ObjectID: r.actor("bob") + "/post", PublishedAt: time.Now()}
				if err := s.db.Create(&post).Error; err != nil {
					t.Fatal(err)
				}
				p.RemotePostID = &post.ID
			case "conversation":
				p.Private = true
				p.DirectTo = r.actor("bob")
			}
			if err := s.db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Create(&model.FediverseFollower{AccountID: s.reader.ID, ActorID: r.actor("bob"), Inbox: r.actor("bob") + "/inbox"}).Error; err != nil {
				t.Fatal(err)
			}
			changed := false
			changeBeforeLocking(t, s.db, "comments", func(db *gorm.DB) {
				changed = true
				if err := db.Model(&p).UpdateColumn("federation_generation", 1).Error; err != nil {
					t.Fatal(err)
				}
			})
			const draft = "new reply"
			var status int
			var body string
			switch mode {
			case "article":
				data, _ := json.Marshal(map[string]any{"slug": s.post.Slug, "content": draft, "reply_to": p.ID, "version": s.post.Version})
				req := httptest.NewRequest("POST", "https://example.test/api/comment", bytes.NewReader(data))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", publicBaseURL())
				req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
				rec := httptest.NewRecorder()
				s.pages.ServeHTTP(rec, req)
				status = rec.Code
			case "discussion":
				status, body, _ = s.page(t, "POST", "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {draft}, "reply_to": {p.ID}})
			case "conversation":
				status, body, _ = replyFromConversationPage(t, s, "/following/private/c/c-"+p.ID, draft)
			}
			if !changed {
				t.Fatalf("parent never locked: %d", status)
			}
			if mode == "article" {
				if status != 200 {
					t.Fatal(status)
				}
				var child model.Comment
				if err := s.db.Take(&child, "reply_to=?", p.ID).Error; err != nil {
					t.Fatal(err)
				}
				p.FederationGeneration = 1
				assertReplyParent(t, s, child.ID, &s.post, publishedCommentID(&p, &s.post))
				return
			}
			if status != 200 || !strings.Contains(body, draft) {
				t.Fatalf("lost conflict draft %d", status)
			}
			var count int64
			for _, m := range []any{&model.Comment{}, &model.FediverseDelivery{}} {
				q := s.db.Model(m)
				if _, ok := m.(*model.Comment); ok {
					q = q.Where("reply_to=?", p.ID)
				}
				if err := q.Count(&count).Error; err != nil || count != 0 {
					t.Fatal(err, count)
				}
			}
		})
	}
}

func TestPostgresAbandonedParentDelivery(t *testing.T) {
	s := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	for _, action := range []string{"expire", "discard", "single"} {
		inbox := remote.server.URL + "/" + action
		ids := map[string]string{}
		for _, d := range []model.FediverseDelivery{{ObjectID: "parent", Failed: true}, {ObjectID: "child", ParentObjectID: "parent"}, {ObjectID: "grandchild", ParentObjectID: "child"}, {ObjectID: "independent"}} {
			d.AccountID = s.author.ID
			d.Activity = "Create Note"
			d.Inbox = inbox
			d.Payload = `{"type":"Create","to":["as:Public"],"object":{"type":"Note","id":"` + d.ObjectID + `","inReplyTo":"` + d.ParentObjectID + `"}}`
			d.NextAttemptAt = time.Now()
			if err := s.db.Create(&d).Error; err != nil {
				t.Fatal(err)
			}
			ids[d.ObjectID] = d.ID
		}
		if action == "expire" {
			if _, err := model.PruneFederationRecords(t.Context(), s.db, time.Now().Add(31*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
		} else if action == "single" {
			if err := discardDelivery(ids["parent"]); err != nil {
				t.Fatal(err)
			}
		} else {
			app := newTestRouter(testHTTPOptions{})
			app.Post("/discard", discardDeliveries)
			response := httptest.NewRecorder()
			app.ServeHTTP(response, httptest.NewRequest("POST", "/discard", nil))
			if response.Code != 204 {
				t.Fatal(response.Code)
			}
		}
		var rows []model.FediverseDelivery
		if err := s.db.Where("inbox=?", inbox).Find(&rows).Error; err != nil || len(rows) != 3 {
			t.Fatal(action, len(rows), err)
		}
		for _, row := range rows {
			dependent := row.ObjectID == "child" || row.ObjectID == "grandchild"
			if row.ID != ids[row.ObjectID] || row.ObjectID == "parent" || row.Failed != dependent || row.Attempts != 0 || dependent && row.LastError != "Parent delivery discarded" {
				t.Error(action, row)
			}
			delete(ids, row.ObjectID)
		}
		if len(ids) != 1 || ids["parent"] == "" {
			t.Error(action, ids)
		}
		before := len(remote.deliveries())
		deliverDueActivities()
		got := remote.deliveries()
		if len(got) != before+1 || activitypub.ID(got[before]["object"]) != "independent" {
			t.Fatalf("%s sent %v", action, got)
		}
	}
}

func TestPostgresAuthorOnlyLike(t *testing.T) {
	s := newFediverseTestSite(t)
	post := model.RemotePost{ObjectID: articleObjectIDOf(&s.post), AuthorID: actorID(s.author.ID)}
	config := solitudes.System.Config()
	domain := config.Site.Domain
	key, err := actorKey(s.reader.ID)
	if err != nil {
		t.Fatal(err)
	}
	config.Site.Domain = "peer.test"
	sender := model.RemoteActor{ID: actorID(s.reader.ID), KeyID: actorKeyID(s.reader.ID), PublicKeyPEM: key.PublicKeyPEM, Inbox: actorID(s.reader.ID) + "/inbox", FetchedAt: time.Now()}
	activity := reactionActivity(&model.RemoteReaction{AccountID: s.reader.ID, ActivityID: newActivityID(s.reader.ID), Kind: model.ReactionLike}, &post)
	config.Site.Domain = domain
	if err := s.db.Create(&sender).Error; err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(activity)
	if err != nil {
		t.Fatal(err)
	}
	var like activitypub.Object
	if err := json.Unmarshal(encoded, &like); err != nil {
		t.Fatal(err)
	}
	if sortedIDs(like["to"]) != post.AuthorID || like.IsPublic() {
		t.Fatal(like)
	}
	for _, count := range []int64{0, 1} {
		if count == 1 {
			like["to"] = []any{activitypub.PublicAudience}
		}
		body, err := json.Marshal(like)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "https://example.test/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", activitypub.ContentType)
		if err := activitypub.Sign(req, body, sender.KeyID, key.PrivateKeyPEM); err != nil {
			t.Fatal(err)
		}
		if status, reply := s.do(t, req); status != http.StatusAccepted {
			t.Fatalf("%d: %s", status, reply)
		}
		var got int64
		if err := s.db.Model(&model.Webmention{}).Where("article_id=? AND source=?", s.post.ID, like.String("id")).Count(&got).Error; err != nil || got != count {
			t.Fatal(err, got, count)
		}
	}
}

func TestPostgresConcurrentParentDiscard(t *testing.T) {
	s := newFediverseTestSite(t)
	other := otherTestConnection(t, s.db)
	for _, order := range []string{"child first", "discard first"} {
		t.Run(order, func(t *testing.T) {
			const inbox = "https://receiver.example/inbox"
			parent := model.FediverseDelivery{AccountID: s.author.ID, Activity: "Create Note", ObjectID: "parent " + order, Inbox: inbox, Failed: true, Payload: "{}", NextAttemptAt: time.Now()}
			if err := s.db.Create(&parent).Error; err != nil {
				t.Fatal(err)
			}
			child, err := prepareDelivery(s.reader.ID, []string{inbox, "https://other.example/inbox"}, map[string]any{"type": "Create", "object": map[string]any{"type": "Note", "id": "reply " + order, "inReplyTo": parent.ObjectID}})
			if err != nil || child == nil {
				t.Fatal(err)
			}
			tx := other.Begin()
			defer tx.Rollback()
			if order == "child first" {
				if err := child.storeIn(tx); err != nil {
					t.Fatal(err)
				}
				// A maintenance statement cannot finish against a snapshot missing the child.
				err := s.db.Transaction(func(db *gorm.DB) error {
					if err := db.Exec("SET LOCAL lock_timeout='250ms'").Error; err != nil {
						return err
					}
					_, err := model.DiscardDeliveries(db, "id=?", parent.ID)
					return err
				})
				if err == nil || !strings.Contains(err.Error(), "55P03") {
					t.Errorf("expected discard to wait for child, got %v", err)
				}
				if err := tx.Commit().Error; err != nil {
					t.Fatal(err)
				}
				if err := discardDelivery(parent.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := discardDelivery(parent.ID); err != nil {
					t.Fatal(err)
				}
				if err := child.storeIn(tx); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit().Error; err != nil {
					t.Fatal(err)
				}
			}
			grandchild, err := prepareDelivery(s.reader.ID, []string{inbox}, map[string]any{"type": "Create", "object": map[string]any{"type": "Note", "id": "nested " + order, "inReplyTo": child.objectID}})
			if err != nil || grandchild == nil {
				t.Fatal(err)
			}
			if err := s.db.Transaction(grandchild.storeIn); err != nil {
				t.Fatal(err)
			}
			var nested model.FediverseDelivery
			if err := s.db.Take(&nested, "object_id=?", grandchild.objectID).Error; err != nil || !nested.Failed || nested.Attempts != 0 || nested.LastError != "Parent delivery discarded" {
				t.Errorf("late descendant: %+v %v", nested, err)
			}
			var rows []model.FediverseDelivery
			if err := s.db.Where("object_id IN ?", []string{parent.ObjectID, child.objectID}).Find(&rows).Error; err != nil || len(rows) != 2 {
				t.Fatal(err, rows)
			}
			for _, d := range rows {
				if d.ObjectID != child.objectID || d.Attempts != 0 || d.Failed != (d.Inbox == inbox) || d.Failed && d.LastError != "Parent delivery discarded" {
					t.Error(d)
				}
			}
		})
	}
}
