package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/naiba/solitudes/internal/model"
)

// profileDraft is what a profile form held. A save that fails shows the
// form again holding it, with the reason (see showProfileDraft): answered
// with an error page, an introduction written at length was lost, unlike
// a reply or a message, whose form comes back with the text.
type profileDraft struct {
	Nickname, Username, Bio, Links, Email string
	DirectoryVisible                      bool
	// Version is the profile the form was filled from (profileVersion).
	Version string
}

// profileDraftOf is the profile form of an account as stored.
func profileDraftOf(account *model.Account) profileDraft {
	return profileDraft{Nickname: account.Nickname, Username: derefOrEmpty(account.Username), Bio: account.Bio, Links: account.Links,
		Email: account.Email, DirectoryVisible: !account.DirectoryHidden, Version: profileVersion(account)}
}

// profileVersion names the profile an account's forms show (the fields
// they edit), so a save from a form filled before another save changed it
// is refused (profileFormStale) rather than writing the old values back:
// a member saving a page opened before an administrator cleared their
// bio put it back, unseen. Fields the forms do not show (the last login)
// do not change it.
func profileVersion(account *model.Account) string {
	sum := sha256.Sum256([]byte(account.Nickname + "\x00" + derefOrEmpty(account.Username) + "\x00" + account.Bio + "\x00" + account.Links +
		"\x00" + account.Email + "\x00" + account.PendingEmail + "\x00" + strconv.FormatBool(account.DirectoryHidden)))
	return hex.EncodeToString(sum[:12])
}

// profileFormStale reports a form filled from another version of the
// profile than the one stored; a form without its version is not checked.
func profileFormStale(draft profileDraft, stored *model.Account) bool {
	return draft.Version != "" && draft.Version != profileVersion(stored)
}

// BioRunes is the length of the form's bio, as the limit counts it.
func (d profileDraft) BioRunes() int { return utf8.RuneCountInString(d.Bio) }

// BioOverLimit reports a bio longer than the limit, which the form asks
// to shorten (see checkProfileDraft).
func (d profileDraft) BioOverLimit() bool { return d.BioRunes() > model.MaxBioRunes }

// profileRefusal is a profile save refused for a reason the form shows
// (notice, a translation key).
type profileRefusal struct {
	status int
	notice string
}

func (r *profileRefusal) Error() string { return r.notice }

func refuseProfile(status int, notice string) error {
	return &profileRefusal{status: status, notice: notice}
}

// memberProfileNotices are the reasons a member's own profile form can
// show (see showProfileDraft); adminProfileNotices those of the user page,
// which also edits the address. The translation check reads them.
var (
	memberProfileNotices = []string{"profile_error_not_saved", "profile_error_changed_meanwhile", "profile_error_nickname_invalid",
		"profile_error_bio_invalid", "profile_error_username_invalid", "profile_error_links_invalid", "profile_error_username_required",
		"profile_error_username_taken"}
	adminProfileNotices = append(append([]string{}, memberProfileNotices...), "profile_error_email_invalid",
		"profile_error_email_unconfigured", "profile_error_email_taken", "profile_error_email_pending_not_sent", "profile_error_email_no_pending")
)

type profileDraftKey struct{}

// shownProfileDraft is a draft shown again: the form's values (nil: the
// profile as stored, for a change with no form, such as clearing it), why
// it was not saved (notice) and the answer's status.
type shownProfileDraft struct {
	draft  *profileDraft
	notice string
	status int
}

// showProfileDraft answers a profile save that failed with page, its form
// holding draft and the reason. A refusal keeps its status and reason; an
// account that may not be edited (403, 404) is answered as it is; anything
// else (the database, the queue) is logged and answered 503.
func showProfileDraft(writer http.ResponseWriter, httpRequest *http.Request, accountID string, draft *profileDraft, err error,
	page func(http.ResponseWriter, *http.Request) error) error {
	status, notice := http.StatusServiceUnavailable, "profile_error_not_saved"
	var refused *profileRefusal
	var answered *httpError
	switch {
	case errors.As(err, &refused):
		status, notice = refused.status, refused.notice
	case errors.As(err, &answered) && (answered.Code == http.StatusForbidden || answered.Code == http.StatusNotFound):
		return err
	default:
		log.Printf("profile of %s not saved: %v", accountID, err)
	}
	shown := shownProfileDraft{draft: draft, notice: notice, status: status}
	return page(writer, httpRequest.WithContext(context.WithValue(httpRequest.Context(), profileDraftKey{}, shown)))
}

// profileForm is what a page's profile form shows: the draft not saved,
// with its reason and status, or the profile as stored.
func profileForm(httpRequest *http.Request, stored profileDraft) (profileDraft, string, int) {
	shown, ok := httpRequest.Context().Value(profileDraftKey{}).(shownProfileDraft)
	if !ok {
		return stored, "", http.StatusOK
	}
	if shown.draft != nil {
		// Refused as filled from an older profile, the draft is shown with
		// the profile's version now: saved again, after checking, it is
		// taken.
		version := shown.draft.Version
		// A failed mail follows a successful profile commit, so the old
		// version is stale even though the form is being redisplayed.
		if shown.notice == "profile_error_changed_meanwhile" || shown.notice == "profile_error_email_pending_not_sent" {
			version = stored.Version
		}
		stored = *shown.draft
		stored.Version = version
	}
	return stored, shown.notice, shown.status
}
