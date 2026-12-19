package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

type themeStaticTestViews struct{}

func (themeStaticTestViews) Load() error { return nil }

func (themeStaticTestViews) Render(w io.Writer, name string, _ interface{}, _ ...string) error {
	_, err := io.WriteString(w, name)
	return err
}

func newThemeStaticTestApp(t *testing.T) *testHTTPRouter {
	t.Helper()

	previous := solitudes.System
	site, admin := translator.Catalogs()
	t.Cleanup(func() {
		translator.Publish(site, admin)
		solitudes.System = previous
	})
	cfg := &model.Config{}
	cfg.Site.Theme = "cactus"
	cfg.Site.ThemeConfig = map[string]interface{}{}
	cfg.Admin.Theme = "default"
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(cfg)
	// Load real 404 translations before moving to the isolated asset tree.
	t.Chdir("..")
	translator.Reload(cfg.Site.Theme, cfg.Admin.Theme)
	t.Chdir(t.TempDir())

	app := newTestRouter(testHTTPOptions{Views: themeStaticTestViews{}})
	app.Use(trans, auth)
	app.Get("/static/:kind/:theme/*", themeStaticHandler)
	return app
}

func writeThemeStaticTestFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatalf("create fixture directory: %v", err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}
}

func TestThemeStaticHandlerServesThemeAsset(t *testing.T) {
	app := newThemeStaticTestApp(t)
	writeThemeStaticTestFile(t, "resource/themes/site/cactus/static/css/main.css", "body { color: #123; }")

	req := httptest.NewRequest(http.MethodGet, "/static/site/cactus/css/main.css", nil)
	resp, err := testRequest(app, req)
	if err != nil {
		t.Fatalf("request theme asset: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d, body = %q", resp.StatusCode, http.StatusOK, body)
	}
	if string(body) != "body { color: #123; }" {
		t.Fatalf("body = %q", body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=2592000" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := resp.Header.Get("Content-Type"); !strings.Contains(got, "text/css") {
		t.Fatalf("Content-Type = %q, want text/css", got)
	}
}

func TestThemeStaticHandlerBlocksTraversalOutsideThemeRoot(t *testing.T) {
	app := newThemeStaticTestApp(t)
	const secretConfig = "database: postgres://secret.example/solitudes"
	writeThemeStaticTestFile(t, "resource/themes/site/cactus/static/css/main.css", "body {}")
	writeThemeStaticTestFile(t, "data/conf.yml", secretConfig)

	req := httptest.NewRequest(http.MethodGet, "/static/site/cactus/../../../../../data/conf.yml", nil)
	resp, err := testRequest(app, req)
	if err != nil {
		t.Fatalf("request traversal path: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want %d, body = %q", resp.StatusCode, http.StatusNotFound, body)
	}
	if strings.Contains(string(body), secretConfig) {
		t.Fatalf("traversal response leaked config: %q", body)
	}
}

func TestThemeStaticHandlerRejectsInvalidThemeNameAndSymlink(t *testing.T) {
	app := newThemeStaticTestApp(t)
	writeThemeStaticTestFile(t, "resource/themes/site/cactus/static/css/main.css", "safe")
	writeThemeStaticTestFile(t, "data/conf.yml", "secret config")
	if err := os.Symlink(filepath.Join("..", "..", "..", "..", "..", "data", "conf.yml"),
		"resource/themes/site/cactus/static/config.css"); err != nil {
		t.Fatal(err)
	}
	for _, requestPath := range []string{
		"/static/site/%2e%2e/css/main.css",
		"/static/site/cactus/config.css",
		"/static/admin/%2e%2e/css/main.css",
	} {
		t.Run(requestPath, func(t *testing.T) {
			resp, err := testRequest(app, httptest.NewRequest(http.MethodGet, requestPath, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), "secret config") {
				t.Fatalf("status = %d, body = %q", resp.StatusCode, body)
			}
		})
	}
}

func TestThemePreviewRejectsTraversalAndSymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	writeThemeStaticTestFile(t, "resource/themes/site/cactus/screenshot.png", "preview")
	writeThemeStaticTestFile(t, "data/conf.yml", "secret config")
	app := newTestRouter()
	app.Get("/admin/theme/preview/:kind/:name", themePreview)
	for _, requestPath := range []string{
		"/admin/theme/preview/site/cactus",
		"/admin/theme/preview/site/%2e%2e",
		"/admin/theme/preview/site/%2e%2e%2f%2e%2e",
	} {
		resp, err := testRequest(app, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if requestPath == "/admin/theme/preview/site/cactus" && resp.StatusCode != http.StatusOK {
			t.Fatalf("valid preview status = %d", resp.StatusCode)
		}
		if requestPath != "/admin/theme/preview/site/cactus" && resp.StatusCode == http.StatusOK {
			t.Fatalf("traversal preview status = %d", resp.StatusCode)
		}
	}
	if err := os.Remove("resource/themes/site/cactus/screenshot.png"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "..", "data", "conf.yml"),
		"resource/themes/site/cactus/screenshot.png"); err != nil {
		t.Fatal(err)
	}
	resp, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/admin/theme/preview/site/cactus", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("symlink preview status = %d, want 404", resp.StatusCode)
	}
}

func TestThemePreviewUsesSameRootResourceForBothKinds(t *testing.T) {
	t.Chdir(t.TempDir())
	app := newTestRouter()
	app.Get("/preview/:kind/:name", themePreview)
	writeThemeStaticTestFile(t, "data/conf.yml", "private configuration")
	for _, kind := range []string{"site", "admin"} {
		t.Run(kind, func(t *testing.T) {
			root := filepath.Join("resource", "themes", kind, "sample")
			writeThemeStaticTestFile(t, filepath.Join(root, "screenshot.png"), kind+" preview")
			for _, name := range []string{"sample", "missing", "%2e%2e", "%2e%2e%2fsample"} {
				response, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/preview/"+kind+"/"+name, nil))
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				if name == "sample" {
					if response.StatusCode != 200 || string(body) != kind+" preview" || !strings.Contains(response.Header.Get("Content-Type"), "image/png") {
						t.Fatalf("invalid %s preview: %d %s", kind, response.StatusCode, body)
					}
				} else if response.StatusCode != 404 {
					t.Fatalf("invalid preview allowed: %s", name)
				}
			}
			file := filepath.Join(root, "screenshot.png")
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join("..", "..", "..", "..", "data", "conf.yml"), file); err != nil {
				t.Fatal(err)
			}
			response, err := testRequest(app, httptest.NewRequest(http.MethodGet, "/preview/"+kind+"/sample", nil))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != 404 || strings.Contains(string(body), "private configuration") {
				t.Fatal("preview symlink leaked external content")
			}
		})
	}
}
