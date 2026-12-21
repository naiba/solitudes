//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// A logged-in author has more rights than a machine representation. Even
// following an old page or Create link must use the current anonymous view.
func outboxReader(t *testing.T, site *fediverseTestSite) func(string) activitypub.Object {
	t.Helper()
	owner := func(w http.ResponseWriter, r *http.Request) error {
		requestValue(r, solitudes.CtxAccount, &site.author)
		return nil
	}
	site.app.Get("/ap/articles/:id/activity", fediverseArticleCreate)
	site.app.Get("/ap/articles/:id/:generation/activity", fediverseArticleCreate)
	site.app.Get("/ap/users/:id/:collection", owner, fediverseCollection)
	site.app.Get("/ap/articles/:id/:generation", fediverseArticle)
	return func(address string) activitypub.Object {
		t.Helper()
		if !strings.HasPrefix(address, publicBaseURL()+"/") {
			t.Fatalf("invalid local URL %q", address)
		}
		status, body, hdr := site.get(t, strings.TrimPrefix(address, publicBaseURL()), activitypub.ContentType)
		var doc activitypub.Object
		if status != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), activitypub.ContentType) || json.Unmarshal(body, &doc) != nil || doc.String("id") != address || doc["@context"] == nil || strings.Contains(string(body), "forbidden") {
			t.Fatalf("unexpected response for %s: %d %s", address, status, body)
		}
		return doc
	}
}

func TestPostgresOutboxAnonymousHistory(t *testing.T) {
	s := newFediverseTestSite(t)
	read := outboxReader(t, s)
	actor := actorID(s.author.ID)
	root := actor + "/outbox"
	body := "Visible paragraph @bob@social.example.\n\n"
	for _, level := range []string{"members", "editors", "private"} {
		body += "```access:" + level + "\nforbidden-" + level + " ![secret](/forbidden.jpg) @forbidden@social.example\n```\n\n"
	}
	body += "![photo](/visible.png)"
	bob := "https://social.example/users/bob"
	s.post.Content = body
	s.post.FederationMentions = map[string]string{"@bob@social.example": bob, "@forbidden@social.example": "https://social.example/users/forbidden"}
	if err := s.db.Save(&s.post).Error; err != nil {
		t.Fatal(err)
	}
	note := s.post
	note.ID, note.Slug, note.ObjectType, note.FederationGeneration = "", "greeting", "Note", 2
	note.CreatedAt = s.post.CreatedAt.Add(time.Minute)
	if err := s.db.Create(&note).Error; err != nil {
		t.Fatal(err)
	}
	for i, v := range []model.ArticleVisibility{model.VisibilityPrivate, model.VisibilityMembers, model.VisibilityEditors, model.VisibilityPublic, model.VisibilityPublic} {
		hidden := s.post
		hidden.ID, hidden.Slug, hidden.Title, hidden.Visibility = "", fmt.Sprintf("forbidden-%d", i), "forbidden", v
		if i == 3 {
			hidden.TemplateID = solitudes.PageTemplateID
		}
		if i == 4 {
			hidden.AuthorID = &s.reader.ID
		}
		if err := s.db.Create(&hidden).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Model(&s.author).Update("quote_policy", "manual").Error; err != nil {
		t.Fatal(err)
	}
	checkQuoteContext := func(doc activitypub.Object) {
		t.Helper()
		contexts, _ := doc["@context"].([]any)
		for _, item := range contexts {
			terms, _ := item.(map[string]any)
			if activitypub.Object(terms).Embedded("canQuote").String("@id") == "https://gotosocial.org/ns#canQuote" {
				return
			}
		}
		t.Errorf("missing quote vocabulary on %s: %v", doc.String("id"), doc["@context"])
	}
	collection := read(root)
	if collection.Type() != "OrderedCollection" || collection["totalItems"] != float64(2) || collection.String("first") == "" {
		t.Fatalf("outbox metadata: %+v", collection)
	}
	page := read(collection.String("first"))
	checkQuoteContext(page)
	items, _ := page["orderedItems"].([]any)
	if page.Type() != "OrderedCollectionPage" || page.String("partOf") != root || len(items) != 2 || page["next"] != nil || page["prev"] != nil {
		t.Fatalf("first page: %+v", page)
	}
	for i, post := range []*model.Article{&note, &s.post} {
		activity := activitypub.Object(items[i].(map[string]any))
		object := activity.Embedded("object")
		policy := object.Embedded("interactionPolicy").Embedded("canQuote")
		if !slices.Equal(activitypub.IDs(policy["manualApproval"]), []string{activitypub.PublicAudience}) || policy["automaticApproval"] != nil {
			t.Errorf("outbox does not reflect manual quote approval: %v", policy)
		}
		want := read(articleObjectIDOf(post))
		checkQuoteContext(want)
		delete(want, "@context")
		if activity.Type() != "Create" || activity.String("actor") != actor || !activity.IsPublic() || !object.IsPublic() || object.Type() != []string{"Note", "Article"}[i] || activity.String("published") != object.String("published") || !reflect.DeepEqual(object, want) {
			t.Fatalf("public activity %d: %+v", i, activity)
		}
		if !strings.Contains(object.String("content"), "Visible paragraph") || !slices.Equal(activitypub.IDs(activity["cc"]), []string{actor + "/followers", bob}) || !reflect.DeepEqual(activity["cc"], object["cc"]) {
			t.Fatalf("missing public text or mention: %+v", activity)
		}
		if i == 0 && object["attachment"] == nil || i == 1 && object["image"] == nil {
			t.Fatalf("missing image: %+v", object)
		}
		direct := read(activity.String("id"))
		checkQuoteContext(direct)
		delete(direct, "@context")
		if !reflect.DeepEqual(activity, direct) {
			t.Fatalf("Create differs on direct fetch: %+v", direct)
		}
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error; err != nil {
		t.Fatal(err)
	}
	refreshed := read(collection.String("first"))
	if encoded, _ := json.Marshal(refreshed); strings.Contains(string(encoded), bob) {
		t.Fatal("blocked actor in outbox")
	}
	if err := s.db.Model(&note).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := s.get(t, strings.TrimPrefix(activitypub.ID(items[0]), publicBaseURL()), activitypub.ContentType); status != 404 {
		t.Fatalf("private Create status %d", status)
	}
	if got := activitypub.IDs(read(collection.String("first"))["orderedItems"]); !slices.Equal(got, []string{activitypub.ID(items[1])}) {
		t.Fatalf("old page after hiding note: %v", got)
	}
}

func TestPostgresOutboxPages(t *testing.T) {
	s := newFediverseTestSite(t)
	read := outboxReader(t, s)
	root := actorID(s.author.ID) + "/outbox"
	ids := []string{s.post.ID}
	for i := range 41 {
		article := s.post
		article.ID, article.Slug = "", fmt.Sprintf("post-%d", i)
		if err := s.db.Create(&article).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, article.ID)
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	first := read(root).String("first")
	page := read(first)
	var seen []string
	for i := 0; ; i++ {
		items, ok := page["orderedItems"].([]any)
		if !ok || len(items) == 0 || len(items) > 20 || i > 2 {
			t.Fatalf("bad page: %+v", page)
		}
		for _, item := range items {
			seen = append(seen, strings.TrimPrefix(activitypub.ID(item.(map[string]any)["object"]), articleObjectID("")))
		}
		if i == 0 {
			// Newer posts and removing the boundary row must not shift page two.
			if err := s.db.Model(&model.Article{}).Where("id=?", seen[len(seen)-1]).Update("visibility", model.VisibilityPrivate).Error; err != nil {
				t.Fatal(err)
			}
			latest := s.post
			latest.ID, latest.Slug, latest.CreatedAt = "", "newer", time.Now().Add(time.Minute)
			if err := s.db.Create(&latest).Error; err != nil {
				t.Fatal(err)
			}
		}
		if i > 0 && page.String("prev") == "" {
			t.Fatal("missing prev")
		}
		if page.String("next") == "" {
			break
		}
		page = read(page.String("next"))
	}
	if !slices.Equal(seen, ids) {
		t.Fatalf("pagination yielded %v, want %v", seen, ids)
	}
	prev := read(page.String("prev"))
	if got := activitypub.IDs(prev["orderedItems"]); len(got) != 20 || prev.String("next") == "" || !slices.Equal(activitypub.IDs(read(prev.String("next"))["orderedItems"]), activitypub.IDs(page["orderedItems"])) {
		t.Fatalf("previous page: %+v", prev)
	}
}

func TestPostgresOutboxAvailability(t *testing.T) {
	s := newFediverseTestSite(t)
	read := outboxReader(t, s)
	root := actorID(s.author.ID) + "/outbox"
	path := strings.TrimPrefix(root, publicBaseURL())
	for _, q := range []string{"?page=true&before=invalid", "?page=true&after=invalid", "?page=true&page=true", "?page=true&before=1&after=2"} {
		if status, _, _ := s.get(t, path+q, activitypub.ContentType); status != 400 {
			t.Errorf("query %s: %d", q, status)
		}
	}
	t.Run("database error", func(t *testing.T) {
		failReads(t, s.db, "articles")
		for _, suffix := range []string{"", "?page=true"} {
			if status, _, header := s.get(t, path+suffix, activitypub.ContentType); status != 503 || header.Get("Retry-After") == "" {
				t.Errorf("failed read: %d %v", status, header)
			}
		}
	})
	if err := s.db.Model(&s.author).Updates(map[string]any{"disabled_at": time.Now(), "federation_paused_at": time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if collection := read(root); collection["totalItems"] != float64(0) {
		t.Errorf("suspended account: %+v", collection)
	}
	if items, ok := read(root + "?page=true")["orderedItems"].([]any); !ok || len(items) != 0 {
		t.Fatal("suspended outbox must be empty")
	}
}

func TestPostgresOutboxPublicationLifecycle(t *testing.T) {
	s, save := editorSite(t)
	read := outboxReader(t, s.fediverseTestSite)
	root := actorID(s.author.ID) + "/outbox"
	first := read(root).String("first")
	current := func() string {
		t.Helper()
		ids := activitypub.IDs(read(first)["orderedItems"])
		if len(ids) != 1 {
			t.Fatalf("expected a single public Create: %v", ids)
		}
		return ids[0]
	}
	publish := func(visibility model.ArticleVisibility, content string) {
		t.Helper()
		post := s.post
		post.Content = content
		post.ObjectType = "Note"
		if status := save(articleForm(post, visibility, "")); status != 200 {
			t.Fatalf("save: %d", status)
		}
	}
	old := current()
	publish(model.VisibilityMembers, "forbidden")
	if ids := activitypub.IDs(read(first)["orderedItems"]); len(ids) != 0 || read(root)["totalItems"] != float64(0) {
		t.Fatalf("member post in public history: %v", ids)
	}
	publish(model.VisibilityPublic, "new publication")
	newID := current()
	if old == newID {
		t.Fatal("reused the withdrawn activity ID")
	}
	if status, _, _ := s.get(t, strings.TrimPrefix(old, publicBaseURL()), activitypub.ContentType); status != http.StatusGone {
		t.Fatalf("withdrawn activity status %d", status)
	}
	var queued model.FediverseDelivery
	if err := s.db.Take(&queued, "activity=? AND account_id=?", "Create Note", s.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	var sent activitypub.Object
	if err := json.Unmarshal([]byte(queued.Payload), &sent); err != nil || !reflect.DeepEqual(sent, read(newID)) {
		t.Fatalf("queued Create and history differ: %s %v", queued.Payload, err)
	}
	publish(model.VisibilityPublic, "edited public paragraph\n\n"+"```access:private\nforbidden\n```")
	if current() != newID || !strings.Contains(read(newID).Embedded("object").String("content"), "edited public paragraph") {
		t.Fatal("edit lost the current publication")
	}
	if err := s.db.Delete(&s.post).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := s.get(t, strings.TrimPrefix(newID, publicBaseURL()), activitypub.ContentType); status != http.StatusNotFound || len(activitypub.IDs(read(first)["orderedItems"])) != 0 {
		t.Fatalf("deleted activity status %d", status)
	}
}
