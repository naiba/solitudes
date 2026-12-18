package router

import (
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/go-uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/notify"
	"github.com/naiba/solitudes/pkg/translator"
)

type registrationForm struct {
	Email     string `form:"email"`
	Nickname  string `form:"nickname"`
	Password  string `form:"password"`
	Captcha   string `form:"captcha"`
	CaptchaID string `form:"captchaId"`
}

func registerPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	writer.Header().Set("Cache-Control", "no-store")
	return renderPage(writer, httpRequest, http.StatusOK, "site/register", injectSiteData(writer, httpRequest, viewData{
		"title": requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator).T("create_account"), "noindex": true,
		"registration_available": emailSendingConfigured(),
		"return_to":              safeReturnPath(queryValue(httpRequest, "return_to")),
	}))
}

func normalizeRegistration(form *registrationForm) error {
	form.Email = strings.ToLower(strings.TrimSpace(form.Email))
	form.Nickname = strings.TrimSpace(form.Nickname)
	address, err := mail.ParseAddress(form.Email)
	if err != nil || address.Address != form.Email || len(form.Email) > 254 || len([]rune(form.Nickname)) > 80 || form.Nickname == "" || len(form.Password) < 12 || len(form.Password) > 72 {
		return newHTTPError(http.StatusBadRequest, "invalid email, nickname or password (12–72 characters)")
	}
	return nil
}

func registerHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	if !validSiteDomain() {
		return newHTTPError(http.StatusServiceUnavailable, "registration requires a public site domain")
	}
	if !emailSendingConfigured() {
		return newHTTPError(http.StatusServiceUnavailable, "registration requires SMTP and an outbound proxy")
	}
	var form registrationForm
	if err := decodeRequestBody(httpRequest, &form); err != nil {
		return err
	}
	if !verifyCaptcha(form.CaptchaID, form.Captcha) {
		return newHTTPError(http.StatusBadRequest, "invalid captcha")
	}
	if err := normalizeRegistration(&form); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(form.Password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	id, err := uuid.GenerateUUID()
	if err != nil {
		return err
	}
	account := model.Account{ID: id, Email: form.Email, Nickname: form.Nickname, PasswordHash: string(hash), Role: model.RoleUser}
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockEmailAddress(tx, form.Email); err != nil {
			return err
		}
		var already int64
		// An address another account waits to confirm is taken too: registered
		// by someone who knew it, its owner got two identical mails, and the
		// other account's confirmation was refused for good (the new account
		// had the address).
		if err := tx.Model(&model.Account{}).Where("email = ? OR pending_email = ?", form.Email, form.Email).Count(&already).Error; err != nil {
			return err
		}
		if already != 0 {
			return newHTTPError(http.StatusConflict, "email already registered")
		}
		if err := tx.Create(&account).Error; err != nil {
			return fmt.Errorf("create account: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := sendVerification(&account, safeReturnPath(formValue(httpRequest, "return_to"))); err != nil {
		return newHTTPError(http.StatusServiceUnavailable, "account created but verification email could not be sent; try resending")
	}
	return writeText(writer, http.StatusAccepted, "Check your email to verify your account before signing in.")
}

func sendVerification(account *model.Account, returnTo string) error {
	return sendVerificationWith(solitudes.System.DB, account, returnTo)
}

// sendVerificationWith records a confirmation link in db and mails it to
// the account's address.
func sendVerificationWith(db *gorm.DB, account *model.Account, returnTo string) error {
	link, err := recordVerification(db, account, returnTo)
	if err != nil {
		return err
	}
	return notify.SendVerificationEmail(account.Email, link)
}

// recordVerification records a link confirming account.Email (its own
// address, or the pending one, given as Email) in db and returns it. The
// link confirms that address only (see verifyAccountEmail).
func recordVerification(db *gorm.DB, account *model.Account, returnTo string) (string, error) {
	token, err := newSecret()
	if err != nil {
		return "", err
	}
	id, err := uuid.GenerateUUID()
	if err != nil {
		return "", err
	}
	if err := db.Create(&model.EmailAction{
		ID: id, AccountID: account.ID, TokenHash: secretHash(token), Purpose: "verify_email", Email: account.Email,
		ExpiresAt: time.Now().Add(time.Hour),
	}).Error; err != nil {
		return "", err
	}
	link := publicBaseURL() + "/verify-email?token=" + token
	if returnTo != "" {
		link += "&return_to=" + url.QueryEscape(returnTo)
	}
	return link, nil
}

func resendVerification(writer http.ResponseWriter, httpRequest *http.Request) error {
	if !emailSendingConfigured() {
		return newHTTPError(http.StatusServiceUnavailable, "email verification is not configured")
	}
	var form registrationForm
	if err := decodeRequestBody(httpRequest, &form); err != nil {
		return err
	}
	if !verifyCaptcha(form.CaptchaID, form.Captcha) {
		return newHTTPError(http.StatusBadRequest, "invalid captcha")
	}
	sent := false
	var account model.Account
	err := solitudes.System.DB.Where("email = ? AND email_verified_at IS NULL AND disabled_at IS NULL", strings.ToLower(strings.TrimSpace(form.Email))).Take(&account).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err == nil {
		var recent int64
		if err := solitudes.System.DB.Model(&model.EmailAction{}).
			Where("account_id = ? AND created_at > ?", account.ID, time.Now().Add(-time.Hour)).Count(&recent).Error; err != nil {
			return err
		}
		if recent < 3 {
			if err := sendVerification(&account, safeReturnPath(formValue(httpRequest, "return_to"))); err != nil {
				return newHTTPError(http.StatusServiceUnavailable, "verification email unavailable")
			}
			sent = true
		}
	}
	// The enumeration-safe response also covers no delivery and throttling.
	if !sent {
		requestValue(httpRequest, "audit_no_change", true)
	}
	return writeText(writer, http.StatusOK, "If an unverified account exists, a confirmation link has been sent.")
}

func verifyEmailHandler(writer http.ResponseWriter, httpRequest *http.Request) error {
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.Header().Set("Cache-Control", "no-store")
	if err := verifyAccountEmail(httpRequest.Context(), queryValue(httpRequest, "token")); err != nil {
		// Transaction and audit failures leave the token usable for retry.
		if !errors.Is(err, errNoAccount) && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return newHTTPError(http.StatusBadRequest, "invalid or expired verification link")
	}
	requestValue(httpRequest, "audit_recorded", true)
	redirect := "/login?verified=1"
	if target := safeReturnPath(queryValue(httpRequest, "return_to")); target != "" {
		redirect += "&return_to=" + url.QueryEscape(target)
	}
	return redirectResponse(writer, httpRequest, redirect, http.StatusFound)
}
