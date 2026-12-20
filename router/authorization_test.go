package router

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestMediaDeleteRequiresLoginAndSameOrigin(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("data/upload", 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join("data/upload", "photo.jpg")
	if err := os.WriteFile(file, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) {
		if token == "valid-token" {
			return &model.Account{Role: model.RoleAdmin}, nil
		}
		return nil, errNoAccount
	}
	cfg := &model.Config{}
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(cfg)
	ledger := useAuditLedger(t)
	for _, ddl := range []string{
		"CREATE TABLE articles (id TEXT PRIMARY KEY, title TEXT, slug TEXT, content TEXT, version INTEGER)",
		"CREATE TABLE article_histories (article_id TEXT, content TEXT, version INTEGER)",
	} {
		if err := ledger.Exec(ddl).Error; err != nil {
			t.Fatal(err)
		}
	}
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Delete("/admin/media", requireAccount, requireAdmin, mediaHandler)

	for _, tc := range []struct {
		name, token, origin string
		want                int
		deleted             bool
	}{
		{"anonymous", "", "http://example.com", http.StatusFound, false},
		{"invalid token", "not-valid", "http://example.com", http.StatusFound, false},
		{"cross origin", "valid-token", "https://evil.example", http.StatusForbidden, false},
		{"missing origin", "valid-token", "", http.StatusForbidden, false},
		{"authorized", "valid-token", "http://example.com", http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodDelete, "/admin/media?name=photo.jpg", nil)
			req.Host = "example.com"
			req.Header.Set("Host", "example.com")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.token != "" {
				req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: tc.token})
			}
			resp, err := testRequest(app, req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			_, err = os.Stat(file)
			if tc.deleted != os.IsNotExist(err) {
				t.Fatalf("file existence mismatch: %v", err)
			}
			// Only the deletion that happened is on record.
			if actions := auditedActions(t, ledger, "photo.jpg"); tc.deleted != (len(actions) == 1 && actions[0] == "media.delete") {
				t.Fatalf("audit after %s: %v", tc.name, actions)
			}
		})
	}
}

func TestExpiredAdminTokenCannotDeleteMedia(t *testing.T) {
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) { return nil, errNoAccount }
	cfg := &model.Config{}
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(cfg)
	app := newTestRouter()
	app.Use(auth)
	app.Delete("/admin/media", requireAccount, requireAdmin, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		return writeStatus(writer, http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodDelete, "/admin/media", nil)
	req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "expired"})
	resp, err := testRequest(app, req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expired token status = %d, want 302", resp.StatusCode)
	}
}

func TestAccountRolesRestrictPublishingAndAdministration(t *testing.T) {
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) {
		switch token {
		case "admin":
			return &model.Account{Role: model.RoleAdmin}, nil
		case "editor":
			return &model.Account{Role: model.RoleEditor}, nil
		case "user":
			return &model.Account{Role: model.RoleUser}, nil
		}
		return nil, errNoAccount
	}
	app := newTestRouter()
	app.Use(auth)
	app.Get("/account/publish", requireAccount, requirePublishRole, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		return writeStatus(writer, http.StatusOK)
	})
	app.Get("/admin/users", requireAccount, requireAdmin, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		return writeStatus(writer, http.StatusOK)
	})
	for _, tc := range []struct {
		role, path string
		status     int
	}{
		{"admin", "/account/publish", http.StatusOK},
		{"admin", "/admin/users", http.StatusOK},
		{"editor", "/account/publish", http.StatusOK},
		{"editor", "/admin/users", http.StatusForbidden},
		{"user", "/account/publish", http.StatusForbidden},
		{"user", "/admin/users", http.StatusForbidden},
		{"", "/account/publish", http.StatusFound},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.role != "" {
			req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: tc.role})
		}
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s: got %d, want %d", tc.role, tc.path, resp.StatusCode, tc.status)
		}
	}
}

// Exercise the actual handlers, both behind the /admin route guard and by
// themselves. A logged-in member must never gain write access by guessing a
// URL, supplying another article ID, or sending a malformed request body.
func TestArticleHandlersRejectMembersAndAnonymousRequests(t *testing.T) {
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) {
		if token == "member" {
			return &model.Account{ID: "10000000-0000-4000-8000-000000000001", Role: model.RoleUser}, nil
		}
		return nil, errNoAccount
	}
	app := newTestRouter()
	app.Use(auth)
	admin := app.Group("/admin/", requireAccount, requireAdmin)
	admin.Get("/publish", publish)
	admin.Post("/publish", publishHandler)
	admin.Get("/articles", manageArticle)
	admin.Delete("/articles", deleteArticle)
	admin.Post("/upload", upload)
	// This second set deliberately omits the route guards to verify the defense
	// in depth in the handlers, not only the route-group middleware.
	app.Get("/direct/publish", publish)
	app.Post("/direct/publish", publishHandler)
	app.Get("/direct/articles", manageArticle)
	app.Delete("/direct/articles", deleteArticle)
	app.Post("/direct/upload", upload)

	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/publish?id=10000000-0000-4000-8000-000000000002"},
		{http.MethodPost, "/publish"},
		{http.MethodGet, "/articles?page=invalid"},
		{http.MethodDelete, "/articles?id=10000000-0000-4000-8000-000000000002"},
		{http.MethodPost, "/upload"},
	} {
		for _, prefix := range []string{"/admin", "/direct"} {
			for _, token := range []string{"member", ""} {
				name := tc.method + " " + prefix + tc.path + " token=" + token
				t.Run(name, func(t *testing.T) {
					req := httptest.NewRequest(tc.method, prefix+tc.path, nil)
					if token != "" {
						req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
					}
					resp, err := testRequest(app, req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					want := http.StatusForbidden
					if token == "" && prefix == "/admin" {
						want = http.StatusFound
					}
					if resp.StatusCode != want {
						t.Fatalf("status = %d, want %d", resp.StatusCode, want)
					}
				})
			}
		}
	}
}
