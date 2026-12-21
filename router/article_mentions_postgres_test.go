//go:build postgres_test

package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func TestPostgresArticleMentionDelivery(t *testing.T) {
	s := newFediverseTestSite(t)
	initializeTestEmojis(t)
	remote := newFollowableServer(t)
	base := webfingerBase
	webfingerBase = func(host string) string { return "http://" + host }
	t.Cleanup(func() { webfingerBase = base })
	handle := "@bob@" + remote.host()
	actor := remote.actor("bob")
	other := "@carol@" + remote.host()
	for _, kind := range []string{"Article", "Note"} {
		t.Run(kind, func(t *testing.T) {
			post := s.post
			post.ID, post.Slug = "", strings.ToLower(kind)
			post.RawTags = "music"
			if kind == "Note" {
				post.ObjectType = kind
			}
			post.Content = strings.Join([]string{
				"你好" + handle + "，再次 " + strings.ToUpper(handle) + "! :blobfoxwave:",
				"`" + other + "` [" + other + "](https://example.org/) prefix" + other + " https://example.com/" + other,
				"```access:private\n" + other + " :blobhaj_heart:\n```",
				"```\n" + other + "\n```",
				"@ada@example.test",
			}, "\n\n")
			if err := s.db.Create(&post).Error; err != nil {
				t.Fatal(err)
			}
			if err := federateArticle(&post, "Create"); err != nil {
				t.Fatal(err)
			}
			var rows []model.FediverseDelivery
			if err := s.db.Where("object_id=?", articleObjectIDOf(&post)).Find(&rows).Error; err != nil || len(rows) != 1 {
				t.Fatalf("expected a delivery without followers, got %v %v, HTML %s", rows, err, articleObject(&post)["content"])
			}
			row := rows[0]
			if row.Activity != "Create "+kind || row.Inbox != actor+"/inbox" || !slices.Equal(row.NamedRecipients, []string{actor}) {
				t.Fatalf("unexpected route %+v", row)
			}
			check := func(payload string) activitypub.Object {
				t.Helper()
				var a activitypub.Object
				if err := json.Unmarshal([]byte(payload), &a); err != nil {
					t.Fatal(err)
				}
				obj := a.Embedded("object")
				want := []string{actorID(s.author.ID) + "/followers", actor}
				tags, _ := obj["tag"].([]any)
				if !a.IsPublic() || !obj.IsPublic() || !slices.Equal(activitypub.IDs(a["cc"]), want) || !slices.Equal(activitypub.IDs(obj["cc"]), want) {
					t.Fatalf("bad public audience %s", payload)
				}
				mention := map[string]any{"type": "Mention", "href": actor, "name": handle}
				if len(tags) != 3 || !slices.ContainsFunc(tags, func(tag any) bool { return reflect.DeepEqual(tag, mention) }) || !strings.Contains(payload, "#music") {
					t.Fatalf("bad tags %s", payload)
				}
				if !strings.Contains(emojiTags(obj), ":blobfoxwave:") || !strings.Contains(payload, "joinmastodon.org/ns#Emoji") || strings.Contains(payload, "blobhaj_heart") {
					t.Fatalf("wrong emoji after resolving mentions: %s", payload)
				}
				if strings.Count(obj.String("content"), "u-url mention") != 2 || !strings.Contains(obj.String("content"), "你好 <span") {
					t.Fatalf("bad mention %s", payload)
				}
				return obj
			}
			obj := check(row.Payload)
			blocks, err := loadFediverseBlockList()
			if err != nil {
				t.Fatal(err)
			}
			rules, err := blocks.deliveryRefusals()
			if err != nil {
				t.Fatal(err)
			}
			if !rules.allowQueuedDelivery(&row) {
				t.Fatal("worker refused named recipient")
			}
			check(row.Payload)
			status, body, _ := s.get(t, "/ap/articles/"+post.ID, activitypub.ContentType)
			var fetched activitypub.Object
			if status != 200 || json.Unmarshal(body, &fetched) != nil || !reflect.DeepEqual(obj["tag"], fetched["tag"]) || !reflect.DeepEqual(obj["cc"], fetched["cc"]) || obj["content"] != fetched["content"] {
				t.Fatalf("GET disagrees with delivery: %d %s", status, body)
			}
			receipt, err := reserveNoteWithdrawal(&row)
			if err != nil || receipt == nil {
				t.Fatalf("in flight copy not tracked %v", err)
			}
			if err := s.db.Model(&post).Update("content", "mention removed").Error; err != nil {
				t.Fatal(err)
			}
			if err := federateArticle(&post, "Update"); err != nil {
				t.Fatal(err)
			}
			if rules.allowQueuedDelivery(&row) {
				t.Fatal("removed mention still authorized a retry")
			}
			if err := federateArticle(&post, "Delete"); err != nil {
				t.Fatal(err)
			}
			if err := s.db.Where("object_id=?", row.ObjectID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Activity != "Delete Tombstone" || rows[0].Inbox != row.Inbox || !slices.Equal(rows[0].NamedRecipients, row.NamedRecipients) {
				t.Fatalf("withdrawal %v %v", rows, err)
			}
		})
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if remote.webfingerGets != 2 || remote.actorGets["carol"] != 0 {
		t.Fatalf("unexpected lookups %d %+v", remote.webfingerGets, remote.actorGets)
	}
}

func TestPostgresArticleMentionEdits(t *testing.T) {
	s, save := editorSite(t)
	remote := newFollowableServer(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	publish := func(body string) {
		t.Helper()
		post := s.post
		post.Content = body
		post.ObjectType = "Note"
		if status := save(articleForm(post, model.VisibilityPublic, "")); status != 200 {
			t.Fatal(status)
		}
	}
	find := func(inbox string) []model.FediverseDelivery {
		t.Helper()
		var rows []model.FediverseDelivery
		if err := s.db.Where("object_id=? AND inbox=?", articleObjectIDOf(&s.post), inbox).Order("created_at,id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	handle := "@bob@" + remote.host()
	publish("new " + handle + " and @missing@" + remote.host())
	first := find(bob + "/inbox")
	followers := find("https://remote.example/inbox")
	if len(first) != 1 || first[0].Activity != "Create Note" || len(followers) != 1 || followers[0].Activity != "Update Note" || !strings.Contains(followers[0].Payload, bob) || !strings.Contains(first[0].Payload, "@missing@") {
		t.Fatalf("first delivery to a new server %+v, followers %+v", first, followers)
	}
	if err := s.db.Model(&first[0]).Update("failed", true).Error; err != nil {
		t.Fatal(err)
	}
	publish("updated " + handle)
	next := find(bob + "/inbox")
	if len(next) != 2 || next[1].Activity != "Update Note" || !next[0].Failed || !strings.Contains(next[0].Payload, "updated ") {
		t.Fatalf("updated routes %+v", next)
	}
	publish("now @carol@" + remote.host())
	if stale := find(bob + "/inbox"); len(stale) != 0 {
		t.Fatalf("stale named rows after edit: %+v", stale)
	}
	if rows := find(carol + "/inbox"); len(rows) != 1 || !slices.Equal(rows[0].NamedRecipients, []string{carol}) {
		t.Fatalf("new mention %+v", rows)
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: carol}).Error; err != nil {
		t.Fatal(err)
	}
	blocks, err := loadFediverseBlockList()
	if err != nil {
		t.Fatal(err)
	}
	rules, err := blocks.deliveryRefusals()
	if err != nil {
		t.Fatal(err)
	}
	if !rules.allowQueuedDelivery(&followers[0]) || strings.Contains(followers[0].Payload, carol) || strings.Contains(followers[0].Payload, bob) || !strings.Contains(followers[0].Payload, "@carol@") {
		t.Fatalf("blocked mention forwarded on retry %s", followers[0].Payload)
	}
	status, body, _ := s.get(t, "/ap/articles/"+s.post.ID, activitypub.ContentType)
	if status != 200 || strings.Contains(string(body), carol) {
		t.Fatalf("blocked mention on GET %d %s", status, body)
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if remote.webfingerGets != 3 {
		t.Errorf("discovery on retry, fetch or unchanged handle: %d", remote.webfingerGets)
	}
}

func TestPostgresArticleMentionAudience(t *testing.T) {
	s, save := editorSite(t)
	remote := newFollowableServer(t)
	bob, carol := remote.actor("bob"), remote.actor("carol")
	shared := remote.server.URL + "/inbox"
	remote.mu.Lock()
	remote.inboxByUser = map[string]string{"bob": shared, "carol": shared}
	remote.mu.Unlock()
	if err := s.db.Where("account_id=?", s.author.ID).Delete(&model.FediverseFollower{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: bob, Inbox: shared}).Error; err != nil {
		t.Fatal(err)
	}
	post := s.post
	post.Content = "@bob@" + remote.host() + " @carol@" + remote.host()
	for _, v := range []model.ArticleVisibility{model.VisibilityPrivate, model.VisibilityPublic} {
		if status := save(articleForm(post, v, "music")); status != 200 {
			t.Fatal(status)
		}
		if v == model.VisibilityPrivate && remote.webfingerGets != 0 {
			t.Fatal("private content triggered discovery")
		}
	}
	var stored model.Article
	if err := s.db.Take(&stored, "id=?", post.ID).Error; err != nil || stored.FederationGeneration != 1 || len(stored.FederationMentions) != 2 {
		t.Fatalf("republished generation %d, mentions %v, err %v", stored.FederationGeneration, stored.FederationMentions, err)
	}
	var rows []model.FediverseDelivery
	if err := s.db.Where("object_id=?", articleObjectIDOf(&stored)).Find(&rows).Error; err != nil || len(rows) != 1 || len(rows[0].NamedRecipients) != 2 || !slices.Contains(rows[0].NamedRecipients, bob) || !slices.Contains(rows[0].NamedRecipients, carol) {
		t.Fatalf("shared destination %+v %v", rows, err)
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: carol}).Error; err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	var receipts []model.DeliveredNote
	if err := s.db.Where("object_id=?", articleObjectIDOf(&stored)).Find(&receipts).Error; err != nil || len(receipts) != 1 || !slices.Equal(receipts[0].Recipients, []string{bob}) {
		t.Fatalf("tracked recipients %+v %v", receipts, err)
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	var created, withdrawn int
	for _, body := range remote.bodies {
		var a activitypub.Object
		if err := json.Unmarshal(body, &a); err != nil {
			t.Fatal(err)
		}
		switch {
		case a.Type() == "Delete" && activitypub.ID(a["object"]) == articleObjectIDOf(&post):
			withdrawn++
		case a.Type() == "Create" && activitypub.ID(a["object"]) == articleObjectIDOf(&stored):
			created++
			if strings.Contains(string(body), carol) || !strings.Contains(string(body), bob) {
				t.Fatalf("wrong audience %s", body)
			}
		default:
			t.Fatalf("unexpected activity %s", body)
		}
	}
	if withdrawn != 1 || created != 1 {
		t.Fatalf("received %d withdrawals and %d creates", withdrawn, created)
	}
}

func TestPostgresArticleMentionDiscovery(t *testing.T) {
	s, save := editorSite(t)
	remote := newFollowableServer(t)
	// Explicit follow discovery accepts a canonical handle, but text in a
	// public post must not silently notify an account with another subject.
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"subject": "acct:bob@" + remote.host(),
			"links": []any{map[string]any{"rel": "self", "type": activitypub.ContentType, "href": remote.actor("bob")}}})
	}))
	defer alias.Close()
	handle := "@bob@" + strings.TrimPrefix(alias.URL, "http://")
	post := s.post
	post.Content = "hello " + handle
	if status := save(articleForm(post, model.VisibilityPublic, "music")); status != 200 {
		t.Fatal(status)
	}
	var stored model.Article
	if err := s.db.Take(&stored, "id=?", post.ID).Error; err != nil || len(stored.FederationMentions) != 0 || stored.Content != post.Content {
		t.Fatalf("unverified handle: %+v %v", stored.FederationMentions, err)
	}
	if candidate, err := resolveFollowTarget(context.Background(), handle); err != nil || candidate.Target != remote.actor("bob") {
		t.Errorf("explicit follow lost canonical account: %+v %v", candidate, err)
	}
	attempts := failWrites(t, s.db, "remote_actors")
	post.Content = "hello @bob@" + remote.host()
	if status := save(articleForm(post, model.VisibilityPublic, "music")); status != http.StatusServiceUnavailable || attempts() == 0 {
		t.Errorf("actor cache unavailable: status %d, writes %d", status, attempts())
	}
	var after model.Article
	if err := s.db.Take(&after, "id=?", post.ID).Error; err != nil || after.Content != stored.Content {
		t.Fatalf("saved a partial edit: %q %v", after.Content, err)
	}
}
