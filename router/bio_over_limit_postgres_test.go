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

func TestPostgresProfileBioLimitAppliesToEverySave(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	long := strings.Repeat("b", 500) + "\n\n" + strings.Repeat("i", 5000)
	admin := model.Account{Email: "admin@example.com", Nickname: "Admin", Role: model.RoleAdmin, EmailVerifiedAt: &now}
	member := model.Account{Email: "member@example.com", Nickname: "Member", Role: model.RoleUser, EmailVerifiedAt: &now, Bio: long}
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
	stored := func() model.Account {
		var account model.Account
		if err := db.Take(&account, "id = ?", member.ID).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return account
	}
	if status, body := send(http.MethodGet, "/account/profile", "member-session", nil); status != http.StatusOK || !strings.Contains(body, "account-profile-bio-over-limit") {
		t.Fatalf("the member's form does not ask to shorten the bio: %d", status)
	}
	if status, _ := send(http.MethodPost, "/account/profile", "member-session", url.Values{"nickname": {"Renamed"}, "bio": {long}, "directory_visible": {"on"}}); status != http.StatusBadRequest {
		t.Fatalf("saving the nickname of a profile whose bio is over the limit: %d", status)
	}
	if got := stored(); got.Nickname != "Member" || got.Bio != long {
		t.Fatalf("after the save: %q, bio kept %v", got.Nickname, got.Bio == long)
	}
	if status, body := send(http.MethodPost, "/account/profile", "member-session", url.Values{"nickname": {"Renamed"}, "bio": {long + " more"}, "directory_visible": {"on"}}); status != http.StatusBadRequest ||
		!strings.Contains(body, "account-profile-error") {
		t.Fatalf("a changed bio still over the limit: %d", status)
	}
	if status, _ := send(http.MethodPost, "/account/profile", "member-session", url.Values{"nickname": {"Renamed"}, "bio": {"Short now."}, "directory_visible": {"on"}}); status != http.StatusSeeOther || stored().Bio != "Short now." {
		t.Fatalf("a bio shortened: %d", status)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", member.ID).Update("bio", long).Error; err != nil {
		t.Fatal(err)
	}
	if status, body := send(http.MethodGet, "/admin/users/"+member.ID, "admin-session", nil); status != http.StatusOK || !strings.Contains(body, "user-profile-bio-over-limit") {
		t.Fatalf("the administrator's form does not say the bio is over the limit: %d", status)
	}
	if status, _ := send(http.MethodPost, "/admin/users/"+member.ID+"/profile", "admin-session", url.Values{"nickname": {"By The Admin"}, "email": {member.Email},
		"bio": {long}, "username": {""}, "links": {""}, "directory_visible": {"on"}}); status != http.StatusBadRequest || stored().Nickname != "Renamed" {
		t.Fatalf("an administrator saving the nickname of a profile whose bio is over the limit: %d", status)
	}
	if status, _ := send(http.MethodPost, "/admin/users/"+member.ID+"/profile", "admin-session", url.Values{"nickname": {"By The Admin"}, "email": {member.Email}, "bio": {strings.Repeat("字", model.MaxBioRunes)}}); status != http.StatusSeeOther || stored().Nickname != "By The Admin" {
		t.Fatalf("admin at the limit: %d", status)
	}
}
