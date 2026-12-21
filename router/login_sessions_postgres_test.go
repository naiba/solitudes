//go:build postgres_test

package router

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func accountRequest(s *followingTestSite, method, path, session, body, media string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(body))
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Content-Type", media)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: session})
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.pages.ServeHTTP(rec, req)
	return rec
}

func TestPostgresLoginInputAndAccountLookupFailures(t *testing.T) {
	db, _, reader := auditTestDB(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&reader).Update("password_hash", string(hash)).Error; err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOLITUDES_E2E", "")
	app := newTestRouter()
	app.Use(auditMiddleware, auth, csrfGuard)
	app.Post("/login", guestRequired, loginHandler)
	const form = "application/x-www-form-urlencoded"
	const credentials = "email=unknown@example.test&password=private-input&captchaId=login-challenge&captcha=answer"
	for _, tc := range []struct {
		name, media, body string
		status            int
		reason            string
	}{
		{"empty", form, "", 400, "invalid_login_form"},
		{"invalid email", form, strings.Replace(credentials, "@", "", 1), 400, "invalid_login_form"},
		{"missing password", form, strings.Replace(credentials, "private-input", "", 1), 400, "invalid_login_form"},
		{"missing challenge", form, strings.Replace(credentials, "login-challenge", "", 1), 400, "invalid_login_form"},
		{"missing answer", form, strings.TrimSuffix(credentials, "answer"), 400, "invalid_login_form"},
		{"malformed form", form, credentials + "&extra=%ZZ", 400, "invalid_login_form"},
		{"malformed multipart", "multipart/form-data", credentials, 400, "invalid_login_form"},
		{"malformed JSON", "application/json", `{"password":"private-input"}{}`, 400, "invalid_login_form"},
		{"malformed XML", "text/xml", "<password>private-input", 400, "invalid_login_form"},
		{"unsupported type", "text/plain", credentials, 415, "request_rejected"},
		{"wrong captcha", form, strings.Replace(credentials, "answer", "incorrect", 1), 400, "invalid_captcha"},
		{"unknown account", form, credentials, 401, "invalid_credentials"},
		{"wrong password", form, strings.Replace(credentials, "unknown@example.test", reader.Email, 1), 401, "invalid_credentials"},
		{"lookup failure", form, credentials, 500, "database_42P01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status == 500 {
				if err := db.Exec("ALTER TABLE accounts RENAME TO unavailable_accounts").Error; err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := db.Exec("ALTER TABLE unavailable_accounts RENAME TO accounts").Error; err != nil {
						t.Error(err)
					}
				})
			}
			if err := captchaStore.Set("login-challenge", "answer"); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "https://example.test/login", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.media)
			req.Header.Set("Origin", "https://example.test")
			resp := httptest.NewRecorder()
			app.ServeHTTP(resp, req)
			if resp.Code != tc.status || resp.Header().Get("Set-Cookie") != "" || resp.Header().Get("Location") != "" {
				t.Errorf("login returned %d, want %d with no cookie or redirect", resp.Code, tc.status)
			}
			unused := tc.reason == "invalid_login_form" || tc.status == 415
			if retained := captchaStore.Get("login-challenge", true) == "answer"; retained != unused {
				t.Errorf("captcha retained=%t, want %t", retained, unused)
			}
			var event model.AuditEvent
			if err := db.Where("request_id = ?", resp.Header().Get("X-Request-ID")).Take(&event).Error; err != nil {
				t.Fatal(err)
			}
			action, outcome := "session.login", "failure"
			if tc.status == 500 {
				action = "request.error"
			} else if tc.status == 401 {
				outcome = "denied"
			}
			if event.Status != tc.status || event.Action != action || event.Outcome != outcome || event.Reason != tc.reason || event.ActorID != "" {
				t.Errorf("unexpected audit: %d %s %s %s", event.Status, event.Action, event.Outcome, event.Reason)
			}
			for _, sensitive := range []string{"private-input", "unknown@example.test", reader.Email, "loginForm.", "login-challenge"} {
				if strings.Contains(resp.Body.String(), sensitive) || strings.Contains(event.Details, sensitive) {
					t.Error("response or audit disclosed login data")
				}
			}
		})
	}
	var sessions int64
	if err := db.Model(&model.LoginSession{}).Count(&sessions).Error; err != nil || sessions != 0 {
		t.Fatalf("failed logins left %d sessions: %v", sessions, err)
	}
}

func TestPostgresLogoutRevokesOnlyCurrentSession(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	s.pages.Post("/logout", requireAccount, logoutHandler)
	if err := s.db.Create(&model.LoginSession{AccountID: s.reader.ID, TokenHash: secretHash("other-browser"), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	rec := accountRequest(s, "POST", "/logout", "reader-session", "", "")
	cookies := rec.Result().Cookies()
	if rec.Code != 302 || rec.Header().Get("Location") != "/" || len(cookies) != 1 {
		t.Fatalf("logout %d, %d cookies", rec.Code, len(cookies))
	}
	if c := cookies[0]; c.Name != solitudes.AuthCookie || c.Value != "" || c.MaxAge >= 0 || c.Path != "/" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Error("logout did not clear the secure session cookie")
	}
	if code, _, loc := s.page(t, "POST", "/logout", "reader-session", nil); code != 302 || loc != "/login" {
		t.Errorf("reused session: %d %s", code, loc)
	}
	if a, err := findLoginSession("reader-session"); err == nil || a != nil {
		t.Error("revoked session remained active")
	}
	for session, owner := range map[string]string{"author-session": s.author.ID, "other-browser": s.reader.ID} {
		if a, err := findLoginSession(session); err != nil || a.ID != owner {
			t.Errorf("unrelated login invalidated: %v", err)
		}
	}
}

func TestPostgresPasskeyChallenges(t *testing.T) {
	s := newFollowingTestSite(t, "indie")
	if err := s.db.AutoMigrate(&model.Passkey{}, &model.PasskeyCeremony{}); err != nil {
		t.Fatal(err)
	}
	s.pages.Post("/account/passkeys/begin", requireAccount, beginPasskeyRegistration)
	s.pages.Post("/account/passkeys/finish", requireAccount, finishPasskeyRegistration)
	s.pages.Post("/auth/passkey/login/begin", beginPasskeyLogin)
	s.pages.Post("/auth/passkey/login/finish", finishPasskeyLogin)
	post := func(path, token string, want int, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		rec := accountRequest(s, "POST", path, token, `{"email":"  MORGAN@example.test "}`, "application/json", cookies...)
		if rec.Code != want {
			t.Fatalf("%s: got %d want %d", path, rec.Code, want)
		}
		return rec
	}
	const reg = "/account/passkeys/"
	const login = "/auth/passkey/login/"
	post(reg+"begin", "", 302)
	post(login+"begin", "", 503)
	cfg := solitudes.System.Config()
	cfg.Site.SpaceName = "Test Blog"
	cfg.Auth.WebAuthn.RPID = "example.test"
	cfg.Auth.WebAuthn.Origin = "https://example.test"
	post(login+"begin", "", 400)
	keys := []model.Passkey{
		{AccountID: s.reader.ID, CredentialID: []byte("reader-key"), PublicKey: []byte("reader public key")},
		{AccountID: s.author.ID, CredentialID: []byte("author-key"), PublicKey: []byte("author public key")},
	}
	if err := s.db.Create(&keys).Error; err != nil {
		t.Fatal(err)
	}
	begin := func(purpose string) *http.Cookie {
		t.Helper()
		path, token, field := reg, "reader-session", "excludeCredentials"
		if purpose == "login" {
			path, token, field = login, "", "allowCredentials"
		}
		before := time.Now()
		rec := post(path+"begin", token, 200)
		var response struct{ PublicKey map[string]json.RawMessage }
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		var credentials []struct{ ID, Type string }
		if err := json.Unmarshal(response.PublicKey[field], &credentials); err != nil || len(credentials) != 1 || credentials[0].ID != base64.RawURLEncoding.EncodeToString(keys[0].CredentialID) || credentials[0].Type != "public-key" {
			t.Fatalf("%s: wrong credentials, %v", purpose, err)
		}
		opts := response.PublicKey
		if purpose == "register" {
			var selection map[string]json.RawMessage
			if err := json.Unmarshal(opts["authenticatorSelection"], &selection); err != nil {
				t.Fatal(err)
			}
			opts = selection
		}
		if string(opts["userVerification"]) != `"required"` {
			t.Errorf("%s missing user verification", purpose)
		}
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected one challenge cookie, got %d", len(cookies))
		}
		c := cookies[0]
		if c.Name != passkeyCookie || len(c.Value) != 64 || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 300 || c.Path != "/" {
			t.Fatal("challenge cookie scope or lifetime")
		}
		var row model.PasskeyCeremony
		if err := s.db.Take(&row, "cookie_hash=?", secretHash(c.Value)).Error; err != nil {
			t.Fatal(err)
		}
		var session struct{ Challenge string }
		if err := json.Unmarshal(row.SessionJSON, &session); err != nil || session.Challenge == "" || string(response.PublicKey["challenge"]) != `"`+session.Challenge+`"` {
			t.Fatalf("stored challenge mismatch %v", err)
		}
		if row.Purpose != purpose || row.AccountID != s.reader.ID || row.ExpiresAt.Before(before.Add(5*time.Minute-time.Microsecond)) || row.ExpiresAt.After(time.Now().Add(5*time.Minute)) {
			t.Error("wrong challenge account, purpose or expiry")
		}
		return c
	}
	register := begin("register")
	post(reg+"finish", "reader-session", 400)
	post(login+"finish", "", 400, register)
	post(reg+"finish", "author-session", 403, register)
	post(reg+"finish", "reader-session", 400, register)
	expired := begin("login")
	if err := s.db.Model(&model.PasskeyCeremony{}).Where("cookie_hash=?", secretHash(expired.Value)).Update("expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	post(login+"finish", "", 400, expired)
	active := begin("login")
	if err := s.db.Model(&s.reader).Update("disabled_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	post(login+"begin", "", 400)
	concurrentRequestDB(t, s.db)
	results := make(chan int, 2)
	for range 2 {
		go func() {
			results <- accountRequest(s, "POST", login+"finish", "", "{}", "application/json", active).Code
		}()
	}
	a, b := <-results, <-results
	if !((a == 401 && b == 400) || (a == 400 && b == 401)) {
		t.Errorf("expected a single consumption rejected for disabled account and a spent challenge, got %d %d", a, b)
	}
	var sessions, remaining int64
	if err := s.db.Model(&model.LoginSession{}).Count(&sessions).Error; err != nil || sessions != 2 {
		t.Fatalf("unexpected sessions: %d %v", sessions, err)
	}
	if err := s.db.Model(&model.PasskeyCeremony{}).Where("expires_at>?", time.Now()).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Errorf("remaining live challenges %d %v", remaining, err)
	}
}
