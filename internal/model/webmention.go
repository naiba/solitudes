package model

import "time"

// Webmention statuses. A pending mention has been accepted by the endpoint
// but its source has not been fetched yet; only verified mentions are shown.
const (
	WebmentionPending  = "pending"
	WebmentionVerified = "verified"
)

// Webmention is a response published on another site (W3C Webmention). The
// article ID and source document identify it across renames. The target is
// the backlink to verify and can later belong to another article.
type Webmention struct {
	ArticleVersion uint
	ID             string `gorm:"type:uuid;primary_key;default:uuid_generate_v4()"`
	CreatedAt      time.Time
	UpdatedAt      time.Time

	ArticleID string   `gorm:"type:uuid;not null;index;index:idx_webmention_document,priority:1;uniqueIndex:idx_webmention_article_source_target"`
	Article   *Article `gorm:"constraint:OnDelete:CASCADE"`
	Source    string   `gorm:"not null;uniqueIndex:idx_webmention_article_source_target"`
	// SourceDigest narrows the lookup. Compare the complete key before merging.
	SourceDigest string `gorm:"type:varchar(64);index:idx_webmention_document,priority:2"`
	// SourceHost is the source's host as the queue quota counts it (see
	// webmentionSourceHost in router). Read back from Source in SQL, a
	// source without a path ("https://host?1") gave "host?1", and such
	// notifications never counted against their host.
	SourceHost string `gorm:"type:varchar(255);not null;default:'';index:idx_webmentions_queued_source_host,where:needs_check"`
	// A backlink to one particular local comment must not be reinterpreted
	// as a reply to the whole article if the comment is hidden or removed.
	TargetCommentID *string `gorm:"type:uuid;index:idx_webmention_comment,where:target_comment_id IS NOT NULL" json:"-" form:"-"`
	Target          string  `gorm:"not null;uniqueIndex:idx_webmention_article_source_target"`
	Status          string  `gorm:"type:varchar(16);not null;default:pending;index"`
	// Attempts counts failed fetches of the source, so an unreachable site is
	// retried a few times and then dropped instead of being polled forever.
	Attempts int `gorm:"not null;default:0"`
	// NeedsCheck queues the source for (re)verification at NextCheckAt. The
	// queue is in the database so accepted notifications survive a restart.
	// Only the queued rows are indexed (idx_webmentions_check_due): the
	// verifier and the queue quota look for them, never for the others. Its
	// queries write the condition as "needs_check", without a parameter, so
	// the index also serves cached statement plans.
	NeedsCheck  bool      `gorm:"not null;default:false"`
	NextCheckAt time.Time `gorm:"not null;index:idx_webmentions_check_due,where:needs_check"`
	// LocalFailureSince is when this work first failed on this site's
	// side (its outgoing proxy or resolver), while it still does: such
	// failures only put it off, until localFailureGrace has passed (see
	// router/outgoing_failures.go).
	LocalFailureSince *time.Time
	IsSpam            bool `gorm:"not null;default:false;index"`
	// HeldWhileClosed marks a response received after comments on the
	// article were closed; it is shown once comments open again.
	HeldWhileClosed bool `gorm:"not null;default:false"`
	// NotifierIP is the address that sent the notification, kept for the
	// spam check of responses with text (often a relay such as Bridgy).
	NotifierIP string `gorm:"type:varchar(64)"`

	Type        string `gorm:"type:varchar(16);not null;default:mention"`
	AuthorName  string
	AuthorURL   string
	AuthorPhoto string
	URL         string
	Content     string `gorm:"type:text"`
	PublishedAt *time.Time
	// RemoteActorID is the fediverse account that sent a like or a boost
	// stored here. Only it may take the reaction back. The author's address
	// above is what the account says of itself: matching on it once let an
	// account claiming a blog's address remove that blog's Webmentions.
	RemoteActorID string `gorm:"not null;default:'';index"`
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

// SentWebmention reserves a target for the first public edition that
// cited it. Archived editions keep their links even when a later one
// omits them. Only editing that edition or withdrawing the article can
// release the target.
type SentWebmention struct {
	ArticleVersion uint
	ArticleID      string `gorm:"type:uuid;primaryKey"`
	Target         string `gorm:"primaryKey"`
	UpdatedAt      time.Time
}

// Outgoing Webmention states.
const (
	OutgoingWebmentionPending    = "pending"
	OutgoingWebmentionSent       = "sent"
	OutgoingWebmentionNoEndpoint = "no_endpoint"
	OutgoingWebmentionFailed     = "failed"
)

// OutgoingWebmention is one notification this site sends to another, kept
// after sending so the administrator can see what reached whom. Pending
// rows are the send queue; it lives in the database so a restart loses none.
// The source is an article or a member's direct reply to a feed entry or
// verified Webmention (CommentID, its public reply page).
type OutgoingWebmention struct {
	// A withdrawn article link has no live citation left at this source.
	Withdrawn bool    `gorm:"not null;default:false"`
	ID        string  `gorm:"type:uuid;primary_key;default:uuid_generate_v4()"`
	ArticleID *string `gorm:"type:uuid;index;default:NULL"`
	CommentID *string `gorm:"type:uuid;index;default:NULL"`
	Source    string  `gorm:"not null;uniqueIndex:idx_outgoing_webmention_source_target"`
	Target    string  `gorm:"not null;uniqueIndex:idx_outgoing_webmention_source_target"`
	Status    string  `gorm:"type:varchar(16);not null;default:pending;index"`
	Endpoint  string
	Error     string `gorm:"type:text"`
	Attempts  int    `gorm:"not null;default:0"`
	// Only pending rows are indexed: the sender looks for them alone, with
	// the status written into its query (see NeedsCheck of Webmention).
	NextAttemptAt time.Time `gorm:"not null;index:idx_outgoing_webmentions_due,where:status = 'pending'"`
	SentAt        *time.Time
	// LocalFailureSince is when this work first failed on this site's
	// side (its outgoing proxy or resolver), while it still does: such
	// failures only put it off, until localFailureGrace has passed (see
	// router/outgoing_failures.go).
	LocalFailureSince *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}
