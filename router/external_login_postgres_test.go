//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func TestPostgresExternalLoginEntryPoints(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.OAuthAttempt{}); err != nil {
		t.Fatal(err)
	}
	s.pages.Get("/admin/auth/providers", requireAdmin, loginProvidersPage)
	s.pages.Get("/register", guestRequired, registerPage)
	s.pages.Get("/auth/{provider}", guestRequired, beginOAuthLogin)
	s.pages.Post("/auth/{provider}/link", requireAccount, beginOAuthLink)
	s.pages.Get("/auth/{provider}/callback", oauthCallback)
	cfg := solitudes.System.Config()
	cfg.Auth.GitHub.ClientID, cfg.Auth.GitHub.ClientSecret = "public-app-id", "secret-not-for-display"
	cfg.Auth.Google.ClientID, cfg.Auth.Google.ClientSecret = "second-app-id", "another-private-value"
	if code, body, _ := s.page(t, "GET", "/admin/auth/providers", "reader-session", nil); code != 403 || strings.Contains(body, "public-app-id") {
		t.Errorf("editor settings: %d", code)
	}
	if code, body, _ := s.page(t, "GET", "/admin/auth/providers", "author-session", nil); code != 200 || !strings.Contains(body, "https://example.test/auth/github/callback") || !strings.Contains(body, "public-app-id") || strings.Contains(body, cfg.Auth.GitHub.ClientSecret) || strings.Contains(body, cfg.Auth.Google.ClientSecret) {
		t.Errorf("provider settings exposed secret or missing callback, status %d", code)
	}
	rec := accountRequest(s, "GET", "/register?return_to=%2Faccount", "", "", "")
	doc, err := goquery.NewDocumentFromReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("registration response %d, cache %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if doc.Find(`[data-testid="register-submit"][disabled], [data-testid="resend-submit"][disabled]`).Length() != 2 {
		t.Error("registration and resending must be disabled without SMTP")
	}
	for _, provider := range []string{"github", "google"} {
		href, ok := doc.Find(`a[href^="/auth/` + provider + `?"]`).Attr("href")
		u, err := url.Parse(href)
		if !ok || err != nil || u.Query().Get("return_to") != "/account" {
			t.Errorf("missing %s login or lost return path", provider)
		}
	}
	for _, tc := range []struct{ provider, method, suffix, session, returnTo, host string }{
		{"github", "GET", "", "", "/account", "github.com"},
		{"google", "POST", "/link", "reader-session", "//elsewhere.example", "accounts.google.com"},
	} {
		path := "/auth/" + tc.provider + tc.suffix + "?return_to=" + url.QueryEscape(tc.returnTo)
		rec := accountRequest(s, tc.method, path, tc.session, "", "")
		u, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || rec.Code != 302 || u.Scheme != "https" || u.Host != tc.host {
			t.Fatalf("provider redirect %d %v", rec.Code, err)
		}
		q := u.Query()
		state := q.Get("state")
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 || len(state) != 64 || cookies[0].Value != state || cookies[0].Name != oauthStateCookie || cookies[0].Path != "/auth/" || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].MaxAge != 600 {
			t.Fatal("invalid OAuth challenge cookie")
		}
		var attempt model.OAuthAttempt
		if err := s.db.Take(&attempt, "state_hash=?", secretHash(state)).Error; err != nil {
			t.Fatal(err)
		}
		if attempt.Provider != tc.provider || attempt.Verifier == "" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != oauth2.S256ChallengeFromVerifier(attempt.Verifier) || q.Has("client_secret") || q.Get("redirect_uri") != "https://example.test/auth/"+tc.provider+"/callback" || time.Until(attempt.ExpiresAt) <= 0 {
			t.Error("provider, callback, expiry or PKCE mismatch")
		}
		if tc.session == "" {
			if attempt.AccountID != nil || attempt.ReturnTo != "/account" {
				t.Error("login was treated as account linking or lost return path")
			}
		} else if attempt.AccountID == nil || *attempt.AccountID != s.reader.ID || attempt.ReturnTo != "" {
			t.Error("linking attempt lost owner or accepted external return path")
		}
		cb := "/auth/" + tc.provider + "/callback?error=access_denied&state=" + state
		if res := accountRequest(s, "GET", cb, tc.session, "", "", cookies[0]); res.Code != 400 {
			t.Errorf("denied authorization: %d", res.Code)
		}
		var n int64
		if err := s.db.Model(&model.OAuthAttempt{}).Count(&n).Error; err != nil || n != 0 {
			t.Fatalf("declined state persisted: %d %v", n, err)
		}
	}
}

func TestPostgresOIDCClientCreationAndKeyRotation(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.OIDCClient{}, &model.OIDCSigningKey{}, &model.OIDCCryptoKey{}); err != nil {
		t.Fatal(err)
	}
	s.pages.Post("/account/oidc/clients", requireAccount, createOIDCClient)
	s.pages.Post("/admin/oidc/clients", requireAdmin, createOIDCClient)
	s.pages.Post("/admin/oidc/keys/rotate", requireAdmin, rotateOIDCKeys)
	form := url.Values{"name": {"Reading app"}, "homepage_url": {"https://reader.example/"}, "redirect_uris": {"https://reader.example/callback"}}
	duplicate := form.Get("redirect_uris")
	form.Set("redirect_uris", duplicate+"\n"+duplicate)
	if code, _, _ := s.page(t, "POST", "/account/oidc/clients", "reader-session", form); code != 400 {
		t.Errorf("duplicate redirects %d", code)
	}
	form.Set("redirect_uris", duplicate)
	for _, tc := range []struct {
		path, session, owner string
		public               bool
	}{
		{"/account/oidc/clients", "reader-session", s.reader.ID, false},
		{"/admin/oidc/clients", "author-session", s.author.ID, true},
	} {
		if tc.public {
			form.Set("public", "on")
		}
		rec := accountRequest(s, "POST", tc.path, tc.session, form.Encode(), "application/x-www-form-urlencoded")
		if rec.Code != 201 || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("create client: %d", rec.Code)
		}
		doc, err := goquery.NewDocumentFromReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		id, secret := doc.Find(`[data-testid="oidc-created-id"]`).Text(), doc.Find(`[data-testid="oidc-created-secret"]`).Text()
		var client model.OIDCClient
		if err := s.db.Take(&client, "id=?", id).Error; err != nil {
			t.Fatal(err)
		}
		if client.Public != tc.public || client.OwnerID == nil || *client.OwnerID != tc.owner || client.RedirectURIsJSON != `["https://reader.example/callback"]` {
			t.Error("incorrect app type, owner, or redirect")
		}
		if tc.public {
			if client.SecretHash != "" || secret != "" {
				t.Error("public client got a secret")
			}
		} else if len(secret) != 64 || bcrypt.CompareHashAndPassword([]byte(client.SecretHash), []byte(secret)) != nil {
			t.Error("displayed secret does not match stored credentials")
		}
	}
	var total int64
	if err := s.db.Model(&model.OIDCClient{}).Count(&total).Error; err != nil || total != 2 {
		t.Fatalf("client count: %d %v", total, err)
	}
	if _, _, err := ensureOIDCKeys(s.db); err != nil {
		t.Fatal(err)
	}
	storage := oidcStorage{db: s.db}
	active := func() string {
		t.Helper()
		k, err := storage.SigningKey(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return k.ID()
	}
	before := active()
	const path = "/admin/oidc/keys/rotate"
	if code, _, _ := s.page(t, "POST", path, "reader-session", nil); code != 403 || active() != before {
		t.Fatal("editor could rotate signing keys")
	}
	if code, _, loc := s.page(t, "POST", path, "author-session", nil); code != 303 || loc != "/admin/oidc/clients" {
		t.Fatalf("rotation: %d %q", code, loc)
	}
	after := active()
	if after == before {
		t.Fatal("rotation kept the old active key")
	}
	failInserts(t, s.db, "audit_events")
	if code, _, _ := s.page(t, "POST", path, "author-session", nil); code != 500 || active() != after {
		t.Error("failed audit did not roll back rotation")
	}
	keys, err := storage.KeySet(t.Context())
	if err != nil || len(keys) != 2 {
		t.Fatalf("published keys: %d %v", len(keys), err)
	}
	published := map[string]bool{}
	for _, k := range keys {
		published[k.ID()] = true
	}
	if !published[before] || !published[after] {
		t.Error("clients cannot verify both current and previously issued tokens")
	}
}
