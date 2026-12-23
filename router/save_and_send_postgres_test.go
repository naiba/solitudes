//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/blevesearch/bleve/v2"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// failInserts makes inserts into one table fail, as under a lock timeout.
func failInserts(t *testing.T, db *gorm.DB, table string) {
	t.Helper()
	var mu sync.Mutex
	name := "test:fail-inserts-" + table
	if err := db.Callback().Create().Before("gorm:create").Register(name, func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if tx.Statement.Table == table {
			tx.AddError(errors.New("simulated lock timeout"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Create().Remove(name) })
}

// What a member sends is saved together with what carries it to other
// servers, or not at all: a comment, a reply, a message, a like, a follow
// or an unfollow whose delivery cannot be queued leaves nothing behind,
// and a form comes back with the text written. Saved first and queued
// after, with the failure only logged, it stayed here while the servers
// it was for never got it.
func TestPostgresWhatAMemberSendsIsSavedWithItsDelivery(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	site.pages.Post("/api/comment", commentHandler)
	site.pages.Post("/following/private/new", requireAccount, sendPrivateMessage)
	remote := newFollowableServer(t)
	followBob(t, site, remote)
	bob := remote.actor("bob")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: remote.actor("carol"), Inbox: remote.server.URL + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	note := remote.note("bob", "all-or-nothing", "<p>Hello followers</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/all-or-nothing", "type": "Create", "actor": bob, "object": note})
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
		t.Fatal(err)
	}
	message := receivePrivate(t, site, model.RemotePost{ObjectID: remote.server.URL + "/notes/all-or-nothing-message", AuthorID: bob, AuthorName: "Bob",
		Content: "<p>Psst</p>"}, &site.reader)
	conversation := "/following/private/c/p-" + message.ID
	_, page, _ := site.page(t, http.MethodGet, conversation, "reader-session", nil)
	answer := conversationAnswer.FindStringSubmatch(page)
	if answer == nil {
		t.Fatalf("the conversation names no message: %s", page)
	}
	failInserts(t, site.db, "fediverse_deliveries")
	saved := func(t *testing.T, content string) {
		t.Helper()
		var count int64
		if err := site.db.Model(&model.Comment{}).Where("content = ?", content).Count(&count).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if count != 0 {
			t.Fatalf("%q was kept here, though nothing carries it to other servers", content)
		}
	}
	keptInForm := func(t *testing.T, status int, body, content string) {
		t.Helper()
		if status != http.StatusOK || !strings.Contains(body, content+"</textarea>") || !strings.Contains(body, "following-notice") {
			t.Fatalf("the form did not come back with the text (%d): %s", status, body)
		}
	}
	t.Run("a comment on an article", func(t *testing.T) {
		payload, _ := json.Marshal(map[string]any{"slug": site.post.Slug, "version": site.post.Version, "content": "Comment that waits"})
		request := httptest.NewRequest(http.MethodPost, "https://example.test/api/comment", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://example.test")
		request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "reader-session"})
		recorder := httptest.NewRecorder()
		site.pages.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("a comment that could not be sent: %d %s", recorder.Code, recorder.Body.String())
		}
		saved(t, "Comment that waits")
	})
	t.Run("a reply to a followed post", func(t *testing.T) {
		status, body, _ := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Reply that waits"}})
		keptInForm(t, status, body, "Reply that waits")
		saved(t, "Reply that waits")
	})
	t.Run("a reply in a conversation", func(t *testing.T) {
		status, body, _ := site.page(t, http.MethodPost, conversation+"/reply", "reader-session", url.Values{"content": {"Answer that waits"}, "answer": {answer[1]}})
		keptInForm(t, status, body, "Answer that waits")
		saved(t, "Answer that waits")
	})
	t.Run("a new private message", func(t *testing.T) {
		status, body, _ := site.page(t, http.MethodPost, "/following/private/new", "reader-session", url.Values{"recipients": {bob}, "content": {"Message that waits"}})
		keptInForm(t, status, body, "Message that waits")
		saved(t, "Message that waits")
	})
	t.Run("a like", func(t *testing.T) {
		site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}})
		var likes int64
		if err := site.db.Model(&model.RemoteReaction{}).Where("post_id = ?", post.ID).Count(&likes).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if likes != 0 {
			t.Fatal("a like nobody was told about was kept")
		}
	})
	t.Run("an unfollow", func(t *testing.T) {
		var source model.FollowedSource
		if err := site.db.Take(&source, "account_id = ? AND target = ?", site.reader.ID, bob).Error; err != nil {
			t.Fatal(err)
		}
		site.page(t, http.MethodPost, "/following/sources/"+source.ID+"/remove", "reader-session", nil)
		if err := site.db.Take(&source, "id = ?", source.ID).Error; err != nil {
			t.Fatalf("an unfollow Bob was never told about was kept: %v", err)
		}
	})
	t.Run("a follow", func(t *testing.T) {
		site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@carol@" + remote.host()}})
		var follows int64
		if err := site.db.Model(&model.FollowedSource{}).Where("account_id = ? AND target = ?", site.reader.ID, remote.actor("carol")).Count(&follows).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if follows != 0 {
			t.Fatal("a follow Carol was never asked for was kept")
		}
	})
}

// An article is saved, or deleted, together with what tells other
// servers and sites, or not at all: saved first, an edit queued nothing
// when the queue failed, and the servers kept the old text.
func TestPostgresAnArticleChangeIsSavedWithItsDelivery(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.author.ID, ActorID: "https://remote.example/users/y", Inbox: "https://remote.example/inbox"}).Error; err != nil {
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
	failInserts(t, site.db, "fediverse_deliveries")
	form := url.Values{"id": {site.post.ID}, "title": {site.post.Title}, "content": {"An edit nobody hears of"}, "slug": {site.post.Slug},
		"object_type": {model.ObjectArticle}, "template": {strconv.Itoa(int(solitudes.ArticleTemplateID))}, "visibility": {string(model.VisibilityPublic)}, "new_version": {"0"}}
	request := httptest.NewRequest(http.MethodPost, "/account/publish", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := testRequest(app, request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if response.StatusCode == http.StatusOK || strings.Contains(article.Content, "nobody hears of") {
		t.Fatalf("an edit whose Update could not be queued: %d, saved %v", response.StatusCode, strings.Contains(article.Content, "nobody hears of"))
	}
	if err := deleteArticleByID(&site.author, site.post.ID, nil); err == nil {
		t.Fatal("a deletion whose Delete could not be queued went through")
	}
	var left int64
	if err := site.db.Model(&model.Article{}).Where("id = ?", site.post.ID).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 1 {
		t.Fatal("the article is gone, though other servers were never told")
	}
}

// An administrator restoring or hiding a member's comment changes it
// together with what tells other servers, or not at all.
func TestPostgresModeratingACommentIsSavedWithItsDelivery(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	comment := memberCommentOnPost(t, site)
	failInserts(t, site.db, "fediverse_deliveries")
	if _, err := setCommentSpam(comment, true, "", nil); err == nil {
		t.Fatal("hiding a comment whose withdrawal could not be queued went through")
	}
	var stored model.Comment
	if err := site.db.Take(&stored, "id = ?", comment.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.IsSpam {
		t.Fatal("the comment is hidden here, though still shown on other servers")
	}
	if err := deleteCommentAndWithdraw(comment, nil); err == nil {
		t.Fatal("deleting a comment whose withdrawal could not be queued went through")
	}
	var left int64
	if err := site.db.Model(&model.Comment{}).Where("id = ?", comment.ID).Count(&left).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if left != 1 {
		t.Fatal("the comment is gone here, though still on other servers")
	}
}

// A change of an account that followers' servers are told of is saved
// with what tells them, or not at all: a profile edited by its member, a
// follower accepted or removed, an account paused.
func TestPostgresAccountChangesAreSavedWithTheirDelivery(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	// A profile not saved shows the account page again (see showProfileDraft).
	migrateProfilePageTables(t, site.db)
	site.pages.Post("/account/profile", requireAccount, updateAccountProfile)
	remote := newFollowableServer(t)
	bob := remote.actor("bob")
	if _, err := remoteActor(t.Context(), bob, false); err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: bob, Inbox: remote.server.URL + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := actorKey(site.reader.ID); err != nil {
		t.Fatal(err)
	}
	failInserts(t, site.db, "fediverse_deliveries")
	reader := func() model.Account {
		var stored model.Account
		if err := site.db.Take(&stored, "id = ?", site.reader.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return stored
	}
	t.Run("a profile", func(t *testing.T) {
		status, _, _ := site.page(t, http.MethodPost, "/account/profile", "reader-session", url.Values{"nickname": {"Renamed nobody hears of"},
			"username": {*site.reader.Username}})
		if status != http.StatusServiceUnavailable || reader().Nickname == "Renamed nobody hears of" {
			t.Fatalf("a profile whose Update could not be queued was saved: %d", status)
		}
	})
	t.Run("a follower accepted", func(t *testing.T) {
		follow := map[string]any{"id": bob + "#follows/again", "type": "Follow", "actor": bob, "object": actorID(site.author.ID)}
		if status, _ := site.do(t, remote.signed(t, "bob", "/ap/users/"+site.author.ID+"/inbox", follow)); status != http.StatusServiceUnavailable {
			t.Fatalf("a follow whose Accept could not be queued: %d", status)
		}
		var followers int64
		if err := site.db.Model(&model.FediverseFollower{}).Where("account_id = ? AND actor_id = ?", site.author.ID, bob).Count(&followers).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if followers != 0 {
			t.Fatal("a follower was kept without its Accept")
		}
	})
	t.Run("a follower removed", func(t *testing.T) {
		if err := removeFollower(site.reader.ID, bob, nil); err == nil {
			t.Fatal("a follower was removed without its Reject")
		}
		var followers int64
		if err := site.db.Model(&model.FediverseFollower{}).Where("account_id = ? AND actor_id = ?", site.reader.ID, bob).Count(&followers).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if followers != 1 {
			t.Fatal("the follower is gone here, though its server still follows")
		}
	})
	t.Run("an account paused", func(t *testing.T) {
		if err := site.db.Model(&model.Account{}).Where("id = ?", site.reader.ID).Update("role", model.RoleUser).Error; err != nil {
			t.Fatal(err)
		}
		syncFederationState(site.reader.ID)
		if reader().FederationPausedAt != nil {
			t.Fatal("the account was paused, though its followers' servers were never told")
		}
	})
}
