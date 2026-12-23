//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// An article public again, with its comments, is published under new
// object ids. Mastodon keeps a tombstone for every object id it was told
// was deleted and silently drops a later Create with that id: published
// again under the old ids, they never came back there.
func TestPostgresAnArticlePublicAgainIsPublishedUnderNewIDs(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.app.Get("/ap/articles/:id/:generation", fediverseArticle)
	site.app.Get("/ap/comments/:id/:generation", fediverseComment)
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://remote.example/users/y", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	comment := memberCommentOnPost(t, site)
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previousSearch := solitudes.System.Search
	solitudes.System.Search = index
	t.Cleanup(func() { solitudes.System.Search = previousSearch })
	app := newTestRouter()
	app.Post("/account/publish", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, &site.author)
		return publishHandler(writer, httpRequest)
	})
	// Saved as the editor saves it.
	save := func(visibility model.ArticleVisibility, content string) {
		t.Helper()
		form := url.Values{"id": {site.post.ID}, "title": {site.post.Title}, "content": {content}, "slug": {site.post.Slug},
			"object_type": {model.ObjectArticle}, "template": {strconv.Itoa(int(solitudes.ArticleTemplateID))}, "visibility": {string(visibility)}, "new_version": {"0"}}
		request := httptest.NewRequest(http.MethodPost, "/account/publish", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := testRequest(app, request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("saving as %s: %d", visibility, response.StatusCode)
		}
	}
	setVisibility := func(visibility model.ArticleVisibility) { save(visibility, site.post.Content) }
	oldArticle, oldComment := publicBaseURL()+"/ap/articles/"+site.post.ID, publicBaseURL()+"/ap/comments/"+comment.ID
	newArticle, newComment := oldArticle+"/g1", oldComment+"/g1"
	setVisibility(model.VisibilityPrivate)
	setVisibility(model.VisibilityPublic)
	queued := func(kind, object string) int64 {
		var count int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("activity LIKE ? AND object_id = ?", kind+"%", object).Count(&count).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return count
	}
	// Withdrawn under the ids other servers know, published under new ones.
	if queued("Delete", oldArticle) == 0 || queued("Delete", oldComment) == 0 || queued("Create", newArticle) == 0 || queued("Create", newComment) == 0 {
		t.Fatalf("queued: Delete article %d, Delete comment %d, Create article %d, Create comment %d",
			queued("Delete", oldArticle), queued("Delete", oldComment), queued("Create", newArticle), queued("Create", newComment))
	}
	// The new ids answer with themselves; the old ones are gone.
	for old, current := range map[string]string{oldArticle: newArticle, oldComment: newComment} {
		path := current[len(publicBaseURL()):]
		status, body, _ := site.get(t, path, activitypub.ContentType)
		var object activitypub.Object
		if status == http.StatusOK {
			object, _ = decodeObject(body)
		}
		if status != http.StatusOK || object.String("id") != current {
			t.Fatalf("GET %s: %d %s", path, status, body)
		}
		if status, _, _ := site.get(t, old[len(publicBaseURL()):], activitypub.ContentType); status != http.StatusGone {
			t.Fatalf("GET %s, withdrawn: %d, want 410", old, status)
		}
	}
	// Answers to either id still reach the article and the comment.
	for _, ref := range []string{newArticle, oldArticle} {
		if article, _, err := localObjectFor(ref); err != nil || article == nil || article.ID != site.post.ID {
			t.Fatalf("%s does not name the article", ref)
		}
	}
	for _, ref := range []string{oldComment, newComment} {
		if article, found, err := localObjectFor(ref); err != nil || article == nil || article.ID != site.post.ID || found == nil || found.ID != comment.ID {
			t.Fatalf("%s does not name the comment on this article: %v", ref, err)
		}
	}
	// Edited, the article keeps its generation: saved whole, it went back
	// to the ids deleted elsewhere.
	save(model.VisibilityPublic, "Edited body.")
	var stored model.Article
	if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.FederationGeneration != 1 || queued("Update", newArticle) == 0 {
		t.Fatalf("after an edit: generation %d, Update under the new id %d", stored.FederationGeneration, queued("Update", newArticle))
	}

	// Withdrawn and published once more: deleted under the ids of the
	// first republication, published under a third pair.
	setVisibility(model.VisibilityPrivate)
	setVisibility(model.VisibilityPublic)
	thirdArticle, thirdComment := oldArticle+"/g2", oldComment+"/g2"
	if queued("Delete", newArticle) == 0 || queued("Delete", newComment) == 0 || queued("Create", thirdArticle) == 0 || queued("Create", thirdComment) == 0 {
		t.Fatalf("queued the second time: Delete article %d, Delete comment %d, Create article %d, Create comment %d",
			queued("Delete", newArticle), queued("Delete", newComment), queued("Create", thirdArticle), queued("Create", thirdComment))
	}
	if status, _, _ := site.get(t, thirdArticle[len(publicBaseURL()):], activitypub.ContentType); status != http.StatusOK {
		t.Fatalf("GET %s: %d", thirdArticle, status)
	}
	if status, _, _ := site.get(t, newArticle[len(publicBaseURL()):], activitypub.ContentType); status != http.StatusGone {
		t.Fatalf("GET %s, withdrawn: %d, want 410", newArticle, status)
	}
	// A like of the newest id is the article's, and so is its undoing.
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	like := map[string]any{"id": bob + "#likes/1", "type": "Like", "actor": bob, "object": thirdArticle}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", like)); status != http.StatusAccepted {
		t.Fatalf("like: %d %s", status, body)
	}
	if mentions, _ := loadArticleWebmentions(site.db, site.post.ID); mentions.Count() != 1 {
		t.Fatalf("a like of %s is not the article's: %d responses", thirdArticle, mentions.Count())
	}
	undo := map[string]any{"id": bob + "#likes/1/undo", "type": "Undo", "actor": bob, "object": like}
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", undo)); status != http.StatusAccepted {
		t.Fatalf("undo: %d %s", status, body)
	}
	if mentions, _ := loadArticleWebmentions(site.db, site.post.ID); mentions.Count() != 0 {
		t.Fatalf("the undone like stays: %d responses", mentions.Count())
	}
}

// The generation is saved with the visibility that makes it due, in the
// same statement. Counted up afterwards on its own, a failed count left
// the article on generation 0, and a save between the two published the
// article again under the ids just deleted elsewhere.
func TestPostgresAGenerationChangesOnlyWithTheVisibility(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://remote.example/users/y", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	// Any other change of the generation fails, as the separate count did
	// under a lock timeout.
	if err := site.db.Exec(`CREATE FUNCTION refuse_lone_generation_change() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.federation_generation <> OLD.federation_generation AND NEW.visibility = OLD.visibility THEN
				RAISE EXCEPTION 'generation changed without the visibility';
			END IF;
			RETURN NEW;
		END $$`).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Exec(`CREATE TRIGGER refuse_lone_generation_change BEFORE UPDATE ON articles FOR EACH ROW EXECUTE FUNCTION refuse_lone_generation_change()`).Error; err != nil {
		t.Fatal(err)
	}
	index, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	previousSearch := solitudes.System.Search
	solitudes.System.Search = index
	t.Cleanup(func() { solitudes.System.Search = previousSearch })
	app := newTestRouter()
	app.Post("/account/publish", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, &site.author)
		return publishHandler(writer, httpRequest)
	})
	for _, visibility := range []model.ArticleVisibility{model.VisibilityPrivate, model.VisibilityPublic} {
		form := url.Values{"id": {site.post.ID}, "title": {site.post.Title}, "content": {site.post.Content}, "slug": {site.post.Slug},
			"object_type": {model.ObjectArticle}, "template": {strconv.Itoa(int(solitudes.ArticleTemplateID))}, "visibility": {string(visibility)}, "new_version": {"0"}}
		request := httptest.NewRequest(http.MethodPost, "/account/publish", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := testRequest(app, request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("saving as %s: %d", visibility, response.StatusCode)
		}
	}
	var stored model.Article
	if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var created int64
	if err := site.db.Model(&model.FediverseDelivery{}).Where("activity LIKE 'Create%' AND object_id = ?", articleObjectID(site.post.ID)+"/g1").Count(&created).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.FederationGeneration != 1 || created == 0 {
		t.Fatalf("published again: generation %d, %d Creates under the new id", stored.FederationGeneration, created)
	}
}

// A page is not a fediverse object: checked for visibility only,
// /ap/articles/{page id} served pages, and likes of them were taken.
func TestPostgresPagesAreNotFediverseObjects(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	page := model.Article{Title: "About", Slug: "about-page", Content: "About me", TemplateID: solitudes.PageTemplateID, Version: 1,
		Visibility: model.VisibilityPublic, AuthorID: &site.author.ID}
	if err := site.db.Create(&page).Error; err != nil {
		t.Fatal(err)
	}
	if status, body, _ := site.get(t, "/ap/articles/"+page.ID, activitypub.ContentType); status != http.StatusNotFound {
		t.Fatalf("GET the page as an object: %d %s", status, body)
	}
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": bob + "#like-page", "type": "Like", "actor": bob,
		"object": articleObjectID(page.ID)})); status != http.StatusAccepted {
		t.Fatalf("like: %d %s", status, body)
	}
	var likes int64
	if err := site.db.Model(&model.Webmention{}).Where("article_id = ?", page.ID).Count(&likes).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if likes != 0 {
		t.Fatal("a like of a page was kept")
	}
}
