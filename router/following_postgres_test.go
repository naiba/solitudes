//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"github.com/naiba/solitudes/pkg/translator"
)

// followableServer is a remote fediverse server with two accounts (bob and
// carol): it answers WebFinger, serves actors and notes, and records what
// arrives at its inboxes.
type followableServer struct {
	actorGone   bool
	aliases     map[string][]string
	inboxByUser map[string]string
	server      *httptest.Server
	keys        map[string][2]string
	mu          sync.Mutex
	bodies      [][]byte
	notes       map[string]map[string]any
	// selfReplies and otherReplies are the items of a note's replies
	// collection, shaped like Mastodon's: the author's own replies by id on
	// the first page, other accounts' replies on the next page.
	selfReplies  map[string][]any
	otherReplies map[string][]any
	// actorGets counts the fetches of each account document.
	destinations []string
	actorGets    map[string]int
	// webfingerGets counts the WebFinger lookups.
	webfingerGets int
	// noteDelay slows each note's answer; noteFetches, when set, counts
	// the note requests in progress (servers may share one).
	noteDelay   time.Duration
	noteFetches *fetchTracker
}

// fetchTracker counts requests in progress, the most at once and all of
// them.
type fetchTracker struct {
	mu       sync.Mutex
	inFlight int
	most     int
	total    int
}

func (f *fetchTracker) begin() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight++
	f.total++
	f.most = max(f.most, f.inFlight)
}

func (f *fetchTracker) started() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total
}

func (f *fetchTracker) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
}

func (f *fetchTracker) mostAtOnce() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.most
}

func newFollowableServer(t *testing.T) *followableServer {
	t.Helper()
	f := &followableServer{keys: map[string][2]string{}, notes: map[string]map[string]any{}, selfReplies: map[string][]any{}, otherReplies: map[string][]any{}, actorGets: map[string]int{}}
	for _, user := range []string{"bob", "carol"} {
		publicPEM, privatePEM, err := activitypub.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		f.keys[user] = [2]string{publicPEM, privatePEM}
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/webfinger":
			f.mu.Lock()
			f.webfingerGets++
			f.mu.Unlock()
			user := strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("resource"), "acct:"), "@"+f.host())
			if _, ok := f.keys[user]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/jrd+json")
			json.NewEncoder(w).Encode(map[string]any{"subject": "acct:" + user + "@" + f.host(),
				"links": []any{map[string]any{"rel": "self", "type": activitypub.ContentType, "href": f.actor(user)}}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/users/"):
			user := strings.TrimPrefix(r.URL.Path, "/users/")
			f.mu.Lock()
			f.actorGets[user]++
			keys, ok := f.keys[user]
			gone := f.actorGone
			aliases := f.aliases[user]
			inbox := firstNonEmpty(f.inboxByUser[user], f.actor(user)+"/inbox")
			f.mu.Unlock()
			if !ok && gone {
				w.WriteHeader(http.StatusGone)
				return
			}
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", activitypub.ContentType)
			json.NewEncoder(w).Encode(map[string]any{"id": f.actor(user), "alsoKnownAs": aliases, "type": "Person", "preferredUsername": user,
				"name": strings.ToUpper(user[:1]) + user[1:] + " Remote", "inbox": inbox, "url": f.server.URL + "/@" + user,
				"publicKey": map[string]any{"id": f.actor(user) + "#main-key", "owner": f.actor(user), "publicKeyPem": keys[0]}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/notes/") && strings.HasSuffix(r.URL.Path, "/replies"):
			noteID := f.server.URL + strings.TrimSuffix(r.URL.Path, "/replies")
			f.mu.Lock()
			items := f.otherReplies[noteID]
			f.mu.Unlock()
			w.Header().Set("Content-Type", activitypub.ContentType)
			json.NewEncoder(w).Encode(map[string]any{"id": noteID + "/replies?only_other_accounts=true&page=true", "type": "CollectionPage",
				"partOf": noteID + "/replies", "items": items})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/notes/"):
			if f.noteFetches != nil {
				f.noteFetches.begin()
				defer f.noteFetches.end()
			}
			time.Sleep(f.noteDelay)
			f.mu.Lock()
			stored, ok := f.notes[f.server.URL+r.URL.Path]
			note := map[string]any{}
			for key, value := range stored {
				note[key] = value
			}
			id, _ := note["id"].(string)
			if self, other := f.selfReplies[id], f.otherReplies[id]; self != nil || other != nil {
				note["replies"] = map[string]any{"id": id + "/replies", "type": "Collection", "first": map[string]any{"type": "CollectionPage",
					"partOf": id + "/replies", "items": append([]any{}, self...), "next": id + "/replies?only_other_accounts=true&page=true"}}
			}
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", activitypub.ContentType)
			json.NewEncoder(w).Encode(note)
		case r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.destinations = append(f.destinations, r.Host+r.URL.RequestURI())
			f.bodies = append(f.bodies, body)
			f.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *followableServer) actor(user string) string { return f.server.URL + "/users/" + user }

func (f *followableServer) host() string {
	parsed, _ := url.Parse(f.server.URL)
	return parsed.Host
}

func (f *followableServer) note(user, id, content string, public bool) map[string]any {
	note := map[string]any{"id": f.server.URL + "/notes/" + id, "type": "Note", "attributedTo": f.actor(user), "content": content,
		"url": f.server.URL + "/@" + user + "/" + id, "published": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		"cc": []string{f.actor(user) + "/followers"}}
	if public {
		note["to"] = []string{activitypub.PublicAudience}
	} else {
		note["to"] = []string{f.actor(user) + "/followers"}
		note["cc"] = []string{}
	}
	f.mu.Lock()
	f.notes[note["id"].(string)] = note
	f.mu.Unlock()
	return note
}

// forget makes a note answer 404, as after its deletion.
func (f *followableServer) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.notes, id)
	for key, items := range f.selfReplies {
		f.selfReplies[key] = withoutItem(items, id)
	}
	for key, items := range f.otherReplies {
		f.otherReplies[key] = withoutItem(items, id)
	}
}

func withoutItem(items []any, id string) []any {
	kept := []any{}
	for _, item := range items {
		if activitypub.ID(item) != id {
			kept = append(kept, item)
		}
	}
	return kept
}

// received lists the activities of one type that reached the server.
func (f *followableServer) received(kind string) []activitypub.Object {
	f.mu.Lock()
	defer f.mu.Unlock()
	var objects []activitypub.Object
	for _, body := range f.bodies {
		var object activitypub.Object
		json.Unmarshal(body, &object)
		if object.Type() == kind {
			objects = append(objects, object)
		}
	}
	return objects
}

func (f *followableServer) signed(t *testing.T, user, path string, activity map[string]any) *http.Request {
	t.Helper()
	body, _ := json.Marshal(activity)
	request := httptest.NewRequest(http.MethodPost, "https://example.test"+path, bytes.NewReader(body))
	request.Header.Set("Content-Type", activitypub.ContentType)
	if err := activitypub.Sign(request, body, f.actor(user)+"#main-key", f.keys[user][1]); err != nil {
		t.Fatal(err)
	}
	return request
}

// followingTestSite is the fediverse test site with the following pages
// served through the real templates, and a reader who joined the fediverse.
type followingTestSite struct {
	*fediverseTestSite
	pages *testHTTPRouter
}

func newFollowingTestSite(t *testing.T, theme string) *followingTestSite {
	t.Helper()
	site := newFediverseTestSite(t)
	if err := site.db.AutoMigrate(&model.RemotePost{}, &model.RemotePostRecipient{}, &model.Comment{}, &model.FollowedSource{}, &model.FeedSource{}, &model.RemotePostOrigin{}, &model.RemoteReaction{}, &model.OutgoingCharge{}, &model.FormSubmission{}); err != nil {
		t.Fatal(err)
	}
	// Following other sites is for authors: Morgan writes as an editor.
	site.reader.Role = model.RoleEditor
	// Older than a week, so the stricter limits of new accounts do not apply.
	site.reader.CreatedAt = time.Now().Add(-30 * 24 * time.Hour)
	verified := time.Now()
	if err := site.db.Model(&site.reader).Updates(map[string]any{"role": model.RoleEditor, "created_at": site.reader.CreatedAt, "email_verified_at": verified}).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Model(&site.author).Update("email_verified_at", verified).Error; err != nil {
		t.Fatal(err)
	}
	for token, account := range map[string]string{"reader-session": site.reader.ID, "author-session": site.author.ID} {
		if err := site.db.Create(&model.LoginSession{AccountID: account, TokenHash: secretHash(token), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	previousWebfinger := webfingerBase
	webfingerBase = func(host string) string { return "http://" + host }
	t.Cleanup(func() { webfingerBase = previousWebfinger })
	t.Chdir("..")
	previousEngine, previousTranslations := globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() { globalDynamicEngine.engine, translator.Trans = previousEngine, previousTranslations })
	solitudes.System.Config().Site.Theme = theme
	solitudes.System.Config().Admin.Theme = "default"
	if err := LoadTemplates(); err != nil {
		t.Fatal(err)
	}
	pages := newTestRouter(testHTTPOptions{Views: globalDynamicEngine, ErrorHandler: func(writer http.ResponseWriter, httpRequest *http.Request, err error) error {
		t.Logf("%s %s: %v", httpRequest.Method, requestPath(httpRequest), err)
		return applicationError(writer, httpRequest, err)
	}})
	pages.Use(trans, auth, csrfGuard)
	pages.Get("/account/followers", requireAccount, accountFollowersPage)
	pages.Post("/account/connections", requireAccount, changeAccountConnection)
	pages.Get(savedPostsPath, requireAccount, savedPostsPage)
	pages.Get(followedTagsPath, requireAccount, followedTagsPage)
	pages.Get(accountStatusesPath, requireAccount, accountStatusesPage)
	pages.Get(interactionSettingsPath, requireAccount, interactionSettingsPage)
	pages.Get("/account/note", requireAccount, requirePublishRole, quickNotePage)
	pages.Get(libraryPath, requireAccount, readerLibrary)
	pages.Post(libraryPath, requireAccount, updateLibrary)
	pages.Get("/following/library/export", requireAccount, exportSources)
	pages.Post("/following/library/import", requireAccount, importSources)
	pages.Get("/following", requireAccount, followingTimeline)
	pages.Get("/following/sources", requireAccount, followingSourcesPage)
	pages.Post("/following/sources", requireAccount, followSourceHandler)
	pages.Post("/following/sources/{id}/remove", requireAccount, unfollowSourceHandler)
	pages.Get("/following/private", requireAccount, followingPrivatePage)
	pages.Post("/following/private/{id}/remove", requireAccount, removePrivateMessage)
	pages.Get("/following/private/c/{key}", requireAccount, privateConversationPage)
	pages.Post("/following/private/c/{key}/reply", requireAccount, replyInConversation)
	pages.Get("/following/posts/{id}", requireAccount, followedPostPage)
	pages.Post("/following/posts/{id}/reply", requireAccount, replyToFollowedPost)
	pages.Post("/following/posts/{id}/react", requireAccount, reactToFollowedPost)
	pages.Get("/replies/{id}", replyPage)
	pages.Post("/replies/{id}/delete", requireAccount, deleteReplyHandler)
	pages.Get("/@{username}", profileByUsername)
	pages.Get("/admin/comments", requireAdmin, comments)
	pages.Get("/admin/users/{id}", requireAdmin, adminUserDetail)
	pages.Get("/admin/fediverse/following", requireAdmin, fediverseFollowingPage)
	pages.Get("/admin/fediverse/posts", requireAdmin, remotePostsPage)
	pages.Post("/admin/batch/{kind}", batchHandler)
	pages.Post("/admin/fediverse/posts/purge", requireAdmin, purgeRemotePosts)
	pages.Post("/admin/users/{id}/following/clear", requireAdmin, clearMemberFollows)
	return &followingTestSite{fediverseTestSite: site, pages: pages}
}

// page sends a request as a signed-in account (token) and returns the
// status, body and Location.
func (s *followingTestSite) page(t *testing.T, method, path, token string, form url.Values) (int, string, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request := httptest.NewRequest(method, "https://example.test"+path, body)
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	request.Header.Set("Origin", "https://example.test")
	if token != "" {
		request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
	}
	recorder := httptest.NewRecorder()
	s.pages.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String(), recorder.Header().Get("Location")
}

func (s *followingTestSite) inbox(t *testing.T, remote *followableServer, user string, activity map[string]any) {
	t.Helper()
	if status, body := s.do(t, remote.signed(t, user, "/ap/users/"+s.reader.ID+"/inbox", activity)); status != http.StatusAccepted {
		t.Fatalf("inbox %s: %d %s", activity["type"], status, body)
	}
}

func TestPostgresFollowingAFediverseAccountEndToEnd(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) { checkFollowingAFediverseAccount(t, theme) })
	}
}

func checkFollowingAFediverseAccount(t *testing.T, theme string) {
	site := newFollowingTestSite(t, theme)
	remote := newFollowableServer(t)

	// Follow by handle: WebFinger, then a Follow to bob's inbox.
	status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}})
	if status != http.StatusSeeOther || !strings.Contains(location, "notice=follow_requested") {
		t.Fatalf("follow: %d %s", status, location)
	}
	var source model.FollowedSource
	if err := site.db.Take(&source, "account_id = ?", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if source.Target != remote.actor("bob") || source.State != model.FollowStatePending || source.Handle != "@bob@"+remote.host() || source.FollowActivityID == "" {
		t.Fatalf("follow stored as %+v", source)
	}
	deliverDueActivities()
	follows := remote.received("Follow")
	if len(follows) != 1 || follows[0].String("id") != source.FollowActivityID || activitypub.ID(follows[0]["object"]) != remote.actor("bob") ||
		activitypub.ID(follows[0]["actor"]) != actorID(site.reader.ID) {
		t.Fatalf("Follow delivered as %+v", follows)
	}

	// Posts sent before the Accept are kept too (servers do not order them),
	// but only public ones and the author's own thread.
	first := remote.note("bob", "1", "<p>Hello from <b>bob</b><script>alert(1)</script></p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/1", "type": "Create", "actor": remote.actor("bob"), "object": first})
	site.inbox(t, remote, "bob", map[string]any{"type": "Accept", "actor": remote.actor("bob"), "id": remote.server.URL + "/accept/1",
		"object": map[string]any{"id": source.FollowActivityID, "type": "Follow", "actor": actorID(site.reader.ID), "object": remote.actor("bob")}})
	if err := site.db.Take(&source, "id = ?", source.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if source.State != model.FollowStateActive {
		t.Fatalf("Accept left the follow %s", source.State)
	}
	// A private message to someone elsewhere names nobody here: it is not
	// kept. (Followers-only posts are covered in following_private_postgres_test.go.)
	private := remote.note("bob", "2", "followers only secret", false)
	private["to"], private["cc"] = []string{remote.actor("carol")}, []string{}
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/2", "type": "Create", "actor": remote.actor("bob"), "object": private})
	elsewhere := remote.note("bob", "3", "answering someone else", true)
	elsewhere["inReplyTo"] = "https://other.example/notes/9"
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/3", "type": "Create", "actor": remote.actor("bob"), "object": elsewhere})
	var posts []model.RemotePost
	site.db.Find(&posts)
	if len(posts) != 1 || posts[0].ObjectID != first["id"] || strings.Contains(posts[0].Content, "script") || !strings.Contains(posts[0].Content, "<b>bob</b>") {
		t.Fatalf("stored posts %+v", posts)
	}
	post := posts[0]

	// The reading page shows it to the follower, not to anyone else.
	status, body, _ := site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, "Hello from") || !strings.Contains(body, `data-testid="remote-post"`) || strings.Contains(body, "followers only secret") {
		t.Fatalf("reading page %d: %s", status, body)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/following", "author-session", nil); strings.Contains(body, "Hello from") {
		t.Fatal("another member saw posts they do not follow")
	}
	if status, _, _ := site.page(t, http.MethodGet, "/following/posts/"+post.ID, "author-session", nil); status != http.StatusNotFound {
		t.Fatalf("another member opened a post they do not follow: %d", status)
	}

	// The reply: a public Note replying to the post and mentioning bob.
	status, _, location = site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Nice **post**, bob."}})
	if status != http.StatusSeeOther || !strings.HasPrefix(location, "/replies/") {
		t.Fatalf("reply: %d %s", status, location)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "remote_post_id = ?", post.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reply.ArticleID != nil || reply.AccountID == nil || *reply.AccountID != site.reader.ID || !reply.Markdown {
		t.Fatalf("reply stored as %+v", reply)
	}
	deliverDueActivities()
	creates := remote.received("Create")
	if len(creates) != 1 {
		t.Fatalf("reply deliveries %+v", creates)
	}
	note := creates[0].Embedded("object")
	tags, _ := note["tag"].([]any)
	if note.String("id") != commentObjectID(reply.ID) || activitypub.ID(note["inReplyTo"]) != first["id"] || note.String("url") != publicBaseURL()+"/replies/"+reply.ID ||
		!strings.Contains(note.String("content"), "@<span>bob</span>") || !strings.Contains(note.String("content"), "<strong>post</strong>") ||
		len(tags) != 1 || activitypub.ID(tags[0]) != remote.actor("bob") || !containsString(activitypub.IDs(note["cc"]), remote.actor("bob")) {
		t.Fatalf("reply as delivered: %+v", note)
	}
	var article model.Article
	if err := site.db.Take(&article, "id = ?", site.post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if article.CommentNum != 0 {
		t.Fatalf("a reply to another site counted on an article: %d", article.CommentNum)
	}

	// Bob answers on his server; the answer joins the conversation.
	answer := remote.note("bob", "4", "<p>Thanks, morgan!</p>", true)
	answer["inReplyTo"] = commentObjectID(reply.ID)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/4", "type": "Create", "actor": remote.actor("bob"), "object": answer})
	var followUp model.Comment
	if err := site.db.Take(&followUp, "remote_id = ?", answer["id"]).Error; err != nil {
		t.Fatalf("the answer to the reply was not kept: %v", err)
	}
	if followUp.RemotePostID == nil || *followUp.RemotePostID != post.ID || followUp.ReplyTo == nil || *followUp.ReplyTo != reply.ID || followUp.ArticleID != nil {
		t.Fatalf("answer stored as %+v", followUp)
	}

	// The public reply page: an h-entry replying to the post, then the conversation.
	status, body, _ = site.page(t, http.MethodGet, "/replies/"+reply.ID, "", nil)
	if status != http.StatusOK || !strings.Contains(body, "h-entry") || !strings.Contains(body, `u-in-reply-to h-cite`) ||
		!strings.Contains(body, `href="`+first["url"].(string)+`"`) || !strings.Contains(body, "<strong>post</strong>") || !strings.Contains(body, "Thanks, morgan!") {
		t.Fatalf("reply page %d: %s", status, body)
	}
	status, body, _ = site.page(t, http.MethodGet, "/@morgan", "", nil)
	if status != http.StatusOK || !strings.Contains(body, `data-testid="public-profile-reply-link"`) || !strings.Contains(body, "/replies/"+reply.ID) {
		t.Fatalf("profile does not list the reply: %d %s", status, body)
	}
	status, body, _ = site.page(t, http.MethodGet, "/admin/comments?scope=replies", "author-session", nil)
	if status != http.StatusOK || !strings.Contains(body, `data-testid="admin-comment-reply-target"`) || !strings.Contains(body, `data-testid="admin-comment-delivery"`) {
		t.Fatalf("admin replies list %d: %s", status, body)
	}

	// Like and boost, then take the like back.
	for _, kind := range []string{"like", "announce"} {
		if status, _, location := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {kind}, "return_to": {"/following#post-" + post.ID}}); status != http.StatusSeeOther || location != "/following#post-"+post.ID {
			t.Fatalf("%s: %d %s", kind, status, location)
		}
	}
	deliverDueActivities()
	if likes := remote.received("Like"); len(likes) != 1 || activitypub.ID(likes[0]["object"]) != first["id"] {
		t.Fatalf("Like delivered as %+v", likes)
	}
	if boosts := remote.received("Announce"); len(boosts) != 1 || activitypub.ID(boosts[0]["object"]) != first["id"] || !activitypub.Object(boosts[0]).IsPublic() {
		t.Fatalf("Announce delivered as %+v", boosts)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if !strings.Contains(body, `aria-pressed="true" data-testid="remote-post-like"`) {
		t.Fatalf("the reading page does not show the like: %s", body)
	}
	site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}, "undo": {"1"}})
	deliverDueActivities()
	undos := remote.received("Undo")
	if len(undos) != 1 || undos[0].Embedded("object").Type() != "Like" {
		t.Fatalf("Undo delivered as %+v", undos)
	}
	var reactions int64
	if err := site.db.Model(&model.RemoteReaction{}).Where("account_id = ?", site.reader.ID).Count(&reactions).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if reactions != 1 {
		t.Fatalf("reactions left: %d, want the boost only", reactions)
	}

	// Inbox replies do not need to have been fetched by the thread crawler.
	detail := "/following/posts/" + post.ID
	for _, muted := range []bool{false, true} {
		viewer := site.reader
		if muted {
			viewer.MutedActors = []string{followUp.RemoteAuthorURL}
		}
		notices, err := readerNotifications(site.db, &viewer)
		if err != nil {
			t.Fatal(err)
		}
		var matching []readerNotice
		for _, n := range notices {
			if n.Link == detail+"?focus_post="+post.ID+"&focus="+followUp.ID+"#d-"+followUp.ID && n.Kind == "reply" {
				matching = append(matching, n)
			}
		}
		if len(matching) != map[bool]int{true: 0, false: 1}[muted] || unreadNotifications(&viewer, matching) != len(matching) {
			t.Errorf("missing or leaked reply notification (muted=%v): %v", muted, notices)
		} else if !muted {
			viewer.SeenNotifications = []string{matching[0].Key}
			if unreadNotifications(&viewer, matching) != 0 {
				t.Error("acknowledged reply is still unread")
			}
		}
	}
	_, page, _ := site.page(t, "GET", detail, "reader-session", nil)
	_, row, _ := strings.Cut(page, `id="d-`+followUp.ID+`"`)
	row, _, _ = strings.Cut(row, "</li>")
	if strings.Count(row, `name="comment_id" value="`+followUp.ID+`"`) != 2 || !strings.Contains(row, "discussion-like") || !strings.Contains(row, "discussion-boost") {
		t.Fatalf("public reply lacks its own like and boost actions")
	}
	for _, id := range []string{reply.ID, "bad-id", site.reader.ID} {
		if code, _, _ := site.page(t, "POST", detail+"/react", "reader-session", url.Values{"kind": {"like"}, "comment_id": {id}}); code != 404 {
			t.Fatalf("invalid reaction target %q: %d", id, code)
		}
	}
	for _, kind := range []string{"like", "announce"} {
		form := url.Values{"kind": {kind}, "comment_id": {followUp.ID}}
		for range 2 {
			if code, _, _ := site.page(t, "POST", detail+"/react", "reader-session", form); code != 303 {
				t.Fatalf("reaction on reply %s: %d", kind, code)
			}
		}
		deliverDueActivities()
		verb := map[string]string{"like": "Like", "announce": "Announce"}[kind]
		if got := remote.received(verb); len(got) != 2 || activitypub.ID(got[1]["object"]) != answer["id"] {
			t.Fatalf("wanted one %s addressed to the reply: %+v", verb, got)
		}
		_, page, _ = site.page(t, "GET", detail, "reader-session", nil)
		if strings.Count(page, "Thanks, morgan!") != 1 || !strings.Contains(page, `aria-pressed="true" data-testid="discussion-`+map[string]string{"like": "like", "announce": "boost"}[kind]+`"`) {
			t.Errorf("duplicate reply or stale %s", kind)
		}
		for _, view := range []string{"list", "gallery"} {
			code, review, _ := site.page(t, "GET", "/admin/fediverse/posts?view="+view, "author-session", nil)
			if code != 200 || strings.Count(review, "Thanks, morgan!") != 1 {
				t.Errorf("admin %s after %s: status %d, expected the inbox answer once", view, kind, code)
			}
		}
		form.Set("undo", "1")
		if code, _, _ := site.page(t, "POST", detail+"/react", "reader-session", form); code != 303 {
			t.Fatalf("undo on answer %d", code)
		}
		deliverDueActivities()
		undo := remote.received("Undo")
		if len(undo) < 2 || activitypub.ID(undo[len(undo)-1].Embedded("object")["object"]) != answer["id"] {
			t.Fatalf("wrong undo %+v", undo)
		}
	}

	// A boost by bob of carol's post is fetched from carol's server.
	carols := remote.note("carol", "5", "<p>Carol writes.</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/5", "type": "Announce", "actor": remote.actor("bob"),
		"object": carols["id"], "to": []string{activitypub.PublicAudience}})
	var boosted model.RemotePost
	if err := site.db.Take(&boosted, "object_id = ?", carols["id"]).Error; err != nil {
		t.Fatalf("the boosted post was not kept: %v", err)
	}
	if boosted.AuthorID != remote.actor("carol") {
		t.Fatalf("boosted post author %q", boosted.AuthorID)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if !strings.Contains(body, "Carol writes.") || !strings.Contains(body, `data-testid="remote-post-boost"`) {
		t.Fatalf("the boost is not on the reading page: %s", body)
	}

	// Bob deletes the post morgan answered: the reply page keeps a marker.
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/6", "type": "Delete", "actor": remote.actor("bob"),
		"object": map[string]any{"id": first["id"], "type": "Tombstone"}})
	if err := site.db.Take(&post, "id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if post.DeletedAt == nil || post.Content != "" {
		t.Fatalf("deleted post kept as %+v", post)
	}
	if _, body, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "", nil); !strings.Contains(body, "Nice <strong>post</strong>") || strings.Contains(body, "Hello from") {
		t.Fatalf("reply page after the deletion: %s", body)
	}

	// Unfollow tells bob; the boosted post goes at the next cleanup, the
	// answered one stays.
	if status, _, _ := site.page(t, http.MethodPost, "/following/sources/"+source.ID+"/remove", "reader-session", url.Values{}); status != http.StatusSeeOther {
		t.Fatalf("unfollow: %d", status)
	}
	deliverDueActivities()
	undos = remote.received("Undo")
	if len(undos) != 4 || undos[3].Embedded("object").Type() != "Follow" || undos[3].Embedded("object").String("id") != source.FollowActivityID {
		t.Fatalf("Undo Follow delivered as %+v", undos)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), site.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var left []model.RemotePost
	site.db.Find(&left)
	if len(left) != 1 || left[0].ID != post.ID {
		t.Fatalf("after cleanup %+v", left)
	}
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func TestPostgresFollowingAFeedRepliesWithAWebmention(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	var feedRequests int
	var failing bool
	var mu sync.Mutex
	var feedServer *httptest.Server
	feedServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<html><head><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body>Blog</body></html>`)
		case "/feed.xml":
			feedRequests++
			if failing {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", `"v1"`)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Dana's Blog</title><link>%s/</link>
<item><title>On gardens</title><link>%s/gardens</link><guid>%s/gardens</guid><pubDate>Mon, 07 Dec 2026 10:00:00 GMT</pubDate>
<description>&lt;p&gt;Gardens grow. &lt;a href="/more"&gt;More&lt;/a&gt;&lt;img src="/tulip.png"&gt;&lt;/p&gt;</description></item></channel></rss>`, feedServer.URL, feedServer.URL, feedServer.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(feedServer.Close)

	status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {feedServer.URL + "/"}})
	if status != http.StatusSeeOther || !strings.Contains(location, "notice=followed") {
		t.Fatalf("follow the blog: %d %s", status, location)
	}
	var source model.FollowedSource
	if err := site.db.Take(&source, "account_id = ?", site.reader.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if source.Kind != model.FollowKindFeed || source.Target != feedServer.URL+"/feed.xml" || source.Name != "Dana's Blog" || source.State != model.FollowStateActive {
		t.Fatalf("feed follow %+v", source)
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "url = ?", feedServer.URL+"/gardens").Error; err != nil {
		t.Fatalf("the entry was not stored at once: %v", err)
	}
	if post.Title != "On gardens" || !strings.Contains(post.Content, `href="`+feedServer.URL+`/more"`) || !strings.Contains(post.Content, feedServer.URL+"/tulip.png") {
		t.Fatalf("entry stored as %+v", post)
	}

	// Only the entry is the reply target. Links in the reply are not.
	status, _, location = site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"Lovely gardens. [More flowers](" + feedServer.URL + "/flowers)"}})
	if status != http.StatusSeeOther {
		t.Fatalf("reply: %d", status)
	}
	var reply model.Comment
	if err := site.db.Take(&reply, "remote_post_id = ?", post.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	var mention model.OutgoingWebmention
	var queued int64
	if err := site.db.Model(&model.OutgoingWebmention{}).Where("comment_id = ?", reply.ID).Count(&queued).Error; err != nil || queued != 1 {
		t.Fatalf("expected only the original entry to be notified, got %d jobs: %v", queued, err)
	}
	if err := site.db.Take(&mention, "comment_id = ?", reply.ID).Error; err != nil {
		t.Fatalf("no Webmention queued: %v", err)
	}
	if mention.ArticleID != nil || mention.Source != publicBaseURL()+"/replies/"+reply.ID || mention.Target != post.URL || mention.Status != model.OutgoingWebmentionPending {
		t.Fatalf("Webmention queued as %+v", mention)
	}
	_, body, _ := site.page(t, http.MethodGet, "/replies/"+reply.ID, "", nil)
	if !strings.Contains(body, `class="u-url" href="`+post.URL+`"`) {
		t.Fatalf("the reply page does not link the entry for the Webmention check: %s", body)
	}
	// Deleting the reply sends the Webmention again: the receiver finds it gone.
	if err := site.db.Model(&mention).Update("status", model.OutgoingWebmentionSent).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := site.page(t, http.MethodPost, "/replies/"+reply.ID+"/delete", "reader-session", url.Values{}); status != http.StatusSeeOther {
		t.Fatalf("delete reply: %d", status)
	}
	if err := site.db.Take(&mention, "id = ?", mention.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if mention.Status != model.OutgoingWebmentionPending {
		t.Fatalf("deleting the reply did not resend its Webmention: %s", mention.Status)
	}

	// Polling: a 304 changes nothing; repeated failures mark the feed.
	var feed model.FeedSource
	if err := site.db.Take(&feed, "url = ?", source.Target).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if feed.ETag != `"v1"` {
		t.Fatalf("ETag not kept: %+v", feed)
	}
	before := feedRequests
	pollDueFeeds(time.Now().Add(feedPollInterval + time.Minute))
	if feedRequests != before+1 {
		t.Fatalf("due feed not fetched: %d requests", feedRequests-before)
	}
	mu.Lock()
	failing = true
	mu.Unlock()
	for attempt := 0; attempt < feedFailuresUntilWarn; attempt++ {
		if err := site.db.Model(&model.FeedSource{}).Where("url = ?", source.Target).Update("next_fetch_at", time.Now().Add(-time.Minute)).Error; err != nil {
			t.Fatal(err)
		}
		pollDueFeeds(time.Now())
	}
	if err := site.db.Take(&source, "id = ?", source.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if source.State != model.FollowStateFailing || source.LastError == "" {
		t.Fatalf("failing feed shown as %+v", source)
	}
	_, body, _ = site.page(t, http.MethodGet, "/following/sources?group=all", "reader-session", nil)
	if !strings.Contains(body, `data-testid="following-state-failing"`) {
		t.Fatalf("the sources page does not say the feed fails: %s", body)
	}
}

func TestPostgresFollowingNeedsTheFediverseAndKeepsToLimits(t *testing.T) {
	site := newFollowingTestSite(t, "cactus")
	remote := newFollowableServer(t)
	// An ordinary reader cannot add either kind of source.
	if err := site.db.Model(&site.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	status, body, _ := site.page(t, http.MethodGet, "/following", "reader-session", nil)
	if status != http.StatusOK || !strings.Contains(body, `data-testid="following-join"`) || !strings.Contains(body, `data-testid="following-authors-only"`) {
		t.Fatalf("a member outside the fediverse: %d %s", status, body)
	}
	for _, target := range []string{"@bob@" + remote.host(), remote.server.URL + "/feed.xml", "@other@" + siteHost()} {
		if status, _, _ := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {target}}); status != http.StatusForbidden {
			t.Fatalf("reader adding %q returned %d, want 403", target, status)
		}
	}
	if status, _, location := site.page(t, http.MethodGet, "/following", "", nil); status != http.StatusFound || !strings.HasPrefix(location, "/login") {
		t.Fatalf("a visitor: %d %s", status, location)
	}

	// A new account may send five things an hour.
	if err := site.db.Model(&site.reader).Updates(map[string]any{"role": model.RoleEditor, "created_at": time.Now().Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}}); status != http.StatusSeeOther || !strings.Contains(location, "follow_requested") {
		t.Fatalf("follow: %d %s", status, location)
	}
	for i := 0; i < 4; i++ {
		post := model.RemotePost{ObjectID: fmt.Sprintf("%s/notes/limit-%d", remote.server.URL, i), Kind: model.FollowKindFediverse, AuthorID: remote.actor("bob"),
			AuthorName: "Bob", URL: remote.server.URL + "/n", Content: "<p>x</p>", PublishedAt: time.Now()}
		if err := site.db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		if err := site.db.Create(&model.RemotePostOrigin{PostID: post.ID, Source: remote.actor("bob"), ReceivedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
		if status, _, location := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}}); status != http.StatusSeeOther || strings.Contains(location, "notice") {
			t.Fatalf("like %d: %d %s", i, status, location)
		}
	}
	post := model.RemotePost{ObjectID: remote.server.URL + "/notes/over", Kind: model.FollowKindFediverse, AuthorID: remote.actor("bob"), AuthorName: "Bob",
		URL: remote.server.URL + "/n", Content: "<p>x</p>", PublishedAt: time.Now()}
	if err := site.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	if err := site.db.Create(&model.RemotePostOrigin{PostID: post.ID, Source: remote.actor("bob"), ReceivedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	status, _, location := site.page(t, http.MethodPost, "/following/posts/"+post.ID+"/react", "reader-session", url.Values{"kind": {"like"}})
	if status != http.StatusSeeOther || !strings.Contains(location, "following_error_rate_limit") {
		t.Fatalf("the sixth action of a new account: %d %s", status, location)
	}
	var reactions int64
	if err := site.db.Model(&model.RemoteReaction{}).Where("post_id = ?", post.ID).Count(&reactions).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if reactions != 0 {
		t.Fatal("the refused like was kept")
	}
}

func TestPostgresAdminInboxAnswerVisibility(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	post := func(name string, root *string) model.RemotePost {
		t.Helper()
		p := model.RemotePost{ObjectID: "https://social.example/notes/" + name, Kind: model.FollowKindFediverse,
			AuthorID: "https://social.example/users/river", PublishedAt: time.Now(), ThreadRootID: root}
		if err := site.db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
		return p
	}
	root, other := post("root", nil), post("other", nil)
	target := post("answer", &root.ID)
	parent := model.Comment{Nickname: "Morgan", AccountID: &site.reader.ID, RemotePostID: &root.ID, Content: "Question"}
	if err := site.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	answer := model.Comment{Nickname: "River", Source: "activitypub", RemotePostID: &root.ID, ReplyTo: &parent.ID,
		RemoteID: &target.ObjectID, RemoteAuthorURL: target.AuthorID, Content: "Inbox answer <script>unsafe()</script> :wave:",
		RemoteEmojis: `{":wave:":"https://social.example/wave.png"}`}
	if err := site.db.Create(&answer).Error; err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"list", "gallery"} {
		status, body, _ := site.page(t, http.MethodGet, "/admin/fediverse/posts?view="+view, "author-session", nil)
		if status != http.StatusOK || !strings.Contains(body, "Inbox answer &lt;script&gt;unsafe()&lt;/script&gt;") ||
			strings.Contains(body, "<script>unsafe()") || (view == "gallery" && !strings.Contains(body, `alt=":wave:"`)) {
			t.Fatalf("admin %s: expected escaped answer with its remote emoji, status %d", view, status)
		}
	}
	check := func(want string) {
		t.Helper()
		var rows []adminRemotePostView
		filtered := site.db.Table("remote_posts AS p").Where("p.id = ?", target.ID)
		if err := remotePostsPageQuery(site.db, filtered, 1).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].AnswerContent != want || (want == "" && rows[0].AnswerEmojis != "") {
			t.Fatalf("expected one target with answer %q, got %+v", want, rows)
		}
	}
	update := func(record any, field string, value any) {
		t.Helper()
		if result := site.db.Model(record).Update(field, value); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("update %s: %d rows, %v", field, result.RowsAffected, result.Error)
		}
	}
	const edited = "Updated inbox answer"
	update(&answer, "content", edited)
	check(edited)
	for _, change := range []struct {
		record  any
		field   string
		value   any
		restore any
	}{
		{&answer, "is_spam", true, false},
		{&answer, "private", true, false},
		{&answer, "held_while_closed", true, false},
		{&parent, "is_spam", true, false},
		{&root, "visibility", model.AudienceDirect, model.AudiencePublic},
		{&target, "author_id", "https://social.example/users/sky", target.AuthorID},
		{&target, "thread_root_id", other.ID, root.ID},
		{&target, "content", "<p>Independent post</p>", ""},
	} {
		update(change.record, change.field, change.value)
		check("")
		update(change.record, change.field, change.restore)
		check(edited)
	}
	if err := site.db.Delete(&answer).Error; err != nil {
		t.Fatal(err)
	}
	check("")
	var stored model.RemotePost
	if err := site.db.Take(&stored, "id=?", target.ID).Error; err != nil || stored.Content != "" || stored.Emojis != "" {
		t.Fatalf("review copied moderated fields into the interaction target: %+v, %v", stored, err)
	}
}

func TestPostgresFollowingAdministration(t *testing.T) {
	site := newFollowingTestSite(t, "folio")
	// The user page reads the audit log and the member's applications.
	if err := site.db.AutoMigrate(&model.AuditEvent{}, &model.LoginSummary{}, &model.OIDCClient{}); err != nil {
		t.Fatal(err)
	}
	remote := newFollowableServer(t)
	site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}})
	var source model.FollowedSource
	if err := site.db.Take(&source, "account_id = ?", site.reader.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	note := remote.note("bob", "1", "<p>Review me</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/1", "type": "Create", "actor": remote.actor("bob"), "object": note})

	for path, marker := range map[string]string{
		"/admin/fediverse/following":                     `data-testid="admin-member-following"`,
		"/admin/fediverse/following?host=" + "127.0.0.1": `data-testid="following-block-site"`,
		"/admin/fediverse/posts":                         "Review me",
		"/admin/fediverse/posts?view=list":               `data-testid="admin-remote-post"`,
		"/admin/users/" + site.reader.ID:                 `data-testid="admin-user-following"`,
	} {
		status, body, _ := site.page(t, http.MethodGet, path, "author-session", nil)
		if status != http.StatusOK || !strings.Contains(body, marker) {
			t.Fatalf("%s: %d, missing %s in %s", path, status, marker, body)
		}
	}
	if status, _, _ := site.page(t, http.MethodGet, "/admin/fediverse/posts", "reader-session", nil); status != http.StatusForbidden {
		t.Fatalf("a member opened the admin review: %d", status)
	}

	// Batch removal ends the follow and tells bob.
	batch := func(kind, action string, ids ...string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"action": action, "ids": ids})
		request := httptest.NewRequest(http.MethodPost, "https://example.test/admin/batch/"+kind, bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://example.test")
		request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "author-session"})
		recorder := httptest.NewRecorder()
		site.pages.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"done":1`) {
			t.Fatalf("batch %s %s: %d %s", kind, action, recorder.Code, recorder.Body.String())
		}
	}
	var post model.RemotePost
	if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	batch("remote-posts", "delete", post.ID)
	var count int64
	if err := site.db.Model(&model.RemotePost{}).Count(&count).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if count != 0 {
		t.Fatal("the batch delete kept the post")
	}
	batch("fediverse-following", "remove", source.ID)
	deliverDueActivities()
	if undos := remote.received("Undo"); len(undos) != 1 || undos[0].Embedded("object").Type() != "Follow" {
		t.Fatalf("removing a member's follow sent %+v", undos)
	}
	var audits int64
	if err := site.db.Model(&model.AuditEvent{}).Where("action IN ?", []string{"fediverse.following.remove", "fediverse.post.delete"}).Count(&audits).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if audits != 2 {
		t.Fatalf("audit records for the two removals: %d", audits)
	}

	// Blocking a server ends its follows and removes what it sent.
	if status, _, location := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@carol@" + remote.host()}}); status != http.StatusSeeOther {
		t.Fatalf("follow carol: %d %s", status, location)
	}
	carols := remote.note("carol", "2", "<p>Carol</p>", true)
	site.inbox(t, remote, "carol", map[string]any{"id": remote.server.URL + "/activities/2", "type": "Create", "actor": remote.actor("carol"), "object": carols})
	// Something to remove: the follow and the post are there before the block.
	var followsBefore, postsBefore int64
	if err := site.db.Model(&model.FollowedSource{}).Count(&followsBefore).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Model(&model.RemotePost{}).Where("author_id = ?", remote.actor("carol")).Count(&postsBefore).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if followsBefore == 0 || postsBefore == 0 {
		t.Fatalf("before blocking the server: %d follows, %d of carol's posts", followsBefore, postsBefore)
	}
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "127.0.0.1"}
	if err := site.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	if err := applyFediverseBlock(&block); err != nil {
		t.Fatal(err)
	}
	var follows, posts int64
	if err := site.db.Model(&model.FollowedSource{}).Count(&follows).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := site.db.Model(&model.RemotePost{}).Count(&posts).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if follows != 0 || posts != 0 {
		t.Fatalf("after blocking the server: %d follows, %d posts", follows, posts)
	}
}

func TestPostgresFollowingPausesWhileTheAuthorCannotPublish(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	remote := newFollowableServer(t)
	if status, _, _ := site.page(t, http.MethodPost, "/following/sources", "reader-session", url.Values{"target": {"@bob@" + remote.host()}}); status != http.StatusSeeOther {
		t.Fatalf("follow: %d", status)
	}
	if err := site.db.Model(&site.reader).Update("role", model.RoleUser).Error; err != nil {
		t.Fatal(err)
	}
	paused := remote.note("bob", "1", "<p>Sent while morgan was away</p>", true)
	// Bob's server still delivers to the shared inbox; nothing is kept for an
	// author who may not publish.
	if status, body := site.do(t, remote.signed(t, "bob", "/inbox", map[string]any{"id": remote.server.URL + "/activities/1", "type": "Create", "actor": remote.actor("bob"), "object": paused})); status != http.StatusAccepted {
		t.Fatalf("inbox: %d %s", status, body)
	}
	var stored int64
	if err := site.db.Model(&model.RemotePost{}).Count(&stored).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored != 0 {
		t.Fatal("a post was kept for an author who may not publish")
	}
	if err := site.db.Model(&site.reader).Update("role", model.RoleEditor).Error; err != nil {
		t.Fatal(err)
	}
	resumed := remote.note("bob", "2", "<p>Welcome back</p>", true)
	site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/2", "type": "Create", "actor": remote.actor("bob"), "object": resumed})
	if err := site.db.Model(&model.RemotePost{}).Count(&stored).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored != 1 {
		t.Fatalf("after the role came back: %d posts, want 1", stored)
	}
}

func TestPostgresBlockAfterDiscovery(t *testing.T) {
	s, r := newGroupMessageSite(t)
	bob := r.actor("bob")
	actor, err := remoteActorFromCache(bob)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockActor, Target: bob}).Error; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Like", "Announce"} {
		if err := storeReaction(activitypub.Object{"id": bob + "/" + kind, "actor": bob, "type": kind, "to": []string{activitypub.PublicAudience}, "object": articleObjectIDOf(&s.post)}, actor); err != nil {
			t.Fatal(err)
		}
	}
	var count int64
	if err := s.db.Model(&model.Webmention{}).Where("remote_actor_id=?", bob).Count(&count).Error; err != nil || count != 0 {
		t.Error("blocked reactions", count, err)
	}
	candidate := &followCandidate{Kind: model.FollowKindFediverse, Target: bob}
	if notice, err := followResolvedCandidate(&s.reader, candidate); err == nil || notice != "" {
		t.Error("initial", notice, err)
	}
	if err := s.db.Model(&model.FollowedSource{}).Where("target=?", bob).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("blocked follow %d %v", count, err)
	}
	old := model.FollowedSource{Kind: candidate.Kind, AccountID: s.reader.ID, Target: bob, State: model.FollowStateRefused, FollowActivityID: followActivityID(s.reader.ID)}
	if err := s.db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	if notice, err := followResolvedCandidate(&s.reader, candidate); err == nil || notice != "" {
		t.Error("renewal", notice, err)
	}
	if err := s.db.Take(&model.FollowedSource{}, "id=? AND state=? AND follow_activity_id=?", old.ID, old.State, old.FollowActivityID).Error; err != nil || countDeliveries(t, s.db, "Follow", bob) != 0 {
		t.Fatal(err)
	}
}
