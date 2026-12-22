//go:build postgres_test

package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
)

func collectionSite(t *testing.T) (*followingTestSite, func(string) activitypub.Object) {
	s := newFollowingTestSite(t, "indie")
	for _, base := range []string{"/ap/articles/:id", "/ap/comments/:id"} {
		for _, name := range []string{"likes", "shares", "replies", "context"} {
			s.app.Get(base+"/"+name, publicReplies)
			s.app.Get(base+"/:generation/"+name, publicReplies)
		}
	}
	return s, outboxReader(t, s.fediverseTestSite)
}

func TestPostgresObjectCollections(t *testing.T) {
	s, read := collectionSite(t)
	root := articleObjectIDOf(&s.post)
	for _, kind := range []string{"Article", "Note", "Question"} {
		if err := s.db.Model(&s.post).Update("object_type", kind).Error; err != nil {
			t.Fatal(err)
		}
		for _, obj := range []activitypub.Object{read(root), read(root + "/activity").Embedded("object")} {
			for _, name := range []string{"likes", "shares"} {
				if obj.Embedded(name).String("id") != root+"/"+name || obj.String("context") != root+"/context" {
					t.Fatalf("%s missing %s or conversation identity: %v", kind, name, obj[name])
				}
				if c := read(root + "/" + name); c["totalItems"] != float64(0) || c.Type() != "Collection" || c["items"] != nil {
					t.Errorf("unexpected collection %v", c)
				}
			}
		}
	}
	if err := s.db.Model(&s.post).Update("federation_generation", 2).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"likes", "shares", "context"} {
		if code, _, _ := s.get(t, strings.TrimPrefix(root, publicBaseURL())+"/"+name, activitypub.ContentType); code != 410 {
			t.Errorf("old %s status %d", name, code)
		}
		read(root + "/g2/" + name)
	}
}

func TestPostgresCommentCollections(t *testing.T) {
	s, read := collectionSite(t)
	cm := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "Visible", Version: 1}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	child := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "Nested", Version: 1, ReplyTo: &cm.ID}
	if err := s.db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	// HTML includes both levels plus the blog reply. None of that changes
	// the ActivityPub direct replies or adds a non-Note to its context.
	blog := model.Webmention{ArticleID: s.post.ID, Source: "https://blog.example/reply", Target: publicBaseURL() + articlePathOf(&s.post), Type: "reply", Status: model.WebmentionVerified}
	if err := s.db.Create(&blog).Error; err != nil {
		t.Fatal(err)
	}
	post := s.post
	if pg, err := discussionPage(s.db, &post, 1, 20, nil); err != nil || pg.TotalRecord != 3 {
		t.Fatalf("HTML discussion: %+v %v", pg, err)
	}
	actor := model.RemoteActor{ID: "https://social.example/users/someone"}
	target := publishedCommentID(&cm, &s.post)
	root := articleObjectIDOf(&s.post)
	for _, suffix := range []string{"a", "b", "restricted"} {
		to := activitypub.PublicAudience
		if suffix == "restricted" {
			to = actor.ID + "/followers"
		}
		if err := storeReaction(activitypub.Object{"id": actor.ID + "/" + suffix, "type": "Announce", "actor": actor.ID, "object": target, "to": []string{to}}, &actor); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(target); got.Embedded("shares")["totalItems"] != float64(1) || got.Embedded("likes")["totalItems"] != float64(0) || got.String("context") != root+"/context" {
		t.Fatalf("wrong comment totals/context: %v", got)
	}
	if got := read(root + "/context"); got["totalItems"] != float64(3) || len(activitypub.IDs(got.Embedded("first")["items"])) != 3 || read(root + "/replies")["totalItems"] != float64(1) {
		t.Fatalf("full discussion differs from direct replies: %v", got)
	}
	stored, a, err := federatedComment(cm.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"Create", "Update"} {
		pending, err := commentActivityOf(stored, a, op)
		if err != nil {
			t.Fatal(err)
		}
		obj := pending.activity["object"].(map[string]any)
		if obj["shares"] == nil || obj["context"] != root+"/context" {
			t.Errorf("missing totals on %s", op)
		}
	}
	for i, suffix := range []string{"a", "b"} {
		if err := undoActivity(activitypub.Object{"type": "Undo", "actor": actor.ID, "object": actor.ID + "/" + suffix}, &actor); err != nil {
			t.Fatal(err)
		}
		if got := read(target + "/shares"); got["totalItems"] != float64(1-i) {
			t.Errorf("undo %d: %v", i, got)
		}
	}
	if err := s.db.Model(&cm).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if got := read(root + "/context"); got["totalItems"] != float64(1) {
		t.Errorf("hidden descendants escaped: %v", got)
	}
	for _, name := range []string{"likes", "shares", "replies"} {
		if code, _, _ := s.get(t, strings.TrimPrefix(publishedCommentID(&child, &s.post), publicBaseURL())+"/"+name, activitypub.ContentType); code != 404 {
			t.Errorf("moderated branch %s status %d", name, code)
		}
	}
}

func TestPostgresArticleRepliesFollowPublishedTarget(t *testing.T) {
	s, read := collectionSite(t)
	s.pages.Post("/api/comment", commentHandler)
	s.app.Get("/api/v1/statuses/:id", publicStatus)
	root := articleObjectIDOf(&s.post)
	checkReplies := func(id, target string, want ...string) {
		t.Helper()
		replies := read(target + "/replies")
		if replies["totalItems"] != float64(len(want)) || !slices.Equal(activitypub.IDs(replies["orderedItems"]), want) {
			t.Errorf("replies to %s: %v, want %v", target, replies, want)
		}
		code, body, _ := s.get(t, "/api/v1/statuses/"+id, "application/json")
		var status activitypub.Object
		if code != 200 || json.Unmarshal(body, &status) != nil || status.String("uri") != target || status["replies_count"] != float64(len(want)) {
			t.Errorf("status for %s: %d %s, want %d replies", target, code, body, len(want))
		}
	}
	create := func(c model.Comment) model.Comment {
		t.Helper()
		c.ArticleID, c.Version, c.Content = &s.post.ID, 1, "Public discussion"
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		return c
	}
	checkReplies(s.post.ID, root)
	guest := create(model.Comment{Nickname: "Guest"})
	answer := submitMentionComment(t, s, s.pages, &guest.ID, "Reply to a guest")
	followUp := submitMentionComment(t, s, s.pages, &answer.ID, "Reply to a public Note")
	answerURI, followUpURI := publishedCommentID(&answer, &s.post), publishedCommentID(&followUp, &s.post)
	if derefOrEmpty(answer.ReplyTo) != guest.ID || read(answerURI).String("inReplyTo") != root || read(followUpURI).String("inReplyTo") != answerURI {
		t.Fatal("local and published reply targets were not preserved")
	}
	checkReplies(s.post.ID, root, answerURI)
	checkReplies(answer.ID, answerURI, followUpURI)
	if ctx := read(root + "/context"); ctx["totalItems"] != float64(3) || !slices.Equal(activitypub.IDs(ctx.Embedded("first")["items"]), []string{root, followUpURI, answerURI}) {
		t.Fatalf("unexpected context: %v", ctx)
	}
	if err := s.db.Model(&guest).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	checkReplies(s.post.ID, root)

	// A remote Note retains its original target even when the parent loses
	// its actor. Only a locally published Note can fall back to the article.
	if err := s.db.Model(&s.reader).Updates(map[string]any{"role": model.RoleUser, "reader_identity": true}).Error; err != nil {
		t.Fatal(err)
	}
	parent := create(model.Comment{AccountID: &s.reader.ID, ReaderReply: true})
	parentURI := publishedCommentID(&parent, &s.post)
	local := create(model.Comment{AccountID: &s.author.ID, ReplyTo: &parent.ID})
	localURI := publishedCommentID(&local, &s.post)
	remoteID := "https://social.example/notes/answer"
	remote := create(model.Comment{Source: "activitypub", RemoteID: &remoteID, RemoteAuthorURL: "https://social.example/users/writer", ReplyTo: &parent.ID})
	toRemote := create(model.Comment{AccountID: &s.author.ID, ReplyTo: &remote.ID})
	if read(localURI).String("inReplyTo") != parentURI || read(publishedCommentID(&toRemote, &s.post)).String("inReplyTo") != remoteID {
		t.Fatal("published parent lost its reply")
	}
	checkReplies(s.post.ID, root, parentURI)
	if err := s.db.Model(&s.reader).Update("disabled_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	if read(localURI).String("inReplyTo") != root {
		t.Fatal("reply to a disabled account did not fall back to the article")
	}
	checkReplies(s.post.ID, root, localURI)
	if ctx := read(root + "/context"); ctx["totalItems"] != float64(4) || !slices.Contains(activitypub.IDs(ctx.Embedded("first")["items"]), remoteID) {
		t.Fatalf("lost remote descendant: %v", ctx)
	}
}

func TestPostgresArticleRepliesRequireVisibleAncestors(t *testing.T) {
	s, read := collectionSite(t)
	other := createWebmentionArticle(t, s.db, "other-discussion", model.VisibilityPublic, false)
	for _, ancestor := range []model.Comment{{ArticleID: &other.ID}, {ArticleID: &s.post.ID, Private: true}, {ArticleID: &s.post.ID, PrivateTo: "https://social.example/users/reader"}} {
		parent := model.Comment{ArticleID: &s.post.ID, ReplyTo: &ancestor.ID, LocalOnly: true}
		reply := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, ReplyTo: &parent.ID}
		for _, row := range []*model.Comment{&ancestor, &parent, &reply} {
			if err := s.db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	root := articleObjectIDOf(&s.post)
	if got := read(root + "/replies"); got["totalItems"] != float64(0) || len(activitypub.IDs(got["orderedItems"])) != 0 {
		t.Fatalf("inaccessible replies exposed: %v", got)
	}
	if ctx := read(root + "/context"); ctx["totalItems"] != float64(1) || !slices.Equal(activitypub.IDs(ctx.Embedded("first")["items"]), []string{root}) {
		t.Fatalf("inaccessible discussion exposed: %v", ctx)
	}
}

func TestPostgresArticleRepliesPagePastLocalOnlyParent(t *testing.T) {
	s, read := collectionSite(t)
	root := articleObjectIDOf(&s.post)
	parent := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, LocalOnly: true, Content: "Only here"}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	var want []string
	for range outboxPageSize + 1 {
		reply := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, ReplyTo: &parent.ID, Content: "Reply", CreatedAt: now}
		if err := s.db.Create(&reply).Error; err != nil {
			t.Fatal(err)
		}
		want = append(want, publishedCommentID(&reply, &s.post))
	}
	slices.Sort(want)
	slices.Reverse(want)
	page := read(root + "/replies")
	if page["totalItems"] != float64(len(want)) || !slices.Equal(activitypub.IDs(page["orderedItems"]), want[:outboxPageSize]) || page.String("next") == "" {
		t.Fatalf("wrong first page: %v", page)
	}
	next := read(page.String("next"))
	if next.String("partOf") != root+"/replies" || !slices.Equal(activitypub.IDs(next["orderedItems"]), want[outboxPageSize:]) || next["next"] != nil {
		t.Fatalf("wrong final page: %v", next)
	}
	if err := s.db.Model(&parent).Update("held_while_closed", true).Error; err != nil {
		t.Fatal(err)
	}
	if got := read(page.String("next")); len(activitypub.IDs(got["orderedItems"])) != 0 || read(root + "/replies")["totalItems"] != float64(0) {
		t.Fatalf("moderated branch exposed through a stale cursor: %v", got)
	}
}

func TestPostgresMixedOutbox(t *testing.T) {
	s, read := collectionSite(t)
	root := actorID(s.reader.ID) + "/outbox"
	target := articleObjectIDOf(&s.post)
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 24; i++ {
		c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, CreatedAt: now, Content: "Reply", Version: 1, LocalOnly: i == 21, Private: i == 22, IsSpam: i == 23}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"announce", "save", "mute"} {
		if err := s.db.Create(&model.ArticleAction{ArticleID: s.post.ID, AccountID: s.reader.ID, Kind: kind, ActivityID: root + "/boost", Target: target, CreatedAt: now.Add(time.Second)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	box := read(root)
	if box["totalItems"] != float64(22) || box.String("last") == "" {
		t.Fatalf("public mixed history: %v", box)
	}
	ids := map[string]bool{}
	page := read(box.String("first"))
	for {
		for _, raw := range page["orderedItems"].([]any) {
			item := activitypub.Object(raw.(map[string]any))
			if item.Type() == "Announce" {
				if item.String("object") != target || item.String("id") != root+"/boost" {
					t.Errorf("wrong Announce: %v", item)
				}
			} else if obj := item.Embedded("object"); item.Type() != "Create" || obj.String("inReplyTo") != target || obj.Embedded("likes").String("id") != obj.String("id")+"/likes" {
				t.Errorf("wrong Create: %v", item)
			}
			ids[item.String("id")] = true
		}
		if page.String("next") == "" {
			break
		}
		page = read(page.String("next"))
	}
	if len(ids) != 22 || !ids[root+"/boost"] {
		t.Fatalf("lost or repeated entries: %d", len(ids))
	}
	last := read(box.String("last"))
	if last.String("prev") == "" || last.String("next") != "" {
		t.Fatalf("last links %v %v", last["prev"], last["next"])
	}
	if err := s.db.Model(&s.post).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	if read(root)["totalItems"] != float64(0) {
		t.Error("private thread remained public")
	}
}

func TestPostgresActorCollectionDefaults(t *testing.T) {
	s, read := collectionSite(t)
	root := actorID(s.author.ID)
	check := func(public, featuring bool) {
		t.Helper()
		code, body, _ := s.page(t, "GET", interactionSettingsPath, "author-session", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if code != 200 || err != nil {
			t.Fatalf("settings: %d %v", code, err)
		}
		for name, want := range map[string]bool{"manual": false, "public_follows": public, "feature_approval": featuring} {
			input := doc.Find("#followers input[name=" + name + "]")
			if input.Length() != 1 || input.Is("[checked]") != want {
				t.Errorf("expected %s checked=%t", name, want)
			}
		}
		for _, kind := range []string{"followers", "following"} {
			c := read(root + "/" + kind)
			if c["totalItems"] != float64(0) || (c.String("first") != "") != public {
				t.Errorf("empty %s with public=%t: %v", kind, public, c)
			}
		}
		if got := read(root + "/featuredCollections"); got["totalItems"] != float64(0) {
			t.Errorf("unexpected automatic recommendation: %v", got)
		}
	}
	save := func(form url.Values) {
		t.Helper()
		form.Set("action", "approval")
		code, _, location := s.page(t, "POST", libraryPath, "author-session", form)
		if code != 303 || location != interactionSettingsPath+"#followers" {
			t.Fatalf("save: %d %s", code, location)
		}
	}
	if !s.author.PublicFollows || !s.author.AllowFeaturing || s.author.ApproveFollowers {
		t.Error("new authors should share accepted relationships and allow recommendations with automatic follow approval")
	}
	// Upgrade an existing account from the schema before collection settings.
	if err := s.db.Exec("ALTER TABLE accounts DROP COLUMN public_follows, DROP COLUMN allow_featuring").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.AutoMigrate(&model.Account{}); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	save(url.Values{})
	if err := s.db.AutoMigrate(&model.Account{}); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	save(url.Values{"public_follows": {"1"}})
	check(true, false)
	save(url.Values{"feature_approval": {"1"}})
	check(false, true)
}

func TestPostgresRecommendationsRespectReaderDirectory(t *testing.T) {
	s, read := collectionSite(t)
	form := url.Values{"action": {"approval"}, "featured_accounts": {"morgan"}}
	if code, _, _ := s.page(t, "POST", libraryPath, "author-session", form); code != 303 {
		t.Fatalf("select author: %d", code)
	}
	path := actorID(s.author.ID) + "/featuredCollections"
	verified := time.Now()
	for _, tc := range []struct {
		verified *time.Time
		hidden   bool
		want     float64
	}{
		{&verified, false, 1},
		{&verified, true, 0},
		{nil, false, 0},
		{&verified, false, 1},
	} {
		if err := s.db.Model(&s.reader).Updates(map[string]any{
			"allow_featuring": true, "email_verified_at": tc.verified, "directory_hidden": tc.hidden,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if got := read(path)["totalItems"]; got != tc.want {
			t.Errorf("verified=%t hidden=%t: featured collections=%v want %v", tc.verified != nil, tc.hidden, got, tc.want)
		}
	}
}

func TestPostgresActorCollections(t *testing.T) {
	s, read := collectionSite(t)
	root := actorID(s.author.ID)
	for i := 0; i < 23; i++ {
		id := fmt.Sprintf("https://social.example/users/follower%d", i)
		if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: id, Inbox: id + "/inbox", Pending: i == 22}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if got := read(root + "/followers"); got["totalItems"] != float64(22) || got.String("first") != root+"/followers?page=1" {
		t.Fatalf("initial follower list: %v", got)
	}
	settings := func(a *model.Account, form url.Values) {
		req := httptest.NewRequest(http.MethodPost, "/following/library", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if err := changeActorSettings(req, a, "approval", ""); err != nil {
			t.Fatal(err)
		}
		if err := s.db.First(a, "id=?", a.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	targets := []model.FollowedSource{
		{AccountID: s.author.ID, Target: "https://social.example/publisher", Kind: model.FollowKindFediverse, State: model.FollowStateActive},
		{AccountID: s.author.ID, Target: "https://social.example/private-feed", Kind: model.FollowKindFeed, State: model.FollowStateActive},
		{AccountID: s.author.ID, Target: "https://social.example/pending", Kind: model.FollowKindFediverse, State: model.FollowStatePending},
		{AccountID: s.reader.ID, Target: "https://social.example/another", Kind: model.FollowKindFediverse, State: model.FollowStateActive},
	}
	if err := s.db.Create(&targets).Error; err != nil {
		t.Fatal(err)
	}
	following := read(root + "/following")
	if following["totalItems"] != float64(1) || following.String("first") != root+"/following?page=1" {
		t.Fatalf("initial following list: %v", following)
	}
	if ids := activitypub.IDs(read(following.String("first"))["orderedItems"]); len(ids) != 1 || ids[0] != targets[0].Target {
		t.Fatalf("unaccepted or non-account subscription exposed: %v", ids)
	}
	got := read(root + "/followers")
	if got.String("first") == "" {
		t.Fatal("public follower list unavailable")
	}
	first := read(got.String("first"))
	if len(activitypub.IDs(first["orderedItems"])) != 20 || len(activitypub.IDs(read(first.String("next"))["orderedItems"])) != 2 {
		t.Fatal("missing accepted followers")
	}
	settings(&s.author, url.Values{"public_follows": {"1"}, "feature_approval": {"1"}, "featured_tags": {"go,web"}, "featured_accounts": {"morgan"}})
	doc := read(root)
	tags := read(doc.String("featuredTags"))
	if tags["totalItems"] != float64(2) {
		t.Fatalf("wrong featured tags %v", tags)
	}
	collections := doc.String("featuredCollections")
	if read(collections)["totalItems"] != float64(1) {
		t.Fatal("listed author unavailable for recommendation by default")
	}
	app := newAppWithRoutes(nil)
	ref := "/ap/users/" + s.author.ID + "/recommendations/" + s.reader.ID
	checkReference := func(expected int) {
		for _, suffix := range []string{"", "/authorization"} {
			req := httptest.NewRequest("GET", "https://example.test"+ref+suffix, nil)
			req.Header.Set("Accept", activitypub.ContentType)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != expected {
				t.Fatalf("%s response %d want %d", suffix, rec.Code, expected)
			}
			if expected == 200 {
				var obj activitypub.Object
				if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
					t.Fatal(err)
				}
				if suffix == "" && (obj.Type() != "FeaturedItem" || obj.String("featuredObject") != actorID(s.reader.ID) || obj.String("featureAuthorization") != publicBaseURL()+ref+"/authorization") {
					t.Fatalf("item %v", obj)
				}
				if suffix != "" && (obj.Type() != "FeatureAuthorization" || obj.String("interactionTarget") != actorID(s.reader.ID) || obj.String("interactingObject") != root+"/recommendations") {
					t.Fatalf("approval %v", obj)
				}
			}
		}
	}
	checkReference(200)
	settings(&s.reader, nil)
	checkReference(404)
	if err := s.db.Model(&s.post).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	if got := read(doc.String("featuredTags")); got["totalItems"] != float64(0) {
		t.Fatalf("private tags leaked: %v", got)
	}
	if read(collections)["totalItems"] != float64(0) {
		t.Fatal("revoked account still visible")
	}
	settings(&s.reader, url.Values{"feature_approval": {"1"}})
	checkReference(200)
	settings(&s.author, nil)
	for kind, count := range map[string]float64{"followers": 22, "following": 1} {
		for _, suffix := range []string{"", "?page=1", "?page=2"} {
			code, body, _ := s.get(t, "/ap/users/"+s.author.ID+"/"+kind+suffix, activitypub.ContentType)
			var c activitypub.Object
			if code != 200 || json.Unmarshal(body, &c) != nil || c["totalItems"] != count || c["first"] != nil || c["orderedItems"] != nil || strings.Contains(string(body), "social.example") {
				t.Errorf("expected counts only for %s%s: %d %s", kind, suffix, code, body)
			}
		}
	}
}

func TestPostgresStatusMetadata(t *testing.T) {
	s := newFediverseTestSite(t)
	app := newAppWithRoutes(nil)
	for i := 0; i < 32; i++ {
		a := model.Account{Email: fmt.Sprintf("reader%d@example.test", i), Nickname: fmt.Sprintf("name%d", i), DirectoryHidden: i == 0, Role: model.RoleUser}
		if err := s.db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Create(&model.ArticleLike{ArticleID: s.post.ID, AccountID: a.ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	current := s.post.ID
	var links string
	request := func(path string, want int) []byte {
		req := httptest.NewRequest("GET", "https://example.test/api/v1/statuses/"+current+path, nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), "@example.test") || strings.Contains(rec.Body.String(), "/inbox") {
			t.Fatalf("metadata %s %d: %.200s", path, rec.Code, rec.Body.String())
		}
		links = strings.Join(rec.Header().Values("Link"), ",")
		return rec.Body.Bytes()
	}
	var data map[string]any
	if json.Unmarshal(request("", 200), &data) != nil || data["favourites_count"] != float64(32) || data["quotes_count"] != float64(0) || data["reblogs_count"] != float64(0) || data["replies_count"] != float64(0) {
		t.Fatalf("totals %v", data)
	}
	for i, n := range []int{20, 11, 0} {
		var rows []map[string]any
		if json.Unmarshal(request(fmt.Sprintf("/favourited_by?page=%d", i+1), 200), &rows) != nil || len(rows) != n || strings.Contains(links, `rel="next"`) != (i == 0) || strings.Contains(links, `rel="prev"`) != (i > 0) {
			t.Fatalf("page %d: %v", i+1, rows)
		}
	}
	current = strings.ToUpper(s.post.ID)
	if json.Unmarshal(request("", 200), &data) != nil || data["id"] != s.post.ID || data["uri"] != articleObjectIDOf(&s.post) {
		t.Fatalf("noncanonical status %v", data)
	}
	current = s.post.ID
	actor := "https://social.example/reader"
	quoted := actor + "/quote"
	c := model.Comment{AccountID: &s.author.ID, ArticleID: &s.post.ID, Version: 1, Content: "answer"}
	for _, row := range []any{&c, &model.QuoteGrant{AccountID: s.author.ID, Actor: actor, Target: articleObjectIDOf(&s.post), Quote: quoted, QuoteKey: remoteObjectKey(actor, quoted), State: "approved", Public: true}} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if json.Unmarshal(request("", 200), &data) != nil || data["replies_count"] != float64(1) || data["quotes_count"] != float64(1) {
		t.Fatalf("public replies and quotes %v", data)
	}
	var quotes []interactionMember
	if json.Unmarshal(request("/quotes?limit=80", 200), &quotes) != nil || len(quotes) != 1 || quotes[0].URL != quoted {
		t.Fatalf("quotes %v", quotes)
	}
	current = c.ID
	for _, kind := range []string{"like", "announce", "announce"} {
		if err := s.db.Create(&model.CommentReaction{CommentID: c.ID, Kind: kind, RemoteActorID: actor, AuthorName: "Reader"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if json.Unmarshal(request("", 200), &data) != nil || data["uri"] != publishedCommentID(&c, &s.post) || data["reblogs_count"] != float64(1) || data["favourites_count"] != float64(1) {
		t.Fatalf("comment reactions %v", data)
	}
	for _, list := range []string{"/favourited_by", "/reblogged_by"} {
		var members []interactionMember
		if json.Unmarshal(request(list, 200), &members) != nil || len(members) != 1 || members[0].URL != actor {
			t.Fatalf("comment %s %v", list, members)
		}
	}
	if err := s.db.Model(&c).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	request("/reblogged_by", 404)
	current = s.post.ID
	request("/quotes?page=-1", 400)
	request("/quotes?limit=81", 400)
	request("/quotes?page=1&page=2", 400)
	request("/reblogged_by?limit=0", 400)
	if err := s.db.Model(&s.post).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	request("", 404)
	request("/favourited_by", 404)
}

func TestPostgresConversationPages(t *testing.T) {
	s, read := collectionSite(t)
	root := articleObjectIDOf(&s.post)
	upper := strings.Replace(root, s.post.ID, strings.ToUpper(s.post.ID), 1)
	code, body, _ := s.get(t, strings.TrimPrefix(upper, publicBaseURL())+"/likes", activitypub.ContentType)
	var canonical activitypub.Object
	if code != 200 || json.Unmarshal(body, &canonical) != nil || canonical.String("id") != root+"/likes" || canonical["totalItems"] != float64(0) {
		t.Fatalf("noncanonical collection: %d %s", code, body)
	}
	now := time.Now().UTC().Truncate(time.Second)
	var parent model.Comment
	for i := 0; i < 23; i++ {
		c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, CreatedAt: now, Version: 1, Content: "public", HeldWhileClosed: i == 22, LocalOnly: i == 21}
		if i > 0 {
			c.ReplyTo = &parent.ID
		}
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			parent = c
		}
	}
	ctx := read(root + "/context")
	first := ctx.Embedded("first")
	ids := activitypub.IDs(first["items"])
	if len(ids) != 21 || ids[0] != root || ctx["totalItems"] != float64(22) || first.String("next") == "" {
		t.Fatalf("bad conversation start %v", ctx)
	}
	next := read(first.String("next"))
	rest := activitypub.IDs(next["items"])
	if next.Type() != "CollectionPage" || next.String("partOf") != root+"/context" || len(rest) != 1 || next["next"] != nil || slices.Contains(ids, rest[0]) {
		t.Fatalf("bad next page %v", next)
	}
	if err := s.db.Model(&parent).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if got := read(first.String("next")); len(activitypub.IDs(got["items"])) != 0 || read(root + "/context")["totalItems"] != float64(1) {
		t.Fatalf("stale cursor exposed a moderated reply %v", got)
	}
}

func TestPostgresCommentCollectionRetry(t *testing.T) {
	s, _ := collectionSite(t)
	c := model.Comment{ArticleID: &s.post.ID, AccountID: &s.reader.ID, Content: "Public reply", Version: 1}
	f := model.FediverseFollower{AccountID: s.reader.ID, ActorID: "https://social.example/reader", Inbox: "https://social.example/inbox"}
	for _, row := range []any{&c, &f} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	stored, a, err := federatedComment(c.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := commentActivityOf(stored, a, "Create")
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := pending.prepare()
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.storeIn(s.db); err != nil {
		t.Fatal(err)
	}
	var d model.FediverseDelivery
	if err := s.db.Take(&d, "inbox=? AND object_id=?", f.Inbox, publishedCommentID(stored, a)).Error; err != nil {
		t.Fatal(err)
	}
	var original activitypub.Object
	if err := json.Unmarshal([]byte(d.Payload), &original); err != nil {
		t.Fatal(err)
	}
	if original.Embedded("object").Embedded("likes")["totalItems"] != float64(0) {
		t.Fatal("initial count")
	}
	if err := s.db.Create(&model.CommentReaction{AccountID: &s.author.ID, CommentID: c.ID}).Error; err != nil {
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
	if !rules.allowQueuedDelivery(&d) {
		t.Fatal("queued public comment was not deliverable")
	}
	var retry activitypub.Object
	if err := json.Unmarshal([]byte(d.Payload), &retry); err != nil {
		t.Fatal(err)
	}
	if retry.Embedded("object").Embedded("likes")["totalItems"] != float64(1) {
		t.Fatal("retry ignored current likes")
	}
	original.Embedded("object").Embedded("likes")["totalItems"] = float64(1)
	if !reflect.DeepEqual(original, retry) {
		t.Fatal("retry changed content or audience")
	}
	if err := s.db.Model(&c).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if rules.allowQueuedDelivery(&d) {
		t.Fatal("retried after moderation")
	}
}

func TestPostgresRemoteAnnounceHistory(t *testing.T) {
	s, read := collectionSite(t)
	root := actorID(s.reader.ID) + "/outbox"
	p := model.RemotePost{ObjectID: "https://remote.example/post", AuthorID: "https://remote.example/author", Kind: model.FollowKindFediverse, PublishedAt: time.Now()}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{model.ReactionAnnounce, model.ReactionLike} {
		if err := s.db.Create(&model.RemoteReaction{Kind: kind, AccountID: s.reader.ID, PostID: p.ID, ActivityID: root + "/" + kind}).Error; err != nil {
			t.Fatal(err)
		}
	}
	box := read(root)
	first := box.String("first")
	items := read(first)["orderedItems"].([]any)
	if box["totalItems"] != float64(1) || len(items) != 1 {
		t.Fatalf("public history: %v", items)
	}
	a := activitypub.Object(items[0].(map[string]any))
	if a.Type() != "Announce" || a.String("id") != root+"/announce" || a.String("object") != p.ObjectID || !a.IsPublic() {
		t.Fatalf("invalid boost %v", a)
	}
	for _, visibility := range []string{model.AudienceFollowers, model.AudiencePublic} {
		if err := s.db.Model(&p).Update("visibility", visibility).Error; err != nil {
			t.Fatal(err)
		}
		if visibility == model.AudiencePublic {
			if err := s.db.Where("post_id=? AND kind='announce'", p.ID).Delete(&model.RemoteReaction{}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if got := read(first)["orderedItems"].([]any); len(got) != 0 || read(root)["totalItems"] != float64(0) {
			t.Fatalf("inaccessible or undone boost %v", got)
		}
	}
}
