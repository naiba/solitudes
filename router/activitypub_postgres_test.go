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
	pathKeyID  bool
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
				"publicKey": map[string]any{"id": fake.keyID(), "owner": fake.actorID(), "publicKeyPem": publicPEM},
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

// keyID is Mastodon's form unless a test sets pathKeyID (GoToSocial's form).
func (f *fakeFediverseServer) keyID() string {
	if f.pathKeyID {
		return f.actorID() + "/main-key"
	}
	return f.actorID() + "#main-key"
}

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
	if err := activitypub.Sign(request, body, f.keyID(), f.privatePEM); err != nil {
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
	if err := db.AutoMigrate(&model.ActorKey{}, &model.FediverseFollower{}, &model.FederatedStatus{}, &model.StatusRecipient{}, &model.PollVote{}, &model.NoteVote{}, &model.RemoteBallot{}, &model.ReaderPollAccess{}, &model.QuoteGrant{}, &model.RemoteActor{}, &model.FediverseDelivery{}, &model.DiscardedCreate{}, &model.DeliveredNote{}, &model.FediverseBlock{}, &model.OutgoingWebmention{}, &model.RemoteObjectRevocation{}, &model.RemotePost{}, &model.SavedRemotePost{}, &model.RemotePostRecipient{}, &model.FollowedSource{}, &model.FeedSource{}, &model.RemotePostOrigin{}, &model.RemoteReaction{}); err != nil {
		t.Fatal(err)
	}
	previousClient := newFediverseClient
	newFediverseClient = func() *http.Client { return &http.Client{Timeout: 5 * time.Second} }
	t.Cleanup(func() { newFediverseClient = previousClient })
	authorName, readerName := "ada", "morgan"
	site := &fediverseTestSite{db: db,
		// A bare address is linked only under a top-level domain the
		// Markdown renderer knows; the reserved .example is not one of them.
		author: model.Account{Email: "ada@example.test", Nickname: "Ada", Username: &authorName, Role: model.RoleAdmin, Bio: "Writes <things>. More at https://ada.example.com/about."},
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
	site.app.Get("/ap/statuses/:id", fediverseStatus)
	site.app.Get("/ap/quote-authorizations/:id", quoteAuthorization)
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
			t.Errorf("%s: status %d, want 404 (only editors and administrators can federate)", resource, status)
		}
	}
	status, body, _ = site.get(t, "/ap/users/"+site.author.ID, activitypub.ContentType)
	var actor activitypub.Object
	json.Unmarshal(body, &actor)
	var key model.ActorKey
	if err := site.db.Take(&key, "account_id = ?", site.author.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if status != http.StatusOK || actor.Type() != "Person" || actor.String("preferredUsername") != "ada" ||
		actor.Embedded("publicKey").String("publicKeyPem") != key.PublicKeyPEM || key.PublicKeyPEM == "" {
		t.Fatalf("actor: %d %s", status, body)
	}
	// GoToSocial verifies a signed fetch by webfingering the signer, the
	// instance actor too; it also reads every actor's featured collection.
	site.app.Get("/ap/actor", instanceActor)
	site.app.Get("/ap/users/:id/:collection", fediverseCollection)
	status, body, _ = site.get(t, "/.well-known/webfinger?resource=acct:example.test@example.test", "")
	if status != http.StatusOK || !strings.Contains(string(body), "https://example.test/ap/actor") {
		t.Fatalf("instance actor webfinger: %d %s", status, body)
	}
	site.app.Get("/ap/actor/:collection", instanceActorCollection)
	status, body, _ = site.get(t, "/ap/actor", activitypub.ContentType)
	var instance activitypub.Object
	json.Unmarshal(body, &instance)
	for _, collection := range []string{"outbox", "featured"} {
		link := instance.String(collection)
		if link != "https://example.test/ap/actor/"+collection {
			t.Fatalf("instance actor %s link %q", collection, link)
		}
		if status, _, _ := site.get(t, "/ap/actor/"+collection, activitypub.ContentType); status != http.StatusOK {
			t.Fatalf("instance actor %s: %d", collection, status)
		}
	}
	if actor.String("featured") != actorID(site.author.ID)+"/featured" {
		t.Fatalf("featured collection: %q", actor.String("featured"))
	}
	if status, _, _ := site.get(t, "/ap/users/"+site.author.ID+"/featured", activitypub.ContentType); status != http.StatusOK {
		t.Fatalf("featured collection status %d", status)
	}
	if !strings.Contains(actor.String("summary"), "&lt;things&gt;") {
		t.Fatalf("summary is not escaped: %q", actor.String("summary"))
	}
	// The summary is HTML: a link in the bio is a link on Mastodon too,
	// straight to its site (it used to arrive as dead text).
	if !strings.Contains(actor.String("summary"), `<a href="https://ada.example.com/about"`) || strings.Contains(actor.String("summary"), "/r/go") {
		t.Fatalf("summary link: %q", actor.String("summary"))
	}
	if status, _, header := site.get(t, "/ap/users/"+site.author.ID, "text/html"); status != http.StatusFound || header.Get("Location") != "/@ada" {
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
	if err := site.db.Model(&site.post).Update("visibility", model.VisibilityMembers).Error; err != nil {
		t.Fatal(err)
	}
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
	// A valid signature of alice must not speak for another actor. The
	// other actor is on a server that answers: refused for being
	// unreachable, the check of who signed was never reached.
	other := newFakeFediverseServer(t)
	impersonation := map[string]any{"id": other.actorID() + "#follow/1", "type": "Follow", "actor": other.actorID(), "object": actorID(site.author.ID)}
	if status, _ := site.do(t, remote.signedActivity(t, path, impersonation)); status != http.StatusUnauthorized {
		t.Errorf("impersonation: %d", status)
	}
	tampered := remote.signedActivity(t, path, follow)
	tampered.Body = io.NopCloser(strings.NewReader(strings.Replace(mustJSON(follow), "Follow", "Block", 1)))
	if status, _ := site.do(t, tampered); status != http.StatusUnauthorized {
		t.Errorf("tampered body: %d", status)
	}
	var followers int64
	if err := site.db.Model(&model.FediverseFollower{}).Count(&followers).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if followers != 0 {
		t.Fatalf("rejected activities stored %d followers", followers)
	}
	// Signed by the actor it names, the same activity is taken: only the
	// signer made the difference.
	if status, body := site.do(t, other.signedActivity(t, path, impersonation)); status != http.StatusAccepted {
		t.Fatalf("the actor's own follow: %d %s", status, body)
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
	if err := site.db.Take(&key, "account_id = ?", site.author.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	received := remote.received[0]
	parameters, err := activitypub.ParseSignature(received)
	if err != nil || parameters.KeyID != actorKeyID(site.author.ID) || activitypub.Verify(received, remote.bodies[0], parameters, key.PublicKeyPEM) != nil {
		t.Fatalf("the Accept is not verifiably signed: %v", err)
	}

	if err := federateArticle(&site.post, "Create"); err != nil {
		t.Errorf("federate article: %v", err)
	}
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
	if err := site.db.Model(&model.FediverseFollower{}).Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if count != 0 {
		t.Fatal("unfollow kept the follower")
	}
	before := len(remote.deliveries())
	if err := federateArticle(&site.post, "Update"); err != nil {
		t.Errorf("federate article: %v", err)
	}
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
	// Every activity below is taken (202): refused for another reason, it
	// stored nothing and passed the checks of what was stored.
	accepted := func(server *fakeFediverseServer, activity map[string]any) {
		t.Helper()
		if status, body := site.do(t, server.signedActivity(t, "/inbox", activity)); status != http.StatusAccepted {
			t.Fatalf("%s: %d %s", activity["type"], status, body)
		}
	}
	// A reply to the reply, addressed by the remote parent's object ID.
	accepted(remote, create(note(childID, rootID, "<p>And more</p>", true)))
	// A private mention is not a public comment.
	accepted(remote, create(note(remote.server.URL+"/notes/3", articleObjectID(site.post.ID), "secret", false)))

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
	if err := site.db.Model(&model.Comment{}).Count(&total).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if total != 2 || article.CommentNum != 1 {
		t.Fatalf("comments %d, article count %d", total, article.CommentNum)
	}

	update := map[string]any{"id": rootID + "/edit", "type": "Update", "actor": remote.actorID(), "object": note(rootID, articleObjectID(site.post.ID), "<p>Edited</p>", true)}
	accepted(remote, update)
	if err := site.db.Take(&root, "id = ?", root.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if root.Content != "Edited" {
		t.Fatalf("edit not applied: %q", root.Content)
	}
	// Only the author may delete: a delete naming the reply from elsewhere is ignored.
	other := newFakeFediverseServer(t)
	accepted(other, map[string]any{"id": other.server.URL + "/deletes/1", "type": "Delete", "actor": other.actorID(),
		"object": map[string]any{"id": rootID, "type": "Tombstone"}})
	if err := site.db.Take(&model.Comment{}, "id = ?", root.ID).Error; err != nil {
		t.Fatalf("another account's delete removed the reply: %v", err)
	}
	accepted(remote, map[string]any{"id": rootID + "/delete", "type": "Delete", "actor": remote.actorID(),
		"object": map[string]any{"id": rootID, "type": "Tombstone"}})
	if err := site.db.Take(&model.Comment{}, "id = ?", root.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("deleted reply kept: %v", err)
	}
	if err := site.db.Take(&child, "id = ?", child.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if child.ReplyTo != nil || article.CommentNum != 1 {
		t.Fatalf("the answer to a deleted reply did not move up: reply_to %v count %d", child.ReplyTo, article.CommentNum)
	}

	like := map[string]any{"id": remote.server.URL + "/likes/1", "type": "Like", "actor": remote.actorID(), "object": articleObjectID(site.post.ID)}
	accepted(remote, like)
	mentions, _ := loadArticleWebmentions(site.db, site.post.ID)
	if len(mentions.Likes) != 1 || mentions.Likes[0].AuthorName != "Alice Remote" {
		t.Fatalf("like: %+v", mentions)
	}
	accepted(remote, map[string]any{"id": remote.server.URL + "/likes/1/undo", "type": "Undo", "actor": remote.actorID(), "object": like})
	if mentions, _ = loadArticleWebmentions(site.db, site.post.ID); len(mentions.Likes) != 0 {
		t.Fatal("undone like kept")
	}
}

// An unverified reader cannot publish as a federated actor. After a
// promotion, a new author reply can reach a remote parent.
func TestPostgresFediverseUnverifiedReaderCannotPublish(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	remoteID := remote.server.URL + "/notes/9"
	if _, err := remoteActor(t.Context(), remote.actorID(), true); err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{Nickname: "Alice Remote", Content: "Question?", Version: 1, ArticleID: &site.post.ID, Source: "activitypub",
		RemoteID: &remoteID, RemoteAuthorURL: remote.actorID()}
	if err := site.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	reply := model.Comment{Nickname: "Morgan", Content: "First line\n\nAn <answer>", Version: 1, ArticleID: &site.post.ID,
		AccountID: &site.reader.ID, ReplyTo: &parent.ID}
	if err := site.db.Omit("Account").Create(&reply).Error; err != nil {
		t.Fatal(err)
	}

	if err := federateComment(reply.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	if len(remote.deliveries()) != 0 {
		t.Fatal("an unverified reader's comment was published")
	}
	if status, _, _ := site.get(t, "/ap/comments/"+reply.ID, activitypub.ContentType); status != http.StatusNotFound {
		t.Fatalf("an unverified reader's comment is a fediverse object: %d", status)
	}

	if err := site.db.Model(&site.reader).Update("role", model.RoleEditor).Error; err != nil {
		t.Fatal(err)
	}
	reply = model.Comment{Nickname: "Morgan", Content: "First line\n\nAn <answer>", Version: 1, ArticleID: &site.post.ID,
		AccountID: &site.reader.ID, ReplyTo: &parent.ID}
	if err := site.db.Omit("Account").Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	if err := federateComment(reply.ID, "Create"); err != nil {
		t.Fatal(err)
	}
	deliverDueActivities()
	deliveries := remote.deliveries()
	if len(deliveries) != 1 {
		t.Fatalf("deliveries %d", len(deliveries))
	}
	object := deliveries[0].Embedded("object")
	if tags := activitypub.IDs(object["tag"]); len(tags) != 1 || tags[0] != remote.actorID() {
		t.Errorf("reply must mention its remote parent author: %v", object["tag"])
	}
	if deliveries[0].Type() != "Create" || object.String("inReplyTo") != remoteID || object.String("attributedTo") != actorID(site.reader.ID) ||
		object.String("content") != "<p>First line</p><p>An &lt;answer&gt;</p>" || remote.received[0].URL.Path != "/users/alice/inbox" {
		t.Fatalf("reply delivery: %+v", deliveries[0])
	}
	if status, _, _ := site.get(t, "/ap/comments/"+reply.ID, activitypub.ContentType); status != http.StatusOK {
		t.Fatalf("the federated comment cannot be fetched: %d", status)
	}
}

// A delivery that keeps failing, or is refused, used to be deleted with only a
// log line to show for it. It now stays, marked failed with the last answer,
// for the administrator to retry or discard; the worker leaves it alone.
func TestPostgresFediverseDeliveryRetriesThenKeepsTheFailure(t *testing.T) {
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
	if err := site.db.Model(&model.FediverseDelivery{}).Count(&queued).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if queued != 2 {
		t.Fatalf("duplicate inboxes were queued twice: %d", queued)
	}
	for attempt := 1; attempt <= maxDeliveryAttempts; attempt++ {
		deliverDueActivities()
		if err := site.db.Model(&model.FediverseDelivery{}).Where("1 = 1").Update("next_attempt_at", time.Now()).Error; err != nil {
			t.Fatal(err)
		}
	}
	var kept []model.FediverseDelivery
	site.db.Find(&kept)
	if len(kept) != 2 || calls != maxDeliveryAttempts {
		t.Fatalf("kept %d deliveries after %d attempts", len(kept), calls)
	}
	for _, delivery := range kept {
		switch {
		case !delivery.Failed || delivery.LastError == "":
			t.Fatalf("a given-up delivery is not marked failed with its reason: %+v", delivery)
		case strings.HasPrefix(delivery.Inbox, refusing.URL) && (delivery.LastStatus != http.StatusForbidden || delivery.Attempts != 1):
			t.Fatalf("a refusal is retried or loses its status: %+v", delivery)
		case strings.HasPrefix(delivery.Inbox, failing.URL) && (delivery.LastStatus != http.StatusServiceUnavailable || delivery.Attempts != maxDeliveryAttempts):
			t.Fatalf("an unavailable server is not retried to the last attempt: %+v", delivery)
		}
	}
	deliverDueActivities()
	if calls != maxDeliveryAttempts {
		t.Fatalf("a failed delivery was sent again by the worker: %d calls", calls)
	}
}

// GoToSocial names its keys /users/alice/main-key, not #main-key. Deriving the
// owner from the key id text rejected every activity it sent; the owner is
// now the fetched actor whose publicKey has that id.
func TestPostgresFediverseAcceptsKeysNamedByPath(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	remote.pathKeyID = true
	follow := map[string]any{"id": remote.actorID() + "/follow/1", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.author.ID)}
	if status, body := site.do(t, remote.signedActivity(t, "/ap/users/"+site.author.ID+"/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("follow signed with a path key id: %d %s", status, body)
	}
	// Another actor's key still cannot speak for alice.
	impostor := newFakeFediverseServer(t)
	impostor.pathKeyID = true
	spoofed := map[string]any{"id": impostor.actorID() + "/follow/2", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.author.ID)}
	if status, _ := site.do(t, impostor.signedActivity(t, "/ap/users/"+site.author.ID+"/inbox", spoofed)); status != http.StatusUnauthorized {
		t.Fatalf("a key of another actor was accepted: %d", status)
	}
}

func TestPostgresProfileIDAddressMovesToTheUsername(t *testing.T) {
	site := newFediverseTestSite(t)
	site.app.Get("/users/:id", publicUserProfile)
	request := httptest.NewRequest(http.MethodGet, "https://example.test/users/"+site.author.ID+"?articles_page=2", nil)
	response, err := testRequest(site.app, request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusFound || !strings.Contains(response.Header.Get("Cache-Control"), "no-store") || response.Header.Get("Location") != "/@ada?articles_page=2" {
		t.Fatalf("id address: %d %q", response.StatusCode, response.Header.Get("Location"))
	}
}

// Closing comments used to refuse fediverse replies, losing them for good.
// They are now kept but held: not shown, not counted, not answerable, until
// comments open again.
func TestPostgresFediverseReplyToClosedArticleIsHeldUntilCommentsReopen(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	closedAt := time.Now().Add(-time.Hour)
	if err := site.db.Model(&site.post).Updates(map[string]any{"disable_comment": true, "comments_closed_at": closedAt}).Error; err != nil {
		t.Fatal(err)
	}
	early := model.Comment{Nickname: "Early", Content: "Before closing", ArticleID: &site.post.ID, Version: 1, CreatedAt: closedAt.Add(-time.Hour)}
	if err := site.db.Create(&early).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&site.post).Update("comment_num", 1).Error; err != nil {
		t.Fatal(err)
	}
	noteID := remote.server.URL + "/notes/late"
	note := map[string]any{"id": noteID, "type": "Note", "attributedTo": remote.actorID(), "inReplyTo": articleObjectID(site.post.ID),
		"content": "<p>After closing</p>", "to": []any{activitypub.PublicAudience}}
	create := map[string]any{"id": noteID + "/activity", "type": "Create", "actor": remote.actorID(), "object": note}
	if status, body := site.do(t, remote.signedActivity(t, "/inbox", create)); status != http.StatusAccepted {
		t.Fatalf("reply to a closed article: %d %s", status, body)
	}
	like := map[string]any{"id": remote.server.URL + "/likes/1", "type": "Like", "actor": remote.actorID(), "object": articleObjectID(site.post.ID)}
	if status, _ := site.do(t, remote.signedActivity(t, "/inbox", like)); status != http.StatusAccepted {
		t.Fatalf("like of a closed article: %d", status)
	}
	var late model.Comment
	if err := site.db.Take(&late, "remote_id = ?", noteID).Error; err != nil || !late.HeldWhileClosed {
		t.Fatalf("the late reply is not held: %+v %v", late, err)
	}
	var visible []model.Comment
	visibleComments(site.db).Where("article_id = ?", site.post.ID).Find(&visible)
	if len(visible) != 1 || visible[0].ID != early.ID {
		t.Fatalf("visible comments while closed: %+v", visible)
	}
	if mentions, _ := loadArticleWebmentions(site.db, site.post.ID); mentions.Count() != 0 {
		t.Fatal("a like received while closed is shown")
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if article.CommentNum != 1 {
		t.Fatalf("comment count %d while closed, want 1 (the held reply does not count)", article.CommentNum)
	}

	if err := reopenArticleComments(site.db, site.post.ID); err != nil {
		t.Fatal(err)
	}
	visible = nil
	visibleComments(site.db).Where("article_id = ?", site.post.ID).Find(&visible)
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if len(visible) != 2 || article.CommentNum != 2 {
		t.Fatalf("after reopening: %d visible, count %d, want 2 and 2", len(visible), article.CommentNum)
	}
	if mentions, _ := loadArticleWebmentions(site.db, site.post.ID); mentions.Count() != 1 {
		t.Fatal("the held like is not shown after reopening")
	}
}

// A Markdown comment reaches other servers rendered, with real link
// addresses (no redirect page) and its Markdown as the source.
func TestPostgresFediverseMarkdownCommentIsDeliveredRendered(t *testing.T) {
	site := newFediverseTestSite(t)
	remote := newFakeFediverseServer(t)
	follow := map[string]any{"id": remote.actorID() + "#follow/md", "type": "Follow", "actor": remote.actorID(), "object": actorID(site.reader.ID)}
	if err := site.db.Model(&site.reader).Update("role", model.RoleEditor).Error; err != nil {
		t.Fatal(err)
	}
	if status, body := site.do(t, remote.signedActivity(t, "/ap/users/"+site.reader.ID+"/inbox", follow)); status != http.StatusAccepted {
		t.Fatalf("follow: %d %s", status, body)
	}
	deliverDueActivities()
	markdown := "**Hi** see [this](https://example.com/a)\n\n![p](https://tracker.example/p.gif)"
	comment := model.Comment{Nickname: "Morgan", Content: markdown, Markdown: true, Version: 1, ArticleID: &site.post.ID, AccountID: &site.reader.ID}
	site.db.Omit("Account").Create(&comment)
	federateComment(comment.ID, "Create")
	deliverDueActivities()
	deliveries := remote.deliveries()
	object := deliveries[len(deliveries)-1].Embedded("object")
	content := object.String("content")
	if !strings.Contains(content, "<strong>Hi</strong>") || !strings.Contains(content, `href="https://example.com/a"`) ||
		strings.Contains(content, "/r/go") || strings.Contains(content, "<img") {
		t.Fatalf("delivered content %q", content)
	}
	source := object.Embedded("source")
	if source == nil || source.String("content") != markdown || source.String("mediaType") != "text/markdown" {
		t.Fatalf("source %+v", object["source"])
	}
}
