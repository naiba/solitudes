//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/sync/singleflight"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/internal/theme"
)

func TestPostgresBundledMenusWorkWithoutCustomPages(t *testing.T) {
	themes, err := theme.LoadThemes("../resource/themes")
	if err != nil {
		t.Fatal(err)
	}
	for _, meta := range themes.Site {
		t.Run(meta.ID, func(t *testing.T) {
			site := newFollowingTestSite(t, meta.ID)
			if err := site.db.AutoMigrate(&model.OIDCCryptoKey{}, &model.OIDCSigningKey{}, &model.FeedVisit{}, &model.OperationDay{}); err != nil {
				t.Fatal(err)
			}
			solitudes.System.SafeCache = new(singleflight.Group)
			cfg := solitudes.System.Config()
			model.SyncThemeConfig(cfg, themes)
			previous := activeOIDCProvider
			t.Cleanup(func() { activeOIDCProvider = previous })
			app := newApp()
			for key, value := range cfg.Site.ThemeConfig {
				if !strings.HasSuffix(key, "menus") {
					continue
				}
				// Exercise the actual routes as a guest. A valid slug can still
				// point to a page that the site owner has never published.
				for _, entry := range value.([]any) {
					link := entry.(map[string]any)["link"].(string)
					if !strings.HasPrefix(link, "/") {
						continue
					}
					w := httptest.NewRecorder()
					app.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://example.test"+canonicalPath(link), nil))
					if w.Code != http.StatusOK {
						t.Errorf("%s links to %q, got HTTP %d on a site without custom pages", key, link, w.Code)
					}
				}
				cfg.Site.ThemeConfig[key] = []any{map[string]any{"link": "/about", "name": "About"}}
				model.SyncThemeConfig(cfg, themes)
				entries := cfg.Site.ThemeConfig[key].([]any)
				if len(entries) != 1 || entries[0].(map[string]any)["link"] != "/about" {
					t.Errorf("synchronization replaced the site's own %s: %v", key, entries)
				}
			}
		})
	}
}
