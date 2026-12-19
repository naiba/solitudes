//go:build postgres_test

package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mmcdole/gofeed"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/activitypub"
	"gorm.io/gorm"
)

func TestPostgresFeedSourcesOwnTheirEntries(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	for _, name := range []string{"secret-token", "free"} {
		f := &gofeed.Feed{Items: []*gofeed.Item{{Link: "https://blog.example/story", Title: name}, {GUID: "opaque", Title: "unlinked"}, {Link: "#entry", Title: "subscriber headline"}}}
		for range 2 {
			if err := storeFeedItems("https://blog.example/rss?key="+name, f, time.Now(), true); err != nil {
				t.Fatal(err)
			}
		}
	}
	var rows []model.RemotePost
	if err := s.db.Where("kind=?", model.FollowKindFeed).Find(&rows).Error; err != nil || len(rows) != 6 {
		t.Errorf("%d independent posts: %v", len(rows), err)
	}
	checked := 0
	for _, row := range rows {
		if row.URL == "https://blog.example/story" {
			continue
		}
		checked++
		if row.URL != "" {
			t.Errorf("unexpected public URL %s", row.URL)
		}
		cm := model.Comment{Nickname: s.reader.Nickname, AccountID: &s.reader.ID, Account: &s.reader, RemotePostID: &row.ID, Content: "reply"}
		if err := s.db.Omit("Account").Create(&cm).Error; err != nil {
			t.Fatal(err)
		}
		if status, body, _ := s.page(t, "GET", "/replies/"+cm.ID, "", nil); status != 200 || strings.Contains(body, row.Title) || strings.Contains(body, "reply-original") || strings.Contains(body, "secret-token") {
			t.Errorf("invalid public reply for unlinked entry: %d", status)
		}
		obj, err := conversationCommentObject(&cm)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		if obj["inReplyTo"] != nil || strings.Contains(row.AuthorURL+row.ObjectID+string(body), "secret-token") {
			t.Errorf("non-public link %s %s %s", row.AuthorURL, row.ObjectID, body)
		}
	}
	if checked != 4 {
		t.Errorf("checked %d private entry links", checked)
	}
}

func TestPostgresFeedDiscussionDoesNotGrantReading(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	feed := "https://blog.example/sub?secret"
	src := model.FollowedSource{AccountID: s.reader.ID, Target: feed, Kind: model.FollowKindFeed, State: model.FollowStateActive}
	p := model.RemotePost{ObjectID: "feed:edition", Kind: model.FollowKindFeed, Title: "Exclusive story", Content: "paid content", PublishedAt: time.Now()}
	for _, row := range []any{&src, &p} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := addPostOrigin(p.ID, feed, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	parent := model.Comment{AccountID: &s.reader.ID, RemotePostID: &p.ID, Content: "public discussion"}
	if err := s.db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	path := "/following/posts/" + p.ID
	if code, _, _ := s.page(t, "POST", path+"/reply", "author-session", map[string][]string{"reply_to": {parent.ID}, "content": {"public answer"}}); code != 303 {
		t.Fatalf("answer %d", code)
	}
	var answer model.Comment
	if err := s.db.Take(&answer, "reply_to=? AND account_id=?", parent.ID, s.author.ID).Error; err != nil {
		t.Fatal(err)
	}
	if status, body, _ := s.page(t, "GET", path, "author-session", nil); status != 404 || strings.Contains(body, p.Content) {
		t.Errorf("unsubscribed detail %d", status)
	}
	if status, body, _ := s.page(t, "GET", path, "reader-session", nil); status != 200 || !strings.Contains(body, p.Content) {
		t.Errorf("subscriber detail %d", status)
	}
	// A transient feed outage does not end the subscription.
	if err := s.db.Model(&src).Update("state", model.FollowStateFailing).Error; err != nil {
		t.Fatal(err)
	}
	if status, body, _ := s.page(t, "GET", path, "reader-session", nil); status != 200 || !strings.Contains(body, p.Content) {
		t.Errorf("subscriber during outage %d", status)
	}
}

func TestPostgresConcurrentFeedAdoption(t *testing.T) {
	s, r := newGroupMessageSite(t)
	other := otherTestConnection(t, s.db)
	bob := r.actor("bob")
	link := bob + "/post"
	entry := model.RemotePost{Kind: model.FollowKindFeed, ObjectID: "feed:story", URL: link, PublishedAt: time.Now()}
	if err := s.db.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(entry.ID, r.server.URL+"/@bob.rss", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	makePost := func(key string) *model.RemotePost {
		return &model.RemotePost{ObjectID: bob + key, AuthorID: bob, URL: link, Kind: model.FollowKindFediverse, Content: key, PublishedAt: time.Now()}
	}
	// Commit the competing transaction after the first has selected its candidate.
	competed := false
	if err := s.db.Callback().Update().Before("gorm:update").Register("adopt_competing_object", func(tx *gorm.DB) {
		if competed || tx.Statement.Table != "remote_posts" {
			return
		}
		competed = true
		if err := other.Transaction(func(db *gorm.DB) error {
			if err := db.Exec("SET LOCAL lock_timeout='2s'").Error; err != nil {
				return err
			}
			_, err := storeRemotePost(db, makePost("/second"), "")
			return err
		}); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := saveRemotePost(makePost("/first")); err != nil || !competed {
		t.Fatalf("competing transaction %v %v", competed, err)
	}
	for _, key := range []string{"/first", "/second"} {
		var p model.RemotePost
		if err := s.db.Take(&p, "object_id=?", bob+key).Error; err != nil || p.Content != key {
			t.Errorf("lost %s %v", key, err)
		}
	}
}

func TestPostgresWebmentionPublicSourceHistory(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		s := newFediverseTestSite(t)
		before := s.post
		before.TemplateID = solitudes.PageTemplateID
		old := "https://example.test/" + before.Slug
		target := "https://other.example/story"
		if err := s.db.Create(&model.SentWebmention{ArticleID: before.ID, Target: target}).Error; err != nil {
			t.Fatal(err)
		}
		solitudes.System.Config().Federation.WebmentionDisabled = disabled
		after := before
		after.Slug = "secret"
		after.Visibility = model.VisibilityMembers
		work, err := articleChangeWork(before, &after, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.Transaction(work.storeIn); err != nil {
			t.Fatal(err)
		}
		var rows []model.OutgoingWebmention
		if err := s.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Source != old || rows[0].Target != target || rows[0].Status != model.OutgoingWebmentionPending {
			t.Errorf("disabled=%v withdrawal %+v %v", disabled, rows, err)
		}
	}
}

func TestPostgresWebmentionArticleIdentityAndMediaType(t *testing.T) {
	db := newWebmentionTestSite(t)
	a := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "Text/Plain; charset=utf-8")
		w.Write([]byte("https://example.test/story"))
	}))
	defer server.Close()
	row := queueWebmention(t, db, a, server.URL)
	if err := verifyWebmention(server.Client(), &row); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&row, "id=?", row.ID).Error; err != nil || row.Status != model.WebmentionVerified {
		t.Errorf("mixed case MIME %v %s", err, row.Status)
	}
	source := "https://elsewhere.example/reply"
	old := queueWebmention(t, db, a, source)
	if err := db.Model(&old).Update("is_spam", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&a).UpdateColumn("slug", "moved").Error; err != nil {
		t.Fatal(err)
	}
	b := createWebmentionArticle(t, db, "story", model.VisibilityPublic, false)
	app := newTestRouter()
	app.Post("/webmention", receiveWebmention)
	if status, body := postWebmention(t, app, source, old.Target); status != 202 {
		t.Fatal(status, body)
	}
	var newRow model.Webmention
	if err := db.Take(&newRow, "source=? AND article_id=?", source, b.ID).Error; err != nil || newRow.ArticleID != b.ID || newRow.IsSpam || newRow.ID == old.ID {
		t.Errorf("reused slug %+v %v", newRow, err)
	}
	if err := db.Take(&old, "id=? AND article_id=?", old.ID, a.ID).Error; err != nil || !old.IsSpam {
		t.Errorf("original moderation lost: %v", err)
	}
	if code, _ := postWebmention(t, app, source, "https://example.test/moved"); code != 202 {
		t.Fatal(code)
	}
	var restored model.Webmention
	if err := db.Take(&restored, "article_id=? AND source=?", a.ID, source).Error; err != nil || restored.ID != old.ID || !restored.IsSpam || !restored.NeedsCheck {
		t.Errorf("original decision lost: %+v %v", restored, err)
	}
}

func TestImageRootBlock(t *testing.T) {
	if imageBlockAddress("https://image.example/?token") != imageBlockAddress("https://image.example") {
		t.Fatal("root alias evaded block")
	}
}
func TestPostgresFeedIsolationAndAtomicOrigin(t *testing.T) {
	s, r := newGroupMessageSite(t)
	followBob(t, s, r)
	feed := r.server.URL + "/@bob.rss"
	link := r.actor("bob") + "/post"
	now := time.Now()
	p := model.RemotePost{Kind: model.FollowKindFediverse, ObjectID: link, AuthorID: r.actor("bob"), URL: link, PublishedAt: now, DeletedAt: &now}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	f := &gofeed.Feed{Items: []*gofeed.Item{{Title: "new", Link: link}, {Title: "other", GUID: "other"}}}
	if err := storeFeedItems(feed, f, now, true); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := s.db.Model(&model.RemotePost{}).Where("kind='feed'").Count(&n).Error; err != nil || n != 2 {
		t.Errorf("live entries %d %v", n, err)
	}
	if err := s.db.Create(&model.FollowedSource{AccountID: s.author.ID, Target: feed, Kind: model.FollowKindFediverse, State: model.FollowStatePending}).Error; err != nil {
		t.Fatal(err)
	}
	if rows, total, err := loadTimeline(s.db, s.author.ID, "", 1); err != nil || len(rows) != 0 || total != 0 {
		t.Errorf("wrong subscription %d %v", total, err)
	}
	if err := s.db.Exec("ALTER TABLE remote_post_origins ADD CONSTRAINT reject_origin CHECK(source NOT LIKE '%reject%')").Error; err != nil {
		t.Fatal(err)
	}
	requireRejectedWrite(t, storeFeedItems(feed+"reject", f, now, true), "reject_origin")
	if err := s.db.Model(&model.RemotePost{}).Where("kind='feed'").Count(&n).Error; err != nil || n != 2 {
		t.Fatalf("partial import %d %v", n, err)
	}
	if err := s.db.Exec("ALTER TABLE remote_post_origins DROP CONSTRAINT reject_origin").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := storeFeedItems(feed+"reject", f, now, true); err != nil {
			t.Fatal(err)
		}
		checkFeedTitles(t, s.db, feed+"reject", []string{"new", "other"})
		if err := s.db.Model(&model.RemotePost{}).Where("kind='feed'").Count(&n).Error; err != nil || n != 4 {
			t.Fatalf("posts after recovery %d %v", n, err)
		}
	}
}
func TestPostgresPollUsesRedirectedFeedBase(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/feed" {
			http.Redirect(w, r, "/journal/feed?key=secret", 302)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Write([]byte(`<rss version="2.0"><channel><title>Site</title><item><title>Post</title><link>story</link></item></channel></rss>`))
	}))
	defer server.Close()
	src := model.FeedSource{URL: server.URL + "/feed", NextFetchAt: time.Now()}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	pollFeed(&src)
	var p model.RemotePost
	if err := s.db.Take(&p, "kind='feed'").Error; err != nil || p.URL != server.URL+"/journal/story" {
		t.Errorf("%s %v", p.URL, err)
	}
}
func TestPostgresPausedWebmentionSystemMove(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	solitudes.System.Config().Federation.WebmentionDisabled = true
	defer func() { solitudes.System.Config().Federation.WebmentionDisabled = false }()
	if err := s.db.AutoMigrate(&model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	a := model.Article{Title: "Following", Slug: "following", Content: "[site](https://example.org/story)", TemplateID: solitudes.ArticleTemplateID, Version: 1, Visibility: model.VisibilityPublic, AuthorID: &s.author.ID}
	if err := s.db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.SentWebmention{ArticleID: a.ID, Target: "https://example.org/story"}).Error; err != nil {
		t.Fatal(err)
	}
	moveArticlesOffSystemPaths()
	var rows []model.OutgoingWebmention
	if err := s.db.Where("article_id=?", a.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Source != publicBaseURL()+"/following" {
		t.Errorf("withdrawal %+v %v", rows, err)
	}
}
func TestPostgresSubscriptionLinkVariants(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	f := &gofeed.Feed{Link: "https://BLOG.example:443/rss?token=secret", Items: []*gofeed.Item{{Title: "entry", Link: "https://CDN.example:443/rss?token=final#entry"}}}
	if err := storeFeedFrom("https://blog.example/rss?token=secret", "https://cdn.example/rss?token=final", f, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	var row model.RemotePost
	if err := s.db.Take(&row, "title=?", "entry").Error; err != nil || row.URL != "" || row.AuthorURL != "" {
		t.Errorf("unsafe entry %s %s %v", row.URL, row.AuthorURL, err)
	}
}
func TestPostgresSignedGetRedirectBoundaries(t *testing.T) {
	newFollowingTestSite(t, "indie")
	key, err := actorKey("")
	if err != nil {
		t.Fatal(err)
	}
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Referer() != "" || r.Header.Get("Signature") != "" {
			t.Error("origin headers sent to another server")
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Write([]byte("<rss version='2.0'><channel><title>news</title></channel></rss>"))
	}))
	defer foreign.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			http.Redirect(w, r, foreign.URL, 302)
		case "/signed":
			http.Redirect(w, r, "/actual?query=2", 302)
		default:
			sig, err := activitypub.ParseSignature(r)
			if err == nil {
				err = activitypub.Verify(r, nil, sig, key.PublicKeyPEM)
			}
			if err != nil || r.Referer() != "" {
				t.Errorf("signed redirect invalid: %v, referer %q", err, r.Referer())
			}
			w.Header().Set("Content-Type", "application/activity+json")
			w.Write([]byte("{\"type\":\"Person\"}"))
		}
	}))
	defer origin.Close()
	if _, status, err := signedFetch(t.Context(), origin.URL+"/signed?token=private"); err != nil || status != 200 {
		t.Error(status, err)
	}
	if doc, _, err := readFollowAddress(t.Context(), origin.URL+"/signed?token=private"); err != nil || doc == nil {
		t.Error(doc, err)
	}
	if _, page, err := readFollowAddress(t.Context(), origin.URL+"/cross?token=private"); err != nil || page == nil || page.feed == nil {
		t.Error(page, err)
	}
	if f, _, _, _, _, err := fetchFeed(t.Context(), origin.URL+"/cross?token=private", "", ""); err != nil || f == nil {
		t.Error(err)
	}
}

// A retired source stays offline. A member's own public answer is independent.
func TestPostgresDeletedFeedReplyVisibility(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	now := time.Now()
	p := model.RemotePost{Kind: "feed", ObjectID: "feed:removed", Title: "Retired headline", Content: "Offline subscriber text", PublishedAt: now, DeletedAt: &now}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	cm := model.Comment{AccountID: &s.reader.ID, RemotePostID: &p.ID, Content: "Independent public answer", Nickname: s.reader.Nickname}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/replies/" + cm.ID: cm.Content, "/@morgan": "/replies/" + cm.ID} {
		if code, body, _ := s.page(t, "GET", path, "", nil); code != 200 || !strings.Contains(body, want) || strings.Contains(body, p.Content) || strings.Contains(body, p.Title) || strings.Contains(body, p.ObjectID) {
			t.Errorf("%s status %d, visible=%t", path, code, strings.Contains(body, want))
		}
	}
}

func queueFeedReply(t *testing.T, db *gorm.DB, cm model.Comment, parent string) model.FediverseDelivery {
	t.Helper()
	object := commentObjectID(cm.ID)
	queued, err := prepareDelivery(*cm.AccountID, []string{"https://remote.example/inbox"}, map[string]any{
		"type": "Create", "to": []string{activitypub.PublicAudience},
		"object": map[string]any{"type": "Note", "id": object, "inReplyTo": parent},
	})
	if err != nil || queued == nil {
		t.Fatal(err)
	}
	if err := db.Transaction(queued.storeIn); err != nil {
		t.Fatal(err)
	}
	var row model.FediverseDelivery
	if err := db.Take(&row, "object_id=?", object).Error; err != nil || row.ParentObjectID != parent || !strings.Contains(row.Payload, "inReplyTo") {
		t.Fatal(row, err)
	}
	return row
}

func TestPostgresFirstSubscriptionRedirect(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/feed" {
			http.Redirect(w, r, "/journal/feed?key=cdn-token", 302)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, "<rss version=\"2.0\"><channel><title>News</title><link>http://%[1]s/</link><item><title>relative</title><link>story</link></item><item><title>original</title><link>http://%[1]s/feed?key=source-token#first</link></item><item><title>final</title><link>http://%[1]s/journal/feed?key=cdn-token#last</link></item></channel></rss>", r.Host)
	}))
	defer server.Close()
	original := server.URL + "/feed?key=source-token"
	final := server.URL + "/journal/feed?key=cdn-token"
	old := model.RemotePost{Kind: "feed", ObjectID: "feed:prior", Title: "historical", URL: original + "#old", PublishedAt: time.Now()}
	if err := s.db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(old.ID, final, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	priorReply := model.Comment{AccountID: &s.reader.ID, RemotePostID: &old.ID, Content: "keep this reply"}
	if err := s.db.Create(&priorReply).Error; err != nil {
		t.Fatal(err)
	}
	queued := queueFeedReply(t, s.db, priorReply, old.URL)
	if err := s.db.Create(&model.OutgoingWebmention{CommentID: &priorReply.ID, Source: "https://example.test/replies/" + priorReply.ID, Target: old.URL}).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, loc := s.page(t, "POST", "/following/sources", "reader-session", url.Values{"target": {original}}); status != 303 || !strings.Contains(loc, "notice=followed") {
		t.Fatalf("follow %d %s", status, loc)
	}
	var source model.FollowedSource
	var feed model.FeedSource
	var n int64
	if err := s.db.Model(&model.OutgoingWebmention{}).Where("comment_id=?", priorReply.ID).Count(&n).Error; err != nil || n != 0 {
		t.Errorf("unsafe queued webmention %d %v", n, err)
	}
	if err := s.db.Take(&queued, "id=?", queued.ID).Error; err != nil || queued.ParentObjectID != "" || strings.Contains(queued.Payload, "inReplyTo") {
		t.Errorf("queued Note %s %v", queued.Payload, err)
	}
	if err := s.db.Take(&source).Error; err != nil || source.Target != original {
		t.Errorf("source %s: %v", source.Target, err)
	}
	if err := s.db.Take(&feed).Error; err != nil || feed.URL != original {
		t.Errorf("poll %s: %v", feed.URL, err)
	}
	var rows []model.RemotePost
	if err := s.db.Where("kind='feed'").Find(&rows).Error; err != nil || len(rows) != 4 {
		t.Fatalf("%d: %v", len(rows), err)
	}
	for _, p := range rows {
		if p.Title == "relative" {
			if p.URL != server.URL+"/journal/story" {
				t.Errorf("relative: %s", p.URL)
			}
			continue
		}
		if p.URL != "" {
			t.Errorf("%s exposes %s", p.Title, p.URL)
		}
		cm := model.Comment{Nickname: s.reader.Nickname, AccountID: &s.reader.ID, Account: &s.reader, RemotePostID: &p.ID, Content: "reply"}
		if err := s.db.Omit("Account").Create(&cm).Error; err != nil {
			t.Fatal(err)
		}
		if status, body, _ := s.page(t, "GET", "/replies/"+cm.ID, "", nil); status != 200 || strings.Contains(body, "-token") {
			t.Errorf("%s public reply %d or leaked credential", p.Title, status)
		}
		obj, err := conversationCommentObject(&cm)
		if err != nil || obj["inReplyTo"] != nil {
			t.Errorf("%s inReplyTo %v: %v", p.Title, obj["inReplyTo"], err)
		}
	}
}
func TestPostgresFeedEntryIdentityKinds(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	address := "https://blog.example/entries"
	f := &gofeed.Feed{Items: []*gofeed.Item{{GUID: "entry", Title: "one"}, {Link: "#entry", Title: "two"}, {GUID: "#entry", Title: "three"}}}
	for range 2 {
		if err := storeFeedItems(address, f, time.Now(), true); err != nil {
			t.Fatal(err)
		}
	}
	var titles []string
	if err := s.db.Table("remote_posts p").Joins("JOIN remote_post_origins o ON o.post_id=p.id").Where("o.source=?", address).Order("title").Pluck("title", &titles).Error; err != nil || strings.Join(titles, ",") != "one,three,two" {
		t.Errorf("%v %v", titles, err)
	}
}
func TestPostgresPrivateUnfollowLog(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	src := model.FollowedSource{AccountID: s.reader.ID, Target: "https://blog.example/?secret-token", Kind: model.FollowKindFeed, State: model.FollowStateActive}
	if err := s.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	attempts := failWrites(t, s.db, "followed_sources")
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	status, _, _ := s.page(t, "POST", "/following/sources/"+src.ID+"/remove", "reader-session", url.Values{})
	if status != 303 || attempts() != 1 || strings.Contains(buf.String(), "secret-token") {
		t.Errorf("status %d attempts %d log %s", status, attempts(), buf.String())
	}
}

func TestPostgresPollProtectsHistoricalReplies(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	for _, status := range []int{200, 304, 503, 422, 0} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/feed" {
				http.Redirect(w, r, "/new?key=private-token", 302)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			if status == 503 {
				w.WriteHeader(status)
				return
			}
			if status == 422 {
				fmt.Fprint(w, "broken feed")
				return
			}
			if status == 304 && (r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "") {
				w.WriteHeader(304)
				return
			}
			w.Header().Set("ETag", "fresh")
			fmt.Fprint(w, `<rss version="2.0"><channel><title>journal</title><item><title>Fresh</title><link>article</link><description><![CDATA[<a href="/new?key=private-token">label</a><img src="/new?key=private-token"><a href="/keep">keep</a>]]></description></item></channel></rss>`)
		}))
		defer server.Close()
		source := model.FeedSource{URL: server.URL + "/feed", ETag: "prior"}
		final := server.URL + "/new?key=private-token"
		p := model.RemotePost{Kind: "feed", FeedDigest: model.FeedDigest(source.URL), ObjectID: feedEntryID(source.URL, "prior"), URL: final + "#entry", AuthorURL: final, Content: fmt.Sprintf("<a href='%s'>label</a><img src='%s'><a href='https://example.org/keep'>keep</a>", final, final), Attachments: fmt.Sprintf(`[{"url":%q},{"url":"https://example.org/keep"}]`, final), Title: "previous", PublishedAt: time.Now()}
		for _, row := range []any{&source, &p} {
			if err := s.db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := addPostOrigin(p.ID, source.URL, "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		cm := model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "retain reply"}
		if err := s.db.Create(&cm).Error; err != nil {
			t.Fatal(err)
		}
		d := queueFeedReply(t, s.db, cm, p.URL)
		notice := model.OutgoingWebmention{CommentID: &cm.ID, Source: publicBaseURL() + "/replies/" + cm.ID, Target: p.URL, Status: model.OutgoingWebmentionPending}
		if err := s.db.Create(&notice).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Take(&notice).Error; err != nil {
			t.Fatal(err)
		}
		blocks, err := loadFediverseBlockList()
		if err != nil {
			t.Fatal(err)
		}
		refusals, err := blocks.deliveryRefusals()
		if err != nil || !refusals.allowQueuedDelivery(&d) {
			t.Fatalf("initial queued delivery %v", err)
		}
		if status == 0 {
			sub := model.FollowedSource{Kind: "feed", Target: source.URL, AccountID: s.reader.ID, State: "active"}
			if err := s.db.Create(&sub).Error; err != nil {
				t.Fatal(err)
			}
			if err := unfollowSource(&sub, nil); err != nil {
				t.Fatal(err)
			}
			if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
				t.Fatal(err)
			}
			var n int64
			if err := s.db.Model(&model.RemotePostOrigin{}).Where("post_id=?", p.ID).Count(&n).Error; err != nil || n != 0 {
				t.Fatal(n, err)
			}
			if _, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: "feed", Target: source.URL, feedFinal: final, feedETag: "fresh", feed: &gofeed.Feed{}}); err != nil {
				t.Fatal(err)
			}
			source = model.FeedSource{URL: source.URL}
		} else {
			pollFeed(&source)
		}
		failed := status >= 400
		if err := s.db.Take(&source, "url=?", source.URL).Error; err != nil || (source.LastFetchedAt == nil) != failed || failed && (source.Failures != 1 || source.ProtectedDestination != "") {
			t.Fatalf("poll %d: %v %s", status, err, source.LastError)
		}
		var stored []model.RemotePost
		if err := s.db.Where("id=? OR url=?", p.ID, server.URL+"/article").Find(&stored).Error; err != nil || len(stored) != map[bool]int{true: 1, false: 2}[failed || status == 0] || source.ETag != map[bool]string{true: "prior", false: "fresh"}[failed] {
			t.Errorf("poll %d: got %d entries, validator %q %v", status, len(stored), source.ETag, err)
		}
		for _, entry := range stored {
			if strings.Contains(entry.Content+entry.Attachments, "private-token") || !strings.Contains(entry.Content, "label") || !strings.Contains(entry.Content, "/keep") || entry.ID == p.ID && !strings.Contains(entry.Attachments, "/keep") {
				t.Errorf("%d entry %q %s", status, entry.Content, entry.Attachments)
			}
		}
		if refusals.allowQueuedDelivery(&d) {
			t.Errorf("%d stale queued delivery permitted", status)
		}
		if err := s.db.Take(&d, "id=?", d.ID).Error; err != nil || d.ParentObjectID != "" || strings.Contains(d.Payload, "private-token") || !refusals.allowQueuedDelivery(&d) {
			t.Errorf("%d cleaned payload %s %v", status, d.Payload, err)
		}
		var count int64
		if err := s.db.Model(&model.OutgoingWebmention{}).Where("id=?", notice.ID).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("%d notices %d %v", status, count, err)
		}
		calls := 0
		client := &http.Client{Transport: requestTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, fmt.Errorf("retired notification") })}
		if err := sendWhenItsTurn(client, &serverLocks{}, server.URL+"/endpoint", &notice); err == nil || calls != 0 {
			t.Errorf("%d retired notice sent: %d %v", status, calls, err)
		}
		if code, page, _ := s.page(t, "GET", "/replies/"+cm.ID, "", nil); code != 200 || !strings.Contains(page, cm.Content) || strings.Contains(page, "private-token") {
			t.Errorf("%d public reply %d or token exposed", status, code)
		}
	}
}
func TestPostgresFeedDocumentGUIDs(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	source := "https://blog.example/rss"
	final := source + "?key=subscriber"
	prior := model.RemotePost{FeedDigest: model.FeedDigest(source), ObjectID: feedEntryID(source, "link\x00"+final), Kind: "feed", Title: "first", PublishedAt: time.Now()}
	if err := s.db.Create(&prior).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(prior.ID, source, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	fragment := model.RemotePost{Kind: "feed", FeedDigest: model.FeedDigest(source), ObjectID: feedEntryID(source, "fragment\x00#entry"), Title: "fifth", PublishedAt: time.Now()}
	if err := s.db.Create(&fragment).Error; err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(fragment.ID, source, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	reply := model.Comment{RemotePostID: &fragment.ID, Content: "existing reply"}
	if err := s.db.Create(&reply).Error; err != nil {
		t.Fatal(err)
	}
	feed := &gofeed.Feed{Items: []*gofeed.Item{{Link: "#entry", GUID: "sixth", Title: "sixth"}, {Link: "#entry", GUID: "fifth", Title: "fifth"}, {Link: final, GUID: "first", Title: "first"}, {Link: final, GUID: "second", Title: "second"}, {Link: source, GUID: "third", Title: "third"}, {Link: source, GUID: "fourth", Title: "fourth"}}}
	for range 2 {
		if err := storeFeedFrom(source, final, feed, time.Now(), true); err != nil {
			t.Fatal(err)
		}
		var count int64
		if err := s.db.Model(&model.RemotePost{}).Where("kind='feed'").Count(&count).Error; err != nil || count != 6 {
			t.Errorf("entries %d %v", count, err)
		}
	}
	var rows []model.RemotePost
	if err := s.db.Where("kind='feed'").Find(&rows).Error; err != nil || len(rows) != 6 {
		t.Fatal(len(rows), err)
	}
	for _, p := range rows {
		if p.URL != "" || p.ObjectID != feedEntryID(source, "guid\x00"+p.Title) || p.Title == "first" && p.ID != prior.ID || p.Title == "fifth" && p.ID != fragment.ID {
			t.Errorf("wrong identity %s %s", p.Title, p.ID)
		}
	}
	if err := s.db.Take(&reply, "id=? AND remote_post_id=?", reply.ID, fragment.ID).Error; err != nil {
		t.Fatal(err)
	}
}
func TestPostgresSameAddressSubscriptions(t *testing.T) {
	s, r := newGroupMessageSite(t)
	target := r.actor("bob")
	actor := model.FollowedSource{Kind: model.FollowKindFediverse, Target: target, AccountID: s.reader.ID, State: model.FollowStateRefused}
	if err := s.db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	notice, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: model.FollowKindFeed, Target: target})
	if err != nil || notice != "followed" {
		t.Errorf("subscription %s %v", notice, err)
	}
	var feed model.FollowedSource
	if err := s.db.Take(&feed, "kind='feed' AND account_id=?", s.reader.ID).Error; err != nil {
		t.Error(err)
	} else if err := s.db.Delete(&feed).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&actor, "id=?", actor.ID).Error; err != nil || actor.State != model.FollowStateRefused {
		t.Errorf("changed actor %v %s", err, actor.State)
	}
}
func TestPostgresRefusedActorDoesNotKeepFeed(t *testing.T) {
	s, r := newGroupMessageSite(t)
	target := r.actor("bob")
	actor := model.FollowedSource{Kind: model.FollowKindFediverse, Target: target, AccountID: s.reader.ID, State: model.FollowStateRefused}
	feed := model.FeedSource{URL: target, NextFetchAt: time.Now().Add(-time.Hour)}
	p := model.RemotePost{ObjectID: feedEntryID(target, "entry"), Kind: "feed", Title: "old", PublishedAt: time.Now()}
	for _, row := range []any{&actor, &feed, &p} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := addPostOrigin(p.ID, target, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	pollDueFeeds(time.Now())
	if err := s.db.Take(&feed, "url=?", target).Error; err != nil || feed.Failures != 0 || feed.LastFetchedAt != nil || feed.NextFetchAt.After(time.Now()) {
		t.Errorf("feed still polled %v %+v", err, feed)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{&feed, &p} {
		var count int64
		if err := s.db.Model(row).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("retained %T: %d %v", row, count, err)
		}
	}
}

func TestPostgresFeedSurvivesActorBlock(t *testing.T) {
	s, r := newGroupMessageSite(t)
	target := r.actor("bob")
	feed := model.FeedSource{URL: target}
	p := model.RemotePost{Kind: "feed", Title: "entry", ObjectID: feedEntryID(target, "entry"), PublishedAt: time.Now()}
	for _, row := range []any{&feed, &p, &model.FollowedSource{Kind: "feed", AccountID: s.reader.ID, Target: target, State: "active"}, &model.FollowedSource{Kind: "fediverse", AccountID: s.reader.ID, Target: target, State: "active"}, &model.FediverseBlock{Kind: model.FediverseBlockActor, Target: blockActorKey(target)}} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := addPostOrigin(p.ID, target, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := cleanUpAfterBlocks(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.PruneFollowedContent(t.Context(), s.db, time.Now()); err != nil {
		t.Fatal(err)
	}
	var sources []model.FollowedSource
	if err := s.db.Where("target=?", target).Find(&sources).Error; err != nil || len(sources) != 1 || sources[0].Kind != "feed" {
		t.Fatalf("subscriptions after block %v %v", sources, err)
	}
	if rows, n, err := loadTimeline(s.db, s.reader.ID, sources[0].ID, 1); err != nil || n != 1 || len(rows) != 1 || rows[0].Post.ID != p.ID {
		t.Fatalf("feed gone: %v %d", err, n)
	}
}
func TestPostgresRefusedSourceCount(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	target := "https://remote.example/user"
	f := model.FollowedSource{Kind: "fediverse", AccountID: s.reader.ID, Name: "writer", Target: target, State: "active"}
	p := model.RemotePost{Kind: "fediverse", AuthorID: target, ObjectID: target + "/entry", Content: "entry", PublishedAt: time.Now()}
	for _, row := range []any{&f, &p} {
		if err := s.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := addPostOrigin(p.ID, target, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := addPostOrigin(p.ID, target, target, target+"/boost", time.Now()); err != nil {
		t.Fatal(err)
	}
	for i, state := range []string{"active", "refused"} {
		if err := s.db.Model(&f).Update("state", state).Error; err != nil {
			t.Fatal(err)
		}
		_, n, err := loadTimeline(s.db, s.reader.ID, f.ID, 1)
		if err != nil || n != int64(1-i) {
			t.Fatalf("timeline %d %v", n, err)
		}
		var views []adminRemotePostView
		if err := remotePostsPageQuery(s.db, s.db.Table("remote_posts AS p"), 1).Scan(&views).Error; err != nil || len(views) != 1 || views[0].Followers != n {
			t.Errorf("followers %s: %+v %v", state, views, err)
		}
		status, body, _ := s.page(t, "GET", "/admin/fediverse/following", "author-session", nil)
		if status != 200 || !strings.Contains(body, "kind=fediverse") || !strings.Contains(body, fmt.Sprintf(">%d posts<", n)) && !strings.Contains(body, fmt.Sprintf(">%d 条内容<", n)) {
			t.Errorf("admin count mismatch %s: %d", state, status)
		}
		status, body, _ = s.page(t, "GET", "/admin/fediverse/posts?account="+s.reader.ID, "author-session", nil)
		if status != 200 || strings.Contains(body, p.ID) != (n == 1) {
			t.Errorf("admin filter %s: %d", state, status)
		}
		code, page, _ := s.page(t, "GET", "/following/sources", "reader-session", nil)
		if code != 200 || !strings.Contains(page, fmt.Sprintf("· %d posts", n)) && !strings.Contains(page, fmt.Sprintf("· %d 条内容", n)) {
			t.Errorf("%s source count differs from timeline %d: %d", state, n, code)
		}
	}
}

func TestPostgresFeedReplyPreparedBeforeRedirect(t *testing.T) {
	for _, entry := range []string{"submit", "restore", "promote"} {
		t.Run(entry, func(t *testing.T) {
			s, r := newGroupMessageSite(t)
			source := r.server.URL + "/feed"
			final := r.server.URL + "/new?key=private-token"
			post := model.RemotePost{Kind: "feed", Title: "existing", URL: final, ObjectID: feedEntryID(source, "entry"), PublishedAt: time.Now()}
			for _, row := range []any{&post, &model.FollowedSource{Kind: "feed", Target: source, AccountID: s.reader.ID, State: "active"}, &model.FediverseFollower{AccountID: s.reader.ID, ActorID: r.actor("bob"), Inbox: r.actor("bob") + "/inbox"}} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := addPostOrigin(post.ID, source, "", "", time.Now()); err != nil {
				t.Fatal(err)
			}
			cleaned := false
			clean := func(db *gorm.DB) {
				if err := db.Transaction(func(tx *gorm.DB) error { return protectRedirectedFeedLinks(tx, source, final) }); err != nil {
					t.Fatal(err)
				}
				cleaned = true
			}
			wantGeneration := 1
			switch entry {
			case "promote":
				parent := model.Comment{RemotePostID: &post.ID, IsSpam: true, Content: "hidden parent"}
				if err := s.db.Create(&parent).Error; err != nil {
					t.Fatal(err)
				}
				child := model.Comment{RemotePostID: &post.ID, AccountID: &s.reader.ID, ReplyTo: &parent.ID, Content: "nested reply"}
				if err := s.db.Create(&child).Error; err != nil {
					t.Fatal(err)
				}
				changeBeforeLocking(t, s.db, "remote_posts", clean)
				if err := deleteCommentAndWithdraw(parent, nil); err != nil {
					t.Fatal(err)
				}
			case "restore":
				cm := model.Comment{RemotePostID: &post.ID, AccountID: &s.reader.ID, IsSpam: true, Content: "held reply"}
				if err := s.db.Create(&cm).Error; err != nil {
					t.Fatal(err)
				}
				changeBeforeLocking(t, s.db, "remote_posts", clean)
				if changed, err := setCommentSpam(cm, false, "", nil); err != nil || !changed {
					t.Fatal(changed, err)
				}
			case "submit":
				wantGeneration = 0
				changeBeforeLocking(t, s.db, "remote_posts", clean)
				submit := func() (int, string) {
					code, body, _ := s.page(t, "POST", "/following/posts/"+post.ID+"/reply", "reader-session", url.Values{"content": {"preserve draft"}})
					return code, body
				}
				code, page := submit()
				if code != http.StatusOK || !strings.Contains(page, "preserve draft") {
					t.Fatalf("changed target must return the draft, status %d", code)
				}
				for _, table := range []any{&model.Comment{}, &model.OutgoingWebmention{}, &model.FediverseDelivery{}} {
					var count int64
					if err := s.db.Model(table).Count(&count).Error; err != nil || count != 0 {
						t.Fatalf("rejected draft left %d rows in %T: %v", count, table, err)
					}
				}
				code, _ = submit()
				if code != 303 {
					t.Fatalf("submit %d", code)
				}
			}
			if !cleaned {
				t.Fatal("cleanup did not run")
			}
			var replies []model.Comment
			if err := s.db.Where("remote_post_id=? AND NOT is_spam", post.ID).Find(&replies).Error; err != nil || len(replies) != 1 {
				t.Fatal(err, len(replies))
			}
			if replies[0].ReplyTo != nil || replies[0].FederationGeneration != wantGeneration {
				t.Fatalf("wrong published reply: %+v", replies[0])
			}
			if got := queuedActivities(t, s, s.reader.ID); len(got) != 1 || got[0] != "Create Note" {
				t.Fatalf("before delivery: %v", got)
			}
			deliverDueActivities()
			if got := queuedActivities(t, s, s.reader.ID); len(got) != 0 {
				t.Fatalf("after delivery: %v", got)
			}
			creates := r.received("Create")
			if len(creates) != 1 || creates[0].Embedded("object").String("id") != publishedCommentID(&replies[0], nil) || strings.Contains(fmt.Sprint(creates), "private-token") {
				t.Errorf("delivered %v", creates)
			}
			requests := 0
			sendDueWebmentions(&http.Client{Transport: requestTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				return nil, fmt.Errorf("unexpected request")
			})})
			var count int64
			if err := s.db.Model(&model.OutgoingWebmention{}).Where("comment_id=?", replies[0].ID).Count(&count).Error; err != nil || count != 0 || requests != 0 {
				t.Errorf("stale webmentions %d requests %d %v", count, requests, err)
			}
		})
	}
}

func checkFeedTitles(t *testing.T, db *gorm.DB, source string, want []string) {
	t.Helper()
	var titles []string
	err := db.Table("remote_posts p").Joins("JOIN remote_post_origins o ON p.id=o.post_id").
		Where("o.source=?", source).Order("p.title").Pluck("p.title", &titles).Error
	if err != nil || !slices.Equal(titles, want) {
		t.Fatalf("%s imported %v, want %v: %v", source, titles, want, err)
	}
}

func TestPostgresFeedImportBoundaries(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, size := range []int{0, 49, 50, 51} {
		t.Run(fmt.Sprintf("items/%d", size), func(t *testing.T) {
			source := fmt.Sprintf("https://example.org/news/%d", size)
			feed := &gofeed.Feed{}
			var want []string
			for i := range size {
				name := fmt.Sprintf("entry-%02d", i)
				feed.Items = append(feed.Items, &gofeed.Item{GUID: name, Title: name})
				if i < 50 {
					want = append(want, name)
				}
			}
			if err := storeFeedFrom(source, source, feed, now, false); err != nil {
				t.Fatal(err)
			}
			checkFeedTitles(t, s.db, source, want)
		})
	}
	cutoff := now.Add(-30 * 24 * time.Hour)
	before, after := cutoff.Add(-time.Microsecond), cutoff.Add(time.Microsecond)
	feed := &gofeed.Feed{Items: []*gofeed.Item{
		{GUID: "older", Title: "older", PublishedParsed: &before},
		{GUID: "cutoff", Title: "cutoff", PublishedParsed: &cutoff},
		{GUID: "newer", Title: "newer", UpdatedParsed: &after},
		{GUID: "undated", Title: "undated"},
		{GUID: "empty", Content: "  "},
		{Title: "no identity"},
		{GUID: strings.Repeat("界", 683), Title: "too long"},
		{GUID: strings.Repeat("界", 682) + "ab", Title: "limit"},
	}}
	for _, tc := range []struct {
		name  string
		first bool
		want  []string
	}{
		{"incremental", false, []string{"cutoff", "limit", "newer", "undated"}},
		{"initial", true, []string{"cutoff", "limit", "newer", "older", "undated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "https://example.org/dated/" + tc.name
			for _, first := range []bool{tc.first, false} {
				if err := storeFeedFrom(source, source, feed, now, first); err != nil {
					t.Fatal(err)
				}
				checkFeedTitles(t, s.db, source, tc.want)
			}
		})
	}
}

func TestPostgresFeedOriginalActions(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			s := newFollowingTestSite(t, theme)
			target := "https://journal.example/feed"
			p := model.RemotePost{Kind: "feed", Title: "Guide", Content: "text", AuthorName: "Journal", ObjectID: "feed:guide", PublishedAt: time.Now()}
			f := model.FollowedSource{AccountID: s.reader.ID, Target: target, Kind: "feed", State: "active"}
			for _, row := range []any{&p, &f} {
				if err := s.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := addPostOrigin(p.ID, target, "", "", time.Now()); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"missing", "disabled", "enabled"} {
				solitudes.System.Config().Federation.WebmentionDisabled = mode == "disabled"
				if mode == "disabled" {
					if err := s.db.Model(&p).Update("url", "https://journal.example/entry").Error; err != nil {
						t.Fatal(err)
					}
				}
				for _, path := range []string{"/following", "/following/posts/" + p.ID} {
					code, body, _ := s.page(t, "GET", path, "reader-session", nil)
					_, part, _ := strings.Cut(body, `data-testid="remote-post"`)
					part, _, _ = strings.Cut(part, "</article>")
					has := strings.Contains(part, "View original") || strings.Contains(part, "查看原文")
					if code != 200 || !strings.Contains(part, "Guide") || has != (mode != "missing") || strings.Contains(part, `href=""`) {
						t.Errorf("%s %s original %v code %d", mode, path, has, code)
					}
					if path != "/following" {
						_, hint, _ := strings.Cut(body, `data-testid="following-reply-hint"`)
						hint, _, _ = strings.Cut(hint, "</p>")
						if hint == "" || strings.Contains(hint, "Webmention") != (mode == "enabled") {
							t.Errorf("%s hint %s", mode, hint)
						}
					}
				}
			}
		})
	}
}

func TestPostgresSourceCountLinks(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	target := "https://remote.example/author?key=blog&format=html"
	var posts []model.RemotePost
	for _, kind := range []string{"feed", "fediverse"} {
		f := model.FollowedSource{AccountID: s.reader.ID, Kind: kind, Target: target, State: "active"}
		if err := s.db.Create(&f).Error; err != nil {
			t.Fatal(err)
		}
		p := model.RemotePost{Kind: kind, AuthorID: target, ObjectID: "https://remote.example/" + kind, Visibility: model.AudiencePublic, Content: kind, PublishedAt: time.Now()}
		if err := s.db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
		posts = append(posts, p)
	}
	for _, account := range []string{s.reader.ID, s.author.ID} {
		p := model.RemotePost{Kind: "fediverse", AuthorID: target, ObjectID: "https://remote.example/" + account, Visibility: model.AudienceFollowers, Content: "restricted", PublishedAt: time.Now()}
		if err := s.db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Create(&model.RemotePostRecipient{PostID: p.ID, AccountID: account, ReceivedAt: time.Now(), HeldAsSpam: account == s.reader.ID}).Error; err != nil {
			t.Fatal(err)
		}
		posts = append(posts, p)
	}
	for _, p := range posts {
		if err := addPostOrigin(p.ID, target, "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, refused := range []bool{false, true} {
		if refused {
			if err := s.db.Model(&model.FollowedSource{}).Where("kind='fediverse'").Update("state", "refused").Error; err != nil {
				t.Fatal(err)
			}
		}
		code, body, _ := s.page(t, "GET", "/admin/fediverse/following", "author-session", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if code != 200 || err != nil {
			t.Fatal(code, err)
		}
		seen := map[string]bool{}
		doc.Find(`a[href^="/admin/fediverse/posts?source="]`).Each(func(_ int, a *goquery.Selection) {
			href, _ := a.Attr("href")
			u, err := url.Parse(href)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			kind := q.Get("kind")
			seen[kind] = true
			want := 1
			if refused && kind == "fediverse" {
				want = 0
			}
			if q.Get("source") != target || q.Get("account") != s.reader.ID || !strings.HasPrefix(strings.TrimSpace(a.Text()), fmt.Sprintf("%d ", want)) {
				t.Errorf("link %s %s, want %d", href, a.Text(), want)
			}
			code, page, _ := s.page(t, "GET", href, "author-session", nil)
			for i, p := range posts {
				if code != 200 || strings.Contains(page, p.ID) != (i < 2 && kind == p.Kind && want == 1) {
					t.Errorf("%s refused %t post %d: %d listed=%t", kind, refused, i, code, strings.Contains(page, p.ID))
				}
			}
		})
		if !seen["feed"] || !seen["fediverse"] {
			t.Fatal(seen)
		}
	}
}

func TestPostgresFeedSubscriptionSnapshot(t *testing.T) {
	for _, residual := range []bool{true, false} {
		t.Run(fmt.Sprintf("residual=%v", residual), func(t *testing.T) {
			s := newFollowingTestSite(t, "indie")
			other := otherTestConnection(t, s.db)
			const source = "https://example.org/rss"
			const final = "https://example.org/news/doc"
			now := time.Now()
			if residual {
				if err := s.db.Create(&model.FeedSource{URL: source, ETag: "old", LastFetchedAt: &now, ProtectedDestination: feedDestinationDigest(final), NextFetchAt: now}).Error; err != nil {
					t.Fatal(err)
				}
			}
			observed := false
			if err := s.db.Callback().Create().Before("gorm:create").Register("inspect_poll_visibility", func(tx *gorm.DB) {
				if tx.Statement.Table != "remote_posts" || observed {
					return
				}
				observed = true
				var count int64
				if err := other.Model(&model.FollowedSource{}).Where("target=?", source).Count(&count).Error; err != nil || count != 0 {
					t.Error("pollable before first import", count, err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			feed := &gofeed.Feed{Items: []*gofeed.Item{{Title: "original", Link: "../posts/entry", Content: `<a href="other">read</a>`, Image: &gofeed.Image{URL: "photo.png"}}, {Title: "fallback", GUID: "fallback", Content: `<img src="photo.png">`}}}
			if msg, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: "feed", Target: source, feedFinal: final, feed: feed, feedETag: "current"}); err != nil || msg != "followed" {
				t.Fatal(msg, err)
			}
			var p model.FeedSource
			if err := s.db.Take(&p, "url=?", source).Error; err != nil || !observed || p.ETag != "current" || p.LastFetchedAt == nil {
				t.Error("import", observed, p.ETag, err)
			}
			checkFeedTitles(t, s.db, source, []string{"fallback", "original"})
			for _, name := range []string{"original", "fallback"} {
				var row model.RemotePost
				if err := s.db.Take(&row, "title=?", name).Error; err != nil {
					t.Fatal(err)
				}
				if name == "original" && (row.URL != "https://example.org/posts/entry" || !strings.Contains(row.Content, "https://example.org/posts/other") || !strings.Contains(row.Attachments, "https://example.org/posts/photo.png")) || name == "fallback" && !strings.Contains(row.Content, "https://example.org/news/photo.png") {
					t.Error(name, row.Content, row.URL, row.Attachments)
				}
			}
		})
	}
}
func TestPostgresFeedImportRetryAndReplacement(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	requests := make(chan string, 3)
	firstResponse := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("If-None-Match") + r.Header.Get("If-Modified-Since")
		if firstResponse {
			firstResponse = false
			w.WriteHeader(304)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Header().Set("ETag", "fetched")
		fmt.Fprint(w, `<rss version="2.0"><channel><title>Site</title><item><title>Retry</title><link>retry</link><pubDate>Mon, 02 Jan 2006 15:04:05 GMT</pubDate></item></channel></rss>`)
	}))
	defer server.Close()
	source := server.URL + "/feed"
	f := &followCandidate{Kind: "feed", Target: source, feedFinal: source, feedETag: "first", feedLast: "previous", feed: &gofeed.Feed{Items: []*gofeed.Item{{Title: "First", GUID: "first"}, {Title: "Rejected", GUID: "second"}}}}
	if err := s.db.Exec("ALTER TABLE remote_posts ADD CONSTRAINT reject_entry CHECK (title <> 'Rejected')").Error; err != nil {
		t.Fatal(err)
	}
	follow := func() {
		t.Helper()
		if msg, err := followResolvedCandidate(&s.reader, f); err != nil || msg != "followed" {
			t.Fatal(msg, err)
		}
	}
	load := func() model.FeedSource {
		t.Helper()
		var row model.FeedSource
		if err := s.db.Take(&row, "url=?", source).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	follow()
	old := load()
	if old.ETag != "" || old.LastModified != "" || old.LastFetchedAt != nil || old.NextFetchAt.After(time.Now()) {
		t.Fatalf("failed import not due: %+v", old)
	}
	var count int64
	if err := s.db.Model(&model.RemotePost{}).Where("kind='feed'").Count(&count).Error; err != nil || count != 0 {
		t.Fatal("partial import", count, err)
	}
	pollFeed(&old)
	old = load()
	if len(requests) != 1 || <-requests != "" || old.LastFetchedAt != nil || old.ETag != "" {
		t.Error("unconditional 304 committed", old)
	}
	pollFeed(&old)
	if len(requests) != 1 || <-requests != "" || load().ETag != "fetched" {
		t.Fatal("missing unconditional retry")
	}
	checkFeedTitles(t, s.db, source, []string{"Retry"})
	old = load()
	var sub model.FollowedSource
	if err := s.db.Take(&sub, "target=?", source).Error; err != nil {
		t.Fatal(err)
	}
	if err := unfollowSource(&sub, nil); err != nil {
		t.Fatal(err)
	}
	f.feedETag = "replacement"
	f.feed.Items = f.feed.Items[:1]
	follow()
	replacement := load()
	checkFeedTitles(t, s.db, source, []string{"First"})
	pollFeed(&old)
	current := load()
	if len(requests) != 1 || <-requests != "fetched" || current.ETag != "replacement" || current.LastFetchedAt == nil || !current.NextFetchAt.Equal(replacement.NextFetchAt) || current.CreatedAt.Equal(old.CreatedAt) {
		t.Fatalf("old poll overwrote new subscription: %+v", current)
	}
}

func TestPostgresFeedOwnershipAcrossImports(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.AuditEvent{}); err != nil {
		t.Fatal(err)
	}
	c := &followCandidate{Kind: "feed", Target: "https://journal.example/feed", feedFinal: "https://cdn.example/path/rss", feed: &gofeed.Feed{Items: []*gofeed.Item{{GUID: "entry", Title: "old", Image: &gofeed.Image{URL: "photo"}}}}}
	for _, host := range []string{"journal.example", "cdn.example"} {
		block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: host}
		if err := s.db.Create(&block).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := followResolvedCandidate(&s.reader, c); err != errFollowBlocked {
			t.Fatalf("accepted blocked %s: %v", host, err)
		}
		for _, table := range []any{&model.FollowedSource{}, &model.FeedSource{}, &model.RemotePost{}} {
			var count int64
			if err := s.db.Model(table).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("blocked subscription left %T rows: %d %v", table, count, err)
			}
		}
		if err := s.db.Delete(&block).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresRetainedFeedRefreshAndPurge(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.AuditEvent{}); err != nil {
		t.Fatal(err)
	}
	c := &followCandidate{Kind: "feed", Target: "https://journal.example/feed", feedFinal: "https://cdn.example/path/rss", feed: &gofeed.Feed{Items: []*gofeed.Item{{GUID: "entry", Title: "old", Image: &gofeed.Image{URL: "photo"}}}}}
	if _, err := followResolvedCandidate(&s.reader, c); err != nil {
		t.Fatal(err)
	}
	var p model.RemotePost
	var f model.FollowedSource
	if err := s.db.Take(&p, "title='old'").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&f, "target=?", c.Target).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.Comment{AccountID: &s.reader.ID, RemotePostID: &p.ID, Content: "reply"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := unfollowSource(&f, nil); err != nil {
		t.Fatal(err)
	}
	c.feedFinal = "https://cdn.example/latest/rss"
	c.feed.Items[0].Title = "refreshed"
	c.feed.Items[0].Content = `<a href="more">more</a>`
	if _, err := followResolvedCandidate(&s.reader, c); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&p).Error; err != nil || p.Title != "refreshed" || !strings.Contains(p.Content, "/latest/more") || !strings.Contains(p.Attachments, "/latest/photo") {
		t.Error(p.Title, p.Content, p.Attachments, err)
	}
	if code, body, _ := s.page(t, "GET", "/admin/fediverse/posts?host=journal.example", "author-session", nil); code != 200 || !strings.Contains(body, p.ID) {
		t.Error("missing host", code)
	}
	if code, body, _ := s.page(t, "POST", "/admin/fediverse/posts/purge", "author-session", url.Values{"host": {"journal.example"}}); code != 200 || !strings.Contains(body, `"deleted":1`) {
		t.Error(code, body)
	}
	if err := s.db.Take(&p).Error; err != nil || p.DeletedAt == nil || p.Content != "" {
		t.Error("purge", err, p.DeletedAt)
	}
	// Origin pruning can precede the domain cleanup.
	orphan := model.RemotePost{Kind: "feed", ObjectID: "feed:retained", FeedHost: "journal.example", Content: "retained", PublishedAt: time.Now()}
	if err := s.db.Create(&orphan).Error; err != nil {
		t.Fatal(err)
	}
	block := model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "journal.example"}
	if err := s.db.Create(&block).Error; err != nil {
		t.Fatal(err)
	}
	if err := cleanUpAfterBlocks(); err != nil {
		t.Fatal(err)
	}
	// With no replies or reactions this row can be removed outright.
	var remaining int64
	if err := s.db.Model(&model.RemotePost{}).Where("id=?", orphan.ID).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Error("block", err, remaining)
	}
	if err := s.db.Model(&model.Comment{}).Where("remote_post_id=? AND content='reply'", p.ID).Count(&remaining).Error; err != nil || remaining != 1 {
		t.Error("lost retained reply", err, remaining)
	}
}
func TestPostgresAgedFeedHistory(t *testing.T) {
	for _, resubscribe := range []bool{false, true} {
		t.Run(fmt.Sprint("resubscribe=", resubscribe), func(t *testing.T) {
			s := newFollowingTestSite(t, "indie")
			now := time.Now()
			old := now.Add(-2 * model.FollowedContentRetention)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Header.Get("If-None-Match") != "prior" {
					t.Errorf("missing validator: %v", req.Header)
				}
				w.Header().Set("ETag", "fresh")
				w.Header().Set("Content-Type", "application/rss+xml")
				fmt.Fprintf(w, `<rss version="2.0"><channel><title>journal</title><item><guid>story</guid><link>https://blog.example/entry</link><title>changed</title><description>updated text</description><pubDate>%[1]s</pubDate><enclosure url="https://blog.example/new.png" type="image/png" length="42"/></item><item><guid>other</guid><title>pruned</title><pubDate>%[1]s</pubDate></item></channel></rss>`, old.UTC().Format(time.RFC1123Z))
			}))
			defer server.Close()
			src := server.URL + "/feed"
			link := "https://blog.example/entry"
			entry := &gofeed.Item{PublishedParsed: &old, Title: "original", GUID: "story", Link: link}
			feed := &gofeed.Feed{Items: []*gofeed.Item{entry}}
			candidate := &followCandidate{Kind: "feed", Target: src, feedFinal: src, feed: feed, feedETag: "prior"}
			follow := func() {
				if _, err := followResolvedCandidate(&s.reader, candidate); err != nil {
					t.Fatal(err)
				}
			}
			follow()
			var p model.RemotePost
			if err := s.db.Take(&p, "url=?", link).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.db.Create(&model.Comment{RemotePostID: &p.ID, AccountID: &s.reader.ID, Content: "existing"}).Error; err != nil {
				t.Fatal(err)
			}
			entry.Title = "changed"
			entry.Description = "updated text"
			entry.Image = &gofeed.Image{URL: "https://blog.example/new.png"}
			if resubscribe {
				var sub model.FollowedSource
				if err := s.db.Take(&sub, "target=?", src).Error; err != nil {
					t.Fatal(err)
				}
				if err := unfollowSource(&sub, nil); err != nil {
					t.Fatal(err)
				}
				if err := s.db.Where("source=?", src).Delete(&model.RemotePostOrigin{}).Error; err != nil {
					t.Fatal(err)
				}
				follow()
			} else {
				var source model.FeedSource
				if err := s.db.Take(&source, "url=?", src).Error; err != nil || source.LastFetchedAt == nil {
					t.Fatal(err, source)
				}
				pollFeed(&source)
				if err := s.db.Take(&source, "url=?", src).Error; err != nil || source.ETag != "fresh" || source.Failures != 0 || source.LastError != "" {
					t.Fatal(err, source)
				}
			}
			checkFeedTitles(t, s.db, src, []string{"changed"})
			var current model.RemotePost
			if err := s.db.Take(&current, "id=? AND title='changed' AND EXISTS (SELECT 1 FROM comments c WHERE c.remote_post_id=remote_posts.id AND content='existing')", p.ID).Error; err != nil || !strings.Contains(current.Attachments, "new.png") || !strings.Contains(current.Content, "updated text") {
				t.Error("lost entry or discussion", err, current)
			}
		})
	}
}
func TestPostgresQuickFeedResubscription(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	c := &followCandidate{Kind: "feed", Target: "https://example.org/feed", feed: &gofeed.Feed{Items: []*gofeed.Item{{GUID: "old", Title: "previous"}}}}
	if _, err := followResolvedCandidate(&s.reader, c); err != nil {
		t.Fatal(err)
	}
	var sub model.FollowedSource
	var p model.RemotePost
	if err := s.db.Take(&sub, "target=?", c.Target).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Take(&p, "title='previous'").Error; err != nil {
		t.Fatal(err)
	}
	if err := unfollowSource(&sub, nil); err != nil {
		t.Fatal(err)
	}
	c.feed.Items = nil
	if _, err := followResolvedCandidate(&s.reader, c); err != nil {
		t.Fatal(err)
	}
	if _, err := remotePostFor(s.db, &s.reader, p.ID); err == nil {
		t.Error("old subscription restored")
	}
	checkFeedTitles(t, s.db, c.Target, nil)
}

func TestPostgresRedirectProtectsCurrentFeedRevision(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	source, final := "https://one.example/feed", "https://two.example/feed"
	p := model.RemotePost{Kind: "feed", ObjectID: "entry", FeedDigest: model.FeedDigest(final), PublishedAt: time.Now(), Content: `<a href="https://one.example/feed">old</a>`, Attachments: `[{"url":"https://one.example/feed"},{"url":"https://two.example/old"}]`}
	if err := s.db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	const content = "latest body"
	const media = `[{"url":"https://two.example/new"}]`
	save := func(db *gorm.DB) error {
		return db.Model(&p).Updates(map[string]any{"content": content, "attachments": media}).Error
	}
	attempted, blocked := false, false
	changeBeforeWriting(t, s.db, "update", "remote_posts", func(db *gorm.DB) {
		attempted = true
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT id FROM remote_posts WHERE id=? FOR UPDATE NOWAIT", p.ID).Error; err != nil {
				return err
			}
			return save(tx)
		})
		if err != nil {
			if !strings.Contains(err.Error(), "55P03") {
				t.Error(err)
			}
			blocked = true
		}
	})
	if err := s.db.Transaction(func(tx *gorm.DB) error { return protectRedirectedFeedLinks(tx, source, final) }); err != nil {
		t.Fatal(err)
	}
	if !attempted {
		t.Fatal("missing redirect cleanup")
	}
	var current model.RemotePost
	if err := s.db.Take(&current, "id=?", p.ID).Error; err != nil || strings.Contains(current.Content+current.Attachments, source) {
		t.Fatal(err, current)
	}
	if blocked {
		if err := save(otherTestConnection(t, s.db)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Take(&current, "id=?", p.ID).Error; err != nil || current.Content != content || current.Attachments != media {
		t.Error(err, current.Content, current.Attachments)
	}
}

func TestPostgresFederatedArticleReferences(t *testing.T) {
	s, r := newGroupMessageSite(t)
	s.post.Content = "[next](../story#read) [external](//news.example.org/item#one) [again](//news.example.org/item#two)\n\n![sky](/photos/sky.jpg)"
	if err := s.db.Model(&s.post).Update("content", s.post.Content).Error; err != nil {
		t.Fatal(err)
	}
	if links := articleOutboundLinks(&s.post); len(links) != 1 || links[0] != "https://news.example.org/item" {
		t.Error(links)
	}
	check := func(obj activitypub.Object) {
		t.Helper()
		body := obj.String("content")
		for _, link := range []string{"https://example.test/story#read", "https://example.test/photos/sky.jpg", "https://news.example.org/item#one"} {
			if !strings.Contains(body, link) {
				t.Error(link, body)
			}
		}
		post, ok := readRemotePost(obj, &model.RemoteActor{ID: actorID(s.author.ID)})
		if !ok || !strings.Contains(post.Content, "sky.jpg") || !strings.Contains(string(newRemotePostView(*post).HTML), "/r/go") {
			t.Error("recipient view", post)
		}
	}
	status, data, _ := s.get(t, "/ap/articles/"+s.post.ID, "application/activity+json")
	var obj activitypub.Object
	if status != 200 || json.Unmarshal(data, &obj) != nil {
		t.Fatal(status, string(data))
	}
	check(obj)
	bob := r.actor("bob")
	if err := s.db.Create(&model.FediverseFollower{AccountID: s.author.ID, ActorID: bob, Inbox: bob + "/inbox"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Create", "Update"} {
		if err := federateArticle(&s.post, kind); err != nil {
			t.Fatal(err)
		}
		deliverDueActivities()
		got := r.received(kind)
		if len(got) != 1 {
			t.Fatal(kind, len(got))
		}
		check(got[0].Embedded("object"))
	}
}

func TestPostgresSharedFeedPermalink(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	const source = "https://radio.example/rss"
	const link = "https://radio.example/show"
	now := time.Now().UTC().Truncate(time.Second)
	first, second := now.Add(-time.Hour), now.Add(-time.Minute)
	a := &gofeed.Item{Link: link, GUID: "morning", Title: "morning", PublishedParsed: &first}
	b := &gofeed.Item{Link: link, GUID: "evening", Title: "evening", PublishedParsed: &second}
	save := func(items ...*gofeed.Item) {
		t.Helper()
		if err := storeFeedFrom(source, source, &gofeed.Feed{Items: items}, now, false); err != nil {
			t.Fatal(err)
		}
	}
	save(a)
	var original model.RemotePost
	if err := s.db.Take(&original, "url=?", link).Error; err != nil {
		t.Fatal(err)
	}
	a.GUID = "reissued"
	save(a)
	if err := s.db.Create(&model.Comment{RemotePostID: &original.ID, Content: "morning discussion"}).Error; err != nil {
		t.Fatal(err)
	}
	a.Title = "morning edit"
	save(b, a)
	var posts []model.RemotePost
	if err := s.db.Where("url=?", link).Order("published_at").Find(&posts).Error; err != nil || len(posts) != 2 || posts[0].ID != original.ID || posts[1].Title != b.Title {
		t.Fatalf("shared link: %v %+v", err, posts)
	}
	if err := s.db.Create(&model.Comment{RemotePostID: &posts[1].ID, Content: "evening discussion"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, item := range []*gofeed.Item{a, b} {
		item.Content = item.GUID + " text"
		item.Title = item.GUID + " revised"
		item.Image = &gofeed.Image{URL: link + "/" + item.GUID + ".jpg"}
	}
	save(a, b)
	b.Content = "evening alone"
	save(b)
	for i, item := range []*gofeed.Item{a, b} {
		var post model.RemotePost
		if err := s.db.Take(&post, "id=? AND EXISTS (SELECT 1 FROM comments c WHERE c.remote_post_id=remote_posts.id AND c.content=?)", posts[i].ID, []string{"morning discussion", "evening discussion"}[i]).Error; err != nil || post.Title != item.Title || !post.PublishedAt.Equal(*item.PublishedParsed) || !strings.Contains(post.Content, item.Content) || !strings.Contains(post.Attachments, item.Image.URL) {
			t.Errorf("entry %d: %v %+v", i, err, post)
		}
	}
	var count int64
	if err := s.db.Model(&model.RemotePost{}).Count(&count).Error; err != nil || count != 2 {
		t.Fatal(count, err)
	}
	// A new source can reuse a permalink on its very first read.
	const other = "https://radio.example/archive"
	for _, items := range [][]*gofeed.Item{{a, b}, {b, a}, {a}} {
		if err := storeFeedFrom(other, other, &gofeed.Feed{Items: items}, now, true); err != nil {
			t.Fatal(err)
		}
		checkFeedTitles(t, s.db, other, []string{b.Title, a.Title})
	}
}

func TestPostgresAggregateFeedBlocks(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<rss version="2.0"><channel><title>mixed</title><item><title>blocked</title><link>https://sub.blocked.example/entry</link></item><item><title>fresh</title><link>https://open.example/item</link></item></channel></rss>`)
	}))
	defer server.Close()
	follow := func(path string) {
		t.Helper()
		source := server.URL + path
		f := &gofeed.Feed{Items: []*gofeed.Item{{Title: "blocked", Link: "https://sub.blocked.example/entry"}, {Title: "allowed", Link: "https://open.example/item"}}}
		if _, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: "feed", Target: source, feedFinal: source, feed: f}); err != nil {
			t.Fatal(err)
		}
	}
	follow("/feed")
	checkFeedTitles(t, s.db, server.URL+"/feed", []string{"allowed", "blocked"})
	if err := s.db.Create(&model.FediverseBlock{Kind: model.FediverseBlockDomain, Target: "blocked.example"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := cleanUpAfterBlocks(); err != nil {
		t.Fatal(err)
	}
	checkFeedTitles(t, s.db, server.URL+"/feed", []string{"allowed"})
	var source model.FeedSource
	if err := s.db.Take(&source, "url=?", server.URL+"/feed").Error; err != nil {
		t.Fatal(err)
	}
	pollFeed(&source)
	checkFeedTitles(t, s.db, source.URL, []string{"fresh"})
	follow("/more")
	checkFeedTitles(t, s.db, server.URL+"/more", []string{"allowed"})
}

func TestPostgresRetainedFeedWindow(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	old := time.Now().Add(-2 * model.FollowedContentRetention)
	var fetches, unchanged atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fetches.Add(1)
		if req.Header.Get("If-None-Match") == "current" {
			unchanged.Add(1)
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", "current")
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<rss version="2.0"><channel><title>archive</title>`)
		for i := 1; i <= 51; i++ {
			fmt.Fprintf(w, `<item><guid>id-%d</guid><title>fresh-%d</title><pubDate>%s</pubDate></item>`, i, i, old.UTC().Format(time.RFC1123Z))
		}
		fmt.Fprint(w, "</channel></rss>")
	}))
	defer server.Close()
	src := server.URL + "/archive"
	f := &gofeed.Feed{Items: []*gofeed.Item{{GUID: "id-50", Title: "old-50", PublishedParsed: &old}, {GUID: "id-51", Title: "old-51", PublishedParsed: &old}}}
	if _, err := followResolvedCandidate(&s.reader, &followCandidate{Kind: "feed", Target: src, feedFinal: src, feed: f}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var source model.FeedSource
		if err := s.db.Take(&source, "url=?", src).Error; err != nil {
			t.Fatal(err)
		}
		pollFeed(&source)
		if err := s.db.Take(&source, "url=?", src).Error; err != nil || source.ETag != "current" || source.LastError != "" {
			t.Fatal(source, err)
		}
		checkFeedTitles(t, s.db, src, []string{"fresh-50", "old-51"})
	}
	if fetches.Load() != 2 || unchanged.Load() != 1 {
		t.Fatal("expected a 200 followed by a conditional 304", fetches.Load(), unchanged.Load())
	}
}
