package model

import "time"

// Webmention statuses. A pending mention has been accepted by the endpoint
// but its source has not been fetched yet; only verified mentions are shown.
const (
	WebmentionPending  = "pending"
	WebmentionVerified = "verified"
)

// Webmention is a response published on another site (W3C Webmention). The
// source and target pair identifies it: a repeated notification updates or
// removes the same row instead of adding a duplicate.
type Webmention struct {
	ID        string `gorm:"type:uuid;primary_key;default:uuid_generate_v4()"`
	CreatedAt time.Time
	UpdatedAt time.Time

	ArticleID string   `gorm:"type:uuid;not null;index"`
	Article   *Article `gorm:"constraint:OnDelete:CASCADE"`
	Source    string   `gorm:"not null;uniqueIndex:idx_webmention_source_target"`
	Target    string   `gorm:"not null;uniqueIndex:idx_webmention_source_target"`
	Status    string   `gorm:"type:varchar(16);not null;default:pending;index"`
	// Attempts counts failed fetches of the source, so an unreachable site is
	// retried a few times and then dropped instead of being polled forever.
	Attempts int `gorm:"not null;default:0"`
	// NeedsCheck queues the source for (re)verification at NextCheckAt. The
	// queue is in the database so accepted notifications survive a restart.
	NeedsCheck  bool      `gorm:"not null;default:false;index"`
	NextCheckAt time.Time `gorm:"not null"`
	IsSpam      bool      `gorm:"not null;default:false;index"`

	Type        string `gorm:"type:varchar(16);not null;default:mention"`
	AuthorName  string
	AuthorURL   string
	AuthorPhoto string
	URL         string
	Content     string `gorm:"type:text"`
	PublishedAt *time.Time
}

// IsResponse reports whether the mention carries text worth listing (a reply
// or a mention); likes, reposts and bookmarks are shown as reactions.
func (w Webmention) IsResponse() bool { return w.Type == "reply" || w.Type == "mention" }

// Date is when the response was published on its own site, falling back to
// when it was received.
func (w Webmention) Date() time.Time {
	if w.PublishedAt != nil {
		return *w.PublishedAt
	}
	return w.CreatedAt
}

// SentWebmention records the links an article pointed to when Webmentions
// were last sent for it. The specification asks a sender to notify targets
// that were removed in an update, so the previous set must be remembered.
type SentWebmention struct {
	ArticleID string `gorm:"type:uuid;primaryKey"`
	Target    string `gorm:"primaryKey"`
	UpdatedAt time.Time
}
