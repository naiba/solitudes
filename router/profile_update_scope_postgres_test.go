//go:build postgres_test

package router

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Followers' servers are told of a profile save only when it changes what
// they show (name, introduction, links, handle). A new address waiting for
// confirmation sent every follower's server an Update of a profile that
// had not changed.
func TestPostgresAProfileSaveTellsFollowersOnlyOfWhatTheySee(t *testing.T) {
	site := federatedReader(t)
	site.pages.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	port, messages := startMailCatcher(t)
	config := solitudes.System.Config()
	configureAccountTestProxy(t, solitudes.System.Config(), "http://proxy.example:8080")
	config.Email.Host, config.Email.Port, config.Email.User = "127.0.0.1", port, "test@localhost"
	var reader model.Account
	if err := site.db.Take(&reader, "id = ?", site.reader.ID).Error; err != nil {
		t.Fatal(err)
	}
	save := func(email, nickname string) {
		t.Helper()
		form := url.Values{"nickname": {nickname}, "email": {email}, "bio": {reader.Bio}, "username": {*reader.Username}, "links": {reader.Links}}
		if !reader.DirectoryHidden {
			form.Set("directory_visible", "on")
		}
		if status, body, _ := site.page(t, http.MethodPost, "/admin/users/"+reader.ID+"/profile", "author-session", form); status != http.StatusSeeOther {
			t.Fatalf("saving the profile: %d %s", status, body)
		}
	}
	updates := func() int64 {
		var count int64
		if err := site.db.Model(&model.FediverseDelivery{}).Where("account_id = ? AND activity = ?", reader.ID, profileUpdateActivity).Count(&count).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		return count
	}
	save("morgan@new.example", reader.Nickname)
	confirmationLink(t, messages, "morgan@new.example")
	if count := updates(); count != 0 {
		t.Fatalf("Updates queued for a new address alone: %d, want 0", count)
	}
	save("morgan@new.example", "Morgan Renamed")
	if count := updates(); count != 1 {
		t.Fatalf("Updates queued for a new name: %d, want 1", count)
	}
}
