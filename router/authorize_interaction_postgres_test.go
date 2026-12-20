//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresAuthorizeInteraction(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			site := newFollowingTestSite(t, theme)
			if err := site.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
				t.Fatal(err)
			}
			oldProvider := activeOIDCProvider
			t.Cleanup(func() { activeOIDCProvider = oldProvider })
			app := newApp()
			get := func(path, session string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "https://example.test"+path, nil)
				if session != "" {
					req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
				}
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				return w
			}
			const path = "/authorize_interaction?uri=https%3A%2F%2Fsocial.example%2F%403birds"
			guest := get(path, "")
			if guest.Code != 302 || guest.Header().Get("Location") != "/login?return_to="+url.QueryEscape(path) {
				t.Fatalf("guest: %d %q", guest.Code, guest.Header().Get("Location"))
			}
			const actor = "https://social.example/users/bob?a=1&b=%2F"
			for address, want := range map[string]string{
				path: "https://social.example/@3birds",
				"/authorize_interaction?acct=acct%3Auser%40social.example": "@user@social.example",
				"/authorize_interaction?uri=%40user%40social.example":      "@user@social.example",
				"/authorize_interaction?uri=acct:alice@social.example":     "@alice@social.example",
				"/authorize_interaction?uri=" + url.QueryEscape(actor):     actor,
				"/following/sources": "",
			} {
				w := get(address, "reader-session")
				if w.Code != 200 || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
					t.Fatalf("%s: status=%d headers=%v", address, w.Code, w.Header())
				}
				doc, err := goquery.NewDocumentFromReader(w.Body)
				if err != nil {
					t.Fatal(err)
				}
				input := doc.Find(`form[method="post"][action="/following/sources"] input[name="target"]`)
				if input.Length() != 1 || input.AttrOr("value", "") != want {
					t.Errorf("%s: found %d inputs, value=%q want %q", address, input.Length(), input.AttrOr("value", ""), want)
				}
			}
			var count int64
			if err := site.db.Model(&model.FollowedSource{}).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("GET followed a source: %d %v", count, err)
			}
			if theme != "indie" {
				return
			}
			for _, raw := range []string{"", "uri=", "uri=javascript:alert(1)", "uri=//social.example", "uri=https://user:pass@social.example", "uri=alice@social.example%0A", "uri=a@a.test&uri=b@b.test", "uri=" + strings.Repeat("x", 2049), "uri=acct:a@b.test%3Fother"} {
				if w := get("/authorize_interaction?"+raw, "reader-session"); w.Code != 400 {
					t.Errorf("malformed input: %.48s status %d", raw, w.Code)
				}
			}
			if w := get("/authorize_interaction?uri=acct:ada@example.test", "reader-session"); w.Code != 302 || w.Header().Get("Location") != "/@ada" {
				t.Errorf("local profile: %d %q", w.Code, w.Header().Get("Location"))
			}
			remote := newFollowableServer(t)
			followBob(t, site, remote)
			note := remote.note("bob", "interaction", "<p>Read me</p>", true)
			site.inbox(t, remote, "bob", map[string]any{"id": remote.server.URL + "/activities/interaction", "type": "Create", "actor": remote.actor("bob"), "object": note})
			var post model.RemotePost
			if err := site.db.Take(&post, "object_id = ?", note["id"]).Error; err != nil {
				t.Fatal(err)
			}
			for _, uri := range []string{post.ObjectID, post.URL} {
				address := "/authorize_interaction?uri=" + url.QueryEscape(uri)
				if w := get(address, "reader-session"); w.Code != 302 || w.Header().Get("Location") != "/following/posts/"+post.ID {
					t.Errorf("post %q: %d %q", uri, w.Code, w.Header().Get("Location"))
				}
				if w := get(address, "author-session"); w.Code != 200 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), post.ID) {
					t.Errorf("post exposed outside reader's timeline: %d %q", w.Code, w.Header().Get("Location"))
				}
			}
			solitudes.System.Config().Federation.ActivityPubDisabled = true
			if w := get(path, "reader-session"); w.Code != 503 {
				t.Errorf("disabled: %d", w.Code)
			}
		})
	}
}

func TestPostgresWebFingerSubscribeTemplate(t *testing.T) {
	site := newFediverseTestSite(t)
	for _, user := range []string{"ada", "example.test"} {
		status, body, _ := site.get(t, "/.well-known/webfinger?resource=acct:"+user+"@example.test", "")
		var doc struct {
			Links []struct{ Rel, Template string }
		}
		if status != 200 || json.Unmarshal(body, &doc) != nil {
			t.Fatalf("invalid webfinger: %d %s", status, body)
		}
		var templates []string
		for _, link := range doc.Links {
			if link.Rel == "http://ostatus.org/schema/1.0/subscribe" {
				templates = append(templates, link.Template)
			}
		}
		if user == "ada" && (len(templates) != 1 || templates[0] != "https://example.test/authorize_interaction?uri={uri}") || user != "ada" && len(templates) != 0 {
			t.Errorf("%s: subscribe templates %v", user, templates)
		}
	}
}
