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

// Administrators review and correct every public field of a user, and can
// clear what the user wrote in one step. Each change is audited; a new email
// address must be verified again; a handle cannot be taken from another user.
func TestPostgresAdminReviewsAndEditsAUserProfile(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	taken := "taken_name"
	admin := model.Account{Email: "admin@example.com", Nickname: "Admin", Role: model.RoleAdmin, EmailVerifiedAt: &now}
	reader := model.Account{Email: "reader@example.com", Nickname: "Reader", Role: model.RoleUser, EmailVerifiedAt: &now,
		Bio: "Buy pills at https://spam.example\n\n## Offensive\n\nText", Links: "https://spam.example"}
	other := model.Account{Email: "other@example.com", Nickname: "Other", Role: model.RoleUser, Username: &taken}
	for _, account := range []*model.Account{&admin, &reader, &other} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.LoginSession{AccountID: admin.ID, TokenHash: secretHash("admin-session"), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.LoginSession{AccountID: reader.ID, TokenHash: secretHash("reader-session"), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	// An edit refused shows the user page again (see showProfileDraft).
	app := profilePagesTestRouter(t, db)
	app.Use(auth, csrfGuard)
	app.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	app.Post("/admin/users/{id}/clear-profile", requireAdmin, adminClearUserProfile)
	post := func(action, token string, fields url.Values) int {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "http://localhost:8080/admin/users/"+reader.ID+"/"+action, strings.NewReader(fields.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", "http://localhost:8080")
		request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: token})
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		return response.Code
	}
	profile := url.Values{"nickname": {"Reader"}, "email": {"reader@example.com"}, "bio": {"Cleaned bio\r\n\r\nHello"}, "username": {"reader_one"},
		"links": {"https://reader.example"}, "directory_visible": {"on"}}
	if status := post("profile", "reader-session", profile); status != http.StatusForbidden {
		t.Fatalf("a reader edited another profile: %d", status)
	}
	withTakenName := url.Values{}
	for key, values := range profile {
		withTakenName[key] = values
	}
	withTakenName.Set("username", taken)
	if status := post("profile", "admin-session", withTakenName); status != http.StatusConflict {
		t.Fatalf("taking another user's handle: %d, want 409", status)
	}
	withBadLink := url.Values{}
	for key, values := range profile {
		withBadLink[key] = values
	}
	withBadLink.Set("links", "javascript:alert(1)")
	if status := post("profile", "admin-session", withBadLink); status != http.StatusBadRequest {
		t.Fatalf("an invalid link: %d, want 400", status)
	}

	profile.Set("email", "New@Example.com")
	// A new address waits for its confirmation by mail (see
	// TestPostgresANewAddressWaitsForItsConfirmation).
	port, messages := startMailCatcher(t)
	invalidAccountTestProxy(t)
	solitudes.System.Config().Email.Host = "127.0.0.1"
	solitudes.System.Config().Email.Port = port
	solitudes.System.Config().Email.User = "test@localhost"
	if status := post("profile", "admin-session", profile); status != 409 {
		t.Errorf("unavailable mail: %d", status)
	}
	var pending int64
	if err := db.Raw("SELECT (SELECT count(*) FROM accounts WHERE pending_email<>'')+(SELECT count(*) FROM email_actions)").Row().Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
	configureAccountTestProxy(t, solitudes.System.Config(), "http://proxy.example:8080")
	if status := post("profile", "admin-session", profile); status != http.StatusSeeOther {
		t.Fatalf("save profile: %d", status)
	}
	select {
	case message := <-messages:
		if !strings.Contains(message, "To: new@example.com") {
			t.Fatalf("the confirmation went to: %s", message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no confirmation was sent to the new address")
	}
	var stored model.Account
	if err := db.Take(&stored, "id = ?", reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Bio != "Cleaned bio\n\nHello" || stored.Links != "https://reader.example" ||
		stored.Username == nil || *stored.Username != "reader_one" || stored.Email != "reader@example.com" || stored.PendingEmail != "new@example.com" ||
		stored.EmailVerifiedAt == nil || stored.DirectoryHidden {
		t.Fatalf("stored profile %+v", stored)
	}
	var event model.AuditEvent
	if err := db.Take(&event, "action = ? AND target_id = ?", "user.profile.update", reader.ID).Error; err != nil || event.ActorID != admin.ID ||
		event.Details != "bio,links,username,pending_email" {
		t.Fatalf("profile audit %+v %v", event, err)
	}
	// The same form again sends the pending address a new link, and changes
	// nothing to audit.
	if status := post("profile", "admin-session", profile); status != http.StatusSeeOther {
		t.Fatalf("saving unchanged: %d", status)
	}
	select {
	case message := <-messages:
		if !strings.Contains(message, "To: new@example.com") {
			t.Fatalf("the confirmation sent again went to: %s", message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the pending address was not sent its link again")
	}
	var updates int64
	if err := db.Model(&model.AuditEvent{}).Where("action = ? AND target_id = ?", "user.profile.update", reader.ID).Count(&updates).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if updates != 1 {
		t.Fatalf("an unchanged save was audited (%d events)", updates)
	}

	if status := post("clear-profile", "admin-session", url.Values{}); status != http.StatusBadRequest {
		t.Fatalf("clearing without confirmation: %d, want 400", status)
	}
	if status := post("clear-profile", "admin-session", url.Values{"confirm": {"clear"}}); status != http.StatusSeeOther {
		t.Fatalf("clear profile: %d", status)
	}
	if err := db.Take(&stored, "id = ?", reader.ID).Error; err != nil {
		t.Errorf("query: %v", err)
	}
	if stored.Bio != "" || stored.Links != "" || stored.Nickname != "Reader" {
		t.Fatalf("after clearing %+v", stored)
	}
	// A fresh value: gorm adds the primary key of a filled struct to the
	// query, so reusing the update event could never find the clear event.
	var cleared model.AuditEvent
	if err := db.Take(&cleared, "action = ? AND target_id = ?", "user.profile.clear", reader.ID).Error; err != nil || cleared.ActorID != admin.ID {
		t.Fatalf("clear audit %+v %v", cleared, err)
	}
	if err := db.Model(&model.Account{}).Where("id=?", reader.ID).Updates(map[string]any{"disabled_at": time.Now(), "bio": "before"}).Error; err != nil {
		t.Fatal(err)
	}
	if status := post("clear-profile", "admin-session", url.Values{"confirm": {"clear"}}); status != http.StatusSeeOther {
		t.Errorf("clear disabled profile %d", status)
	}
	if err := db.Take(&stored, "id=?", reader.ID).Error; err != nil || stored.Bio != "" || stored.DisabledAt == nil {
		t.Errorf("disabled profile not cleared: %v", err)
	}
}
