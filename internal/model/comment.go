package model

import (
	"net/url"
	"strings"
	"time"
)

// Comment 评论表
type Comment struct {
	CanSave     bool   `gorm:"-" json:"-" form:"-"`
	Saved       bool   `gorm:"-" json:"-" form:"-"`
	Announced   bool   `gorm:"-" json:"-" form:"-"`
	CanAnnounce bool   `gorm:"-" json:"-" form:"-"`
	ShareCount  int64  `gorm:"-" json:"-" form:"-"`
	QuoteCount  int    `gorm:"-" json:"-" form:"-"`
	QuoteMode   string `gorm:"-" json:"-" form:"-"`
	LikeCount   int64  `gorm:"-" json:"-" form:"-"`
	Liked       bool   `gorm:"-" json:"-" form:"-"`
	ShowLikes   bool   `gorm:"-" json:"-" form:"-"`
	CanLike     bool   `gorm:"-" json:"-" form:"-"`
	// Pin every resolved handle at submission. Values are local account UUIDs
	// or remote actor URLs. A later render or approval must never re-resolve it.
	MentionTargets  map[string]string         `gorm:"serializer:json;type:jsonb" json:"-" form:"-"`
	MentionProfiles map[string]CommentMention `gorm:"-" json:"-" form:"-"`
	RemoteHandle    string                    `gorm:"-" json:"-" form:"-"`
	RemoteEmojis    string                    `json:"-"`
	AuthorEmojis    string                    `json:"-"`
	ID              string                    `gorm:"type:uuid;primary_key;default:uuid_generate_v4()"`
	CreatedAt       time.Time                 `gorm:"index"`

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
	ChildComments []*Comment  `gorm:"foreignkey:ReplyTo" form:"-" validate:"-"`

	// Article discussion only. A received Webmention has no comments row
	// and must not be offered local comment actions or published as a Note.
	WebmentionReply    *Webmention `gorm:"-" json:"-" form:"-"`
	ReplyAuthor        string      `gorm:"-" json:"-" form:"-"`
	ReplyAccountID     string      `gorm:"-" json:"-" form:"-"`
	ReplyRemoteActor   string      `gorm:"-" json:"-" form:"-"`
	ReplyHandle        string      `gorm:"-" json:"-" form:"-"`
	BlogSource         string      `gorm:"-" json:"-" form:"-"`
	VerificationTarget string      `gorm:"-" json:"-" form:"-"`
}

// CommentMention is a display projection. Identity and delivery never use
// a nickname, which can change or be shared by different accounts.
type CommentMention struct {
	Name, URL string
}

// TableName specifies the table name for Comment model
func (Comment) TableName() string {
	return "comments"
}

// DirectRecipients are the accounts a new private message was sent to.
func (c Comment) DirectRecipients() []string { return strings.Fields(c.DirectTo) }

// CountsTowardArticle is for new comments whose parent was just authorized
// under the article lock. Changes to existing branches require a full recount.
func (c Comment) CountsTowardArticle() bool {
	return c.ArticleID != nil && c.RemotePostID == nil && c.DirectTo == "" && c.PrivateTo == "" && !c.Private && !c.IsSpam && !c.HeldWhileClosed
}

const visibleArticleComment = `NOT (c.is_spam OR c.held_while_closed OR c.private)
 AND c.direct_to='' AND c.private_to='' AND c.remote_post_id IS NULL`

// A signed ActivityPub reply and a verified Webmention can describe the
// same document. Use only the verified source, never a claimed permalink
// or display name. A signed reply cannot take over a different site's link.
const DistinctBlogReply = `NOT EXISTS (
 SELECT 1 FROM comments ap
 WHERE ap.article_id=webmentions.article_id AND ap.source='activitypub'
 AND (ap.remote_id=webmentions.source OR (ap.remote_url=webmentions.source
 AND split_part(ap.remote_id,'/',3)=split_part(ap.remote_url,'/',3)))
)`

// VisibleArticleCommentsCTE follows a WITH RECURSIVE discussion_articles(id).
// Walking down from visible roots excludes orphaned, cyclic and cross-article
// replies even when a local parent has no public ActivityPub object.
const VisibleArticleCommentsCTE = `visible_comments AS (
 SELECT c.article_id, c.id, c.created_at, c.account_id FROM comments c JOIN discussion_articles a ON a.id=c.article_id
 WHERE c.reply_to IS NULL AND ` + visibleArticleComment + `
 UNION ALL
 SELECT c.article_id, c.id, c.created_at, c.account_id FROM comments c JOIN visible_comments p ON p.id=c.reply_to AND p.article_id=c.article_id
 WHERE ` + visibleArticleComment + `
)`

// ArticleDiscussionCTE adds verified blog replies to the HTML discussion.
// The caller's discussion_articles must also select visibility.
const ArticleDiscussionCTE = VisibleArticleCommentsCTE + `, discussion AS (
 SELECT article_id, id, created_at AS published, false AS webmention FROM visible_comments
 UNION ALL
 SELECT webmentions.article_id, webmentions.id, coalesce(webmentions.published_at,webmentions.created_at), true
 FROM webmentions JOIN discussion_articles a ON a.id=webmentions.article_id AND a.visibility IN ('','public')
 WHERE webmentions.type='reply' AND webmentions.status='verified' AND NOT webmentions.is_spam AND NOT webmentions.held_while_closed
 AND ` + DistinctBlogReply + `
 AND (webmentions.target_comment_id IS NULL OR EXISTS (
   SELECT 1 FROM visible_comments target WHERE target.article_id=webmentions.article_id AND target.id=webmentions.target_comment_id AND target.account_id IS NOT NULL))
)`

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
