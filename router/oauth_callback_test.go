//go:build !postgres_test

package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress/egresstest"
)

func TestOAuthCallbackProxyFailureConsumesStateWithoutRejectingIdentity(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	if err := db.Exec("CREATE TABLE o_auth_attempts (id TEXT PRIMARY KEY, state_hash TEXT, provider TEXT, verifier TEXT, nonce TEXT, account_id TEXT, return_to TEXT, expires_at datetime, created_at datetime)").Error; err != nil {
		t.Fatal(err)
	}
	auth := &solitudes.System.Config().Auth
	auth.GitHub.ClientID, auth.GitHub.ClientSecret = "github-client", "local-secret"
	auth.Google.ClientID, auth.Google.ClientSecret = "google-client", "local-secret"
	proxy := egresstest.Use(t, nil, func(string) bool { return false })
	app := newTestRouter()
	app.Get("/auth/{provider}/callback", oauthCallback)
	for provider, host := range map[string]string{"github": "github.com:443", "google": "oauth2.googleapis.com:443"} {
		state := strings.Repeat("a", 64)
		if err := db.Create(&model.OAuthAttempt{ID: provider, Provider: provider, StateHash: secretHash(state), ExpiresAt: time.Now().Add(time.Minute)}).Error; err != nil {
			t.Fatal(err)
		}
		snapshot := operationSnapshot()
		before := len(proxy.Targets())
		for _, want := range []int{503, 400} {
			r := httptest.NewRequest("GET", "/auth/"+provider+"/callback?state="+state+"&code=local-code", nil)
			r.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: state})
			w := httptest.NewRecorder()
			app.ServeHTTP(w, r)
			if w.Code != want || strings.Contains(w.Body.String(), "local-") {
				t.Errorf("%s: status %d, want %d, body %q", provider, w.Code, want, w.Body.String())
			}
		}
		if c := operationSnapshot(); c.ProviderUnavailable != snapshot.ProviderUnavailable+1 || c.IdentityRejected != snapshot.IdentityRejected || c.IdentityVerified != snapshot.IdentityVerified {
			t.Errorf("misclassified exchange or counted a replay: %+v", c)
		}
		if got := proxy.Targets()[before:]; len(got) != 1 || got[0] != host {
			t.Errorf("%s exchange attempts %v, want just one", provider, got)
		}
	}
	for _, table := range []string{"accounts", "external_identities", "login_sessions", "o_auth_attempts"} {
		var n int64
		if err := db.Table(table).Count(&n).Error; err != nil || n != 0 {
			t.Errorf("%s count %d: %v", table, n, err)
		}
	}
}

func TestOAuthProviderFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		err         error
		unavailable bool
	}{
		{nil, false}, {errors.New("OIDC nonce mismatch"), false},
		{errors.New("GitHub has no verified primary email"), false},
		{fmt.Errorf("exchange: %w", context.DeadlineExceeded), true},
		{&oauth2.RetrieveError{Response: &http.Response{StatusCode: 400}, ErrorCode: "invalid_grant"}, false},
		{&oauth2.RetrieveError{Response: &http.Response{StatusCode: 429}}, true},
		{&oauth2.RetrieveError{Response: &http.Response{StatusCode: 502}}, true},
		{&oauth2.RetrieveError{ErrorCode: "temporarily_unavailable"}, true},
	} {
		if got := providerUnavailable(tc.err); got != tc.unavailable {
			t.Errorf("%v: unavailable=%t", tc.err, got)
		}
	}
	for _, code := range []int{200, 401, 408, 429, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			fmt.Fprint(w, "{}")
		}))
		err := oauthGetJSON(context.Background(), server.Client(), server.URL, "local-token", &struct{}{})
		server.Close()
		if (err == nil) != (code == 200) || providerUnavailable(err) != (code == 408 || code == 429 || code == 503) {
			t.Errorf("profile status %d: %v", code, err)
		}
	}
}

func TestOAuthRedirectsProtectCredentialsAndAllowDiscovery(t *testing.T) {
	client := loginProviderClient()
	defer client.CloseIdleConnections()
	for _, tc := range []struct {
		method, target string
		bearer, allow  bool
	}{
		{"POST", "https://issuer.example/token", false, false},
		{"GET", "https://issuer.example/userinfo", true, false},
		{"GET", "http://issuer.example/discovery", false, false},
		{"GET", "https://issuer.example/discovery", false, true},
	} {
		original := httptest.NewRequest(tc.method, "https://issuer.example/start", nil)
		if tc.bearer {
			original.Header.Set("Authorization", "Bearer local-token")
		}
		next := httptest.NewRequest("GET", tc.target, nil)
		if err := client.CheckRedirect(next, []*http.Request{original}); (err == nil) != tc.allow {
			t.Errorf("%s to %s with bearer=%t: %v", tc.method, tc.target, tc.bearer, err)
		}
	}
}
