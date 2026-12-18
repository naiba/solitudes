package router

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/egress"
	"github.com/naiba/solitudes/pkg/notify"
)

// adminUpdateUserProfile lets an administrator correct or remove anything a
// user published about themselves, to handle complaints and legal requests
// without asking the user. Every change is audited, and a federated
// account's new profile is sent to its followers' servers. A save that
// fails shows the form again holding what was written, with why (see
// showProfileDraft).
func adminUpdateUserProfile(writer http.ResponseWriter, httpRequest *http.Request) error {
	id := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	draft := profileDraft{Nickname: strings.TrimSpace(formValue(httpRequest, "nickname")),
		Email:            strings.ToLower(strings.TrimSpace(formValue(httpRequest, "email"))),
		Bio:              multilineFormText(formValue(httpRequest, "bio")),
		Username:         strings.ToLower(strings.TrimSpace(formValue(httpRequest, "username"))),
		Links:            multilineFormText(formValue(httpRequest, "links")),
		DirectoryVisible: formValue(httpRequest, "directory_visible") == "on", Version: formValue(httpRequest, "profile_version")}
	pendingSent, err := saveUserProfileEdit(writer, httpRequest, id, draft)
	if err != nil {
		return showProfileDraft(writer, httpRequest, id, &draft, err, adminUserDetail)
	}
	if pendingSent {
		return redirectResponse(writer, httpRequest, "/admin/users/"+id+"?profile_saved=1&pending_email=sent", http.StatusSeeOther)
	}
	return redirectResponse(writer, httpRequest, "/admin/users/"+id+"?profile_saved=1", http.StatusSeeOther)
}

// saveUserProfileEdit saves an administrator's edit; pendingSent reports a
// new address waiting for confirmation, its link mailed.
func saveUserProfileEdit(writer http.ResponseWriter, httpRequest *http.Request, id string, draft profileDraft) (pendingSent bool, err error) {
	// The Update followers' servers get is prepared from the profile as
	// it will be saved, and queued with the save (see saveAndSend).
	var read model.Account
	if err := solitudes.System.DB.Take(&read, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, newHTTPError(http.StatusNotFound)
		}
		return false, err
	}
	if err := checkProfileDraft(draft, read.Bio); err != nil {
		return false, err
	}
	nickname, email, bio, username, links := draft.Nickname, draft.Email, draft.Bio, draft.Username, draft.Links
	if address, err := mail.ParseAddress(email); err != nil || address.Address != email || len(email) > 254 {
		return false, refuseProfile(http.StatusBadRequest, "profile_error_email_invalid")
	}
	changed := false
	previousBio := ""
	saved := read
	saved.Nickname, saved.Bio, saved.Links = nickname, bio, links
	if username != "" {
		saved.Username = &username
	}
	update, err := profileUpdateDelivery(&saved)
	if err != nil {
		return false, fmt.Errorf("prepare the profile's Update: %w", err)
	}
	work := &outgoingWork{}
	work.deliver(update)
	// A new address gets its link once the change is saved (confirmation).
	var confirmation string
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Revalidate both accounts after any concurrent ban or demotion.
		target, err := lockModerationTarget(tx, currentAccount(writer, httpRequest), id)
		if err != nil {
			return err
		}
		if target.DisabledAt != nil {
			return newHTTPError(http.StatusForbidden)
		}
		stored := *target
		if profileMovedMeanwhile(&read, &stored) || profileFormStale(draft, &stored) {
			return errProfileChangedMeanwhile
		}
		previousBio = stored.Bio
		updates := map[string]any{}
		var details []string
		set := func(column, label string, old, new any) {
			if old != new {
				updates[column] = new
				details = append(details, label)
			}
		}
		set("nickname", "nickname", stored.Nickname, nickname)
		set("bio", "bio", stored.Bio, bio)
		set("links", "links", stored.Links, links)
		set("directory_hidden", "directory", stored.DirectoryHidden, !draft.DirectoryVisible)
		oldUsername := ""
		if stored.Username != nil {
			oldUsername = *stored.Username
		}
		if username != oldUsername {
			// A handle followers know can be renamed; removing it would
			// orphan the account's fediverse followers, as for users.
			if username == "" {
				return refuseProfile(http.StatusBadRequest, "profile_error_username_required")
			}
			var taken int64
			if err := tx.Model(&model.Account{}).Where("username = ? AND id <> ?", username, id).Count(&taken).Error; err != nil {
				return err
			}
			if taken > 0 {
				return refuseProfile(http.StatusConflict, "profile_error_username_taken")
			}
			updates["username"] = username
			details = append(details, "username")
		}
		// A new address waits for its owner to confirm it (see
		// requestEmailChange); the account keeps its address until then.
		// Given again, a pending address gets a new link.
		if email != stored.Email {
			link, err := requestEmailChange(tx, &stored, email)
			if err != nil {
				return err
			}
			confirmation = link
			if email != stored.PendingEmail {
				details = append(details, "pending_email")
			}
		}
		if len(updates) == 0 && len(details) == 0 {
			return nil
		}
		changed = true
		// Decided before the write, which copies the new values into stored.
		shown := profileShownChanged(&stored, &saved)
		if len(updates) > 0 {
			if err := tx.Model(&stored).Updates(updates).Error; err != nil {
				return err
			}
		}
		if err := auditMutation(writer, httpRequest, tx, "user.profile.update", id, "", strings.Join(details, ",")); err != nil {
			return err
		}
		if !shown {
			return nil
		}
		return work.storeIn(tx)
	})
	if err != nil {
		return false, err
	}
	// A pending address given again changes nothing but gets a new link.
	if changed {
		requestValue(httpRequest, "audit_recorded", true)
		forgetCachedImages(introductionImages(previousBio))
		work.wake()
	} else {
		requestValue(httpRequest, "audit_no_change", true)
	}
	if confirmation == "" {
		return false, nil
	}
	// Mailed once saved: the pending address stays when the mail fails,
	// and the page offers to send it again.
	if err := sendEmailConfirmation(id, email, confirmation); err != nil {
		return false, err
	}
	return true, nil
}

// emailSendingConfigured reports whether a confirmation can be mailed.
func emailSendingConfigured() bool {
	// A proxy setting rejected at startup cannot carry SMTP. Check before reserving the address.
	return egress.Configured() && solitudes.System.Config().Email.Host != "" && solitudes.System.Config().Email.User != "" && validSiteDomain()
}

// requestEmailChange makes address the account's pending address and
// records, in tx, the link that confirms it; the caller mails the link
// once tx is committed (sendEmailConfirmation). The account keeps its
// address, its verification and its sign-in until the link is opened
// (see verifyAccountEmail). Changed at once and confirmed after, the
// account was locked out until then, and when the mail failed the change
// had to be undone. The links of an earlier pending address confirm
// nothing any more.
//
// An address another account has, or waits to confirm, is refused (it is
// checked again when confirmed). Without mail sending the address could
// never be confirmed: it is refused at once instead of waiting for good.
func requestEmailChange(tx *gorm.DB, account *model.Account, address string) (string, error) {
	if !emailSendingConfigured() {
		return "", refuseProfile(http.StatusConflict, "profile_error_email_unconfigured")
	}
	if err := lockEmailAddress(tx, address); err != nil {
		return "", err
	}
	var taken int64
	if err := tx.Model(&model.Account{}).Where("(email = ? OR pending_email = ?) AND id <> ?", address, address, account.ID).Count(&taken).Error; err != nil {
		return "", err
	}
	if taken > 0 {
		return "", refuseProfile(http.StatusConflict, "profile_error_email_taken")
	}
	if err := tx.Model(&model.Account{}).Where("id = ?", account.ID).Update("pending_email", address).Error; err != nil {
		return "", err
	}
	if err := forgetPendingEmailLinks(tx, account); err != nil {
		return "", err
	}
	return recordVerification(tx, &model.Account{ID: account.ID, Email: address}, "")
}

// forgetPendingEmailLinks spends the unused links of an account that
// confirm another address than its own.
func forgetPendingEmailLinks(tx *gorm.DB, account *model.Account) error {
	return tx.Model(&model.EmailAction{}).Where("account_id = ? AND purpose = ? AND used_at IS NULL AND email <> ?", account.ID, "verify_email", account.Email).
		Update("used_at", time.Now()).Error
}

// sendEmailConfirmation mails the link confirming a pending address; a
// mail that fails leaves the address pending, to be sent again.
func sendEmailConfirmation(accountID, address, link string) error {
	if err := notify.SendEmailChangeConfirmation(address, link); err != nil {
		log.Printf("confirmation of the pending address of %s not sent: %v", accountID, err)
		return refuseProfile(http.StatusServiceUnavailable, "profile_error_email_pending_not_sent")
	}
	return nil
}

// adminPendingEmail sends the confirmation of a user's pending address
// again (action resend) or gives the address up (action cancel).
func adminPendingEmail(writer http.ResponseWriter, httpRequest *http.Request) error {
	id := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	action := formValue(httpRequest, "action")
	if action != "resend" && action != "cancel" {
		return newHTTPError(http.StatusBadRequest, "unknown action")
	}
	var address, link string
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Revalidate both accounts after any concurrent ban or demotion.
		target, err := lockModerationTarget(tx, currentAccount(writer, httpRequest), id)
		if err != nil {
			return err
		}
		if target.DisabledAt != nil {
			return newHTTPError(http.StatusForbidden)
		}
		stored := *target
		if stored.PendingEmail == "" {
			return refuseProfile(http.StatusConflict, "profile_error_email_no_pending")
		}
		// A stale detail page must never cancel or resend a newer change.
		if stored.PendingEmail != formValue(httpRequest, "pending_email") {
			return refuseProfile(http.StatusConflict, "profile_error_changed_meanwhile")
		}
		address = stored.PendingEmail
		if action == "resend" {
			var err error
			link, err = requestEmailChange(tx, &stored, address)
			return err
		}
		if err := tx.Model(&stored).Update("pending_email", "").Error; err != nil {
			return err
		}
		if err := forgetPendingEmailLinks(tx, &stored); err != nil {
			return err
		}
		return auditMutation(writer, httpRequest, tx, "user.profile.update", id, "", "pending_email_cancelled")
	})
	if err == nil && link != "" {
		err = sendEmailConfirmation(id, address, link)
	}
	if err != nil {
		return showProfileDraft(writer, httpRequest, id, nil, err, adminUserDetail)
	}
	if action == "cancel" {
		requestValue(httpRequest, "audit_recorded", true)
		return redirectResponse(writer, httpRequest, "/admin/users/"+id+"?pending_email=cancelled", http.StatusSeeOther)
	}
	// Sending a link again changes nothing a reviewer needs (see auditRoutine).
	auditRoutine(httpRequest)
	return redirectResponse(writer, httpRequest, "/admin/users/"+id+"?pending_email=sent", http.StatusSeeOther)
}

// adminClearUserProfile removes everything a user wrote about themselves
// in one step: the introduction (bio) and links. The nickname stays (an account
// needs one); edit it separately if it is the problem.
func adminClearUserProfile(writer http.ResponseWriter, httpRequest *http.Request) error {
	if formValue(httpRequest, "confirm") != "clear" {
		return newHTTPError(http.StatusBadRequest, "confirmation required")
	}
	id := routeParam(httpRequest, "id")
	if _, err := uuid.Parse(id); err != nil {
		return newHTTPError(http.StatusNotFound)
	}
	if err := clearUserProfile(writer, httpRequest, id); err != nil {
		// The page comes back with the profile as stored, and why.
		return showProfileDraft(writer, httpRequest, id, nil, err, adminUserDetail)
	}
	return redirectResponse(writer, httpRequest, "/admin/users/"+id+"?profile_cleared=1", http.StatusSeeOther)
}

func clearUserProfile(writer http.ResponseWriter, httpRequest *http.Request, id string) error {
	previousBio := ""
	// Cleared with the Update for followers' servers (see saveAndSend).
	var read model.Account
	if err := solitudes.System.DB.Take(&read, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return newHTTPError(http.StatusNotFound)
		}
		return err
	}
	// A repeated clear sends no profile update and records no mutation.
	if read.Bio == "" && read.Links == "" {
		auditRoutine(httpRequest)
		return nil
	}
	cleared := read
	cleared.Bio, cleared.Links = "", ""
	update, err := profileUpdateDelivery(&cleared)
	if err != nil {
		return fmt.Errorf("prepare the profile's Update: %w", err)
	}
	work := &outgoingWork{}
	work.deliver(update)
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Revalidate both accounts after any concurrent ban or demotion.
		target, err := lockModerationTarget(tx, currentAccount(writer, httpRequest), id)
		if err != nil {
			return err
		}
		// Moderators must still be able to erase abusive content after a ban.
		stored := *target
		if profileMovedMeanwhile(&read, &stored) {
			return errProfileChangedMeanwhile
		}
		previousBio = stored.Bio
		result := tx.Model(&model.Account{}).Where("id = ?", id).Updates(map[string]any{"bio": "", "links": ""})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return newHTTPError(http.StatusNotFound)
		}
		if err := auditMutation(writer, httpRequest, tx, "user.profile.clear", id, "", "bio,links"); err != nil {
			return err
		}
		return work.storeIn(tx)
	})
	if err != nil {
		return err
	}
	requestValue(httpRequest, "audit_recorded", true)
	forgetCachedImages(introductionImages(previousBio))
	work.wake()
	return nil
}

// userContentSummary is what a user published, for the review section of
// the user page.
type userContentSummary struct {
	Comments, SpamComments, HeldComments, Articles, PrivateArticles int64
	RecentComments                                                  []model.Comment
	RecentArticles                                                  []model.Article
}

func loadUserContentSummary(db *gorm.DB, id string) (userContentSummary, error) {
	var summary userContentSummary
	counts := []struct {
		target *int64
		query  *gorm.DB
	}{
		{&summary.Comments, db.Model(&model.Comment{}).Where("account_id = ?", id)},
		{&summary.SpamComments, db.Model(&model.Comment{}).Where("account_id = ? AND is_spam = ?", id, true)},
		{&summary.HeldComments, db.Model(&model.Comment{}).Where("account_id = ? AND held_while_closed = ?", id, true)},
		{&summary.Articles, db.Model(&model.Article{}).Where("author_id = ?", id)},
		{&summary.PrivateArticles, db.Model(&model.Article{}).Where("author_id = ? AND visibility <> ?", id, model.VisibilityPublic)},
	}
	for _, count := range counts {
		if err := count.query.Count(count.target).Error; err != nil {
			return summary, err
		}
	}
	if err := db.Preload("Article", func(db *gorm.DB) *gorm.DB { return db.Select("id, slug, title") }).
		Where("account_id = ?", id).Order("created_at DESC, id DESC").Limit(5).Find(&summary.RecentComments).Error; err != nil {
		return summary, err
	}
	err := db.Select("id, slug, title, visibility, created_at").Where("author_id = ?", id).Order("created_at DESC, id DESC").Limit(5).Find(&summary.RecentArticles).Error
	return summary, err
}
