//go:build postgres_test

package router

import (
	"context"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/notify"
	"github.com/naiba/solitudes/pkg/translator"
)

const longIntroduction = "A long introduction written with care.\n\nIt has several paragraphs, and losing it would hurt."

// migrateProfilePageTables adds what the account and user pages read: a
// profile save that fails shows them again (see showProfileDraft).
func migrateProfilePageTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&model.Passkey{}, &model.ExternalIdentity{}, &model.AuditEvent{}, &model.LoginSummary{}, &model.OIDCClient{},
		&model.OIDCAuthRequest{}, &model.OIDCAccessToken{}, &model.OIDCRefreshToken{}, &model.EmailAction{}); err != nil {
		t.Fatal(err)
	}
}

// profilePagesTestRouter is a router rendering pages, with the tables of
// the account and user pages, for tests of a bare database.
func profilePagesTestRouter(t *testing.T, db *gorm.DB) *testHTTPRouter {
	t.Helper()
	if err := db.AutoMigrate(&model.Article{}, &model.Comment{}, &model.FediverseFollower{}, &model.FediverseBlock{}, &model.FediverseDelivery{}, &model.ActorKey{},
		&model.RemoteActor{}, &model.RemotePost{}, &model.RemotePostRecipient{}, &model.FollowedSource{}, &model.FeedSource{},
		&model.RemotePostOrigin{}, &model.RemoteReaction{}, &model.Webmention{}); err != nil {
		t.Fatal(err)
	}
	migrateProfilePageTables(t, db)
	t.Chdir("..")
	previousEngine, previousTranslations := globalDynamicEngine.engine, translator.Trans
	t.Cleanup(func() { globalDynamicEngine.engine, translator.Trans = previousEngine, previousTranslations })
	solitudes.System.Config().Site.Theme = "indie"
	solitudes.System.Config().Admin.Theme = "default"
	if err := LoadTemplates(); err != nil {
		t.Fatal(err)
	}
	app := newTestRouter(testHTTPOptions{Views: globalDynamicEngine, ErrorHandler: func(writer http.ResponseWriter, httpRequest *http.Request, err error) error {
		t.Logf("%s %s: %v", httpRequest.Method, requestPath(httpRequest), err)
		return applicationError(writer, httpRequest, err)
	}})
	app.Use(trans)
	return app
}

// draftShown checks a page answered status with the profile form holding
// what was written and the reason (testid of the notice).
func draftShown(t *testing.T, status, wantStatus int, body, notice string, values ...string) {
	t.Helper()
	if status != wantStatus || !strings.Contains(body, `data-testid="`+notice+`"`) {
		t.Fatalf("answered %d (want %d), notice %s shown %v", status, wantStatus, notice, strings.Contains(body, notice))
	}
	for _, value := range values {
		if !strings.Contains(body, html.EscapeString(value)) {
			t.Fatalf("the form lost %q", value)
		}
	}
}

// A member's profile save that fails shows the profile form again holding
// what was written, with why, in every theme. It answered with an error
// page, and an introduction written at length was lost.
func TestPostgresAMemberProfileNotSavedComesBackWithTheDraft(t *testing.T) {
	for _, theme := range []string{"cactus", "folio", "indie"} {
		t.Run(theme, func(t *testing.T) {
			site := newFollowingTestSite(t, theme)
			migrateProfilePageTables(t, site.db)
			site.pages.Get("/account/profile", requireAccount, accountProfilePage)
			site.pages.Post("/account/profile", requireAccount, updateAccountProfile)
			taken := "taken_name"
			if err := site.db.Create(&model.Account{Email: "other@example.test", Nickname: "Other", Username: &taken}).Error; err != nil {
				t.Fatal(err)
			}
			form := url.Values{"nickname": {"Morgan Renamed"}, "username": {taken}, "bio": {longIntroduction}, "links": {"https://morgan.example"}}
			status, body, _ := site.page(t, http.MethodPost, "/account/profile", "reader-session", form)
			draftShown(t, status, http.StatusConflict, body, "account-profile-error", "Morgan Renamed", taken, longIntroduction, "https://morgan.example")

			// The queue that carries the profile to followers' servers fails.
			if err := site.db.Create(&model.FediverseFollower{AccountID: site.reader.ID, ActorID: "https://remote.example/users/x", Inbox: "https://remote.example/inbox"}).Error; err != nil {
				t.Fatal(err)
			}
			failInserts(t, site.db, "fediverse_deliveries")
			form.Set("username", *site.reader.Username)
			status, body, _ = site.page(t, http.MethodPost, "/account/profile", "reader-session", form)
			draftShown(t, status, http.StatusServiceUnavailable, body, "account-profile-error", "Morgan Renamed", longIntroduction)
			var stored model.Account
			if err := site.db.Take(&stored, "id = ?", site.reader.ID).Error; err != nil {
				t.Errorf("query: %v", err)
			}
			if stored.Bio == longIntroduction {
				t.Fatal("the profile was saved, though its Update was not queued")
			}
		})
	}
}

// An administrator's edit of a profile that fails shows the form again
// holding what was written, with why.
func TestPostgresAnAdministratorProfileEditNotSavedComesBackWithTheDraft(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	migrateProfilePageTables(t, site.db)
	site.pages.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	taken := "taken_name"
	if err := site.db.Create(&model.Account{Email: "other@example.test", Nickname: "Other", Username: &taken}).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"nickname": {"Morgan Edited"}, "email": {site.reader.Email}, "username": {taken}, "bio": {longIntroduction}}
	status, body, _ := site.page(t, http.MethodPost, "/admin/users/"+site.reader.ID+"/profile", "author-session", form)
	draftShown(t, status, http.StatusConflict, body, "user-profile-error", "Morgan Edited", taken, longIntroduction)
}

// mailFor sets up mail sending to addr (the catcher, or nothing).
func mailFor(t *testing.T, port int) {
	t.Helper()
	configureAccountTestProxy(t, solitudes.System.Config(), "http://proxy.example:8080")
	email := &solitudes.System.Config().Email
	previous := *email
	t.Cleanup(func() { *email = previous })
	email.Host, email.Port, email.User = "127.0.0.1", port, "test@localhost"
}

// A new address an administrator gives an account gets its confirmation
// once the change is saved, with the account no longer locked: mailed
// from inside the save, the account was locked for as long as the mail
// server took, and a save that failed after it left a link that
// confirmed nothing. When it cannot be sent, the address stays pending
// (to be sent again) and the account keeps its address; the rest of the
// edit stays.
func TestPostgresAnAdministratorChangesAnAddressAndTheConfirmationFollowsTheSave(t *testing.T) {
	site := newFollowingTestSite(t, "indie")
	migrateProfilePageTables(t, site.db)
	site.pages.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	other := otherTestConnection(t, site.db)
	stored := func() model.Account {
		t.Helper()
		var account model.Account
		if err := site.db.Take(&account, "id = ?", site.reader.ID).Error; err != nil {
			t.Fatal(err)
		}
		return account
	}
	change := func(nickname, email string) (int, string) {
		status, body, _ := site.page(t, http.MethodPost, "/admin/users/"+site.reader.ID+"/profile", "author-session",
			url.Values{"nickname": {nickname}, "email": {email}, "username": {*site.reader.Username}})
		return status, body
	}
	t.Run("the mail server cannot be reached", func(t *testing.T) {
		closed, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := closed.Addr().(*net.TCPAddr).Port
		closed.Close()
		previousDial := notify.DialSMTP
		notify.DialSMTP = (&net.Dialer{}).DialContext
		t.Cleanup(func() { notify.DialSMTP = previousDial })
		mailFor(t, port)
		status, body := change("Morgan Kept", "unreachable@new.example")
		draftShown(t, status, http.StatusServiceUnavailable, body, "user-profile-error", "unreachable@new.example")
		account := stored()
		if account.Email != site.reader.Email || account.EmailVerifiedAt == nil || account.Nickname != "Morgan Kept" || account.PendingEmail != "unreachable@new.example" {
			t.Fatalf("after a confirmation that could not be sent: %s verified %v, nickname %q, pending %q", account.Email, account.EmailVerifiedAt != nil,
				account.Nickname, account.PendingEmail)
		}
		if !strings.Contains(body, `data-testid="user-pending-email-resend"`) {
			t.Fatal("the page offers no way to send the confirmation again")
		}
	})
	t.Run("the mail is sent after the save", func(t *testing.T) {
		port, messages := startMailCatcher(t)
		mailFor(t, port)
		catcher := notify.DialSMTP
		var seen string
		var lockErr error
		notify.DialSMTP = func(ctx context.Context, network, address string) (net.Conn, error) {
			lockErr = other.Transaction(func(tx *gorm.DB) error {
				return tx.Raw("SELECT pending_email FROM accounts WHERE id = ? FOR UPDATE NOWAIT", site.reader.ID).Scan(&seen).Error
			})
			return catcher(ctx, network, address)
		}
		t.Cleanup(func() { notify.DialSMTP = catcher })
		if status, _ := change("Morgan Kept", "reader@new.example"); status != http.StatusSeeOther {
			t.Fatalf("changing the address: %d", status)
		}
		if lockErr != nil || seen != "reader@new.example" {
			t.Fatalf("while mailing, the account was %q (%v): the change was not saved yet", seen, lockErr)
		}
		if message := <-messages; !strings.Contains(message, "To: reader@new.example") {
			t.Fatalf("the confirmation went to: %s", message)
		}
	})
}
