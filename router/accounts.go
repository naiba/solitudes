package router

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
)

func accountProfilePage(w http.ResponseWriter, r *http.Request) error {
	a := currentAccount(w, r)
	w.Header().Set("Cache-Control", "private, no-store")
	problems, err := loadDeliveryProblems(a.ID)
	if err != nil {
		return err
	}
	// A rejected save returns the submitted draft, including the reason.
	profile, notice, status := profileForm(r, profileDraftOf(a))
	return renderPage(w, r, status, "admin/account_profile", injectSiteData(w, r, viewData{
		"title": followingTr(r).T("edit_account_profile"), "noindex": true,
		"reader_actor": isReaderActor(a), "delivery_problems": problems,
		"profile_form": profile, "profile_notice": notice,
		"profile_updated": queryValue(r, "profile_updated") == "1",
	}))
}

func accountSecurityPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	page, err := listPage(queryValue(httpRequest, "passkeys_page"))
	if err != nil {
		return err
	}
	var keys []model.Passkey
	if err := solitudes.System.DB.Where("account_id = ?", account.ID).Order("created_at DESC, id DESC").Limit(11).Offset((page - 1) * 10).Find(&keys).Error; err != nil {
		return err
	}
	if len(keys) > 10 {
		keys = keys[:10]
	}
	var passkeyTotal int64
	if err := solitudes.System.DB.Model(&model.Passkey{}).Where("account_id = ?", account.ID).Count(&passkeyTotal).Error; err != nil {
		return err
	}
	var identities []model.ExternalIdentity
	if err := solitudes.System.DB.Where("account_id = ?", account.ID).Order("provider").Find(&identities).Error; err != nil {
		return err
	}
	type connectedIdentity struct {
		Provider, Hint string
		SubjectHint    bool
		Enabled        bool
	}
	connected := make([]connectedIdentity, 0, len(identities))
	linked := make(map[string]bool, len(identities))
	for _, identity := range identities {
		// A legacy binding can predate login hints. The local email may
		// belong to a different provider and must never be guessed here.
		hint := identity.LoginHint
		if hint == "" {
			hint = maskedLogin(identity.Subject)
		}
		connected = append(connected, connectedIdentity{Provider: identity.Provider, Hint: hint, SubjectHint: identity.LoginHint == "",
			Enabled: externalProviderEnabled(identity.Provider)})
		linked[identity.Provider] = true
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderPage(writer, httpRequest, http.StatusOK, "admin/account_security", injectSiteData(writer, httpRequest, viewData{
		"title": followingTr(httpRequest).T("security"), "noindex": true, "passkeys": keys, "identities": connected,
		"linked_github": linked["github"], "linked_google": linked["google"], "linked_oidc": linked["oidc"],
		"password_changed":    queryValue(httpRequest, "password_changed") == "1",
		"passkeys_navigation": countedNavigation(writer, httpRequest, "passkeys_page", page, passkeyTotal, 10, "passkeys"),
	}))
}

// usernamePattern is the handle accepted in /@username and
// @username@domain: what every fediverse server can address.
var usernamePattern = regexp.MustCompile("^[a-z0-9_]{1,30}$")

// Call with the account row locked. Both profile editors share this
// reservation so that a renamed actor cannot be claimed by someone else.
func reserveUsername(tx *gorm.DB, account *model.Account, name string) error {
	old := derefOrEmpty(account.Username)
	if old == name {
		return nil
	}
	available, err := model.LockHandle(tx, account.ID, name)
	if err != nil {
		return err
	}
	if !available {
		return refuseProfile(http.StatusConflict, "profile_error_username_taken")
	}
	if old == "" {
		return nil
	}
	return tx.Model(account).UpdateColumn("previous_usernames", gorm.Expr("array_append(array_remove(previous_usernames, ?::text), ?::text)", name, old)).Error
}

func updateAccountProfile(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	draft := accountProfileDraft(httpRequest)
	if visible := formValue(httpRequest, "directory_visible"); visible != "" && visible != "on" {
		return newHTTPError(http.StatusBadRequest, "invalid profile preference")
	}
	// Not saved, the form comes back holding what was written, with why
	// (see showProfileDraft).
	if err := saveAccountProfile(writer, httpRequest, account, draft); err != nil {
		return showProfileDraft(writer, httpRequest, account.ID, &draft, err, accountProfilePage)
	}
	return redirectResponse(writer, httpRequest, "/account/profile?profile_updated=1", http.StatusSeeOther)
}

// accountProfileDraft is the profile a member's form sent.
func accountProfileDraft(httpRequest *http.Request) profileDraft {
	return profileDraft{Nickname: strings.TrimSpace(formValue(httpRequest, "nickname")),
		Bio:              multilineFormText(formValue(httpRequest, "bio")),
		Username:         strings.ToLower(strings.TrimSpace(formValue(httpRequest, "username"))),
		Links:            multilineFormText(formValue(httpRequest, "links")),
		DirectoryVisible: formValue(httpRequest, "directory_visible") == "on", Version: formValue(httpRequest, "profile_version")}
}

// Browsers submit CRLF for each textarea newline. Count and store a single
// LF for both profile fields and messages so the server matches the form.
func multilineFormText(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
}

// Use one limit for every saved profile, including administrator edits.
func checkProfileDraft(draft profileDraft) error {
	if draft.Nickname == "" || utf8.RuneCountInString(draft.Nickname) > 80 || strings.ContainsAny(draft.Nickname, "\r\n\x00") {
		return refuseProfile(http.StatusBadRequest, "profile_error_nickname_invalid")
	}
	// The draft already has normalized browser line endings.
	if utf8.RuneCountInString(draft.Bio) > model.MaxBioRunes || strings.ContainsRune(draft.Bio, '\x00') {
		return refuseProfile(http.StatusBadRequest, "profile_error_bio_invalid")
	}
	if draft.Username != "" && !usernamePattern.MatchString(draft.Username) {
		return refuseProfile(http.StatusBadRequest, "profile_error_username_invalid")
	}
	linkLines := strings.Split(draft.Links, "\n")
	if draft.Links != "" && (len(linkLines) > 10 || len(profileLinks(draft.Links)) != len(linkLines)) {
		return refuseProfile(http.StatusBadRequest, "profile_error_links_invalid")
	}
	return nil
}

func saveAccountProfile(writer http.ResponseWriter, httpRequest *http.Request, account *model.Account, draft profileDraft) error {
	nickname, bio, username, links, visible := draft.Nickname, draft.Bio, draft.Username, draft.Links, draft.DirectoryVisible
	previousBio := ""
	// The Update followers' servers get is prepared from the profile as it
	// will be saved, and queued with the save (see saveAndSend).
	var read model.Account
	if err := solitudes.System.DB.Take(&read, "id = ?", account.ID).Error; err != nil {
		return err
	}
	// A reader never submits a handle. Omission must preserve a previously
	// assigned name. Check the role from the database and pin it under lock.
	if !read.Role.CanPublish() {
		if httpRequest.PostForm.Has("username") || username != "" {
			return newHTTPError(http.StatusForbidden)
		}
		username = derefOrEmpty(read.Username)
	}
	// Never return username validation results for a field this role
	// cannot submit, even for blank or malformed values.
	if err := checkProfileDraft(draft); err != nil {
		return err
	}
	saved := read
	saved.Nickname, saved.Bio, saved.Links = nickname, bio, links
	if username != "" {
		saved.Username = &username
	}
	update, err := profileUpdateDelivery(&saved)
	if err != nil {
		return fmt.Errorf("prepare the profile's Update: %w", err)
	}
	work := &outgoingWork{}
	work.deliver(update)
	changed := false
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var stored model.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&stored, "id = ?", account.ID).Error; err != nil {
			return err
		}
		if profileMovedMeanwhile(&read, &stored) || profileFormStale(draft, &stored) {
			return errProfileChangedMeanwhile
		}
		previousBio = stored.Bio
		// A request authenticated before a ban must not restore the moderated nickname.
		if stored.DisabledAt != nil {
			return newHTTPError(http.StatusForbidden)
		}
		// A handle that followers already know is renamed, never removed:
		// removing it would orphan the account's fediverse followers.
		if username == "" && stored.Username != nil {
			return refuseProfile(http.StatusBadRequest, "profile_error_username_required")
		}
		var newUsername *string
		if username != "" {
			newUsername = &username
			if err := reserveUsername(tx, &stored, username); err != nil {
				return err
			}
		}
		// Compare locked database state, not a potentially stale browser session.
		sameUsername := (stored.Username == nil && newUsername == nil) || (stored.Username != nil && newUsername != nil && *stored.Username == *newUsername)
		if stored.Nickname == nickname && stored.Bio == bio && stored.DirectoryHidden == !visible && sameUsername &&
			stored.Links == links {
			return nil
		}
		// Decided before the write, which copies the new values into stored.
		shown := profileShownChanged(&stored, &saved)
		if err := tx.Model(&stored).Updates(map[string]interface{}{"nickname": nickname, "bio": bio, "directory_hidden": !visible,
			"username": newUsername, "links": links}).Error; err != nil {
			return err
		}
		if err := auditMutation(writer, httpRequest, tx, "account.profile.update", account.ID, "", ""); err != nil {
			return err
		}
		changed = true
		if !shown {
			return nil
		}
		return work.storeIn(tx)
	})
	if err != nil {
		return err
	}
	requestValue(httpRequest, "audit_recorded", true)
	// Pictures the introduction no longer shows leave the image cache.
	forgetCachedImages(introductionImages(previousBio))
	if changed {
		work.wake()
	}
	return nil
}

func changeAccountPassword(writer http.ResponseWriter, httpRequest *http.Request) error {
	account := currentAccount(writer, httpRequest)
	oldPassword := formValue(httpRequest, "old_password")
	newPassword := formValue(httpRequest, "new_password")
	if len(newPassword) < 12 || len(newPassword) > 72 {
		return newHTTPError(http.StatusBadRequest, "new password must be 12–72 characters")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var stored model.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&stored, "id = ?", account.ID).Error; err != nil {
			return err
		}
		if stored.DisabledAt != nil || stored.EmailVerifiedAt == nil {
			return newHTTPError(http.StatusForbidden)
		}
		// OAuth accounts can set their first password without an old one. Check
		// locked database state so a stale passwordless request cannot overwrite
		// a password that another request has just set.
		if stored.PasswordHash != "" && bcrypt.CompareHashAndPassword([]byte(stored.PasswordHash), []byte(oldPassword)) != nil {
			return newHTTPError(http.StatusForbidden, "incorrect current password")
		}
		if err := tx.Model(&stored).Update("password_hash", string(hash)).Error; err != nil {
			return err
		}
		if err := tx.Where("account_id = ? AND token_hash <> ?", account.ID,
			secretHash(requestCookie(httpRequest, solitudes.AuthCookie))).Delete(&model.LoginSession{}).Error; err != nil {
			return err
		}
		if err := tx.Where("account_id = ?", account.ID).Delete(&model.OIDCRefreshToken{}).Error; err != nil {
			return err
		}
		return tx.Where("account_id = ?", account.ID).Delete(&model.OIDCAccessToken{}).Error
	}); err != nil {
		return err
	}
	return redirectResponse(writer, httpRequest, "/account/security?password_changed=1", http.StatusSeeOther)
}

// An OAuth-only account must retain at least one usable sign-in method.
func unlinkAccountIdentity(writer http.ResponseWriter, httpRequest *http.Request) error {
	provider := routeParam(httpRequest, "provider")
	if provider != "github" && provider != "google" && provider != "oidc" {
		return newHTTPError(http.StatusNotFound)
	}
	account := currentAccount(writer, httpRequest)
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		var owner model.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&owner, "id = ?", account.ID).Error; err != nil {
			return err
		}
		usableIdentity, err := hasUsableExternalIdentity(tx, account.ID, provider)
		if err != nil {
			return err
		}
		var keys int64
		if err := tx.Model(&model.Passkey{}).Where("account_id = ?", account.ID).Count(&keys).Error; err != nil {
			return err
		}
		if owner.PasswordHash == "" && keys == 0 && !usableIdentity {
			return newHTTPError(http.StatusConflict, "cannot remove the last sign-in method")
		}
		result := tx.Where("account_id = ? AND provider = ?", account.ID, provider).Delete(&model.ExternalIdentity{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return newHTTPError(http.StatusNotFound)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return redirectResponse(writer, httpRequest, "/account/security", http.StatusSeeOther)
}

func hasUsableExternalIdentity(tx *gorm.DB, accountID, exceptProvider string) (bool, error) {
	var identities []model.ExternalIdentity
	if err := tx.Select("provider").Where("account_id = ? AND provider <> ?", accountID, exceptProvider).
		Find(&identities).Error; err != nil {
		return false, err
	}
	for _, identity := range identities {
		if externalProviderEnabled(identity.Provider) {
			return true, nil
		}
	}
	return false, nil
}

func externalProviderEnabled(provider string) bool {
	// Startup can reject a nonempty proxy setting. Only the installed
	// proxy lets a token exchange replace a local credential.
	if !egress.Configured() {
		return false
	}
	cfg := solitudes.System.Config().Auth
	switch provider {
	case "github":
		return cfg.GitHub.ClientID != "" && cfg.GitHub.ClientSecret != ""
	case "google":
		return cfg.Google.ClientID != "" && cfg.Google.ClientSecret != ""
	case "oidc":
		return cfg.OIDC.Issuer != "" && cfg.OIDC.ClientID != "" && cfg.OIDC.ClientSecret != ""
	default:
		return false
	}
}

func usersPage(writer http.ResponseWriter, httpRequest *http.Request) error {
	return adminUsersPage(writer, httpRequest)
}

func setUserRole(writer http.ResponseWriter, httpRequest *http.Request) error {
	id := routeParam(httpRequest, "id")
	role := model.Role(strings.TrimSpace(formValue(httpRequest, "role")))
	if role != model.RoleAdmin && role != model.RoleEditor && role != model.RoleUser {
		return newHTTPError(http.StatusBadRequest, "invalid role")
	}
	actor := currentAccount(writer, httpRequest)
	if actor == nil || id == actor.ID {
		return newHTTPError(http.StatusForbidden, "cannot change your own role")
	}
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		account, err := lockModerationTarget(tx, actor, id)
		if err != nil {
			return err
		}
		previous := account.Role
		// Re-saving an unchanged role is not a privilege change.
		if previous == role {
			return nil
		}
		// A demoted publisher must not keep posting under its old actor.
		if err := tx.Model(account).Updates(map[string]any{"role": role, "reader_identity": false}).Error; err != nil {
			return err
		}
		// A verified editor who never became an actor should receive the
		// same restricted identity immediately as they would at startup.
		if role == model.RoleUser && account.EmailVerifiedAt != nil {
			if err := model.InitializeReaderIdentities(tx, account.ID); err != nil {
				return err
			}
		}
		return auditMutation(writer, httpRequest, tx, "user.role.update", account.ID, "", string(previous)+" -> "+string(role))
	})
	if err != nil {
		return err
	}
	requestValue(httpRequest, "audit_recorded", true)
	// Losing or regaining the right to publish pauses or resumes the
	// author's fediverse account.
	syncFederationState(id)
	return redirectResponse(writer, httpRequest, "/admin/users", http.StatusSeeOther)
}
