package router

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func settingsAccountFixture(t *testing.T) (*testHTTPRouter, *model.Config, *model.Account) {
	t.Helper()
	t.Chdir(t.TempDir())
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	for _, theme := range []struct{ kind, id string }{{"site", "cactus"}, {"admin", "default"}} {
		dir := filepath.Join("resource", "themes", theme.kind, theme.id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"id":"`+theme.id+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("current-test-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{ConfigFilePath: "settings.yml"}
	cfg.Site.Theme, cfg.Admin.Theme = "cactus", "default"
	account := &model.Account{Email: "actual-admin@example.test", Nickname: "Actual administrator", PasswordHash: string(hash), Role: model.RoleAdmin}
	solitudes.System = (&solitudes.SysVariable{}).WithConfig(cfg)
	app := newTestRouter()
	app.Use(func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, account)
		return nil
	})
	app.Post("/admin/settings", requireAdmin, settingsHandler)
	return app, cfg, account
}

func submitSettingsWithAccountFields(t *testing.T, app *testHTTPRouter, encoding string) {
	t.Helper()
	fields := map[string]string{"site_title": "Saved site settings"}
	if encoding != "without-account-fields" {
		// Even a correct current password must not turn site settings into a
		// second account mutation endpoint.
		fields["nickname"] = "Injected nickname"
		fields["email"] = "injected@example.test"
		fields["old_password"] = "current-test-password"
		fields["new_password"] = "injected-new-password"
	}
	var body bytes.Buffer
	var contentType string
	switch encoding {
	case "form":
		values := url.Values{}
		for key, value := range fields {
			values.Set(key, value)
		}
		body.WriteString(values.Encode())
		contentType = "application/x-www-form-urlencoded"
	case "multipart":
		writer := multipart.NewWriter(&body)
		for key, value := range fields {
			if err := writer.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		contentType = writer.FormDataContentType()
	default:
		if err := json.NewEncoder(&body).Encode(fields); err != nil {
			t.Fatal(err)
		}
		contentType = "application/json"
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/settings", &body)
	req.Header.Set("Content-Type", contentType)
	resp, err := testRequest(app, req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save settings: status %d", resp.StatusCode)
	}
}

func TestSettingsCannotModifyCurrentAccount(t *testing.T) {
	app, cfg, account := settingsAccountFixture(t)
	originalAccount := *account
	for _, encoding := range []string{"json", "form", "multipart", "without-account-fields"} {
		t.Run(encoding, func(t *testing.T) {
			submitSettingsWithAccountFields(t, app, encoding)
			if account.Email != originalAccount.Email || account.Nickname != originalAccount.Nickname || account.PasswordHash != originalAccount.PasswordHash {
				t.Fatal("site settings modified account data")
			}
			data, err := os.ReadFile(cfg.ConfigFilePath)
			if err != nil {
				t.Fatal(err)
			}
			var saved model.Config
			if err := yaml.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "\nuser:") || strings.Contains(string(data), "configfilepath:") || saved.Site.SpaceName != "Saved site settings" {
				t.Fatal("saved configuration contains account/runtime data or failed to apply site settings")
			}
		})
	}
}

func TestSystemNotificationSettings(t *testing.T) {
	app, cfg, account := settingsAccountFixture(t)
	for _, tc := range []struct {
		body                  string
		emailOff, telegramOff bool
	}{
		{"site_title=Site", false, false},
		{"system_email=false&system_telegram=true", true, false},
		{"site_title=Site", true, false},
		{"system_telegram=false", true, true},
		{"system_email=true", false, true},
	} {
		req := httptest.NewRequest(http.MethodPost, "/admin/settings", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("settings save failed: %d", resp.StatusCode)
		}
		data, err := os.ReadFile(cfg.ConfigFilePath)
		if err != nil {
			t.Fatal(err)
		}
		var saved model.Config
		if err := yaml.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		for _, value := range []*model.Config{&saved, solitudes.System.Config()} {
			if value.SystemEmailDisabled != tc.emailOff || value.SystemTelegramDisabled != tc.telegramOff || account.NotificationChannels != nil {
				t.Errorf("system switches lost or changed personal settings after %q", tc.body)
			}
		}
	}
}
