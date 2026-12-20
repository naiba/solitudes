//go:build postgres_test

package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

var profileVersionField = regexp.MustCompile(`name="profile_version" value="([0-9a-f]+)"`)

// A profile form filled before another save changed the profile is not
// saved: the form comes back holding what was written, saying so, and
// saved again from there it is taken. Saved as it came, a member's form
// opened before an administrator cleared the bio put the bio back, unseen;
// so did an administrator's form opened before the member's own save.
func TestPostgresAProfileFormFilledBeforeAnotherSaveIsNotSaved(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	admin := model.Account{Email: "admin@example.com", Nickname: "Admin", Role: model.RoleAdmin, EmailVerifiedAt: &now}
	member := model.Account{Email: "member@example.com", Nickname: "Member", Role: model.RoleUser, EmailVerifiedAt: &now, Bio: "An unwanted bio."}
	for _, account := range []*model.Account{&admin, &member} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	for token, account := range map[string]string{"admin-session": admin.ID, "member-session": member.ID} {
		if err := db.Create(&model.LoginSession{AccountID: account, TokenHash: secretHash(token), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	app := profilePagesTestRouter(t, db)
	app.Use(auth, csrfGuard)
	app.Get("/account/profile", requireAccount, accountProfilePage)
	app.Post("/account/profile", requireAccount, updateAccountProfile)
	app.Get("/admin/users/{id}", requireAdmin, adminUserDetail)
	app.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	send := func(method, path, token string, fields url.Values) (int, string) {
		t.Helper()
		request := httptest.NewRequest(method, "http://localhost:8080"+path, strings.NewReader(fields.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", "http://localhost:8080")
		request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		return response.Code, response.Body.String()
	}
	version := func(body string) string {
		t.Helper()
		match := profileVersionField.FindStringSubmatch(body)
		if match == nil {
			t.Fatal("the form carries no profile version")
		}
		return match[1]
	}
	stored := func() model.Account {
		t.Helper()
		var account model.Account
		if err := db.Take(&account, "id = ?", member.ID).Error; err != nil {
			t.Fatal(err)
		}
		return account
	}
	_, page := send(http.MethodGet, "/account/profile", "member-session", nil)
	memberForm := url.Values{"nickname": {"Member"}, "bio": {"An unwanted bio."}, "directory_visible": {"on"}, "profile_version": {version(page)}}
	_, adminPage := send(http.MethodGet, "/admin/users/"+member.ID, "admin-session", nil)
	if status, _ := send(http.MethodPost, "/admin/users/"+member.ID+"/profile", "admin-session", url.Values{"nickname": {"Member"}, "email": {member.Email},
		"bio": {""}, "username": {""}, "links": {""}, "directory_visible": {"on"}, "profile_version": {version(adminPage)}}); status != http.StatusSeeOther || stored().Bio != "" {
		t.Fatalf("the administrator clearing the bio: %d", status)
	}
	memberForm.Set("nickname", "Member Renamed")
	status, body := send(http.MethodPost, "/account/profile", "member-session", memberForm)
	if status != http.StatusConflict || !strings.Contains(body, "account-profile-error") || !strings.Contains(body, "Member Renamed") {
		t.Fatalf("a form filled before the administrator's save: %d", status)
	}
	if got := stored(); got.Bio != "" || got.Nickname != "Member" {
		t.Fatalf("the stale form was saved: %q %q", got.Nickname, got.Bio)
	}
	memberForm.Set("profile_version", version(body))
	if status, _ := send(http.MethodPost, "/account/profile", "member-session", memberForm); status != http.StatusSeeOther || stored().Nickname != "Member Renamed" {
		t.Fatalf("saved again after checking: %d", status)
	}
	// The administrator's page, opened before the member's save, is stale too.
	if status, _ := send(http.MethodPost, "/admin/users/"+member.ID+"/profile", "admin-session", url.Values{"nickname": {"Member"}, "email": {member.Email},
		"bio": {""}, "username": {""}, "links": {""}, "directory_visible": {"on"}, "profile_version": {version(adminPage)}}); status != http.StatusConflict || stored().Nickname != "Member Renamed" {
		t.Fatalf("the administrator's stale form: %d", status)
	}
}
