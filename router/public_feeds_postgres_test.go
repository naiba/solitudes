//go:build postgres_test

package router

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"golang.org/x/sync/singleflight"
)

func TestPostgresPublicFeedIdentifiersAndValidators(t *testing.T) {
	s := newFediverseTestSite(t)
	solitudes.System.SafeCache = &singleflight.Group{}
	if err := s.db.AutoMigrate(&model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	s.app.Get("/feed/:format", feedHandler)
	for format, media := range map[string]string{"rss": "application/rss+xml", "atom": "application/atom+xml", "json": "application/feed+json"} {
		t.Run(format, func(t *testing.T) {
			path := "/feed/" + format
			status, body, h := s.get(t, path, "")
			if status != 200 || !strings.HasPrefix(h.Get("Content-Type"), media) || h.Get("ETag") == "" || h.Get("Last-Modified") == "" {
				t.Errorf("missing media type or validators: %d %v", status, h)
			}
			want := "urn:uuid:" + s.post.ID
			switch format {
			case "json":
				var result struct{ Items []struct{ ID string } }
				if json.Unmarshal(body, &result) != nil || len(result.Items) != 1 || result.Items[0].ID != want {
					t.Errorf("JSON item ID should be %s", want)
				}
			case "rss":
				var result struct {
					GUID string `xml:"channel>item>guid"`
				}
				if xml.Unmarshal(body, &result) != nil || result.GUID != want {
					t.Errorf("RSS guid %q want %s", result.GUID, want)
				}
			case "atom":
				var result struct {
					ID string `xml:"entry>id"`
				}
				if xml.Unmarshal(body, &result) != nil || result.ID != want {
					t.Errorf("Atom ID %q want %s", result.ID, want)
				}
			}
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("If-None-Match", h.Get("ETag"))
			if code, b := s.do(t, req); code != http.StatusNotModified || len(b) != 0 {
				t.Errorf("unchanged feed %d bytes=%d", code, len(b))
			}
			if err := s.db.Model(&s.post).Updates(map[string]any{"slug": "rename-" + format, "updated_at": time.Now().Add(time.Hour)}).Error; err != nil {
				t.Fatal(err)
			}
			if code, b := s.do(t, req.Clone(t.Context())); code != 200 || !strings.Contains(string(b), want) || !strings.Contains(string(b), "rename-"+format) {
				t.Error("rename lost identity or stale 304")
			}
		})
	}
}

func TestPostgresScopedPublicFeeds(t *testing.T) {
	s := newFediverseTestSite(t)
	solitudes.System.SafeCache = &singleflight.Group{}
	if err := s.db.AutoMigrate(&model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	s.app.Get("/feed/:scope/:format", feedHandler)
	s.app.Get("/feed/:scope/:target/:format", feedHandler)
	s.app.Get("/@{username}", profileByUsername)
	s.app.Get("/@{username}/{filter}", authorSubscription)
	s.app.Get("/@{username}/tagged/{tag}", authorSubscription)
	s.app.Get("/tags/{tag}", tags)
	note := model.Article{AuthorID: &s.author.ID, Slug: "photo", TemplateID: solitudes.ArticleTemplateID, ObjectType: "Note", RawTags: "travel", Title: "Travelogue", Content: "![public photo](/sea.png)\n\n```access:members\nforbidden\n```"}
	if err := s.db.Model(&s.post).Update("is_book", true).Error; err != nil {
		t.Fatal(err)
	}
	note.BookRefer = &s.post.ID
	if err := s.db.Create(&note).Error; err != nil {
		t.Fatal(err)
	}
	for _, v := range []model.ArticleVisibility{model.VisibilityPrivate, model.VisibilityMembers, model.VisibilityEditors} {
		hidden := model.Article{AuthorID: &s.author.ID, Slug: "forbidden-" + string(v), Title: "forbidden", Content: "forbidden", TemplateID: solitudes.ArticleTemplateID, Visibility: v, ObjectType: "Note", RawTags: "travel", BookRefer: &s.post.ID}
		if err := s.db.Create(&hidden).Error; err != nil {
			t.Fatal(err)
		}
	}
	reply := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "reply here"}
	noteReply := model.Comment{ArticleID: &note.ID, AccountID: &s.author.ID, Content: "photo reply"}
	for _, c := range []*model.Comment{
		&reply, &noteReply,
		{ArticleID: &s.post.ID, Content: "forbidden", Private: true},
		{ArticleID: &s.post.ID, Content: "forbidden", IsSpam: true},
		{ArticleID: &s.post.ID, Content: "forbidden", HeldWhileClosed: true},
	} {
		if err := s.db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, include, exclude string }{
		{"/@ada.rss", "Travelogue", "reply here"}, {"/tags/travel.rss", "Travelogue", "Hello fediverse"},
		{"/@ada/media.atom", "Travelogue", "Hello fediverse"}, {"/@ada/tagged/travel.rss", "Travelogue", "Hello fediverse"},
		{"/feed/posts/json", "Hello fediverse", "Travelogue"}, {"/feed/notes/atom", "Travelogue", "Hello fediverse"},
		{"/feed/books/" + s.post.ID + "/rss", "Travelogue", "reply here"},
	} {
		code, b, _ := s.get(t, tc.path, "")
		if code != 200 || !strings.Contains(string(b), tc.include) || strings.Contains(string(b), tc.exclude) || strings.Contains(string(b), "forbidden") {
			t.Errorf("wrong or restricted feed %s: %d", tc.path, code)
		}
	}
	link := publicBaseURL() + articlePathOf(&s.post) + "#comment-" + reply.ID
	noteLink := publicBaseURL() + articlePathOf(&note) + "#comment-" + noteReply.ID
	for _, format := range []string{"rss", "atom", "json"} {
		for _, path := range []string{"/@ada/with_replies." + format, "/feed/comments/" + s.post.ID + "/" + format} {
			code, b, _ := s.get(t, path, "")
			body := string(b)
			withNotes := strings.HasPrefix(path, "/@")
			if code != 200 || !strings.Contains(body, "reply here") || !strings.Contains(body, "urn:uuid:"+reply.ID) || !strings.Contains(body, link) ||
				strings.Contains(body, "?thread=") || strings.Contains(body, "forbidden") || strings.Contains(body, "Travelogue") != withNotes || strings.Contains(body, noteLink) != withNotes {
				t.Errorf("wrong comment feed %s: %d %s", path, code, body)
			}
		}
	}
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"books", "comments"} {
		if code, _, _ := s.get(t, "/feed/"+kind+"/"+s.post.ID+"/rss", ""); code != 404 {
			t.Errorf("restricted %s returned %d", kind, code)
		}
	}
}

func TestPostgresWebmentionJSONVerification(t *testing.T) {
	newWebmentionTestSite(t)
	target := publicBaseURL() + "/entry"
	for _, tc := range []struct {
		body        string
		want, retry bool
	}{
		{`{"nested":[{"link":"` + target + `"}]}`, true, false},
		{`{"` + target + `":"unrelated","other":"see ` + target + `"}`, false, false},
		{`{"content":"` + target + `-more"}`, false, false},
		{`{"target":"` + target + `"`, false, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/feed+json; charset=utf-8")
			w.Write([]byte(tc.body))
		}))
		m, err := inspectWebmentionSource(t.Context(), server.Client(), &model.Webmention{Source: server.URL, Target: target})
		server.Close()
		if (err != nil) != tc.retry || (m != nil) != tc.want {
			t.Errorf("JSON %q: found=%t error=%v", tc.body, m != nil, err)
		}
	}
}

func TestPostgresPublishingDiscovery(t *testing.T) {
	s := newFediverseTestSite(t)
	doc, err := actorDocument(&s.author)
	if err != nil {
		t.Fatal(err)
	}
	if doc["attributionDomains"] == nil {
		t.Error("actor has no attribution domains")
	}
	for _, tag := range []string{"", "Note"} {
		s.post.ObjectType = tag
		s.post.ParseTags()
		if got := articleObject(&s.post)["replies"]; got != articleObjectIDOf(&s.post)+"/replies" {
			t.Errorf("missing collection on post %s: %v", tag, got)
		}
	}
	cm := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Account: &s.author, Content: "visible reply"}
	if err := s.db.Create(&cm).Error; err != nil {
		t.Fatal(err)
	}
	o, err := commentObject(&cm, &s.post)
	if err != nil || o["replies"] != publishedCommentID(&cm, &s.post)+"/replies" {
		t.Errorf("missing subthread %v", err)
	}
	s.app.Get("/ap/users/:id/:collection", fediverseCollection)
	status, body, _ := s.get(t, "/ap/users/"+s.author.ID+"/featured", "")
	if status != 200 || !strings.Contains(string(body), `"orderedItems":[]`) {
		t.Errorf("empty featured %d %s", status, body)
	}
}

func TestPostgresPublicCollectionBoundaries(t *testing.T) {
	s := newFediverseTestSite(t)
	s.app.Get("/ap/users/:id/:collection", fediverseCollection)
	s.app.Get("/ap/articles/:id/replies", publicReplies)
	s.app.Get("/ap/comments/:id/replies", publicReplies)
	if err := s.db.Model(&s.post).UpdateColumn("pinned", true).Error; err != nil {
		t.Fatal(err)
	}
	feature := "/ap/users/" + s.author.ID + "/featured"
	replies := "/ap/articles/" + s.post.ID + "/replies"
	visible := model.Comment{ArticleID: &s.post.ID, AccountID: &s.author.ID, Content: "response"}
	if err := s.db.Create(&visible).Error; err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Comment{{Private: true}, {IsSpam: true}, {HeldWhileClosed: true}, {ReplyTo: &visible.ID}} {
		c.ArticleID = &s.post.ID
		c.AccountID = &s.author.ID
		c.Content = "restricted"
		if err := s.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{feature, replies, "/ap/comments/" + visible.ID + "/replies"} {
		code, b, _ := s.get(t, path, "")
		if code != 200 || !strings.Contains(string(b), `"totalItems":1`) || path == replies && !strings.Contains(string(b), visible.ID) {
			t.Errorf("%s %d %s", path, code, b)
		}
	}
	if err := s.db.Model(&s.post).UpdateColumn("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	if code, b, _ := s.get(t, feature, ""); code != 200 || strings.Contains(string(b), s.post.ID) {
		t.Errorf("private pinned item exposed %s", b)
	}
	if code, _, _ := s.get(t, replies, ""); code != 404 {
		t.Errorf("private replies %d", code)
	}
}

func TestPostgresAnonymousDiscoveryAndEmbedding(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/api/oembed", articleEmbed)
	s.pages.Get("/@{username}/{filter}", authorSubscription)
	s.pages.Get("/{slug}", article)
	if err := s.db.AutoMigrate(&model.ArticleHistory{}, &model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.post).Update("content", "public excerpt\n\n```access:members\nsecret fragment ![confidential](/secret.jpg)\n```").Error; err != nil {
		t.Fatal(err)
	}
	link := publicBaseURL() + "/" + s.post.Slug
	embed := "/api/oembed?url=" + url.QueryEscape(link)
	code, body, _ := s.page(t, "GET", embed+"&maxwidth=320", "author-session", nil)
	if code != 200 || !strings.Contains(body, "public excerpt") || strings.Contains(body, "secret") || !strings.Contains(body, `"width":320`) {
		t.Errorf("anonymous oEmbed %d %s", code, body)
	}
	for _, bad := range []string{"https://other.test/" + s.post.Slug, link + "?from=feed", link + "#section"} {
		if code, _, _ := s.page(t, "GET", "/api/oembed?url="+url.QueryEscape(bad), "", nil); code != 404 {
			t.Errorf("accepted %s: %d", bad, code)
		}
	}
	code, body, _ = s.page(t, "GET", "/"+s.post.Slug, "author-session", nil)
	head, _, _ := strings.Cut(body, "</head>")
	for _, m := range []string{"fediverse:creator", articleObjectIDOf(&s.post), "application/json+oembed", "/feed/comments/" + s.post.ID + "/rss"} {
		if code != 200 || !strings.Contains(head, m) {
			t.Errorf("missing discovery %s (%d)", m, code)
		}
	}
	if strings.Contains(head, "secret") || !strings.Contains(body, "secret fragment") {
		t.Error("session permissions reached metadata, or member text lost")
	}
	code, body, _ = s.page(t, "GET", "/@ada/media", "author-session", nil)
	if code != 200 || !strings.Contains(body, "/@ada/media.rss") || strings.Contains(body, "secret.jpg") || strings.Contains(body, s.post.Title) {
		t.Errorf("media index %d", code)
	}
	if err := s.db.Model(&s.post).Update("visibility", "private").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.page(t, "GET", embed, "author-session", nil); code != 404 {
		t.Errorf("private oEmbed %d", code)
	}
}

func TestPostgresWebmentionPartialResponsePreservesBacklink(t *testing.T) {
	newWebmentionTestSite(t)
	for _, status := range []int{202, 204, 206} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(status)
		}))
		found, err := inspectWebmentionSource(t.Context(), server.Client(), &model.Webmention{Source: server.URL, Target: publicBaseURL() + "/entry"})
		server.Close()
		if err == nil || found != nil {
			t.Errorf("incomplete %d taken as authoritative link removal", status)
		}
	}
}

// An embed is interactive only on the article page. All three machine
// formats must retain the stable link and apply anonymous permissions,
// including when the author refreshes the feed.
func TestPostgresPublicFeedPollReferences(t *testing.T) {
	s, save := editorSite(t)
	solitudes.System.SafeCache = &singleflight.Group{}
	if err := s.db.AutoMigrate(&model.FeedVisit{}); err != nil {
		t.Fatal(err)
	}
	s.pages.Get("/feed/{scope}/{format}", feedHandler)
	public := publishNotePoll(t, s, save, notePollForm("public-drink"))
	hidden := publishNotePoll(t, s, save, notePollForm("hidden-drink"))
	s.post.Content = "Introduction\n\n" + pollReference(public) + "\n\n```access:private\nprivate-question\n" + pollReference(hidden) + "\n```"
	if code := save(articleForm(s.post, model.VisibilityPublic, "Travel")); code != 200 {
		t.Fatal(code)
	}
	for _, format := range []string{"rss", "atom", "json"} {
		path := "/feed/posts/" + format
		for _, token := range []string{"author-session", ""} {
			code, body, _ := s.page(t, "GET", path, token, nil)
			if code != 200 || !strings.Contains(body, "Introduction") || !strings.Contains(body, "/read/"+public.ID+"/poll") || strings.Contains(body, hidden.ID) || strings.Contains(body, "private-question") || strings.Contains(body, "Coffee") || strings.Contains(body, "/api/note-vote") {
				t.Fatalf("wrong public embed %s (signed in=%v): %d %.700s", path, token != "", code, body)
			}
		}
	}
}

func TestPostgresAnonymousArticleMedia(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Get("/@{username}/{filter}", authorSubscription)
	s.pages.Get("/{slug}", article)
	example := "```access:members\n![hidden](/private.png)\n```\n\n`![code](/example.png)`"
	for _, withPhoto := range []bool{false, true} {
		body := example
		if withPhoto {
			body += "\n\n![Summit](/peak.png \"Sunrise\")"
		}
		if err := s.db.Model(&s.post).Update("content", body).Error; err != nil {
			t.Fatal(err)
		}
		code, data, _ := s.get(t, "/ap/articles/"+s.post.ID, "application/activity+json")
		var object struct {
			Image *struct{ Type, URL string }
		}
		if code != 200 || json.Unmarshal(data, &object) != nil || strings.Contains(string(data), "private.png") {
			t.Fatalf("invalid public article: %d %s", code, data)
		}
		if (object.Image != nil) != withPhoto || object.Image != nil && (object.Image.Type != "Image" || object.Image.URL != publicBaseURL()+"/peak.png") {
			t.Errorf("photo=%v: unexpected ActivityPub cover %+v", withPhoto, object.Image)
		}
		// Check the real handler with a session that can read the first
		// image. The share cards and BlogPosting must agree with each other.
		code, page, _ := s.page(t, "GET", articlePathOf(&s.post), "author-session", nil)
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
		if code != 200 || err != nil || doc.Find(`#article-body img[src="/private.png"]`).Length() != 1 {
			t.Fatalf("author could not read the restricted image: status=%d err=%v", code, err)
		}
		want := publicBaseURL() + "/logo.png"
		if withPhoto {
			want = "/peak.png"
		}
		for _, selector := range []string{`meta[property="og:image"]`, `meta[name="twitter:image"]`} {
			if got := doc.Find(selector).AttrOr("content", ""); got != want {
				t.Errorf("%s=%q, want %q", selector, got, want)
			}
		}
		posts := 0
		doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, script *goquery.Selection) {
			var data map[string]any
			if err := json.Unmarshal([]byte(script.Text()), &data); err != nil {
				t.Fatal(err)
			}
			if data["@type"] == "BlogPosting" {
				posts++
				if data["image"] != want {
					t.Errorf("structured image=%v, want %q", data["image"], want)
				}
			}
		})
		if posts != 1 {
			t.Fatalf("found %d BlogPosting objects, want one", posts)
		}
		code, page, _ = s.page(t, "GET", "/@ada/media", "author-session", nil)
		if code != 200 || strings.Contains(page, "private.png") || strings.Contains(page, "example.png") ||
			strings.Contains(page, s.post.Title) != withPhoto || strings.Contains(page, publicBaseURL()+"/peak.png") != withPhoto {
			t.Errorf("photo=%v: media page returned %d, title=%v, cover=%v", withPhoto, code, strings.Contains(page, s.post.Title), strings.Contains(page, "/peak.png"))
		}
	}
}
