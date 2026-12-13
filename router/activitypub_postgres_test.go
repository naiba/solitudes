//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

// fakeFediverseServer is a remote server with one actor. It serves the
// actor document and records what arrives at its inbox.
type fakeFediverseServer struct {
	server     *httptest.Server
	publicPEM  string
	privatePEM string
	mu         sync.Mutex
	received   []*http.Request
	bodies     [][]byte
}

func newFakeFediverseServer(t *testing.T) *fakeFediverseServer {
	t.Helper()
	publicPEM, privatePEM, err := activitypub.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeFediverseServer{publicPEM: publicPEM, privatePEM: privatePEM}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/alice":
			w.Header().Set("Content-Type", activitypub.ContentType)
			json.NewEncoder(w).Encode(map[string]any{
				"id": fake.actorID(), "type": "Person", "preferredUsername": "alice", "name": "Alice Remote",
				"inbox": fake.server.URL + "/users/alice/inbox", "endpoints": map[string]any{"sharedInbox": fake.server.URL + "/inbox"},
				"url": fake.server.URL + "/@alice", "icon": map[string]any{"type": "Image", "url": fake.server.URL + "/alice.png"},
				"publicKey": map[string]any{"id": fake.actorID() + "#main-key", "owner": fake.actorID(), "publicKeyPem": publicPEM},
			})
		case r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			fake.mu.Lock()
			fake.received = append(fake.received, r)
			fake.bodies = append(fake.bodies, body)
			fake.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeFediverseServer) actorID() string { return f.server.URL + "/users/alice" }

func (f *fakeFediverseServer) deliveries() []activitypub.Object {
	f.mu.Lock()
	defer f.mu.Unlock()
	var objects []activitypub.Object
	for _, body := range f.bodies {
		var object activitypub.Object
		json.Unmarshal(body, &object)
		objects = append(objects, object)
	}
	return objects
}

// signedActivity builds a POST to a local inbox signed with the remote key.
func (f *fakeFediverseServer) signedActivity(t *testing.T, path string, activity map[string]any) *http.Request {
	t.Helper()
	body, _ := json.Marshal(activity)
	request := httptest.NewRequest(http.MethodPost, "https://example.test"+path, bytes.NewReader(body))
	request.Header.Set("Content-Type", activitypub.ContentType)
	if err := activitypub.Sign(request, body, f.actorID()+"#main-key", f.privatePEM); err != nil {
		t.Fatal(err)
	}
	return request
}

type fediverseTestSite struct {
	db     *gorm.DB
	app    *testHTTPRouter
	author model.Account
	reader model.Account
	post   model.Article
}

func newFediverseTestSite(t *testing.T) *fediverseTestSite {
	t.Helper()
	db := newWebmentionTestSite(t)
	if err := db.AutoMigrate(&model.ActorKey{}, &model.FediverseFollower{}, &model.RemoteActor{}, &model.FediverseDelivery{}); err != nil {
		t.Fatal(err)
	}
	previousClient := newFediverseClient
	newFediverseClient = func() *http.Client { return &http.Client{Timeout: 5 * time.Second} }
	t.Cleanup(func() { newFediverseClient = previousClient })
	authorName, readerName := "ada", "morgan"
	site := &fediverseTestSite{db: db,
		author: model.Account{Email: "ada@example.test", Nickname: "Ada", Username: &authorName, Role: model.RoleAdmin, Bio: "Writes <things>."},
		reader: model.Account{Email: "morgan@example.test", Nickname: "Morgan", Username: &readerName, Role: model.RoleUser}}
	for _, account := range []*model.Account{&site.author, &site.reader} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	site.post = model.Article{Title: "Hello fediverse", Slug: "hello-fediverse", Content: "Body text.", TemplateID: solitudes.ArticleTemplateID,
		Version: 1, Visibility: model.VisibilityPublic, AuthorID: &site.author.ID, RawTags: "go,web"}
	if err := db.Create(&site.post).Error; err != nil {
		t.Fatal(err)
	}
	site.app = newTestRouter()
	site.app.Get("/.well-known/webfinger", webfinger)
	site.app.Get("/ap/users/:id", fediverseActor)
	site.app.Get("/ap/articles/:id", fediverseArticle)
	site.app.Get("/ap/comments/:id", fediverseComment)
	site.app.Post("/ap/users/:id/inbox", fediverseInbox)
	site.app.Post("/inbox", fediverseInbox)
	return site
}

func (s *fediverseTestSite) do(t *testing.T, request *http.Request) (int, []byte) {
	t.Helper()
	response, err := testRequest(s.app, request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, body
}

func (s *fediverseTestSite) get(t *testing.T, path string, accept string) (int, []byte, http.Header) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "https://example.test"+path, nil)
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	response, err := testRequest(s.app, request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, body, response.Header
}

func TestPostgresFediverseDiscoveryAndActor(t *testing.T) {
	site := newFediverseTestSite(t)
	status, body, header := site.get(t, "/.well-known/webfinger?resource=acct:ada@example.test", "")
	if status != http.StatusOK || !strings.Contains(header.Get("Content-Type"), "jrd+json") ||
		!strings.Contains(string(body), "https://example.test/ap/users/"+site.author.ID) {
		t.Fatalf("webfinger: %d %s", status, body)
	}
	for _, resource := range []string{"acct:morgan@example.test", "acct:ada@elsewhere.example", "acct:nobody@example.test"} {
		if status, _, _ := site.get(t, "/.well-known/webfinger?resource="+resource, ""); status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 (readers federate only after opting in)", resource, status)
		}
	}
	status, body, _ = site.get(t, "/ap/users/"+site.author.ID, activitypub.ContentType)
	var actor activitypub.Object
	json.Unmarshal(body, &actor)
	var key model.ActorKey
	site.db.Take(&key, "account_id = ?", site.author.ID)
	if status != http.StatusOK || actor.Type() != "Person" || actor.String("preferredUsername") != "ada" ||
		actor.Embedded("publicKey").String("publicKeyPem") != key.PublicKeyPEM || key.PublicKeyPEM == "" {
		t.Fatalf("actor: %d %s", status, body)
	}
	if !strings.Contains(actor.String("summary"), "&lt;things&gt;") {
		t.Fatalf("summary is not escaped: %q", actor.String("summary"))
	}
	if status, _, header := site.get(t, "/ap/users/"+site.author.ID, "text/html"); status != http.StatusFound || header.Get("Location") != "/users/"+site.author.ID {
		t.Fatalf("a browser is not sent to the profile: %d %s", status, header.Get("Location"))
	}
	if status, _, _ := site.get(t, "/ap/users/"+site.reader.ID, activitypub.ContentType); status != http.StatusNotFound {
		t.Fatalf("a reader who did not opt in is an actor: %d", status)
	}
	status, body, _ = site.get(t, "/ap/articles/"+site.post.ID, activitypub.ContentType)
	var article activitypub.Object
	json.Unmarshal(body, &article)
	if status != http.StatusOK || article.Type() != "Article" || article.String("name") != "Hello fediverse" || !article.IsPublic() ||
		article.String("attributedTo") != actorID(site.author.ID) {
		t.Fatalf("article: %d %s", status, body)
	}
	site.db.Model(&site.post).Update("visibility", model.VisibilityMembers)
	if status, _, _ := site.get(t, "/ap/articles/"+site.post.ID, activitypub.ContentType); status != http.StatusNotFound {
		t.Fatalf("a members-only article is served to the fediverse: %d", status)
	}
}

func TestPostgresFediverseInboxRejectsUnverifiedActivities(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	follow := map[string]any{"id": remote.actorID() + "#follow/1", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.author.ID)}
	path := "/ap/users/" + site.author.ID + "/inbox"

	unsigned := httptest.NewRequest(http.MethodPost, "https://example.test"+path, strings.NewReader("{}"))
	if status, _ := site.do(t, unsigned); status != http.StatusUnauthorized {
		t.Errorf("unsigned activity: %d", status)
	}
	// A valid signature of alice must not speak for another actor.
	impersonation := map[string]any{"id": "https://evil.example/1", "type": "Follow", "actor": "https://evil.example/users/mallory", "object": actorID(site.author.ID)}
	if status, _ := site.do(t, remote.signedActivity(t, path, impersonation)); status != http.StatusUnauthorized {
		t.Errorf("impersonation: %d", status)
	}
	tampered := remote.signedActivity(t, path, follow)
	tampered.Body = io.NopCloser(strings.NewReader(strings.Replace(mustJSON(follow), "Follow", "Block", 1)))
	if status, _ := site.do(t, tampered); status != http.StatusUnauthorized {
		t.Errorf("tampered body: %d", status)
	}
	var followers int64
	site.db.Model(&model.FediverseFollower{}).Count(&followers)
	if followers != 0 {
		t.Fatalf("rejected activities stored %d followers", followers)
	}
}

func mustJSON(value any) string {
	body, _ := json.Marshal(value)
	return string(body)
}

func TestPostgresFediverseFollowIsAcceptedAndArticlesReachFollowers(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	follow := map[string]any{"id": remote.actorID() + "#follow/1", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.author.ID)}
	if status, body := site.do(t, remote.signedActivity(t, "/ap/users/"+site.author.ID+"/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("follow: %d %s", status, body)
	}
	var follower model.FediverseFollower
	if err := site.db.Take(&follower, "actor_id = ?", remote.actorID()).Error; err != nil || follower.SharedInbox != remote.server.URL+"/inbox" {
		t.Fatalf("follower: %+v %v", follower, err)
	}
	deliverDueActivities()
	deliveries := remote.deliveries()
	if len(deliveries) != 1 || deliveries[0].Type() != "Accept" || activitypub.ID(deliveries[0]["object"]) != follow["id"] {
		t.Fatalf("accept: %+v", deliveries)
	}
	// The remote server can verify who sent the Accept.
	var key model.ActorKey
	site.db.Take(&key, "account_id = ?", site.author.ID)
	received := remote.received[0]
	parameters, err := activitypub.ParseSignature(received)
	if err != nil || parameters.KeyID != actorKeyID(site.author.ID) || activitypub.Verify(received, remote.bodies[0], parameters, key.PublicKeyPEM) != nil {
		t.Fatalf("the Accept is not verifiably signed: %v", err)
	}

	federateArticle(&site.post, "Create")
	deliverDueActivities()
	deliveries = remote.deliveries()
	created := deliveries[len(deliveries)-1]
	if created.Type() != "Create" || created.Embedded("object").String("id") != articleObjectID(site.post.ID) ||
		remote.received[len(remote.received)-1].URL.Path != "/inbox" {
		t.Fatalf("article delivery: %+v", created)
	}

	undo := map[string]any{"id": remote.actorID() + "#undo/1", "type": "Undo", "actor": remote.actorID(), "object": follow}
	if status, _ := site.do(t, remote.signedActivity(t, "/inbox", undo)); status != http.StatusAccepted {
		t.Fatalf("undo: %d", status)
	}
	var count int64
	site.db.Model(&model.FediverseFollower{}).Count(&count)
	if count != 0 {
		t.Fatal("unfollow kept the follower")
	}
	before := len(remote.deliveries())
	federateArticle(&site.post, "Update")
	deliverDueActivities()
	if len(remote.deliveries()) != before {
		t.Fatal("an article reached a former follower")
	}
}

func TestPostgresFediverseRepliesBecomeCommentsAndFollowTheirOrigin(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	note := func(id, inReplyTo, content string, public bool) map[string]any {
		to := []any{activitypub.PublicAudience}
		if !public {
			to = []any{actorID(site.author.ID)}
		}
		return map[string]any{"id": id, "type": "Note", "attributedTo": remote.actorID(), "inReplyTo": inReplyTo,
			"content": content, "to": to, "published": "2026-12-01T10:00:00Z", "url": id + "/page"}
	}
	create := func(object map[string]any) map[string]any {
		return map[string]any{"id": object["id"].(string) + "/activity", "type": "Create", "actor": remote.actorID(), "object": object}
	}
	rootID, childID := remote.server.URL+"/notes/1", remote.server.URL+"/notes/2"
	if status, body := site.do(t, remote.signedActivity(t, "/inbox", create(note(rootID, articleObjectID(site.post.ID), "<p>Lovely <b>post</b></p>", true)))); status != http.StatusAccepted {
		t.Fatalf("reply: %d %s", status, body)
	}
	// A reply to the reply, addressed by the public page URL of the article's thread.
	site.do(t, remote.signedActivity(t, "/inbox", create(note(childID, rootID, "<p>And more</p>", true))))
	// A private mention is not a public comment.
	site.do(t, remote.signedActivity(t, "/inbox", create(note(remote.server.URL+"/notes/3", articleObjectID(site.post.ID), "secret", false))))

	var root, child model.Comment
	if err := site.db.Take(&root, "remote_id = ?", rootID).Error; err != nil {
		t.Fatal(err)
	}
	if root.Source != "activitypub" || root.Content != "Lovely post" || root.Nickname != "Alice Remote" || root.RemoteAvatar != remote.server.URL+"/alice.png" ||
		root.ReplyTo != nil || root.Website != remote.server.URL+"/@alice" {
		t.Fatalf("root comment: %+v", root)
	}
	if err := site.db.Take(&child, "remote_id = ?", childID).Error; err != nil || child.ReplyTo == nil || *child.ReplyTo != root.ID {
		t.Fatalf("child comment: %+v %v", child, err)
	}
	var total int64
	site.db.Model(&model.Comment{}).Count(&total)
	var article model.Article
	site.db.Take(&article, "id = ?", site.post.ID)
	if total != 2 || article.CommentNum != 1 {
		t.Fatalf("comments %d, article count %d", total, article.CommentNum)
	}

	update := map[string]any{"id": rootID + "/edit", "type": "Update", "actor": remote.actorID(), "object": note(rootID, articleObjectID(site.post.ID), "<p>Edited</p>", true)}
	site.do(t, remote.signedActivity(t, "/inbox", update))
	site.db.Take(&root, "id = ?", root.ID)
	if root.Content != "Edited" {
		t.Fatalf("edit not applied: %q", root.Content)
	}
	// Only the author may delete: a delete naming the reply from elsewhere is ignored.
	site.do(t, remote.signedActivity(t, "/inbox", map[string]any{"id": rootID + "/delete", "type": "Delete", "actor": remote.actorID(),
		"object": map[string]any{"id": rootID, "type": "Tombstone"}}))
	if err := site.db.Take(&model.Comment{}, "id = ?", root.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("deleted reply kept: %v", err)
	}
	site.db.Take(&child, "id = ?", child.ID)
	site.db.Take(&article, "id = ?", site.post.ID)
	if child.ReplyTo != nil || article.CommentNum != 1 {
		t.Fatalf("the answer to a deleted reply did not move up: reply_to %v count %d", child.ReplyTo, article.CommentNum)
	}

	like := map[string]any{"id": remote.server.URL + "/likes/1", "type": "Like", "actor": remote.actorID(), "object": articleObjectID(site.post.ID)}
	site.do(t, remote.signedActivity(t, "/inbox", like))
	mentions, _ := loadArticleWebmentions(site.db, site.post.ID)
	if len(mentions.Likes) != 1 || mentions.Likes[0].AuthorName != "Alice Remote" {
		t.Fatalf("like: %+v", mentions)
	}
	site.do(t, remote.signedActivity(t, "/inbox", map[string]any{"id": remote.server.URL + "/likes/1/undo", "type": "Undo", "actor": remote.actorID(), "object": like}))
	if mentions, _ = loadArticleWebmentions(site.db, site.post.ID); len(mentions.Likes) != 0 {
		t.Fatal("undone like kept")
	}
}

func TestPostgresFediverseLocalCommentsAreFederatedOnlyByConsent(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	remoteID := remote.server.URL + "/notes/9"
	if _, err := remoteActor(t.Context(), remote.actorID(), true); err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{Nickname: "Alice Remote", Content: "Question?", Version: 1, ArticleID: &site.post.ID, Source: "activitypub",
		RemoteID: &remoteID, RemoteAuthorURL: remote.actorID()}
	site.db.Create(&parent)
	reply := model.Comment{Nickname: "Morgan", Content: "First line\n\nAn <answer>", Version: 1, ArticleID: &site.post.ID,
		AccountID: &site.reader.ID, ReplyTo: &parent.ID}
	site.db.Omit("Account").Create(&reply)

	federateComment(reply.ID, "Create")
	deliverDueActivities()
	if len(remote.deliveries()) != 0 {
		t.Fatal("a reader who did not opt in was published")
	}
	if status, _, _ := site.get(t, "/ap/comments/"+reply.ID, activitypub.ContentType); status != http.StatusNotFound {
		t.Fatalf("the comment is a fediverse object without consent: %d", status)
	}

	site.db.Model(&site.reader).Update("federation_enabled", true)
	federateComment(reply.ID, "Create")
	deliverDueActivities()
	deliveries := remote.deliveries()
	if len(deliveries) != 1 {
		t.Fatalf("deliveries %d", len(deliveries))
	}
	object := deliveries[0].Embedded("object")
	if deliveries[0].Type() != "Create" || object.String("inReplyTo") != remoteID || object.String("attributedTo") != actorID(site.reader.ID) ||
		object.String("content") != "<p>First line</p><p>An &lt;answer&gt;</p>" || remote.received[0].URL.Path != "/users/alice/inbox" {
		t.Fatalf("reply delivery: %+v", deliveries[0])
	}
	if status, _, _ := site.get(t, "/ap/comments/"+reply.ID, activitypub.ContentType); status != http.StatusOK {
		t.Fatalf("the federated comment cannot be fetched: %d", status)
	}
}

func TestPostgresFediverseDeliveryRetriesThenGivesUp(t *testing.T) {
	site := newFediverseTestSite(t)
	var calls int
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer refusing.Close()
	enqueueDelivery(site.author.ID, []string{failing.URL + "/inbox", refusing.URL + "/inbox", failing.URL + "/inbox"}, map[string]any{"type": "Create"})
	var queued int64
	site.db.Model(&model.FediverseDelivery{}).Count(&queued)
	if queued != 2 {
		t.Fatalf("duplicate inboxes were queued twice: %d", queued)
	}
	for attempt := 1; attempt <= maxDeliveryAttempts; attempt++ {
		deliverDueActivities()
		site.db.Model(&model.FediverseDelivery{}).Where("1 = 1").Update("next_attempt_at", time.Now())
	}
	site.db.Model(&model.FediverseDelivery{}).Count(&queued)
	if queued != 0 || calls != maxDeliveryAttempts {
		t.Fatalf("queue %d, attempts %d", queued, calls)
	}
}
