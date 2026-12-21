//go:build !postgres_test

package router

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// identityTestDBs numbers the in-memory databases: named by the test only,
// a test run again (go test -count) found the tables of its first run,
// as a shared in-memory database lives while any connection to it does.
var identityTestDBs atomic.Int64

func newIdentityTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("file:%s-%d?mode=memory&cache=shared", t.Name(), identityTestDBs.Add(1))
	db, err := gorm.Open(sqlite.Open(name), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	// PostgreSQL's uuid_generate_v4() default is not supported by SQLite.
	// Define equivalent tables for portable handler/transaction tests.
	for _, ddl := range []string{
		`CREATE TABLE accounts (
			id TEXT PRIMARY KEY, email TEXT UNIQUE NOT NULL, nickname TEXT, bio TEXT, username TEXT UNIQUE,
			links TEXT NOT NULL DEFAULT '', federation_paused_at DATETIME, directory_hidden BOOL NOT NULL DEFAULT FALSE,
			quote_policy TEXT NOT NULL DEFAULT 'public', public_follows BOOL NOT NULL DEFAULT TRUE,
			allow_featuring BOOL NOT NULL DEFAULT TRUE, featured_tags TEXT, featured_accounts TEXT,
			approve_followers BOOL NOT NULL DEFAULT FALSE, follow_notes BOOL NOT NULL DEFAULT FALSE,
			muted_actors TEXT, blocked_actors TEXT, followed_tags TEXT, seen_notifications TEXT, aliases TEXT, moved_to TEXT,
			reader_identity BOOL NOT NULL DEFAULT FALSE, previous_usernames TEXT,
			notification_channels TEXT, notification_language TEXT, telegram_chat_id INTEGER UNIQUE,
			telegram_bot_hash TEXT, telegram_bound_at DATETIME, telegram_link_hash TEXT UNIQUE, telegram_link_expires_at DATETIME,
			password_hash TEXT, role TEXT, email_verified_at datetime, pending_email TEXT NOT NULL DEFAULT '',
			disabled_at datetime, created_at datetime, updated_at datetime)`,
		`CREATE TABLE login_sessions (id TEXT PRIMARY KEY, account_id TEXT, token_hash TEXT UNIQUE, expires_at datetime, created_at datetime)`,
		`CREATE TABLE email_actions (id TEXT PRIMARY KEY, account_id TEXT, token_hash TEXT UNIQUE, purpose TEXT, email TEXT NOT NULL DEFAULT '', expires_at datetime, used_at datetime, created_at datetime)`,
		`CREATE TABLE external_identities (id TEXT PRIMARY KEY, account_id TEXT, provider TEXT, subject TEXT, login_hint TEXT)`,
		`CREATE TABLE passkeys (id TEXT PRIMARY KEY, account_id TEXT, credential_id BLOB UNIQUE, public_key BLOB, aa_guid BLOB, sign_count INTEGER, user_present BOOL, user_verified BOOL, backup_eligible BOOL, backup_state BOOL, attestation_type TEXT, name TEXT, created_at datetime, updated_at datetime)`,
		`CREATE TABLE passkey_ceremonies (id TEXT PRIMARY KEY, account_id TEXT, cookie_hash TEXT UNIQUE, purpose TEXT, session_json BLOB, expires_at datetime)`,
		`CREATE TABLE comments (id TEXT PRIMARY KEY, article_id TEXT, account_id TEXT, is_spam BOOL, held_while_closed BOOL DEFAULT 0)`,
		`CREATE TABLE o_id_c_clients (id TEXT PRIMARY KEY, owner_id TEXT, name TEXT, description TEXT, homepage_url TEXT, secret_hash TEXT, public BOOL, redirect_uris_json TEXT, post_logout_uris_json TEXT, disabled_at datetime, created_at datetime)`,
		`CREATE TABLE o_id_c_auth_requests (id TEXT PRIMARY KEY, client_id TEXT, account_id TEXT, request_json BLOB, code_hash TEXT UNIQUE, code_used_at datetime, approved BOOL, auth_time datetime, expires_at datetime, created_at datetime)`,
		`CREATE TABLE o_id_c_access_tokens (id TEXT PRIMARY KEY, client_id TEXT, account_id TEXT, scopes TEXT, expires_at datetime, created_at datetime)`,
		`CREATE TABLE o_id_c_refresh_tokens (id TEXT PRIMARY KEY, token_hash TEXT UNIQUE, client_id TEXT, account_id TEXT, access_id TEXT, scopes TEXT, auth_time datetime, expires_at datetime)`,
		`CREATE TABLE o_id_c_signing_keys (id TEXT PRIMARY KEY, key_der BLOB, active BOOL, created_at datetime)`,
		`CREATE TABLE o_id_c_consents (account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, client_id TEXT NOT NULL REFERENCES o_id_c_clients(id) ON DELETE CASCADE, scopes TEXT NOT NULL, created_at datetime, updated_at datetime, PRIMARY KEY (account_id, client_id))`,
		`CREATE INDEX idx_o_id_c_consents_client_id ON o_id_c_consents (client_id)`,
		`CREATE TABLE o_id_c_crypto_keys (id TEXT PRIMARY KEY, key BLOB)`,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&model.AuditEvent{}, &model.LoginSummary{}, &model.RedirectRule{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestIdentityTablesAccessible(t *testing.T) {
	db := newIdentityTestDB(t)
	account := testAccount(t, db, model.RoleUser)
	account.PreviousUsernames = []string{"first", "second"}
	if err := db.Model(&account).Update("previous_usernames", account.PreviousUsernames).Error; err != nil {
		t.Fatal(err)
	}
	var reader model.Account
	if err := db.Take(&reader, "id = ?", account.ID).Error; err != nil || reader.QuotePolicy != "public" ||
		reader.ApproveFollowers || reader.ReaderIdentity || !slices.Equal(reader.PreviousUsernames, account.PreviousUsernames) {
		t.Fatalf("identity defaults or handle history lost: %q %v %v %v, %v", reader.QuotePolicy, reader.ApproveFollowers, reader.ReaderIdentity, reader.PreviousUsernames, err)
	}
	if !reader.PublicFollows || !reader.AllowFeaturing || reader.FollowNotes || len(reader.FeaturedTags)+len(reader.FeaturedAccounts) != 0 {
		t.Fatalf("unexpected initial profile settings: public follows=%t, featuring=%t, follow notes=%t, tags=%v, accounts=%v",
			reader.PublicFollows, reader.AllowFeaturing, reader.FollowNotes, reader.FeaturedTags, reader.FeaturedAccounts)
	}
	client := model.OIDCClient{ID: "consent-fixture", Name: "Consent fixture", RedirectURIsJSON: "[]"}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	consent := model.OIDCConsent{AccountID: account.ID, ClientID: client.ID, Scopes: "email openid"}
	if err := db.Create(&consent).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&consent).Error; err == nil {
		t.Fatal("SQLite fixture accepted duplicate account/client consent")
	}
	var stored model.OIDCConsent
	if err := db.Take(&stored, "account_id = ? AND client_id = ?", account.ID, client.ID).Error; err != nil || stored.Scopes != "email openid" {
		t.Fatalf("SQLite consent round trip: %+v, %v", stored, err)
	}
}

func TestAccountSignInMethodsCannotBeCompletelyRemoved(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	solitudes.System.Config().Auth.Google.ClientID = "enabled"
	solitudes.System.Config().Auth.Google.ClientSecret = "enabled"
	owner := testAccount(t, db, model.RoleUser)
	owner.PasswordHash = ""
	if err := db.Model(&owner).Update("password_hash", "").Error; err != nil {
		t.Fatal(err)
	}
	other := model.Account{ID: "20000000-0000-4000-8000-000000000002", Email: "other@example.com", Nickname: "Other", Role: model.RoleUser}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	for _, identity := range []model.ExternalIdentity{
		{ID: "id1", AccountID: owner.ID, Provider: "github", Subject: "subject1"},
		{ID: "id2", AccountID: owner.ID, Provider: "google", Subject: "subject2"},
		{ID: "id3", AccountID: other.ID, Provider: "github", Subject: "subject3"},
	} {
		if err := db.Create(&identity).Error; err != nil {
			t.Fatal(err)
		}
	}
	app := newTestRouter()
	app.Use(func(writer http.ResponseWriter, httpRequest *http.Request) error {
		requestValue(httpRequest, solitudes.CtxAccount, &owner)
		return nil
	})
	app.Post("/account/identities/:provider/unlink", unlinkAccountIdentity)
	request := func(provider string) int {
		t.Helper()
		resp, err := testRequest(app, httptest.NewRequest(http.MethodPost, "/account/identities/"+provider+"/unlink", nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if status := request("unknown"); status != http.StatusNotFound {
		t.Fatalf("unknown provider: %d", status)
	}
	solitudes.System.Config().Auth.Google.ClientSecret = ""
	if status := request("github"); status != http.StatusConflict {
		t.Fatalf("disabled remaining provider would lock account: %d", status)
	}
	solitudes.System.Config().Auth.Google.ClientSecret = "enabled"
	if status := request("github"); status != 409 {
		t.Fatalf("no proxy: %d", status)
	}
	invalidAccountTestProxy(t)
	if status := request("github"); status != 409 {
		t.Fatalf("invalid proxy allowed unlink: %d", status)
	}
	var remaining int64
	if err := db.Model(&model.ExternalIdentity{}).Where("account_id=?", owner.ID).Count(&remaining).Error; err != nil || remaining != 2 {
		t.Error(remaining, err)
	}
	configureAccountTestProxy(t, solitudes.System.Config(), "http://proxy.example:8080")
	if status := request("github"); status != http.StatusSeeOther {
		t.Fatalf("unlink one identity: %d", status)
	}
	if status := request("google"); status != http.StatusConflict {
		t.Fatalf("last sign-in method removed: %d", status)
	}
	var count int64
	if err := db.Model(&model.ExternalIdentity{}).Where("account_id = ?", other.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("other account affected: count=%d err=%v", count, err)
	}
	if err := db.Model(&owner).Update("password_hash", "set-password").Error; err != nil {
		t.Fatal(err)
	}
	if status := request("google"); status != http.StatusSeeOther {
		t.Fatalf("password owner cannot unlink: %d", status)
	}
	if status := request("github"); status != http.StatusNotFound {
		t.Fatalf("missing identity: %d", status)
	}
	if err := db.Create(&model.Passkey{ID: "key1", AccountID: owner.ID, CredentialID: []byte("key1")}).Error; err != nil {
		t.Fatal(err)
	}
	app.Delete("/account/passkeys/:id", deletePasskey)
	resp, err := testRequest(app, httptest.NewRequest(http.MethodDelete, "/account/passkeys/key1", nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("password owner cannot delete key: %d", resp.StatusCode)
	}
	if err := db.Create(&model.Passkey{ID: "key2", AccountID: owner.ID, CredentialID: []byte("key2")}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&owner).Update("password_hash", "").Error; err != nil {
		t.Fatal(err)
	}
	invalidAccountTestProxy(t)
	if err := db.Create(&model.ExternalIdentity{ID: "linked", AccountID: owner.ID, Provider: "google", Subject: "linked"}).Error; err != nil {
		t.Fatal(err)
	}
	resp, err = testRequest(app, httptest.NewRequest(http.MethodDelete, "/account/passkeys/key2", nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("last passkey removed: %d", resp.StatusCode)
	}
	if err := db.Take(&model.Passkey{}, "id=? AND account_id=?", "key2", owner.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestIdentityUnlinkRequiresOwnerSessionAndSameOrigin(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	owner := testAccount(t, db, model.RoleUser)
	if err := db.Create(&model.ExternalIdentity{ID: "protected", AccountID: owner.ID, Provider: "github", Subject: "protected"}).Error; err != nil {
		t.Fatal(err)
	}
	previousLookup := sessionLookup
	t.Cleanup(func() { sessionLookup = previousLookup })
	sessionLookup = func(token string) (*model.Account, error) {
		if token == "owner" {
			return &owner, nil
		}
		return nil, errNoAccount
	}
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Post("/account/identities/:provider/unlink", requireAccount, unlinkAccountIdentity)
	for _, trial := range []struct {
		name, token, origin string
		want                int
	}{
		{"anonymous", "", "http://example.com", http.StatusFound},
		{"cross origin", "owner", "https://attacker.example", http.StatusForbidden},
		{"missing origin", "owner", "", http.StatusForbidden},
	} {
		t.Run(trial.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/account/identities/github/unlink", nil)
			req.Host = "example.com"
			req.Header.Set("Host", "example.com")
			if trial.token != "" {
				req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: trial.token})
			}
			if trial.origin != "" {
				req.Header.Set("Origin", trial.origin)
			}
			resp, err := testRequest(app, req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != trial.want {
				t.Fatalf("status=%d want=%d", resp.StatusCode, trial.want)
			}
		})
	}
	var count int64
	if err := db.Model(&model.ExternalIdentity{}).Where("id = ?", "protected").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("identity changed without authorization: count=%d err=%v", count, err)
	}
}

func TestPublicDomainMustBeHostOnly(t *testing.T) {
	withIdentityDB(t, newIdentityTestDB(t))
	for _, domain := range []string{"localhost:8080", "blog.example.com"} {
		solitudes.System.Config().Site.Domain = domain
		if !validSiteDomain() {
			t.Errorf("valid domain rejected: %s", domain)
		}
	}
	for _, domain := range []string{"", "example.com/path", "example.com?next=evil", "user@example.com", "evil.com\\@example.com", "example.com\nHost: evil.com"} {
		solitudes.System.Config().Site.Domain = domain
		if validSiteDomain() {
			t.Errorf("unsafe site domain accepted: %q", domain)
		}
	}
}

func testAccount(t *testing.T, db *gorm.DB, role model.Role) model.Account {
	t.Helper()
	now := time.Now()
	account := model.Account{ID: "10000000-0000-4000-8000-000000000001", Email: "writer@example.com",
		Nickname: "Writer", PasswordHash: "hash", Role: role, EmailVerifiedAt: &now}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	return account
}

func withIdentityDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	cfg := &model.Config{}
	cfg.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(cfg)
}

func TestDBSessionsAndVerification(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	account := testAccount(t, db, model.RoleUser)
	raw := strings.Repeat("a", 64)
	session := model.LoginSession{ID: "10000000-0000-4000-8000-000000000002", AccountID: account.ID,
		TokenHash: secretHash(raw), ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	if found, err := findLoginSession(raw); err != nil || found.ID != account.ID {
		t.Fatalf("valid session: %v, %v", found, err)
	}
	if _, err := findLoginSession(strings.Repeat("b", 64)); err == nil {
		t.Fatal("accepted unknown session")
	}
	if err := db.Model(&session).Update("expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := findLoginSession(raw); err == nil {
		t.Fatal("accepted expired session")
	}
	// Reverification must preserve the assigned handle. First-time allocation
	// uses PostgreSQL transaction locks and is covered by the registration tests.
	if err := db.Model(&account).Updates(map[string]any{"email_verified_at": nil, "username": "reader_existing"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&session).Update("expires_at", time.Now().Add(time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := findLoginSession(raw); err == nil {
		t.Fatal("accepted unverified account")
	}

	token := strings.Repeat("v", 64)
	action := model.EmailAction{ID: "10000000-0000-4000-8000-000000000003", AccountID: account.ID,
		TokenHash: secretHash(token), Purpose: "verify_email", Email: account.Email, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&action).Error; err != nil {
		t.Fatal(err)
	}
	if err := verifyAccountEmail(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if err := verifyAccountEmail(context.Background(), token); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("reused email token: %v", err)
	}
	if found, err := findLoginSession(raw); err != nil || found.ID != account.ID ||
		!found.ReaderIdentity || found.Username == nil || *found.Username != "reader_existing" {
		t.Fatalf("verification lost the existing reader identity: %v", err)
	}
}

func TestUpstreamIdentityCannotSilentlyTakeOverEmail(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	owner := testAccount(t, db, model.RoleUser)
	attempt := &model.OAuthAttempt{Provider: "github"}
	identity := upstreamIdentity{Subject: "12345", Email: owner.Email, Name: "Imposter", Verified: true}
	var conflict *httpError
	if _, err := findOrLinkExternalIdentity(attempt, identity, nil); !errors.As(err, &conflict) || conflict.Code != http.StatusConflict {
		t.Fatalf("external identity claiming a registered email: want conflict, got %v", err)
	}
	var count int64
	if err := db.Model(&model.ExternalIdentity{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("identity created without explicit binding: %d %v", count, err)
	}
	attempt.AccountID = &owner.ID
	if _, err := findOrLinkExternalIdentity(attempt, identity, &owner); err != nil {
		t.Fatalf("explicit binding failed: %v", err)
	}
	attempt.AccountID = nil
	linked, err := findOrLinkExternalIdentity(attempt, identity, nil)
	if err != nil || linked.ID != owner.ID {
		t.Fatalf("linked identity failed to sign in: %v %v", linked, err)
	}
}

func TestAccountPasswordChangeRevokesOtherSessions(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	account := testAccount(t, db, model.RoleUser)
	oldHash, err := bcrypt.GenerateFromPassword([]byte("first-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&account).Update("password_hash", string(oldHash)).Error; err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"current", "other"} {
		if err := db.Create(&model.LoginSession{ID: token, AccountID: account.ID,
			TokenHash: secretHash(token), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.OIDCAccessToken{ID: "access", ClientID: "app", AccountID: account.ID,
		ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OIDCRefreshToken{ID: "refresh", TokenHash: secretHash("refresh"),
		ClientID: "app", AccountID: account.ID, AccessID: "access", ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	app := newTestRouter()
	app.Use(auth, csrfGuard)
	app.Post("/account/password", requireAccount, changeAccountPassword)
	change := func(old string) int {
		t.Helper()
		body := url.Values{"old_password": {old}, "new_password": {"second-password"}}
		req := httptest.NewRequest(http.MethodPost, "/account/password", strings.NewReader(body.Encode()))
		req.Host = "localhost"
		req.Header.Set("Host", "localhost")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://localhost")
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "current"})
		response, err := testRequest(app, req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := change("wrong-password"); status != http.StatusForbidden {
		t.Fatalf("wrong old password returned %d", status)
	}
	if status := change("first-password"); status != http.StatusSeeOther {
		t.Fatalf("password change returned %d", status)
	}
	if _, err := findLoginSession("other"); err == nil {
		t.Fatal("other session not revoked")
	}
	var remaining int64
	if err := db.Model(&model.OIDCAccessToken{}).Where("account_id = ?", account.ID).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("OIDC access tokens not revoked: %d %v", remaining, err)
	}
	if err := db.Model(&model.OIDCRefreshToken{}).Where("account_id = ?", account.ID).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("OIDC refresh tokens not revoked: %d %v", remaining, err)
	}
	if _, err := findLoginSession("current"); err != nil {
		t.Fatalf("current session unexpectedly revoked: %v", err)
	}
	if status := change("first-password"); status != http.StatusForbidden {
		t.Fatalf("old password accepted after change: %d", status)
	}
}

func TestRoleAndArticlePrivacy(t *testing.T) {
	id := "10000000-0000-4000-8000-000000000001"
	article := model.Article{ID: "article", AuthorID: &id, Visibility: model.VisibilityPrivate}
	admin := &model.Account{ID: "admin", Role: model.RoleAdmin}
	editor := &model.Account{ID: id, Role: model.RoleEditor}
	otherEditor := &model.Account{ID: "other", Role: model.RoleEditor}
	user := &model.Account{ID: id, Role: model.RoleUser}
	if !canReadArticle(admin, &article) || !canReadArticle(editor, &article) {
		t.Fatal("owner or admin cannot read private article")
	}
	if !canReadArticle(user, &article) || canReadArticle(otherEditor, &article) || canReadArticle(nil, &article) {
		t.Fatal("private article leaked to non-author")
	}
	if !mayEditArticle(admin, &article) || !mayEditArticle(editor, &article) {
		t.Fatal("author or admin cannot edit")
	}
	if mayEditArticle(otherEditor, &article) || mayEditArticle(user, &article) {
		t.Fatal("unauthorized edit")
	}
}

func TestCommentCannotReplyAcrossArticles(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	if err := db.Exec(`INSERT INTO comments (id, article_id, is_spam) VALUES (?, ?, false)`, "private-comment", "private-article").Error; err != nil {
		t.Fatal(err)
	}
	id := "private-comment"
	form := &commentForm{ReplyTo: &id}
	if _, _, err := getCommentType(form, "public-article"); err == nil {
		t.Fatal("cross-article reply accepted")
	}
	if kind, _, err := getCommentType(form, "private-article"); err != nil || kind != "reply" {
		t.Fatalf("same-article reply failed: %s %v", kind, err)
	}
}

func TestOIDCAuthorizationCodeSingleUseAndPKCE(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	account := testAccount(t, db, model.RoleUser)
	storage := &oidcStorage{db: db}
	request := &oidc.AuthRequest{
		ClientID: "test-client", RedirectURI: "https://app.example/callback",
		ResponseType: oidc.ResponseTypeCode, Scopes: oidc.SpaceDelimitedArray{"openid", "email"},
	}
	if err := db.Create(&model.OIDCClient{ID: request.ClientID, Name: "Test", RedirectURIsJSON: "[]"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := storage.CreateAuthRequest(t.Context(), request, ""); err == nil {
		t.Fatal("accepted authorization without PKCE")
	}
	request.CodeChallenge = strings.Repeat("x", 43)
	request.CodeChallengeMethod = oidc.CodeChallengeMethodS256
	stored, err := storage.CreateAuthRequest(t.Context(), request, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.OIDCAuthRequest{}).Where("id = ?", stored.GetID()).Updates(map[string]interface{}{
		"approved": true, "account_id": account.ID, "auth_time": time.Now(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := storage.SaveAuthCode(t.Context(), stored.GetID(), "single-use-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.AuthRequestByCode(t.Context(), "single-use-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.AuthRequestByCode(t.Context(), "single-use-code"); err == nil {
		t.Fatal("reused authorization code")
	}
}

func TestOIDCRefreshTokenRotation(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	account := testAccount(t, db, model.RoleUser)
	storage := &oidcStorage{db: db}
	if err := db.Create(&model.OIDCClient{ID: "client", Name: "Test", RedirectURIsJSON: "[]"}).Error; err != nil {
		t.Fatal(err)
	}
	request := &oidcRefreshRequest{token: model.OIDCRefreshToken{AccountID: account.ID, ClientID: "client", AuthTime: time.Now()}, scopes: []string{"openid", "email"}}
	_, raw, _, err := storage.CreateAccessAndRefreshTokens(t.Context(), request, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.TokenRequestByRefreshToken(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	_, newRaw, _, err := storage.CreateAccessAndRefreshTokens(t.Context(), request, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.TokenRequestByRefreshToken(t.Context(), raw); !errors.Is(err, op.ErrInvalidRefreshToken) {
		t.Fatalf("old refresh token is still valid: %v", err)
	}
	if _, err := storage.TokenRequestByRefreshToken(t.Context(), newRaw); err != nil {
		t.Fatalf("new refresh token invalid: %v", err)
	}
}

func TestOIDCProviderAuthorizationFlow(t *testing.T) {
	db := newIdentityTestDB(t)
	withIdentityDB(t, db)
	account := testAccount(t, db, model.RoleUser)
	client := model.OIDCClient{ID: "test-client", OwnerID: &account.ID, Name: "Test", HomepageURL: "http://localhost:9090/", Public: true,
		RedirectURIsJSON: `["http://localhost:9090/callback"]`}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	provider, err := newOIDCProvider()
	if err != nil {
		t.Fatal(err)
	}
	previousProvider := activeOIDCProvider
	activeOIDCProvider = provider
	t.Cleanup(func() { activeOIDCProvider = previousProvider })
	if err := db.Create(&model.LoginSession{ID: "consent-session", AccountID: account.ID,
		TokenHash: secretHash("consent-cookie"), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	consentApp := newTestRouter()
	consentApp.Use(auth, csrfGuard)
	consentApp.Post("/oidc/consent", requireAccount, consentHandler)
	approve := func(id string) {
		t.Helper()
		body := url.Values{"request_id": {id}, "allow": {"yes"}}
		req := httptest.NewRequest(http.MethodPost, "/oidc/consent", strings.NewReader(body.Encode()))
		req.Host = "localhost:8080"
		req.Header.Set("Host", "localhost:8080")
		req.Header.Set("Origin", "http://localhost:8080")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "consent-cookie"})
		resp, err := testRequest(consentApp, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "/authorize/callback") {
			t.Fatalf("consent result: %d %s", resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	request := func(method, target string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		var body *strings.Reader
		if form == nil {
			body = strings.NewReader("")
		} else {
			body = strings.NewReader(form.Encode())
		}
		req := httptest.NewRequest(method, target, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if strings.HasPrefix(target, "/authorize?") {
			// This test calls the provider directly; production's HTTP adapter
			// resolves the cookie into this browser context before dispatch.
			req = req.WithContext(context.WithValue(req.Context(), oidcBrowserKey{}, oidcBrowserIdentity{secretHash("consent-cookie")}))
		}
		response := httptest.NewRecorder()
		provider.ServeHTTP(response, req)
		return response
	}
	discovery := request(http.MethodGet, "/.well-known/openid-configuration", nil)
	if discovery.Code != http.StatusOK || !strings.Contains(discovery.Body.String(), `"issuer":"http://localhost:8080"`) {
		t.Fatalf("OIDC discovery: %d %s", discovery.Code, discovery.Body.String())
	}
	firstKeys := request(http.MethodGet, "/keys", nil)
	if firstKeys.Code != http.StatusOK {
		t.Fatalf("JWKS: %d %s", firstKeys.Code, firstKeys.Body.String())
	}
	var firstSet struct {
		Keys []struct {
			KID string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(firstKeys.Body.Bytes(), &firstSet); err != nil || len(firstSet.Keys) != 1 {
		t.Fatalf("initial signing key: %v %s", err, firstKeys.Body.String())
	}
	if err := generateSigningKey(db); err != nil {
		t.Fatal(err)
	}
	rotated := request(http.MethodGet, "/keys", nil)
	if rotated.Code != http.StatusOK || !strings.Contains(rotated.Body.String(), firstSet.Keys[0].KID) {
		t.Fatalf("old signing key lost after rotation: %d %s", rotated.Code, rotated.Body.String())
	}
	verifier := strings.Repeat("v", 64)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	query := url.Values{"client_id": {client.ID}, "redirect_uri": {"http://localhost:9090/callback"},
		"response_type": {"code"}, "scope": {"openid email"}, "state": {"state-123"}, "prompt": {"consent"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	start := request(http.MethodGet, "/authorize?"+query.Encode(), nil)
	if start.Code != http.StatusFound {
		t.Fatalf("authorize: %d %s", start.Code, start.Body.String())
	}
	location, err := url.Parse(start.Header().Get("Location"))
	if err != nil || location.Path != "/oidc/consent" {
		t.Fatalf("consent redirect: %v %v", location, err)
	}
	id := location.Query().Get("authRequestID")
	if id == "" {
		t.Fatal("missing authorization request ID")
	}
	var pending model.OIDCAuthRequest
	if err := db.Take(&pending, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if pending.AccountID == nil || *pending.AccountID != account.ID || pending.Approved || pending.AuthTime != nil {
		t.Fatal("authenticated pending request must have an owner without approval")
	}
	approve(id)
	callback := request(http.MethodGet, "/authorize/callback?id="+url.QueryEscape(id), nil)
	if callback.Code != http.StatusFound {
		t.Fatalf("authorization callback: %d %s", callback.Code, callback.Body.String())
	}
	redirect, err := url.Parse(callback.Header().Get("Location"))
	if err != nil || redirect.Query().Get("state") != "state-123" || redirect.Query().Get("code") == "" {
		t.Fatalf("client redirect: %v %v", redirect, err)
	}
	code := redirect.Query().Get("code")
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {"http://localhost:9090/callback"}}
	// A valid verifier must work exactly once.
	result := request(http.MethodPost, "/oauth/token", form)
	if result.Code != http.StatusOK {
		t.Fatalf("token exchange: %d %s", result.Code, result.Body.String())
	}
	var tokens struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &tokens); err != nil || tokens.AccessToken == "" || tokens.IDToken == "" {
		t.Fatalf("missing tokens: %v %s", err, result.Body.String())
	}
	userReq := httptest.NewRequest(http.MethodGet, "/userinfo", nil)
	userReq.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
	userResp := httptest.NewRecorder()
	provider.ServeHTTP(userResp, userReq)
	if userResp.Code != http.StatusOK || !strings.Contains(userResp.Body.String(), account.Email) {
		t.Fatalf("userinfo: %d %s", userResp.Code, userResp.Body.String())
	}
	if response := request(http.MethodPost, "/oauth/token", form); response.Code == http.StatusOK {
		t.Fatal("authorization code reused")
	}
	second := request(http.MethodGet, "/authorize?"+query.Encode(), nil)
	secondURL, err := url.Parse(second.Header().Get("Location"))
	if err != nil || secondURL.Query().Get("authRequestID") == "" {
		t.Fatalf("second authorization: %d %s", second.Code, second.Header().Get("Location"))
	}
	secondID := secondURL.Query().Get("authRequestID")
	approve(secondID)
	secondCallback := request(http.MethodGet, "/authorize/callback?id="+url.QueryEscape(secondID), nil)
	secondRedirect, err := url.Parse(secondCallback.Header().Get("Location"))
	if err != nil || secondRedirect.Query().Get("code") == "" {
		t.Fatalf("second callback: %d %s", secondCallback.Code, secondCallback.Body.String())
	}
	bad := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID},
		"code": {secondRedirect.Query().Get("code")}, "code_verifier": {strings.Repeat("x", 64)},
		"redirect_uri": {"http://localhost:9090/callback"}}
	if response := request(http.MethodPost, "/oauth/token", bad); response.Code == http.StatusOK {
		t.Fatal("PKCE mismatch accepted")
	}
	adminApp := newTestRouter()
	adminApp.Post("/admin/oidc/clients/:id/disable", func(writer http.ResponseWriter, httpRequest *http.Request) error {
		administrator := account
		administrator.Role = model.RoleAdmin
		requestValue(httpRequest, solitudes.CtxAccount, &administrator)
		return disableOIDCClient(writer, httpRequest)
	})
	disableReq := httptest.NewRequest(http.MethodPost, "/admin/oidc/clients/"+client.ID+"/disable", nil)
	disableResp, err := testRequest(adminApp, disableReq)
	if err != nil {
		t.Fatal(err)
	}
	disableResp.Body.Close()
	if disableResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("disable client: %d", disableResp.StatusCode)
	}
	if _, err := (&oidcStorage{db: db}).GetClientByClientID(t.Context(), client.ID); err == nil {
		t.Fatal("disabled client still authorized")
	}
	userResp = httptest.NewRecorder()
	provider.ServeHTTP(userResp, userReq)
	if userResp.Code == http.StatusOK {
		t.Fatal("disabled client's access token still works")
	}
}
