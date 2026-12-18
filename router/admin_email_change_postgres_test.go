//go:build postgres_test

package router

import (
	"context"
	"errors"
	"io"
	"mime/quotedprintable"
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

// confirmationLink reads the one-time link out of a mailed confirmation.
func confirmationLink(t *testing.T, messages <-chan string, to string) string {
	t.Helper()
	var message string
	select {
	case message = <-messages:
	case <-time.After(3 * time.Second):
		t.Fatalf("no confirmation was sent to %s", to)
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(message)))
	if err != nil {
		t.Fatal(err)
	}
	link := regexp.MustCompile(`verify-email\?token=([a-f0-9]{64})`).FindStringSubmatch(string(decoded))
	if link == nil || !strings.Contains(message, "To: "+to) {
		t.Fatalf("the confirmation: %s", message)
	}
	// It says it confirms a new address: sent with the registration text,
	// it could not be told from a registration someone else started.
	if !strings.Contains(string(decoded), "new email address") || strings.Contains(string(decoded), "finish registration") {
		t.Fatalf("the confirmation of a new address reads as a registration: %s", decoded)
	}
	return link[1]
}

// A new address an administrator gives an account waits for its owner to
// confirm it (Account.PendingEmail): the account keeps its address, its
// verification and its sign-in until then, and only the link mailed to
// the new address confirms it. Changed at once and confirmed after, the
// account was unverified, its owner locked out, and a mail that failed
// had to be undone.
func TestPostgresANewAddressWaitsForItsConfirmation(t *testing.T) {
	db := newPostgresIdentityTestDB(t)
	previous := solitudes.System
	t.Cleanup(func() { solitudes.System = previous })
	config := &model.Config{}
	config.Site.Domain = "localhost:8080"
	solitudes.System = (&solitudes.SysVariable{DB: db}).WithConfig(config)
	now := time.Now()
	admin := model.Account{Email: "admin@example.com", Nickname: "Admin", Role: model.RoleAdmin, EmailVerifiedAt: &now}
	reader := model.Account{Email: "reader@example.com", Nickname: "Reader", Role: model.RoleUser, EmailVerifiedAt: &now}
	other := model.Account{Email: "other@example.com", Nickname: "Other", Role: model.RoleUser, EmailVerifiedAt: &now, PendingEmail: "claimed@new.example"}
	for _, account := range []*model.Account{&admin, &reader, &other} {
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
	}
	for token, account := range map[string]string{"admin-session": admin.ID, "reader-session": reader.ID} {
		if err := db.Create(&model.LoginSession{AccountID: account, TokenHash: secretHash(token), ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A link sent to the reader's address before, not used yet.
	if err := db.Create(&model.EmailAction{AccountID: reader.ID, TokenHash: secretHash("old-address-link"), Purpose: "verify_email",
		Email: reader.Email, ExpiresAt: now.Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	// An edit refused or a mail not sent shows the user page again.
	app := profilePagesTestRouter(t, db)
	app.Use(auth, csrfGuard)
	app.Post("/admin/users/{id}/profile", requireAdmin, adminUpdateUserProfile)
	app.Post("/admin/users/{id}/pending-email", requireAdmin, adminPendingEmail)
	var responseBody string
	post := func(path string, fields url.Values) (int, string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "http://localhost:8080"+path, strings.NewReader(fields.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", "http://localhost:8080")
		request.AddCookie(&http.Cookie{Name: solitudes.AuthCookie, Value: "admin-session"})
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		responseBody = response.Body.String()
		return response.Code, response.Header().Get("Location")
	}
	change := func(account *model.Account, email string) (int, string) {
		return post("/admin/users/"+account.ID+"/profile", url.Values{"nickname": {account.Nickname}, "email": {email}, "bio": {""}, "username": {""}, "links": {""}})
	}
	stored := func(account *model.Account) model.Account {
		t.Helper()
		var row model.Account
		if err := db.Take(&row, "id = ?", account.ID).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	unchanged := func(t *testing.T, account *model.Account, pending string) {
		t.Helper()
		row := stored(account)
		if row.Email != account.Email || row.EmailVerifiedAt == nil || row.PendingEmail != pending {
			t.Fatalf("%s: %s verified %v, pending %q (want %q)", account.Nickname, row.Email, row.EmailVerifiedAt != nil, row.PendingEmail, pending)
		}
		if found, err := findLoginSession(map[string]string{admin.ID: "admin-session", reader.ID: "reader-session"}[account.ID]); err != nil || found.ID != account.ID {
			t.Fatalf("%s cannot sign in: %v", account.Nickname, err)
		}
	}

	t.Run("without mail sending, refused", func(t *testing.T) {
		if status, _ := change(&reader, "reader@new.example"); status != http.StatusConflict {
			t.Fatalf("a change that could never be confirmed: %d", status)
		}
		unchanged(t, &reader, "")
	})
	port, messages := startMailCatcher(t)
	configureAccountTestProxy(t, solitudes.System.Config(), "http://proxy.example:8080")
	solitudes.System.Config().Email.Host = "127.0.0.1"
	solitudes.System.Config().Email.Port = port
	solitudes.System.Config().Email.User = "test@localhost"
	t.Run("pending addresses are exclusive across accounts", func(t *testing.T) {
		otherDB := otherTestConnection(t, db)
		first := db.Begin()
		defer first.Rollback()
		if _, err := requestEmailChange(first, &reader, "exclusive@example.net"); err != nil {
			t.Fatal(err)
		}
		second := otherDB.Begin()
		defer second.Rollback()
		if err := second.Exec("SET LOCAL lock_timeout='250ms'").Error; err != nil {
			t.Fatal(err)
		}
		if _, err := requestEmailChange(second, &admin, "exclusive@example.net"); err == nil || !strings.Contains(err.Error(), "55P03") {
			t.Errorf("second writer did not wait: %v", err)
		}
	})
	t.Run("an address another account has or waits to confirm", func(t *testing.T) {
		for _, taken := range []string{other.Email, other.PendingEmail} {
			if status, _ := change(&reader, taken); status != http.StatusConflict {
				t.Fatalf("%s: %d, want 409", taken, status)
			}
		}
		unchanged(t, &reader, "")
	})
	var firstLink string
	t.Run("pending until confirmed, signing in as before", func(t *testing.T) {
		status, location := change(&reader, "first@new.example")
		if status != http.StatusSeeOther || !strings.Contains(location, "pending_email=sent") {
			t.Fatalf("changing the address: %d %s", status, location)
		}
		firstLink = confirmationLink(t, messages, "first@new.example")
		unchanged(t, &reader, "first@new.example")
	})
	t.Run("a link to the old address confirms only the old address", func(t *testing.T) {
		if err := verifyAccountEmail(context.Background(), "old-address-link"); err != nil {
			t.Fatal(err)
		}
		unchanged(t, &reader, "first@new.example")
		// The new address's link is still usable: spent with it, whoever
		// held the old mailbox could cancel the change.
		var first model.EmailAction
		if err := db.Take(&first, "token_hash = ?", secretHash(firstLink)).Error; err != nil || first.UsedAt != nil {
			t.Fatalf("the new address's link after the old one was used: %+v %v", first, err)
		}
	})
	var secondLink string
	t.Run("changed again, the earlier address's link confirms nothing", func(t *testing.T) {
		if status, _ := change(&reader, "second@new.example"); status != http.StatusSeeOther {
			t.Fatalf("changing again: %d", status)
		}
		if status, _ := post("/admin/users/"+reader.ID+"/pending-email", url.Values{"action": {"cancel"}, "pending_email": {"first@new.example"}}); status != 409 {
			t.Fatalf("stale cancel: %d", status)
		}
		secondLink = confirmationLink(t, messages, "second@new.example")
		if err := verifyAccountEmail(context.Background(), firstLink); err == nil {
			t.Fatal("the link of an address replaced since confirmed it")
		}
		unchanged(t, &reader, "second@new.example")
	})
	t.Run("sent again, the earlier link confirms nothing", func(t *testing.T) {
		if status, location := post("/admin/users/"+reader.ID+"/pending-email", url.Values{"action": {"resend"}, "pending_email": {"second@new.example"}}); status != http.StatusSeeOther || !strings.Contains(location, "pending_email=sent") {
			t.Fatalf("sending again: %d %s", status, location)
		}
		resent := confirmationLink(t, messages, "second@new.example")
		if err := verifyAccountEmail(context.Background(), secondLink); err == nil {
			t.Fatal("a link sent before the last one still confirmed")
		}
		secondLink = resent
	})
	workingProxy := solitudes.System.Config().Egress.Proxy
	t.Run("invalid proxy preserves the outstanding confirmation", func(t *testing.T) {
		invalidAccountTestProxy(t)
		if status, _ := change(&reader, "replacement@new.example"); status != http.StatusConflict {
			t.Fatalf("replacement: %d", status)
		}
		if status, _ := post("/admin/users/"+reader.ID+"/pending-email", url.Values{"action": {"resend"}, "pending_email": {"second@new.example"}}); status != http.StatusConflict {
			t.Fatalf("resend: %d", status)
		}
		unchanged(t, &reader, "second@new.example")
		var links []model.EmailAction
		if err := db.Where("account_id=? AND purpose='verify_email' AND used_at IS NULL", reader.ID).Find(&links).Error; err != nil || len(links) != 1 || links[0].TokenHash != secretHash(secondLink) || links[0].Email != "second@new.example" {
			t.Fatalf("pending links after rejected changes: %d, %v", len(links), err)
		}
		if len(messages) != 0 {
			t.Fatal("mailed a link with an invalid proxy")
		}
	})
	configureAccountTestProxy(t, solitudes.System.Config(), workingProxy)
	t.Run("taken by another account before it is confirmed", func(t *testing.T) {
		if err := db.Model(&model.Account{}).Where("id = ?", other.ID).Update("email", "second@new.example").Error; err != nil {
			t.Fatal(err)
		}
		if err := verifyAccountEmail(context.Background(), secondLink); !errors.Is(err, errEmailTakenMeanwhile) {
			t.Fatalf("confirming an address taken meanwhile: %v", err)
		}
		unchanged(t, &reader, "second@new.example")
		if err := db.Model(&model.Account{}).Where("id = ?", other.ID).Update("email", other.Email).Error; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("confirmed, the new address takes over", func(t *testing.T) {
		// A link to the old address, still unused when the new one is
		// confirmed, confirms nothing after.
		if err := db.Create(&model.EmailAction{AccountID: reader.ID, TokenHash: secretHash("old-address-later-link"), Purpose: "verify_email",
			Email: reader.Email, ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := verifyAccountEmail(context.Background(), secondLink); err != nil {
			t.Fatal(err)
		}
		row := stored(&reader)
		if row.Email != "second@new.example" || row.PendingEmail != "" || row.EmailVerifiedAt == nil {
			t.Fatalf("after confirming: %s pending %q verified %v", row.Email, row.PendingEmail, row.EmailVerifiedAt != nil)
		}
		var open int64
		if err := db.Model(&model.EmailAction{}).Where("account_id = ? AND used_at IS NULL", reader.ID).Count(&open).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if open != 0 {
			t.Fatalf("%d links still open once the address was confirmed", open)
		}
		// Recorded as the account's own change, by the account.
		var records []model.AuditEvent
		db.Where("action = ? AND details = ?", "account.verify", "pending_email_confirmed").Find(&records)
		if len(records) != 1 || records[0].TargetID != reader.ID || records[0].ActorID != reader.ID || records[0].Outcome != "success" {
			t.Fatalf("the confirmation's audit records: %+v", records)
		}
	})
	t.Run("withdrawn, its link confirms nothing", func(t *testing.T) {
		if status, _ := change(&admin, "admin@new.example"); status != http.StatusSeeOther {
			t.Fatalf("an administrator changing their own address: %d", status)
		}
		link := confirmationLink(t, messages, "admin@new.example")
		unchanged(t, &admin, "admin@new.example")
		if status, location := post("/admin/users/"+admin.ID+"/pending-email", url.Values{"action": {"cancel"}, "pending_email": {"admin@new.example"}}); status != http.StatusSeeOther || !strings.Contains(location, "pending_email=cancelled") {
			t.Fatalf("withdrawing: %d %s", status, location)
		}
		if err := verifyAccountEmail(context.Background(), link); err == nil {
			t.Fatal("the link of a withdrawn address confirmed it")
		}
		unchanged(t, &admin, "")
		var cancelled int64
		if err := db.Model(&model.AuditEvent{}).Where("action = ? AND target_id = ? AND details = ?", "user.profile.update", admin.ID, "pending_email_cancelled").Count(&cancelled).Error; err != nil {
			t.Errorf("query: %v", err)
		}
		if cancelled != 1 {
			t.Fatalf("%d audit events for the withdrawal", cancelled)
		}
	})
	t.Run("failed SMTP keeps the new draft version", func(t *testing.T) {
		before := stored(&admin)
		solitudes.System.Config().Email.Port = 1
		status, _ := post("/admin/users/"+admin.ID+"/profile", url.Values{"nickname": {before.Nickname}, "email": {"unsent@example.net"}, "profile_version": {profileVersion(&before)}, "bio": {"keep this biography"}})
		after := stored(&admin)
		match := profileVersionField.FindStringSubmatch(responseBody)
		if status != 503 || after.Email != before.Email || after.PendingEmail != "unsent@example.net" || !strings.Contains(responseBody, "keep this biography") || len(match) != 2 || match[1] != profileVersion(&after) || match[1] == profileVersion(&before) {
			t.Fatalf("status %d, pending %q, version %v", status, after.PendingEmail, match)
		}
	})
}
