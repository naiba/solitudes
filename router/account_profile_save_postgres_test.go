//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// A member's profile is saved through the real handler (updateAccountProfile):
// its own checks, the refused saves shown again with the draft, and only
// the signed-in owner's profile changed. These checks ran through a
// stand-in that skipped the handler's own checks and its page.
func TestPostgresAMemberSavesOnlyTheirOwnValidProfile(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	taken := "taken_name"
	owner := model.Account{Email: "owner@example.com", Nickname: "Owner", Role: model.RoleEditor, EmailVerifiedAt: &now}
	other := model.Account{Email: "other@example.com", Nickname: "Other", Role: model.RoleUser, EmailVerifiedAt: &now, Username: &taken}
	for _, account := range []*model.Account{&owner, &other} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.LoginSession{AccountID: owner.ID, TokenHash: secretHash("owner-session"), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	app := profilePagesTestRouter(t, db)
	app.Use(auth, csrfGuard)
	app.Post("/account/profile", requireAccount, updateAccountProfile)
	save := func(token, origin string, fields url.Values) int {
		t.Helper()
		if !fields.Has("nickname") {
			fields.Set("nickname", "Owner")
		}
		fields.Set("account_id", other.ID)
		request := httptest.NewRequest(http.MethodPost, "http://localhost:8080/account/profile", strings.NewReader(fields.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		if token != "" {
			request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		}
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		return response.Code
	}
	const site = "http://localhost:8080"
	for _, check := range []struct {
		name          string
		token, origin string
		fields        url.Values
		want          int
	}{
		{"anonymous", "", site, url.Values{"nickname": {"Intruder"}}, http.StatusFound},
		{"from another site", "owner-session", "https://evil.example", url.Values{"nickname": {"Intruder"}}, http.StatusForbidden},
		{"empty nickname", "owner-session", site, url.Values{"nickname": {""}}, http.StatusBadRequest},
		{"bio over the limit", "owner-session", site, url.Values{"bio": {strings.Repeat("x", model.MaxBioRunes+1)}}, http.StatusBadRequest},
		{"spaces in username", "owner-session", site, url.Values{"username": {"has space"}}, http.StatusBadRequest},
		{"overlong username", "owner-session", site, url.Values{"username": {strings.Repeat("a", 31)}}, http.StatusBadRequest},
		{"username of another account", "owner-session", site, url.Values{"username": {"Taken_Name"}}, http.StatusConflict},
		{"link without scheme", "owner-session", site, url.Values{"links": {"example.com"}}, http.StatusBadRequest},
		{"too many links", "owner-session", site, url.Values{"links": {strings.Repeat("https://example.com/\n", 11)}}, http.StatusBadRequest},
		{"directory choice not on or off", "owner-session", site, url.Values{"directory_visible": {"maybe"}}, http.StatusBadRequest},
	} {
		if got := save(check.token, check.origin, check.fields); got != check.want {
			t.Errorf("%s: %d, want %d", check.name, got, check.want)
		}
	}
	if got := save("owner-session", site, url.Values{"nickname": {"New Name"}, "username": {"Owner_1"}, "directory_visible": {"on"},
		"links": {"https://a.example/\r\nhttps://b.example/"}, "bio": {"## Hello\r\n\r\nWorld"}}); got != http.StatusSeeOther {
		t.Fatalf("a valid save: %d", got)
	}
	var savedOwner, savedOther model.Account
	if err := db.Take(&savedOwner, "id = ?", owner.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if err := db.Take(&savedOther, "id = ?", other.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if savedOwner.Nickname != "New Name" || savedOwner.Username == nil || *savedOwner.Username != "owner_1" || savedOwner.DirectoryHidden ||
		savedOwner.Links != "https://a.example/\nhttps://b.example/" || savedOwner.Bio != "## Hello\n\nWorld" {
		t.Fatalf("the owner's profile: %+v", savedOwner)
	}
	if savedOther.Nickname != "Other" || savedOther.Bio != "" {
		t.Fatalf("another account's profile changed: %+v", savedOther)
	}
	// Followers know the handle: it may be renamed, never cleared.
	if got := save("owner-session", site, url.Values{"username": {""}, "directory_visible": {"on"}}); got != http.StatusBadRequest {
		t.Fatalf("clearing the username: %d", got)
	}
	if err := db.Take(&savedOwner, "id = ?", owner.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if savedOwner.Username == nil || *savedOwner.Username != "owner_1" {
		t.Fatalf("the username after a refused clear: %v", savedOwner.Username)
	}
}
