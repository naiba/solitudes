package model

import (
	"net/url"
	"strings"
	"time"
)

// Comment 评论表
type Comment struct {
	CanSave      bool      `gorm:"-" json:"-" form:"-"`
	Saved        bool      `gorm:"-" json:"-" form:"-"`
	Announced    bool      `gorm:"-" json:"-" form:"-"`
	CanAnnounce  bool      `gorm:"-" json:"-" form:"-"`
	ShareCount   int64     `gorm:"-" json:"-" form:"-"`
	QuoteCount   int       `gorm:"-" json:"-" form:"-"`
	QuoteMode    string    `gorm:"-" json:"-" form:"-"`
	LikeCount    int64     `gorm:"-" json:"-" form:"-"`
	Liked        bool      `gorm:"-" json:"-" form:"-"`
	ShowLikes    bool      `gorm:"-" json:"-" form:"-"`
	CanLike      bool      `gorm:"-" json:"-" form:"-"`
	RemoteEmojis string    `json:"-"`
	AuthorEmojis string    `json:"-"`
	ID           string    `gorm:"type:uuid;primary_key;default:uuid_generate_v4()"`
	CreatedAt    time.Time `gorm:"index"`

	// A reply to a verified external response is a root article comment.
	// Retain its original ID so a later submission cannot retarget the reply.
	WebmentionID     *string  `gorm:"type:uuid;index:idx_comment_webmention,where:webmention_id IS NOT NULL" json:"-" form:"-"`
	WebmentionAuthor string   `gorm:"-" json:"-" form:"-"`
	ReplyTo          *string  `gorm:"type:uuid;index;default:NULL" form:"reply_to"`
	Nickname         string   `form:"nickname" validate:"required"`
	Content          string   `form:"content" validate:"required" gorm:"type:text"`
	Website          string   `form:"website"`
	Version          uint     `form:"-"`
	Email            string   `form:"email"`
	AccountID        *string  `gorm:"type:uuid;index;default:NULL" form:"-"`
	Account          *Account `gorm:"foreignKey:AccountID" form:"-"`
	IP               string
	UserAgent        string
	IsSpam           bool `gorm:"not null;default:false;index"`
	// EmailReadStatus tracks email notification read status: nil (not sent/not applicable), "unread", "read"
	// No "default:NULL" on these two: PostgreSQL stores it as
	// "NULL::character varying", which gorm took for a different default and
	// altered both columns at every start.
	EmailReadStatus *string `gorm:"type:varchar(20)" json:"-" form:"-"`
	// EmailTrackingToken is used to verify email tracking requests (prevents spoofing)
	EmailTrackingToken *string `gorm:"type:varchar(255);uniqueIndex:idx_email_tracking_token" json:"-" form:"-"`

	// LocalOnly survives a later promotion. ReaderReply distinguishes
	// new public replies from an ex-author's private or older posts.
	LocalOnly   bool `gorm:"not null;default:false" json:"-" form:"-"`
	ReaderReply bool `gorm:"not null;default:false" json:"-" form:"-"`
	// Source is "" for comments written on this site and "activitypub" for
	// replies received from the fediverse. RemoteID is the ActivityPub
	// object id, so an Update or Delete from the origin finds the comment.
	Source string `gorm:"type:varchar(16);not null;default:''" form:"-"`
	// Rotate missing discussion answers even when no post copy exists.
	ThreadFetchedAt *time.Time `form:"-"`
	RemoteUpdatedAt *time.Time `form:"-"`
	RemoteID        *string    `gorm:"uniqueIndex;default:NULL" form:"-"`
	RemoteURL       string     `form:"-"`
	RemoteAuthorURL string     `form:"-"`
	RemoteAvatar    string     `form:"-"`
	// HeldWhileClosed marks a fediverse reply that arrived after comments
	// on its article were closed: kept, not shown, not counted, until the
	// article takes comments again.
	HeldWhileClosed bool `gorm:"not null;default:false" form:"-"`
	// Markdown is a content format. Plain text, including fediverse replies,
	// must never be interpreted as user-supplied Markdown.
	Markdown bool `gorm:"not null;default:false" form:"-"`
	// Private marks a direct message or private reply. Its remote audience
	// is fixed at sending. Only the author and administrators can view it
	// on the site.
	Private bool `gorm:"not null;default:false" form:"-"`
	// A restored Note needs a fresh URI: a Delete leaves a permanent tombstone.
	FederationGeneration int `gorm:"not null;default:0" form:"-"`
	// DirectTo lists, separated by spaces, the fediverse accounts (actor
	// ids) a member wrote a new private message to; such a message answers
	// nothing, so it has neither an article nor a followed post. Several
	// accounts make one conversation: each sees the others.
	DirectTo string `gorm:"not null;default:''" form:"-"`
	// PrivateTo lists, separated by spaces, the accounts a member's private
	// reply was sent to, fixed when it was sent. An absent snapshot
	// grants nobody remote access. Worked out again at each
	// use from the comments above it, it changed once one of them was
	// removed (its answers move up): an answer sent to Carol alone was then
	// served to Bob, whose post it was under.
	PrivateTo string `gorm:"not null;default:''" form:"-"`

	ArticleID *string `gorm:"type:uuid;index;default:NULL" form:"article_id" validate:"required,uuid"`
	Article   *Article
	// RemotePostID is set instead of ArticleID on a member's reply to a
	// post of a followed source, and on the replies that conversation
	// receives. Such comments live on their reply page (/replies/{id}) and
	// never count towards, or show on, an article.
	RemotePostID  *string     `gorm:"type:uuid;index;default:NULL" form:"-"`
	RemotePost    *RemotePost `gorm:"foreignKey:RemotePostID" form:"-"`
	ReplyCount    int64       `gorm:"-" form:"-"`
	ChildComments []*Comment  `gorm:"foreignkey:ReplyTo" form:"-" validate:"-"`
}

// TableName specifies the table name for Comment model
func (Comment) TableName() string {
	return "comments"
}

// DirectRecipients are the accounts a new private message was sent to.
func (c Comment) DirectRecipients() []string { return strings.Fields(c.DirectTo) }

// CountsTowardArticle reports whether the comment contributes to the public
// root-comment count stored on its article.
func (c Comment) CountsTowardArticle() bool {
	return c.ReplyTo == nil && !c.IsSpam && !c.HeldWhileClosed
}

// PublicRole is derived from an authenticated account, never from a visitor's
// nickname or email.
func (c Comment) PublicRole() string {
	if c.Source == "activitypub" {
		return "fediverse"
	}
	if c.AccountID != nil && c.Account != nil {
		switch c.Account.Role {
		case RoleAdmin, RoleEditor, RoleUser:
			return string(c.Account.Role)
		}
	}
	return "guest"
}

func (c Comment) PublicName() string {
	if c.AccountID != nil && c.Account != nil && c.Account.Nickname != "" {
		return c.Account.Nickname
	}
	return c.Nickname
}

// RemoteHost is the server a fediverse comment came from, for moderators.
func (c Comment) RemoteHost() string {
	if c.RemoteAuthorURL == "" {
		return ""
	}
	parsed, err := url.Parse(c.RemoteAuthorURL)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}
