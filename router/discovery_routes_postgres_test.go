//go:build postgres_test

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Discovery, OIDC and the admin guard share a mux. Only the registered
// application routes can show which handler takes precedence.
func discoveryApplication(t *testing.T) (*followingTestSite, http.Handler) {
	t.Helper()
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}); err != nil {
		t.Fatal(err)
	}
	previous := activeOIDCProvider
	t.Cleanup(func() { activeOIDCProvider = previous })
	app := newApp()
	if activeOIDCProvider == nil {
		t.Fatal("OIDC discovery routes unavailable")
	}
	return s, app
}

func TestPostgresRetiredAdminIdentityRoutes(t *testing.T) {
	_, app := discoveryApplication(t)
	for _, path := range []string{"/admin/login", "/admin/register", "/admin/verify-email", "/admin/resend-verification"} {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			req := httptest.NewRequest(method, publicBaseURL()+path, nil)
			req.Header.Set("Origin", publicBaseURL())
			out := httptest.NewRecorder()
			app.ServeHTTP(out, req)
			if out.Code != 404 || out.Header().Get("Location") != "" || !strings.Contains(out.Header().Get("Cache-Control"), "no-store") ||
				strings.Contains(out.Body.String(), `type="password"`) || (method == "HEAD") != (out.Body.Len() == 0) {
				t.Errorf("%s %s: status %d, headers %v, %d bytes", method, path, out.Code, out.Header(), out.Body.Len())
			}
		}
	}
}

func TestPostgresNodeInfoDiscoveryAndPublicCounts(t *testing.T) {
	s, app := discoveryApplication(t)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, publicBaseURL()+path, nil)
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "author-session"})
		out := httptest.NewRecorder()
		app.ServeHTTP(out, req)
		return out
	}
	const discovery, info = "/.well-known/nodeinfo", "/nodeinfo/2.1"
	r := get(discovery)
	var document struct{ Links []struct{ Rel, Href string } }
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &document) != nil || len(document.Links) != 1 ||
		document.Links[0].Rel != "http://nodeinfo.diaspora.software/ns/schema/2.1" || document.Links[0].Href != publicBaseURL()+info {
		t.Fatalf("NodeInfo link: %d %s", r.Code, r.Body)
	}
	for _, visibility := range []model.ArticleVisibility{model.VisibilityPrivate, model.VisibilityEditors, model.VisibilityMembers} {
		createWebmentionArticle(t, s.db, "restricted-"+string(visibility), visibility, false)
	}
	check := func(users, posts int) {
		t.Helper()
		out := get(info)
		var data struct {
			Version   string
			Protocols []string
			Software  struct{ Name string }
			Usage     struct {
				Users      struct{ Total *int }
				LocalPosts *int
			}
		}
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &data) != nil || data.Version != "2.1" ||
			!slices.Equal(data.Protocols, []string{"activitypub"}) || data.Software.Name != "solitudes" ||
			data.Usage.Users.Total == nil || *data.Usage.Users.Total != users || data.Usage.LocalPosts == nil || *data.Usage.LocalPosts != posts ||
			strings.Contains(out.Body.String(), "restricted-") || strings.Contains(out.Body.String(), s.author.Email) {
			t.Fatalf("NodeInfo want %d users, %d posts: %d %s", users, posts, out.Code, out.Body)
		}
	}
	check(2, 1)
	if err := s.db.Model(&s.post).Update("visibility", model.VisibilityPrivate).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.reader).Update("disabled_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&s.author).Update("username", nil).Error; err != nil {
		t.Fatal(err)
	}
	check(0, 0)
	config := *solitudes.System.Config()
	config.Federation.ActivityPubDisabled = true
	solitudes.System.SetConfig(&config)
	for _, path := range []string{discovery, info} {
		if out := get(path); out.Code != 503 || out.Header().Get("Retry-After") != "60" || strings.Contains(out.Body.String(), "activitypub") {
			t.Errorf("paused %s: %d %s", path, out.Code, out.Body)
		}
	}
}
