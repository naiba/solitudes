//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/lib/pq"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// changeBeforeLocking runs change once, on another connection, just before
// the first statement that locks a row of table: as another request
// committing between the preparation of a save and its transaction.
// The test database has one connection: the change opens its own.
func changeBeforeLocking(t *testing.T, db *gorm.DB, table string, change func(db *gorm.DB)) {
	t.Helper()
	var once sync.Once
	other := otherTestConnection(t, db)
	name := "test:change-before-locking-" + table
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if _, locking := tx.Statement.Clauses["FOR"]; !locking || tx.Statement.Table != table {
			return
		}
		once.Do(func() { change(other) })
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(name) })
}

// changeBeforeWriting runs change once, on another connection, just
// before the first delete or update (write) of a row of table.
func changeBeforeWriting(t *testing.T, db *gorm.DB, write, table string, change func(db *gorm.DB)) {
	t.Helper()
	var once sync.Once
	other := otherTestConnection(t, db)
	name := "test:change-before-" + write + "-" + table
	hook := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			once.Do(func() { change(other) })
		}
	}
	var err error
	if write == "delete" {
		err = db.Callback().Delete().Before("gorm:delete").Register(name, hook)
		t.Cleanup(func() { db.Callback().Delete().Remove(name) })
	} else {
		err = db.Callback().Update().Before("gorm:update").Register(name, hook)
		t.Cleanup(func() { db.Callback().Update().Remove(name) })
	}
	if err != nil {
		t.Fatal(err)
	}
}

// otherTestConnection is a second connection to the test's schema (the
// test database has one connection).
func otherTestConnection(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	var schema string
	if err := db.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil {
		t.Fatal(err)
	}
	other, err := gorm.Open(postgres.Open(os.Getenv("SOLITUDES_TEST_POSTGRES_DSN")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := other.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := other.Exec("SET search_path TO " + pq.QuoteIdentifier(schema)).Error; err != nil {
		t.Fatal(err)
	}
	// A synchronous test hook cannot wait for its caller to release a
	// lock. Fail at the conflicting statement instead of hanging the suite.
	if err := other.Exec("SET lock_timeout = '3s'").Error; err != nil {
		t.Fatal(err)
	}
	return other
}

// queuedPayloads returns the queued payloads of one kind about an object.
func queuedPayloads(t *testing.T, db *gorm.DB, kind, objectID string) []map[string]any {
	t.Helper()
	var rows []model.FediverseDelivery
	if err := db.Where("split_part(activity, ' ', 1) = ? AND object_id = ?", kind, objectID).Order("created_at, id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var payloads []map[string]any
	for _, row := range rows {
		var payload map[string]any
		if err := json.Unmarshal([]byte(row.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, payload)
	}
	return payloads
}

// postComment sends a comment through the comment form's endpoint as the
// reader and returns the status and the new comment's id.
func postComment(t *testing.T, site *followingTestSite, content string) (int, string) {
	t.Helper()
	return postArticleComment(t, site, map[string]any{"content": content})
}

func postArticleComment(t *testing.T, site *followingTestSite, fields map[string]any) (int, string) {
	t.Helper()
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Fatal(err)
	}
	fields["slug"], fields["version"] = article.Slug, article.Version
	payload, _ := json.Marshal(fields)
	request := httptest.NewRequest(http.MethodPost, "https://example.test/api/comment", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://example.test")
	request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
	recorder := httptest.NewRecorder()
	site.pages.ServeHTTP(recorder, request)
	var answer struct{ ID string }
	_ = json.Unmarshal(recorder.Body.Bytes(), &answer)
	return recorder.Code, answer.ID
}

// editorSite is a following test site whose author saves through the
// editor's endpoint.
func editorSite(t *testing.T) (*followingTestSite, func(form url.Values) int) {
	t.Helper()
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/api/comment", commentHandler)
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://remote.example/users/y", Inbox: "https://remote.example/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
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
	save := func(form url.Values) int {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/account/publish", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := testRequest(app, request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	return site, save
}

func articleForm(article model.Article, visibility model.ArticleVisibility, tags string) url.Values {
	return url.Values{"object_type": {article.ObjectType}, "id": {article.ID}, "title": {article.Title}, "content": {article.Content}, "slug": {article.Slug}, "tags": {tags},
		"template": {strconv.Itoa(int(solitudes.ArticleTemplateID))}, "visibility": {string(visibility)}, "new_version": {"0"}}
}

func TestPostgresArticleCommentClosureTime(t *testing.T) {
	site, save := editorSite(t)
	edit := func(closed bool) *time.Time {
		t.Helper()
		form := articleForm(site.post, model.VisibilityPublic, "go")
		form.Set("disable_comment", strconv.FormatBool(closed))
		if status := save(form); status != http.StatusOK {
			t.Fatalf("saving with comments disabled=%t: status %d", closed, status)
		}
		var stored model.Article
		if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil {
			t.Fatal(err)
		}
		if stored.DisableComment != closed {
			t.Fatalf("disable_comment = %t, want %t", stored.DisableComment, closed)
		}
		return stored.CommentsClosedAt
	}
	started := time.Now().Truncate(time.Microsecond)
	closedAt := edit(true)
	if closedAt == nil || closedAt.Before(started) || closedAt.After(time.Now()) {
		t.Fatalf("unexpected closure time %v", closedAt)
	}
	if edited := edit(true); edited == nil || !edited.Equal(*closedAt) {
		t.Fatalf("editing a closed post changed closure time from %v to %v", closedAt, edited)
	}
	if err := site.db.Model(&site.post).UpdateColumn("comments_closed_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	if edited := edit(true); edited != nil {
		t.Fatalf("editing a closed post invented a closure time %v", edited)
	}
	if reopened := edit(false); reopened != nil {
		t.Fatalf("reopened post has a closure time %v", reopened)
	}
	if reclosed := edit(true); reclosed == nil || !reclosed.After(*closedAt) {
		t.Fatalf("second closure did not record a new time: %v", reclosed)
	}
	if reopened := edit(false); reopened != nil {
		t.Fatalf("reopening did not clear closure time %v", reopened)
	}
}

// updatedOf is when an Update says its object was edited.
func updatedOf(t *testing.T, payload map[string]any) time.Time {
	t.Helper()
	raw, _ := payload["object"].(map[string]any)["updated"].(string)
	updated, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("an Update without its edit time (%q): Mastodon only applies an Update newer than the edit it has", raw)
	}
	return updated
}

func TestPostgresTagRenamePreservesFederatedType(t *testing.T) {
	site, _ := editorSite(t)
	for _, step := range []struct{ from, to, kind string }{{"go", "Topic", "Article"}, {"Topic", "Note", "Article"}, {"Note", "", "Article"}} {
		if err := retag(step.from, step.to); err != nil {
			t.Fatal(err)
		}
		updates := queuedPayloads(t, site.db, "Update", articleObjectID(site.post.ID))
		if len(updates) == 0 || updates[len(updates)-1]["object"].(map[string]any)["type"] != step.kind {
			t.Fatalf("want %s: %v", step.kind, updates)
		}
	}
}

// A tag renamed or removed in the tag management changes the hashtags of
// the public articles it was on: their followers' servers get the
// articles again (Update), saved with the change and a new edit time.
// Changed here alone, Mastodon kept showing the old hashtag on those
// posts; sent with the old edit time (or none, for an article never
// edited), it ignored the Update. A private article changes its tags
// without an Update.
func TestPostgresARenamedOrRemovedTagReachesFollowersServers(t *testing.T) {
	site, _ := editorSite(t)
	site.post.UpdatedAt = time.Now().Add(-time.Hour)
	if err := site.db.Model(&site.post).UpdateColumns(map[string]any{"created_at": site.post.UpdatedAt.Add(-time.Hour), "updated_at": site.post.UpdatedAt}).Error; err != nil {
		t.Fatal(err)
	}
	private := model.Article{Title: "Private", Slug: "private-tagged", Content: "x", TemplateID: solitudes.ArticleTemplateID, Version: 1,
		Visibility: model.VisibilityPrivate, AuthorID: &site.author.ID, RawTags: "go"}
	if err := site.db.Create(&private).Error; err != nil {
		t.Fatal(err)
	}
	// Neither a members-only article nor a public page leaves the site:
	// their tags change, with no Update.
	unsent := []model.Article{
		{Title: "Members", Slug: "members-tagged", Content: "x", TemplateID: solitudes.ArticleTemplateID, Version: 1,
			Visibility: model.VisibilityMembers, AuthorID: &site.author.ID, RawTags: "go"},
		{Title: "Page", Slug: "page-tagged", Content: "x", TemplateID: solitudes.PageTemplateID, Version: 1,
			Visibility: model.VisibilityPublic, AuthorID: &site.author.ID, RawTags: "go"},
	}
	for i := range unsent {
		if err := site.db.Create(&unsent[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := retag("go", "go"); err != nil {
		t.Error(err)
	}
	if err := retag("go", "golang"); err != nil {
		t.Fatal(err)
	}
	updates := queuedPayloads(t, site.db, "Update", articleObjectID(site.post.ID))
	if len(updates) != 1 || strings.Join(hashtagNames(updates[0]), " ") != "#golang #web" {
		t.Fatalf("after renaming go to golang: %d Updates %v", len(updates), updates)
	}
	first := updatedOf(t, updates[0])
	assertPublishedEdit(t, site, first)
	if !first.After(site.post.UpdatedAt.Truncate(time.Millisecond)) {
		t.Fatalf("the rename was sent as edited at %v, the article's last edit was %v", first, site.post.UpdatedAt)
	}
	var privateStored model.Article
	if err := site.db.Take(&privateStored, "id = ?", private.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if strings.Join(privateStored.Tags, ",") != "golang" || len(queuedPayloads(t, site.db, "Update", articleObjectID(private.ID))) != 0 {
		t.Fatalf("the private article: tags %v, Updates sent %d", privateStored.Tags, len(queuedPayloads(t, site.db, "Update", articleObjectID(private.ID))))
	}
	for _, article := range unsent {
		var stored model.Article
		if err := site.db.Take(&stored, "id = ?", article.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if strings.Join(stored.Tags, ",") != "golang" || len(queuedPayloads(t, site.db, "Update", articleObjectID(article.ID))) != 0 {
			t.Fatalf("%s: tags %v, Updates sent %d", article.Title, stored.Tags, len(queuedPayloads(t, site.db, "Update", articleObjectID(article.ID))))
		}
	}

	if err := retag("web", ""); err != nil {
		t.Fatal(err)
	}
	var stored model.Article
	if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	updates = queuedPayloads(t, site.db, "Update", articleObjectID(site.post.ID))
	// The first Update waits ahead of the second (see storeIn).
	latest := map[string]bool{}
	var newest time.Time
	for _, update := range updates {
		latest[strings.Join(hashtagNames(update), " ")] = true
		if updated := updatedOf(t, update); updated.After(newest) {
			newest = updated
		}
	}
	if strings.Join(stored.Tags, ",") != "golang" || len(updates) != 2 || !latest["#golang"] || !newest.After(first) {
		t.Fatalf("after removing web: tags %v, %d Updates %v", stored.Tags, len(updates), updates)
	}
	assertPublishedEdit(t, site, newest)
}

// A comment written under an article published again answers the
// article under its current ids. The comment form read the article
// without its generation: the comment went out under generation 0,
// answering an id other servers keep as deleted, and its later Delete
// (under /gN) did not match what they had.
func TestPostgresACommentOnAnArticlePublicAgainUsesItsGeneration(t *testing.T) {
	site, _ := editorSite(t)
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("federation_generation", 1).Error; err != nil {
		t.Fatal(err)
	}
	status, id := postComment(t, site, "A comment on the article public again")
	if status != http.StatusOK || id == "" {
		t.Fatalf("comment: %d", status)
	}
	if old := queuedPayloads(t, site.db, "Create", commentObjectID(id)); len(old) != 0 {
		t.Fatal("the comment went out under the id of generation 0")
	}
	created := queuedPayloads(t, site.db, "Create", commentObjectID(id)+"/g1")
	if len(created) != 1 {
		t.Fatalf("%d Creates under the comment's current id", len(created))
	}
	if inReplyTo := created[0]["object"].(map[string]any)["inReplyTo"]; inReplyTo != articleObjectID(site.post.ID)+"/g1" {
		t.Fatalf("the comment answers %v", inReplyTo)
	}
}

// hashtagNames lists the names of an activity's Hashtags.
func hashtagNames(payload map[string]any) []string {
	var names []string
	tags, _ := payload["object"].(map[string]any)["tag"].([]any)
	for _, tag := range tags {
		if entry, ok := tag.(map[string]any); ok && entry["type"] == "Hashtag" {
			names = append(names, entry["name"].(string))
		}
	}
	return names
}

// An article saved from the editor carries its tags as hashtags. The
// activities were prepared before saving parsed the tags field: a Create
// went out without hashtags, and an Update cleared those a server had.
func TestPostgresAnArticleSavedFromTheEditorCarriesItsHashtags(t *testing.T) {
	site, save := editorSite(t)
	if status := save(url.Values{"title": {"Tagged"}, "content": {"Tagged body."}, "slug": {"tagged-article"}, "tags": {"go,fediverse"},
		"object_type": {model.ObjectArticle}, "template": {strconv.Itoa(int(solitudes.ArticleTemplateID))}, "visibility": {"public"}, "new_version": {"0"}}); status != http.StatusOK {
		t.Fatalf("publish: %d", status)
	}
	var created model.Article
	if err := site.db.Take(&created, "slug = ?", "tagged-article").Error; err != nil {
		t.Fatal(err)
	}
	creates := queuedPayloads(t, site.db, "Create", articleObjectID(created.ID))
	if len(creates) != 1 || strings.Join(hashtagNames(creates[0]), " ") != "#go #fediverse" {
		t.Fatalf("the Create's hashtags: %d Creates, %v", len(creates), creates)
	}
	if status := save(articleForm(created, model.VisibilityPublic, "go,rust")); status != http.StatusOK {
		t.Fatalf("edit: %d", status)
	}
	updates := queuedPayloads(t, site.db, "Update", articleObjectID(created.ID))
	if len(updates) != 1 || strings.Join(hashtagNames(updates[0]), " ") != "#go #rust" {
		t.Fatalf("the Update's hashtags: %d Updates, %v", len(updates), updates)
	}
	// Edited within its first minute, the Update still names the edit.
	updatedOf(t, updates[0])
}

// What a save sends is prepared before its transaction from the article
// and comments as read then; the transaction checks them again, locked.
// Unchecked, a change committed in between went unannounced: an article
// made public meanwhile stayed on other servers once deleted here, and a
// comment written meanwhile was neither withdrawn with its article nor
// sent under the article's new ids.
func TestPostgresASaveIsPreparedAgainWhenWhatItWasPreparedFromChanged(t *testing.T) {
	newComment := func(db *gorm.DB, site *followingTestSite, spam bool) model.Comment {
		comment := model.Comment{Nickname: "Morgan", Content: "Written meanwhile", AccountID: &site.reader.ID, ArticleID: &site.post.ID, Markdown: true, IsSpam: spam}
		if err := db.Create(&comment).Error; err != nil {
			t.Fatal(err)
		}
		return comment
	}
	t.Run("an article deleted while it is made public", func(t *testing.T) {
		site, _ := editorSite(t)
		site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("visibility", model.VisibilityPrivate)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
			db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("visibility", model.VisibilityPublic)
		})
		if err := deleteArticleByID(&site.author, site.post.ID, nil); err != nil {
			t.Fatal(err)
		}
		if len(queuedPayloads(t, site.db, "Delete", articleObjectID(site.post.ID))) != 1 {
			t.Fatal("the article made public meanwhile was not withdrawn")
		}
	})
	t.Run("an article deleted while a comment is written", func(t *testing.T) {
		site, _ := editorSite(t)
		var written model.Comment
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) { written = newComment(db, site, false) })
		if err := deleteArticleByID(&site.author, site.post.ID, nil); err != nil {
			t.Fatal(err)
		}
		if len(queuedPayloads(t, site.db, "Delete", commentObjectID(written.ID))) != 1 {
			t.Fatal("the comment written meanwhile was not withdrawn with its article")
		}
	})
	t.Run("an article withdrawn while a comment is written", func(t *testing.T) {
		site, save := editorSite(t)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) { newComment(db, site, false) })
		if status := save(articleForm(site.post, model.VisibilityPrivate, "go,web")); status != http.StatusConflict {
			t.Fatalf("a withdrawal that missed a comment: %d, want 409", status)
		}
		var stored model.Article
		if err := site.db.Take(&stored, "id = ?", site.post.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if !stored.Public() || len(queuedPayloads(t, site.db, "Delete", articleObjectID(site.post.ID))) != 0 {
			t.Fatal("the withdrawal was saved, though it missed the comment written meanwhile")
		}
	})
	t.Run("an article saved while one of its tags is renamed", func(t *testing.T) {
		site, save := editorSite(t)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
			db.Exec("UPDATE articles SET tags = array_replace(tags, 'go', 'golang') WHERE id = ?", site.post.ID)
		})
		if status := save(articleForm(site.post, model.VisibilityPublic, "go,web")); status != http.StatusConflict {
			t.Fatalf("a save that would write the old tag back: %d, want 409", status)
		}
	})
	t.Run("a comment written while its article is published again", func(t *testing.T) {
		site, _ := editorSite(t)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
			db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("federation_generation", 1)
		})
		status, id := postComment(t, site, "Written while the article changed")
		if status != http.StatusOK {
			t.Fatalf("comment: %d", status)
		}
		if len(queuedPayloads(t, site.db, "Create", commentObjectID(id))) != 0 || len(queuedPayloads(t, site.db, "Create", commentObjectID(id)+"/g1")) != 1 {
			t.Fatal("the comment was not sent under the article's new ids")
		}
	})
	t.Run("a comment written while its article's address moves to another article", func(t *testing.T) {
		site, _ := editorSite(t)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
			db.Model(&model.Article{}).Where("id = ?", site.post.ID).Update("slug", site.post.Slug+"-moved")
			other := model.Article{Title: "Another", Slug: site.post.Slug, Content: "Another article.", TemplateID: solitudes.ArticleTemplateID, Version: 1,
				Visibility: model.VisibilityPublic, AuthorID: &site.author.ID}
			if err := db.Create(&other).Error; err != nil {
				t.Error(err)
			}
		})
		status, id := postComment(t, site, "Written while the address moved")
		if status != http.StatusOK {
			t.Fatalf("comment: %d", status)
		}
		var stored model.Comment
		if err := site.db.Take(&stored, "id = ?", id).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		creates := queuedPayloads(t, site.db, "Create", commentObjectID(id))
		if stored.ArticleID == nil || *stored.ArticleID != site.post.ID || len(creates) == 0 ||
			creates[0]["object"].(map[string]any)["inReplyTo"] != articleObjectID(site.post.ID) {
			t.Fatalf("saved on %v, sent answering %v, want both the article it was written on", stored.ArticleID, creates)
		}
	})
	t.Run("a comment restored while its article leaves the public", func(t *testing.T) {
		site, _ := editorSite(t)
		hidden := newComment(site.db, site, true)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
			db.Model(&model.Article{}).Where("id = ?", site.post.ID).Updates(map[string]any{"visibility": model.VisibilityPrivate, "federation_generation": 1})
		})
		if _, err := setCommentSpam(hidden, false, "", nil); err != nil {
			t.Fatal(err)
		}
		var count int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("object_id LIKE ?", commentObjectID(hidden.ID)+"%").Count(&count).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if count != 0 {
			t.Fatal("a comment restored under an article no longer public was sent")
		}
	})
	t.Run("a hidden comment deleted while it is restored", func(t *testing.T) {
		site, _ := editorSite(t)
		hidden := newComment(site.db, site, true)
		changeBeforeLocking(t, site.db, "articles", func(db *gorm.DB) {
			db.Model(&model.Comment{}).Where("id = ?", hidden.ID).Update("is_spam", false)
		})
		if err := deleteCommentAndWithdraw(hidden, nil); err != nil {
			t.Fatal(err)
		}
		if len(queuedPayloads(t, site.db, "Delete", commentObjectID(hidden.ID))) != 1 {
			t.Fatal("the comment restored meanwhile was not withdrawn")
		}
	})
	t.Run("a conversation reply deleted while it is restored", func(t *testing.T) {
		site, _ := editorSite(t)
		remote := newFollowableServer(t)
		followBob(t, site, remote)
		note := remote.note("bob", "state-check", "<p>Hello</p>", true)
		site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/state-check", "type": "Create", "actor": remote.actor("bob"), "object": note})
		var post model.RemotePost
		if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
			t.Fatal(err)
		}
		reply := model.Comment{Nickname: "Morgan", Content: "A hidden reply", AccountID: &site.reader.ID, RemotePostID: &post.ID, Markdown: true, IsSpam: true}
		if err := site.db.Create(&reply).Error; err != nil {
			t.Fatal(err)
		}
		changeBeforeLocking(t, site.db, "comments", func(db *gorm.DB) {
			db.Model(&model.Comment{}).Where("id = ?", reply.ID).Update("is_spam", false)
		})
		if err := deleteCommentAndWithdraw(reply, nil); err != nil {
			t.Fatal(err)
		}
		// One per inbox: the member's followers' and Bob's.
		if len(queuedPayloads(t, site.db, "Delete", commentObjectID(reply.ID))) != 2 {
			t.Fatal("the reply restored meanwhile was not withdrawn")
		}
	})
}

func TestPostgresCommentWriterPermissionAfterDemotion(t *testing.T) {
	s, _ := editorSite(t)
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityEditors).Error; err != nil {
		t.Fatal(err)
	}
	changeBeforeLocking(t, s.db, "accounts", func(db *gorm.DB) {
		if err := db.Model(&model.Account{}).Where("id=?", s.reader.ID).Update("role", model.RoleUser).Error; err != nil {
			t.Fatal(err)
		}
	})
	status, id := postComment(t, s, "Access lost")
	var rows int64
	if err := s.db.Model(&model.Comment{}).Where("article_id=?", s.post.ID).Count(&rows).Error; err != nil || status != 404 || id != "" || rows != 0 {
		t.Fatalf("comment %d %s rows=%d %v", status, id, rows, err)
	}
}
func TestPostgresDeletedArticleLeavesNoSearchDocument(t *testing.T) {
	s, _ := editorSite(t)
	id := s.post.GetIndexID()
	if err := solitudes.System.Search.Index(id, s.post); err != nil {
		t.Fatal(err)
	}
	if err := deleteArticleByID(&s.author, s.post.ID, nil); err != nil {
		t.Fatal(err)
	}
	if doc, err := solitudes.System.Search.Document(id); err != nil || doc != nil {
		t.Fatal("stale index", id, err)
	}
}
func TestPostgresModeratedNicknameReachesFollowers(t *testing.T) {
	s, _ := editorSite(t)
	s.pages.Post("/admin/users/{id}/nickname", requireAdmin, updateUserNickname)
	status, _, _ := s.page(t, "POST", "/admin/users/"+s.reader.ID+"/nickname", "author-session", url.Values{"nickname": {"Corrected"}})
	var row model.FediverseDelivery
	if err := s.db.Take(&row, "account_id=? AND activity=?", s.reader.ID, profileUpdateActivity).Error; err != nil || status != 303 || !strings.Contains(row.Payload, "Corrected") {
		t.Fatal(status, err)
	}
}
func TestPostgresDisabledProfileByIDAndLookupFailure(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/users/{id}", publicUserProfile)
	if err := s.db.Model(&s.reader).Updates(map[string]any{"disabled_at": time.Now(), "bio": "Forbidden text"}).Error; err != nil {
		t.Fatal(err)
	}
	if status, body, _ := s.page(t, "GET", "/users/"+s.reader.ID, "", nil); status != 404 || strings.Contains(body, "Forbidden text") {
		t.Error(status)
	}
	if err := s.db.Callback().Query().Before("gorm:query").Register("test:profile-query-error", func(tx *gorm.DB) {
		if tx.Statement.Table == "accounts" {
			tx.AddError(os.ErrDeadlineExceeded)
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer s.db.Callback().Query().Remove("test:profile-query-error")
	if status, _, _ := s.page(t, "GET", "/@ada", "", nil); status < 500 {
		t.Error(status)
	}
}
func TestPostgresArticleReplacementFields(t *testing.T) {
	s, save := editorSite(t)
	for _, tags := range []string{"Note", "go", ""} {
		f := articleForm(s.post, model.VisibilityPublic, tags)
		if tags == "Note" {
			f.Set("object_type", "Note")
		}
		f.Set("content", "text only")
		if code := save(f); code != 200 {
			t.Fatal(code)
		}
		queued := queuedPayloads(t, s.db, "Update", articleObjectIDOf(&s.post))
		if len(queued) == 0 {
			t.Fatal("no Update")
		}
		obj := queued[len(queued)-1]["object"].(map[string]any)
		if a, ok := obj["attachment"].([]any); !ok || len(a) != 0 {
			t.Errorf("%s missing explicit attachment clear", tags)
		}
		if a, ok := obj["image"].([]any); !ok || len(a) != 0 {
			t.Errorf("%s missing image clear", tags)
		}
		if tags == "" {
			if a, ok := obj["tag"].([]any); !ok || len(a) != 0 {
				t.Errorf("missing tag clear: %v", obj["tag"])
			}
		}
		if tags == "Note" && (obj["name"] != "" || obj["summary"] != "") {
			t.Error("missing title/summary clears")
		}
	}
}
func TestPostgresCanonicalArticleWithdrawal(t *testing.T) {
	s, save := editorSite(t)
	f := articleForm(s.post, model.VisibilityPrivate, "go")
	f.Set("id", strings.ToUpper(s.post.ID))
	if code := save(f); code != 200 {
		t.Fatal(code)
	}
	if len(queuedPayloads(t, s.db, "Delete", articleObjectIDOf(&s.post))) != 1 {
		t.Error("missing canonical Delete")
	}
}

func TestPostgresModeratedAncestorFederation(t *testing.T) {
	for _, entry := range []string{"moderator", "remote withdrawal", "remote edit"} {
		t.Run(entry, func(t *testing.T) { checkPromotedReplies(t, entry) })
	}
}

func checkPromotedReplies(t *testing.T, entry string) {
	s, _ := editorSite(t)
	parent := model.Comment{ArticleID: &s.post.ID, Content: "parent"}
	remoteID := "https://author.example/parent"
	if entry != "moderator" {
		parent.RemoteAuthorURL, parent.RemoteID, parent.Source = "https://author.example/actor", &remoteID, "activitypub"
	}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	child := model.Comment{ArticleID: &s.post.ID, ReplyTo: &parent.ID, AccountID: &s.reader.ID, Content: "member answer"}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(child.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	grandchild := model.Comment{ArticleID: &s.post.ID, ReplyTo: &child.ID, AccountID: &s.reader.ID, Content: "nested answer"}
	if err := s.db.Create(&grandchild).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(grandchild.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	id := publishedCommentID(&child, &s.post)
	check := func(want int) {
		t.Helper()
		status, body, _ := s.get(t, "/ap/comments/"+child.ID, "application/activity+json")
		if status != want || strings.Contains(string(body), child.Content) != (want == 200) {
			t.Errorf("object %d want %d", status, want)
		}
	}
	check(200)
	if changed, err := setCommentSpam(parent, true, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	check(404)
	if live, err := publishedNow(id); err != nil || live {
		t.Errorf("hidden object live %v %v", live, err)
	}
	if len(queuedPayloads(t, s.db, "Create", id)) != 0 || len(queuedPayloads(t, s.db, "Delete", id)) != 1 {
		t.Error("missing descendant withdrawal")
	}
	if err := s.db.Take(&parent, "id=?", parent.ID).Error; err != nil {
		t.Fatal(err)
	}
	if changed, err := setCommentSpam(parent, false, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if err := s.db.Take(&child, "id=?", child.ID).Error; err != nil || child.FederationGeneration != 1 || len(queuedPayloads(t, s.db, "Create", publishedCommentID(&child, &s.post))) != 1 {
		t.Errorf("descendant not republished %v %d", err, child.FederationGeneration)
	}
	if err := s.db.Take(&grandchild, "id=?", grandchild.ID).Error; err != nil || grandchild.FederationGeneration != 1 {
		t.Fatalf("grandchild %d %v", grandchild.FederationGeneration, err)
	}
	posted := queuedPayloads(t, s.db, "Create", publishedCommentID(&grandchild, &s.post))
	if len(posted) != 1 || posted[0]["object"].(map[string]any)["inReplyTo"] != publishedCommentID(&child, &s.post) {
		t.Errorf("wrong parent after restore: %v", posted)
	}

	if changed, err := setCommentSpam(parent, true, "", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if err := s.db.Take(&parent, "id=?", parent.ID).Error; err != nil || !parent.IsSpam {
		t.Fatal(parent, err)
	}
	prior := publishedCommentID(&child, &s.post)
	sender := &model.RemoteActor{ID: parent.RemoteAuthorURL}
	var err error
	switch entry {
	case "remote withdrawal":
		err = withdrawRemoteObject(remoteID, sender)
	case "remote edit":
		err = applyRemotePostEdit(map[string]any{"id": remoteID, "content": ""}, sender)
	default:
		err = deleteCommentAndWithdraw(parent, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	var promoted, nested model.Comment
	if err := s.db.Take(&promoted, "id=?", child.ID).Error; err != nil || promoted.ReplyTo != nil || promoted.FederationGeneration != 2 {
		t.Errorf("promoted: %+v %v", promoted, err)
	}
	if err := s.db.Take(&nested, "id=?", grandchild.ID).Error; err != nil || nested.FederationGeneration != 2 || derefOrEmpty(nested.ReplyTo) != promoted.ID {
		t.Errorf("nested: %+v %v", nested, err)
	}
	if live, err := publishedNow(prior); err != nil || live {
		t.Errorf("reused deleted URI: %v %v", live, err)
	}
	for id, target := range map[string]string{publishedCommentID(&promoted, &s.post): articleObjectIDOf(&s.post), publishedCommentID(&nested, &s.post): publishedCommentID(&promoted, &s.post)} {
		posted := queuedPayloads(t, s.db, "Create", id)
		if len(posted) != 1 || posted[0]["object"].(map[string]any)["inReplyTo"] != target {
			t.Errorf("wrong promoted parent: %v want %s", posted, target)
		}
	}
}

func TestPostgresArticleFetchEditClock(t *testing.T) {
	s, _ := editorSite(t)
	p := s.post
	p.CreatedAt = time.Unix(1700000000, 0).UTC()
	for _, tags := range []string{"Note", "go"} {
		p.ObjectType = model.ObjectArticle
		if tags == "Note" {
			p.ObjectType = model.ObjectNote
		}
		p.Tags = nil
		var previous *time.Time
		for _, elapsed := range []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, 61*time.Second + time.Millisecond} {
			p.UpdatedAt = p.CreatedAt.Add(elapsed)
			obj := articleObject(&p)
			if elapsed == 0 {
				if obj["updated"] != nil {
					t.Error("unedited")
				}
				continue
			}
			rev := remoteRevision(obj)
			if obj["updated"] != deliveryArticleObject(&p, "Update")["updated"] || rev == nil || !rev.Equal(p.UpdatedAt) || staleRevision(previous, rev) || !staleRevision(rev, rev) {
				t.Errorf("%s %s fetched %v", tags, elapsed, obj["updated"])
			}
			previous = rev
		}
	}
}

func assertPublishedEdit(t *testing.T, s *followingTestSite, queued time.Time) {
	t.Helper()
	var saved model.Article
	if err := s.db.Take(&saved, "id=?", s.post.ID).Error; err != nil {
		t.Fatal(err)
	}
	status, b, _ := s.get(t, "/ap/articles/"+saved.ID, "application/activity+json")
	var object map[string]any
	if status != 200 || json.Unmarshal(b, &object) != nil {
		t.Fatal(status, string(b))
	}
	if !queued.Equal(saved.UpdatedAt.Truncate(time.Millisecond)) || object["updated"] != queued.UTC().Format(activityEditTime) {
		t.Errorf("queued %s, stored %s, GET %v", queued, saved.UpdatedAt, object["updated"])
	}
}

func TestPostgresArticleEditorRevision(t *testing.T) {
	for _, tags := range []string{"go", "Note"} {
		t.Run(tags, func(t *testing.T) {
			s, save := editorSite(t)
			if tags == "Note" {
				s.post.ObjectType = "Note"
			}
			clock := s.db.Config.NowFunc
			defer func() { s.db.Config.NowFunc = clock }()
			s.db.Config.NowFunc = func() time.Time { return time.Now().Add(time.Second) }
			if code := save(articleForm(s.post, model.VisibilityPublic, tags)); code != 200 {
				t.Fatal(code)
			}
			rows := queuedPayloads(t, s.db, "Update", articleObjectIDOf(&s.post))
			if len(rows) != 1 {
				t.Fatal(len(rows))
			}
			assertPublishedEdit(t, s, updatedOf(t, rows[0]))
		})
	}
}
