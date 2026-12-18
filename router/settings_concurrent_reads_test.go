package router

import (
	"encoding/json"
	"gopkg.in/yaml.v3"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/translator"
)

// Observe the running snapshot while Save marshals a candidate.
type settingsSaveProbe struct{ observed *atomic.Bool }

func (p settingsSaveProbe) MarshalYAML() (any, error) {
	if solitudes.System.Config().Site.SpaceName == "Unsaved" {
		p.observed.Store(true)
	}
	return "checked", nil
}

// Pages are served while an administrator saves settings and switches
// themes. Saving wrote the running configuration over in place, and the
// theme switch replaced the templates and translations, while other
// requests read them: a reader could see a half-written value. Run with
// -race, which reports the unsynchronized access.
func TestPagesAreServedWhileSettingsAndThemesChange(t *testing.T) {
	t.Chdir(t.TempDir())
	previousSystem, previousEngine, previousTranslations, previousAdminTranslations := solitudes.System, globalDynamicEngine.engine, translator.Trans, translator.AdminTrans
	t.Cleanup(func() {
		solitudes.System = previousSystem
		globalDynamicEngine.engine = previousEngine
		translator.Trans, translator.AdminTrans = previousTranslations, previousAdminTranslations
	})
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("resource/themes/site/cactus/metadata.json", `{"id":"cactus"}`)
	write("resource/themes/site/cactus/templates/marker.html", `{{define "site/marker"}}{{.Conf.Site.SpaceName}}{{end}}`)
	for _, name := range []string{"default", "custom-admin"} {
		root := filepath.Join("resource", "themes", "admin", name)
		write(filepath.Join(root, "metadata.json"), `{"id":"`+name+`","name":"`+name+`"}`)
		write(filepath.Join(root, "templates", "marker.html"), `{{define "admin/marker"}}`+name+`|{{.Tr.T "switch_marker"}}{{end}}`)
		write(filepath.Join(root, "translations", "en.json"), `[{"locale":"en","key":"switch_marker","trans":"`+name+`-en"}]`)
	}
	config := &model.Config{ConfigFilePath: "config.yml"}
	config.Site.Theme, config.Admin.Theme, config.Site.SpaceName = "cactus", "default", "Before"
	config.Site.ThemeConfig = map[string]interface{}{"retained": "site-value"}
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(config)
	if err := LoadTemplates(); err != nil {
		t.Fatal(err)
	}
	app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine})
	app.Use(trans, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, &model.Account{Role: model.RoleAdmin})
		return nil
	})
	app.Post("/admin/settings", requireAdmin, settingsHandler)
	app.Get("/admin/marker", requireAdmin, func(writer http.ResponseWriter, httpRequest *http.Request) error {
		return renderPage(writer, httpRequest, http.StatusOK, "admin/marker", injectSiteData(writer, httpRequest, viewData{}))
	})
	app.Get("/site-marker", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		return renderPage(writer, httpRequest, http.StatusOK, "site/marker", injectSiteData(writer, httpRequest, viewData{}))
	})
	serve := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Language", "en")
		recorder := httptest.NewRecorder()
		app.ServeHTTP(recorder, req)
		result, _ := io.ReadAll(recorder.Result().Body)
		return recorder.Code, string(result)
	}

	var stop atomic.Bool
	var readers sync.WaitGroup
	unexpected := make(chan string, 8)
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for !stop.Load() {
				if status, body := serve(http.MethodGet, "/site-marker", ""); status != http.StatusOK || body != "Before" && body != "After" {
					select {
					case unexpected <- "site page: " + body:
					default:
					}
				}
				if status, body := serve(http.MethodGet, "/admin/marker", ""); status != http.StatusOK || body != "default|default-en" && body != "custom-admin|custom-admin-en" {
					select {
					case unexpected <- "admin page: " + body:
					default:
					}
				}
			}
		}()
	}
	for _, change := range []settingsRequest{
		{AdminTheme: "custom-admin", SiteTitle: "Before"}, {AdminTheme: "custom-admin", SiteTitle: "After"},
		{AdminTheme: "default", SiteTitle: "After"}, {AdminTheme: "default", SiteTitle: "Before"}, {AdminTheme: "custom-admin", SiteTitle: "After"},
	} {
		body, _ := json.Marshal(change)
		if status, result := serve(http.MethodPost, "/admin/settings", string(body)); status != http.StatusOK {
			stop.Store(true)
			readers.Wait()
			t.Fatalf("save settings %+v: %d %s", change, status, result)
		}
	}
	stop.Store(true)
	readers.Wait()
	close(unexpected)
	for message := range unexpected {
		t.Errorf("unexpected answer while settings changed: %s", message)
	}
	var premature atomic.Bool
	probe := solitudes.System.Config().Clone()
	probe.Site.ThemeConfig["probe"] = settingsSaveProbe{&premature}
	solitudes.System.SetConfig(probe)
	if code, _ := serve(http.MethodPost, "/admin/settings", `{"site_title":"Unsaved"}`); code != 200 || premature.Load() {
		t.Errorf("candidate published before save: %v status %d", premature.Load(), code)
	}
	start := make(chan struct{})
	results := make(chan int, 2)
	for _, body := range []string{`{"upload_limit_mb":13}`, `{"image_cache_limit_mb":173}`} {
		go func() { <-start; status, _ := serve(http.MethodPost, "/admin/settings", body); results <- status }()
	}
	close(start)
	for range 2 {
		if status := <-results; status != 200 {
			t.Errorf("save %d", status)
		}
	}
	var disk model.Config
	raw, err := os.ReadFile(config.ConfigFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*model.Config{&disk, solitudes.System.Config()} {
		if c.Limits.UploadMB != 13 || c.Limits.ImageCacheMB != 173 {
			t.Errorf("lost concurrent settings: %+v", c.Limits)
		}
	}
	if got := solitudes.System.Config().Admin.Theme; got != "custom-admin" {
		t.Fatalf("admin theme %q after the last change", got)
	}
}
