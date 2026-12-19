package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/go-uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

var errNoAccount = errors.New("account not found")

func newSecret() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}

func secretHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func findLoginSession(token string) (*model.Account, error) {
	if solitudes.System == nil || solitudes.System.DB == nil || token == "" {
		return nil, errNoAccount
	}
	var session model.LoginSession
	if err := solitudes.System.DB.Where("token_hash = ? AND expires_at > ?", secretHash(token), time.Now()).Take(&session).Error; err != nil {
		return nil, err
	}
	var account model.Account
	if err := solitudes.System.DB.Where("id = ? AND email_verified_at IS NOT NULL AND disabled_at IS NULL", session.AccountID).Take(&account).Error; err != nil {
		return nil, err
	}
	return &account, nil
}

// sessionLookup is replaceable in handler tests. Authentication requires a
// live database session and fails closed when storage is unavailable.
var sessionLookup = findLoginSession

func currentAccount(writer http.ResponseWriter, httpRequest *http.Request) *model.Account {
	account, _ := requestValue(httpRequest, solitudes.CtxAccount).(*model.Account)
	return account
}

func issueLoginSession(writer http.ResponseWriter, httpRequest *http.Request, account *model.Account, remember bool) error {
	token, err := newSecret()
	if err != nil {
		return err
	}
	id, err := uuid.GenerateUUID()
	if err != nil {
		return err
	}
	expires := time.Now().Add(4 * time.Hour)
	if remember {
		expires = time.Now().AddDate(0, 3, 0)
	}
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Serialize session issuance with moderation so an in-flight login cannot survive a ban.
		var stored model.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&stored, "id = ?", account.ID).Error; err != nil {
			return err
		}
		if stored.DisabledAt != nil || stored.EmailVerifiedAt == nil {
			return newHTTPError(http.StatusForbidden)
		}
		if err := tx.Create(&model.LoginSession{ID: id, AccountID: account.ID, TokenHash: secretHash(token), ExpiresAt: expires}).Error; err != nil {
			return err
		}
		reason := "password"
		if strings.Contains(requestPath(httpRequest), "/passkey/") {
			reason = "passkey"
		} else if strings.HasPrefix(requestPath(httpRequest), "/auth/") {
			reason = "oauth"
		}
		return saveAudit(httpRequest.Context(), tx, model.AuditEvent{Action: "session.login", Outcome: "success", ActorID: account.ID,
			Method: httpRequest.Method, Route: requestRoute(httpRequest).Path, Status: http.StatusOK, Reason: reason})
	}); err != nil {
		return fmt.Errorf("create login session: %w", err)
	}
	requestValue(httpRequest, "audit_recorded", true)
	http.SetCookie(writer, &http.Cookie{
		Name: solitudes.AuthCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestScheme(httpRequest) == "https",
	})
	return nil
}

// verifyAccountEmail audits the confirmation and the account that owns the
// link in one transaction. Do not record the address or attribute the action
// to a different account that happens to be signed in on this browser.
func verifyAccountEmail(ctx context.Context, raw string) error {
	if raw == "" {
		return errNoAccount
	}
	return solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// The account is locked before its link (see the lock order): the
		// link is found first without a lock, then read again locked.
		// Locked first, an administrator changing the pending address
		// while its owner opened the link made each wait for the other.
		var found model.EmailAction
		if err := tx.Select("account_id").Where("token_hash = ? AND purpose = ?", secretHash(raw), "verify_email").Take(&found).Error; err != nil {
			return err
		}
		var account model.Account
		if err := tx.Clauses(lockForUpdate).Take(&account, "id = ? AND disabled_at IS NULL", found.AccountID).Error; err != nil {
			return err
		}
		var action model.EmailAction
		if err := tx.Clauses(lockForUpdate).
			Where("token_hash = ? AND purpose = ? AND used_at IS NULL AND expires_at > ?", secretHash(raw), "verify_email", time.Now()).
			Take(&action).Error; err != nil {
			return err
		}
		now := time.Now()
		// Read before the update below, which writes the new address into
		// account: compared after it, a switch looked like a confirmation
		// of the account's own address, and the old address's links stayed
		// usable.
		switched := false
		// A link confirms the address it was sent to (EmailAction.Email):
		// the account's own, or its pending one, which then replaces it.
		// Any other link (sent to an address replaced or given up since)
		// confirms nothing: one confirmed the new address for whoever held
		// the old one.
		updates := map[string]any{"email_verified_at": now}
		switch {
		case action.Email != "" && action.Email == account.Email:
		case action.Email != "" && action.Email == account.PendingEmail:
			// Checked again: the address may have been taken since the
			// change (by a new account, or another change confirmed).
			if err := lockEmailAddress(tx, action.Email); err != nil {
				return err
			}
			var taken int64
			if err := tx.Model(&model.Account{}).Where("(email = ? OR pending_email = ?) AND id <> ?", action.Email, action.Email, account.ID).Count(&taken).Error; err != nil {
				return err
			}
			if taken > 0 {
				return errEmailTakenMeanwhile
			}
			updates["email"], updates["pending_email"] = action.Email, ""
			switched = true
		default:
			return gorm.ErrRecordNotFound
		}
		// Assign once, at first verification. Changing an email must never
		// rotate an existing handle or reactivate a suspended publisher.
		if account.Role == model.RoleUser && account.EmailVerifiedAt == nil && account.FederationPausedAt == nil {
			name, err := model.ReaderHandle(tx, &account)
			if err != nil {
				return err
			}
			updates["username"], updates["reader_identity"] = name, true
		}
		if err := tx.Model(&account).Updates(updates).Error; err != nil {
			return err
		}
		// Its other links confirm nothing any more: all of them once the
		// pending address took over, those of the same address otherwise.
		// Spent all at once, a link to the old address, opened by whoever
		// holds that mailbox, spent the new address's link too.
		spent := tx.Model(&model.EmailAction{}).Where("account_id = ? AND purpose = ? AND used_at IS NULL", account.ID, "verify_email")
		if !switched {
			spent = spent.Where("email = ?", action.Email)
		}
		if err := spent.Update("used_at", now).Error; err != nil {
			return err
		}
		details := "email_verified"
		if switched {
			details = "pending_email_confirmed"
		}
		return saveAudit(ctx, tx, model.AuditEvent{Action: "account.verify", Outcome: "success", ActorID: account.ID, TargetID: account.ID,
			Method: http.MethodGet, Route: "/verify-email", Status: http.StatusFound, Details: details})
	})
}

// errEmailTakenMeanwhile refuses a pending address another account took
// before it was confirmed.
var errEmailTakenMeanwhile = newHTTPError(http.StatusConflict, "this address now belongs to another account; ask for the change again with another address")

func safeReturnPath(raw string) string {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") {
		return ""
	}
	// Browsers remove tabs and newlines from a URL before resolving it, which
	// turns "/\t/host" into the protocol-relative "//host". Refuse every
	// control character instead of listing the ones known to be stripped.
	for _, character := range raw {
		if character < 0x20 || character == 0x7f {
			return ""
		}
	}
	return raw
}

func publicBaseURL() string {
	host := solitudes.System.Config().Site.Domain
	if parsed, err := url.Parse("//" + host); err == nil {
		if parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1" {
			return "http://" + host
		}
	}
	return "https://" + host
}

func validSiteDomain() bool {
	host := strings.TrimSpace(solitudes.System.Config().Site.Domain)
	if host == "" || strings.ContainsAny(host, "/\\?#@ \t\r\n") {
		return false
	}
	u, err := url.Parse("//" + host)
	return err == nil && u.Host == host && u.Hostname() != "" && u.User == nil
}

func requireAdmin(writer http.ResponseWriter, httpRequest *http.Request) error {
	if account := currentAccount(writer, httpRequest); account == nil || !account.Role.IsAdmin() {
		return newHTTPError(http.StatusForbidden, "administrator required")
	}
	return nil
}

func requireAccount(writer http.ResponseWriter, httpRequest *http.Request) error {
	if currentAccount(writer, httpRequest) == nil {
		if httpRequest.Method == http.MethodGet {
			return redirectResponse(writer, httpRequest, "/login?return_to="+url.QueryEscape(requestTarget(httpRequest)), http.StatusFound)
		}
		return redirectResponse(writer, httpRequest, "/login", http.StatusFound)
	}
	return nil
}

// A unique constraint on email cannot protect a concurrent reservation
// in pending_email. All four writers serialize on the normalized address.
func lockEmailAddress(tx *gorm.DB, address string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	} // SQLite serializes writers.
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "email:"+strings.ToLower(strings.TrimSpace(address))).Error
}
