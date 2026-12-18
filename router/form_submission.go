package router

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// formSubmission is the token a member's form carries (submissionToken,
// a hidden field), so that sending the form twice saves what it says once
// (see model.FormSubmission). A form without a valid token is saved each
// time it is sent, as before.
type formSubmission struct {
	accountID, token, digest string
}

// errSubmittedBefore rolls back a form sent again: the first sending saved
// and sent what it says.
var errSubmittedBefore = errors.New("this form was sent before")

func submissionOf(httpRequest *http.Request, accountID string) formSubmission {
	token := formValue(httpRequest, "submission")
	if _, err := uuid.Parse(token); err != nil {
		token = ""
	}
	// A restored browser form can reuse the token with a new draft.
	digest := sha256.Sum256([]byte(httpRequest.URL.EscapedPath() + "\n" + httpRequest.PostForm.Encode()))
	return formSubmission{accountID: accountID, token: token, digest: fmt.Sprintf("%x", digest)}
}

// sentBefore is where an earlier sending of the same form went, "" when
// it was not sent before.
func (s formSubmission) sentBefore() (string, error) {
	if s.token == "" {
		return "", nil
	}
	var sent model.FormSubmission
	err := solitudes.System.DB.Select("location,digest").Take(&sent, "account_id = ? AND token = ?", s.accountID, s.token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if sent.Digest != s.digest {
		return "", nil
	}
	return sent.Location, err
}

// claim records the sending in tx, the transaction that saves what the
// form says, with where it leads: errSubmittedBefore when another sending
// of the form did first. Two at once wait for each other on the unique
// index: the second finds the first committed, or takes its place when
// the first was rolled back.
func (s formSubmission) claim(tx *gorm.DB, location string) error {
	if s.token == "" {
		return nil
	}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.FormSubmission{AccountID: s.accountID, Token: s.token, Digest: s.digest, Location: location})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errSubmittedBefore
	}
	return nil
}

// answerSentBefore answers a form sent again with where it went the first
// time; handled is false when it was not sent before.
func (s formSubmission) answerSentBefore(writer http.ResponseWriter, httpRequest *http.Request) (handled bool, err error) {
	location, err := s.sentBefore()
	if err != nil || location == "" {
		return false, err
	}
	return true, redirectResponse(writer, httpRequest, location, http.StatusSeeOther)
}

// submissionToken is the token a form is rendered with (see formSubmission).
func submissionToken() string { return uuid.NewString() }
