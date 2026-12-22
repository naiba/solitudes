//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func submitMentionComment(t *testing.T, s *followingTestSite, app http.Handler, parent *string, content string) model.Comment {
	t.Helper()
	body, err := json.Marshal(commentForm{Content: content, Slug: s.post.Slug, Version: 1, ReplyTo: parent})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "https://example.test/api/comment", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://example.test")
	r.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	var saved struct{ ID string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.ID == "" {
		t.Fatalf("submit: %d %.500s", w.Code, w.Body.String())
	}
	var cm model.Comment
	if err := s.db.Preload("Account").Take(&cm, "id=?", saved.ID).Error; err != nil {
		t.Fatal(err)
	}
	return cm
}

func TestPostgresLocalCommentMentions(t *testing.T) {
	s, app := notificationSite(t)
	now := time.Now()
	name, hidden := "member", "hidden"
	member := model.Account{Username: &name, Nickname: "Member", Email: "member@example.test", EmailVerifiedAt: &now, Role: model.RoleUser, ReaderIdentity: true}
	if err := s.db.Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.Account{Username: &hidden, Nickname: "Invisible", Email: "hidden@example.test", EmailVerifiedAt: &now, Role: model.RoleUser, DirectoryHidden: true}).Error; err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "original"}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	cm := submitMentionComment(t, s, app, &parent.ID, "@ada 谢谢@Member，@member @hidden @unknown `@member` @morgan")
	if !maps.Equal(cm.MentionTargets, map[string]string{"@member": member.ID, "@ada": s.author.ID, "@morgan": s.reader.ID}) || cm.ReplyTo == nil || *cm.ReplyTo != parent.ID {
		t.Fatalf("reply or recipients: %+v", cm)
	}
	var deliveries []model.NotificationDelivery
	if err := s.db.Where("event_id=?", cm.ID).Order("kind").Find(&deliveries).Error; err != nil || len(deliveries) != 2 || deliveries[0].Kind != "mention" || deliveries[0].Recipient != member.ID || deliveries[1].Kind != "reply" || deliveries[1].Recipient != s.author.ID {
		t.Fatalf("duplicate, self or incorrect notice: %+v %v", deliveries, err)
	}
	path, err := notificationPath(s.db, &member, &deliveries[0])
	if err != nil || !strings.HasSuffix(path, "#comment-"+cm.ID) {
		t.Fatalf("notice path %q %v", path, err)
	}
	notices, err := readerNotifications(s.db, &member)
	if err != nil || len(notices) != 1 || notices[0].Kind != "mention" || notices[0].Link != path {
		t.Fatalf("notice list: %+v %v", notices, err)
	}
	if err := s.db.Model(&member).Update("username", "renamed").Error; err != nil {
		t.Fatal(err)
	}
	if err := loadCommentMentionProfiles(s.db, []*model.Comment{&cm}); err != nil {
		t.Fatal(err)
	}
	if html := string(displayedArticleComment(cm, "")); strings.Count(html, `href="/@renamed"`) != 2 || !strings.Contains(html, "<code>@member</code>") || strings.Contains(html, `href="/@hidden"`) {
		t.Fatalf("lost pinned or literal identity: %s", html)
	}
	if err := s.db.Model(&parent).UpdateColumn("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if path, err := notificationPath(s.db, &member, &deliveries[0]); err != nil || path != "" {
		t.Fatalf("hidden ancestor exposed notice: %q %v", path, err)
	}
	if err := s.db.Model(&parent).UpdateColumn("is_spam", false).Error; err != nil {
		t.Fatal(err)
	}
	member.BlockedActors = []string{actorID(s.reader.ID)}
	if path, err := notificationPath(s.db, &member, &deliveries[0]); err != nil || path != "" {
		t.Fatalf("blocked sender: %q %v", path, err)
	}
}

func TestPostgresFederatedCommentMentions(t *testing.T) {
	s, app := notificationSite(t)
	server := newFollowableServer(t)
	actor, handle := server.actor("bob"), "@bob@"+server.host()
	cm := submitMentionComment(t, s, app, nil, "thanks "+handle+" and "+handle+"! `@carol@"+server.host()+"` @ada")
	if cm.MentionTargets[handle] != actor {
		t.Fatalf("unresolved actor: %v", cm.MentionTargets)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Where("object_id=?", publishedCommentID(&cm, &s.post)).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Inbox != actor+"/inbox" || !slices.Equal(rows[0].NamedRecipients, []string{actor}) {
		t.Fatalf("wrong route: %v %v", rows, err)
	}
	blocks, err := loadFediverseBlockList()
	if err != nil {
		t.Fatal(err)
	}
	checks, err := blocks.deliveryRefusals()
	if err != nil || !checks.allowQueuedDelivery(&rows[0]) {
		t.Fatalf("mention not authorized: %v", err)
	}
	var activity activitypub.Object
	if err := json.Unmarshal([]byte(rows[0].Payload), &activity); err != nil {
		t.Fatal(err)
	}
	obj := activity.Embedded("object")
	if obj.String("inReplyTo") != articleObjectIDOf(&s.post) || !slices.Contains(activitypub.IDs(obj["cc"]), actor) || !slices.Equal(activitypub.IDs(activity["cc"]), activitypub.IDs(obj["cc"])) || strings.Count(obj.String("content"), "u-url mention") != 3 {
		t.Fatalf("inconsistent content or audience: %s", rows[0].Payload)
	}
	tags, _ := obj["tag"].([]any)
	if len(tags) != 2 || activitypub.ID(tags[0].(map[string]any)["href"]) != actor {
		t.Fatalf("wrong mention tags: %v", tags)
	}
	if err := loadCommentMentionProfiles(s.db, []*model.Comment{&cm}); err != nil {
		t.Fatal(err)
	}
	if html := string(displayedArticleComment(cm, "")); strings.Count(html, `href="/r/go?url=`) != 2 || strings.Contains(html, `href="`+actor) {
		t.Fatal(html)
	}
	status, body, _ := s.get(t, "/ap/comments/"+cm.ID, activitypub.ContentType)
	var fetched activitypub.Object
	if status != 200 || json.Unmarshal(body, &fetched) != nil || obj.String("content") != fetched.String("content") || !slices.Equal(activitypub.IDs(fetched["cc"]), activitypub.IDs(obj["cc"])) {
		t.Fatalf("served note diverged: %d %s", status, body)
	}
	// A pending job is not a permit to contact an actor blocked since submission.
	if err := s.db.Model(&s.reader).Update("blocked_actors", pq.StringArray{actor}).Error; err != nil {
		t.Fatal(err)
	}
	if checks.allowQueuedDelivery(&rows[0]) {
		t.Fatal("a later personal block left the queued mention deliverable")
	}
	if err := s.db.Model(&s.reader).Update("federation_paused_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	other := submitMentionComment(t, s, app, nil, "not sent @carol@"+server.host())
	if len(other.MentionTargets) != 0 {
		t.Fatal("pause retained an audience")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.webfingerGets != 1 || server.actorGets["carol"] != 0 {
		t.Fatalf("unexpected network lookups: %d %+v", server.webfingerGets, server.actorGets)
	}
}

func TestPostgresInboundCommentMentions(t *testing.T) {
	s, _ := notificationSite(t)
	remote := newFollowableServer(t)
	target := actorID(s.reader.ID)
	for _, test := range []struct {
		label             string
		tagged, addressed bool
	}{
		{"text", false, false}, {"tag-only", true, false}, {"audience-only", false, true}, {"explicit", true, true},
	} {
		note := remote.note("bob", test.label, "hello @morgan", true)
		note["inReplyTo"] = articleObjectIDOf(&s.post)
		if test.tagged {
			note["tag"] = map[string]any{"type": "Mention", "href": target, "name": "@misleading"}
		}
		if test.addressed {
			note["cc"] = []string{target}
		}
		activity := map[string]any{"actor": remote.actor("bob"), "id": remote.actor("bob") + "/" + test.label, "type": "Create", "object": note}
		s.inbox(t, remote, "bob", activity)
		s.inbox(t, remote, "bob", activity)
		var deliveries []model.NotificationDelivery
		if err := s.db.Where("recipient=?", s.reader.ID).Find(&deliveries).Error; err != nil {
			t.Fatal(err)
		}
		if !test.tagged || !test.addressed {
			if len(deliveries) != 0 {
				t.Fatalf("%s authorized a mention: %+v", test.label, deliveries)
			}
			continue
		}
		var cm model.Comment
		if err := s.db.Take(&cm, "remote_id=?", note["id"]).Error; err != nil {
			t.Fatal(err)
		}
		if len(deliveries) != 1 || deliveries[0].Kind != "mention" || deliveries[0].Origin != "article" || deliveries[0].EventID != cm.ID || cm.MentionTargets["@morgan"] != s.reader.ID {
			t.Fatalf("wrong or duplicated notice %+v, targets=%v", deliveries, cm.MentionTargets)
		}
		if path, err := notificationPath(s.db, &s.reader, &deliveries[0]); err != nil || !strings.HasSuffix(path, "#comment-"+cm.ID) {
			t.Fatalf("missing mention: %q %v", path, err)
		}
		if err := s.db.Model(&cm).Update("is_spam", true).Error; err != nil {
			t.Fatal(err)
		}
		if path, err := notificationPath(s.db, &s.reader, &deliveries[0]); err != nil || path != "" {
			t.Fatalf("moderated mention exposed: %q %v", path, err)
		}
		if err := s.db.Model(&cm).Update("is_spam", false).Error; err != nil {
			t.Fatal(err)
		}
		note["content"], note["tag"], note["updated"] = "edited", []any{}, time.Now().UTC().Format(time.RFC3339Nano)
		activity["id"], activity["type"] = remote.actor("bob")+"/edit-mention", "Update"
		s.inbox(t, remote, "bob", activity)
		if path, err := notificationPath(s.db, &s.reader, &deliveries[0]); err != nil || path != "" {
			t.Fatalf("withdrawn mention exposed: %q %v", path, err)
		}
		var count int64
		if err := s.db.Model(&model.NotificationDelivery{}).Where("recipient=?", s.reader.ID).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("duplicate notifications after approval and edit: %d %v", count, err)
		}
	}
}
