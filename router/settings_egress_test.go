package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

func postSettingsJSON(t *testing.T, app *testHTTPRouter, fields map[string]any) int {
	t.Helper()
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(fields); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/settings", &body)
	request.Header.Set("Content-Type", "application/json")
	response, err := testRequest(app, request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

func savedEgressProxy(t *testing.T, cfg *model.Config) string {
	t.Helper()
	data, err := os.ReadFile(cfg.ConfigFilePath)
	if err != nil {
		t.Fatal(err)
	}
	var saved model.Config
	if err := yaml.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	return saved.Egress.Proxy
}

// The proxy setting is checked before anything is saved, applied to
// outgoing requests as soon as it is saved, kept when a form leaves it
// out, and removed (stopping outgoing requests) when sent empty.
func TestSettingsEgressProxyIsValidatedAppliedAndKept(t *testing.T) {
	app, cfg, _ := settingsAccountFixture(t)
	t.Cleanup(func() { egress.Configure("") })
	egress.Configure("")

	for _, invalid := range []string{"ftp://proxy.example:21", "socks5://proxy.example", "not a proxy", "http://proxy.example:99999", "http://proxy.example:8080/path"} {
		if status := postSettingsJSON(t, app, map[string]any{"egress_proxy": invalid}); status != http.StatusBadRequest {
			t.Errorf("proxy %q: status %d, want 400", invalid, status)
		}
		if cfg.Egress.Proxy != "" || egress.Configured() {
			t.Fatalf("an invalid proxy %q changed the running configuration", invalid)
		}
	}

	if status := postSettingsJSON(t, app, map[string]any{"egress_proxy": "  socks5://user:pass@proxy.example:1080  "}); status != http.StatusOK {
		t.Fatalf("valid proxy: status %d", status)
	}
	if solitudes.System.Config().Egress.Proxy != "socks5://user:pass@proxy.example:1080" || savedEgressProxy(t, cfg) != solitudes.System.Config().Egress.Proxy || !egress.Configured() {
		t.Fatalf("valid proxy not saved and applied: running %q, saved %q, configured %v", solitudes.System.Config().Egress.Proxy, savedEgressProxy(t, cfg), egress.Configured())
	}

	// A form without the field (an older page, a script) keeps the proxy.
	if status := postSettingsJSON(t, app, map[string]any{"site_title": "Other change"}); status != http.StatusOK {
		t.Fatalf("save without proxy field: status %d", status)
	}
	if solitudes.System.Config().Egress.Proxy != "socks5://user:pass@proxy.example:1080" || !egress.Configured() {
		t.Fatalf("saving other settings dropped the proxy: %q", solitudes.System.Config().Egress.Proxy)
	}

	if status := postSettingsJSON(t, app, map[string]any{"egress_proxy": ""}); status != http.StatusOK {
		t.Fatalf("clear proxy: status %d", status)
	}
	if solitudes.System.Config().Egress.Proxy != "" || savedEgressProxy(t, cfg) != "" || egress.Configured() {
		t.Fatalf("clearing the proxy left it in use: running %q, configured %v", solitudes.System.Config().Egress.Proxy, egress.Configured())
	}
}

// Testing the proxy is a diagnostic: a missing or malformed proxy is the
// answer (200, ok false), not a failed request, so it adds nothing to the
// security audit. Each test used to leave an audit entry.
func TestEgressProxyTestRequiresAProxy(t *testing.T) {
	app, cfg, _ := settingsAccountFixture(t)
	app.Post("/admin/settings/egress-test", requireAdmin, testEgressProxy)
	cfg.Egress.Proxy = ""
	for _, form := range []url.Values{{}, {"egress_proxy": {"ftp://proxy.example:21"}}} {
		request := httptest.NewRequest(http.MethodPost, "/admin/settings/egress-test", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := testRequest(app, request)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		decodeErr := json.NewDecoder(response.Body).Decode(&result)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || decodeErr != nil || result.OK || result.Error == "" {
			t.Errorf("proxy test with %v: status %d, result %+v, %v", form, response.StatusCode, result, decodeErr)
		}
	}
}

func configureAccountTestProxy(t *testing.T, config *model.Config, address string) {
	t.Helper()
	config.Egress.Proxy = address
	if err := egress.Configure(address); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { egress.Configure("") })
}

func invalidAccountTestProxy(t *testing.T) {
	t.Helper()
	configureAccountTestProxy(t, solitudes.System.Config(), "")
	solitudes.System.Config().Egress.Proxy = "http://proxy.example"
	if egress.Configure(solitudes.System.Config().Egress.Proxy) == nil || egress.Configured() {
		t.Fatal("invalid proxy accepted")
	}
}
