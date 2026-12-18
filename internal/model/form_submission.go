package model

import "time"

// FormSubmission records that a member's form was sent: each form carries
// a token of its own, saved with what the form saved, in the same
// transaction. Sent twice (a double click, a reload), a private message
// or reply went out twice; the second sending now finds the token and
// is answered with where the first went (Location). Kept a day.
type FormSubmission struct {
	ID        string    `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID string    `gorm:"type:uuid;not null;uniqueIndex:idx_form_submission_account_token"`
	Token     string    `gorm:"type:varchar(64);not null;uniqueIndex:idx_form_submission_account_token"`
	Digest    string    `gorm:"type:varchar(64);not null;default:''"`
	Location  string    `gorm:"type:text;not null"`
	CreatedAt time.Time `gorm:"not null;index"`
}

// FormSubmissionLifetime is how long a sent form is remembered.
const FormSubmissionLifetime = 24 * time.Hour
