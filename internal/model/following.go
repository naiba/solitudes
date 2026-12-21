package model

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// Kinds of sources a member can follow: a fediverse account (followed with
// ActivityPub, its posts are pushed to the inbox) or a web feed (RSS, Atom
// or JSON Feed, polled).
const (
	FollowKindFediverse = "fediverse"
	FollowKindFeed      = "feed"
)

// States of a follow. A fediverse follow is pending until the remote
// account accepts it; a feed that keeps failing to load is failing.
const (
	FollowStatePending = "pending"
	FollowStateActive  = "active"
	FollowStateRefused = "refused"
	FollowStateFailing = "failing"
)

// MaxFollowsPerAccount bounds how many sources one member follows.
const MaxFollowsPerAccount = 300

// Audiences of a fediverse post, from its addressing: everyone (listed or
// not), the author's followers, or only the accounts it names.
const (
	AudiencePublic    = "public"
	AudienceUnlisted  = "unlisted"
	AudienceFollowers = "followers"
	AudienceDirect    = "direct"
)

// FollowedContentRetention is how long posts of followed sources are kept.
// Replies, reactions and saved posts can keep content beyond this window.
const FollowedContentRetention = 30 * 24 * time.Hour

// FollowedSource is one source a member follows. Target is the actor id of
// a fediverse account or the address of a feed.
type FollowedSource struct {
	Emojis  string
	GroupID *string `gorm:"type:uuid;index"`
	// A subscription can only use its owner's groups. Deleting one must
	// leave the owner intact and move the source to the ungrouped list.
	Group     *SourceGroup `gorm:"foreignKey:AccountID,GroupID;references:AccountID,ID;constraint:fk_followed_sources_owner_group,OnDelete:SET NULL (group_id)" json:"-"`
	ID        string       `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID string       `gorm:"type:uuid;not null;uniqueIndex:idx_followed_source_account_kind_target"`
	Account   *Account     `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Kind      string       `gorm:"type:varchar(16);not null;uniqueIndex:idx_followed_source_account_kind_target"`
	Target    string       `gorm:"not null;uniqueIndex:idx_followed_source_account_kind_target;index"`
	// Name, Handle, URL and Icon describe the source for the reading page:
	// display name, @user@host (fediverse only), web page and avatar.
	Name   string
	Handle string
	URL    string
	Icon   string
	State  string `gorm:"type:varchar(16);not null;default:pending;index"`
	// FollowActivityID is the id of the Follow sent, named again by the
	// remote Accept or Reject and by our Undo.
	FollowActivityID string `gorm:"index"`
	LastError        string `gorm:"type:text"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// FeedSource is the polling state of one feed, shared by every member who
// follows it.
type FeedSource struct {
	// Keep the diagnostic category separate from errors containing private URLs.
	FailureKind string
	URL         string `gorm:"primaryKey"`
	Title       string
	SiteURL     string
	// Only a digest of the redirect is needed to avoid rescanning history on every 304.
	ProtectedDestination string
	ETag                 string
	LastModified         string
	NextFetchAt          time.Time `gorm:"not null;index"`
	Failures             int       `gorm:"not null;default:0"`
	LastError            string    `gorm:"type:text"`
	LastFetchedAt        *time.Time
	// LocalFailureSince is when this work first failed on this site's
	// side (its outgoing proxy or resolver), while it still does: such
	// failures only put it off, until localFailureGrace has passed (see
	// router/outgoing_failures.go).
	LocalFailureSince *time.Time
	CreatedAt         time.Time
}

// RemoteObjectRevocation prevents a delayed Create from restoring a withdrawn
// object or granting access after a private message edit. Only a
// digest of the author and object is retained, even after pruning the post.
type RemoteObjectRevocation struct {
	Key string `gorm:"primaryKey;size:64"`
}

// RemotePost holds feed entries, public and unlisted posts and discussion
// replies. Followers-only and direct posts require a RemotePostRecipient
// grant even when they also have a timeline origin or a discussion root.
type RemotePost struct {
	LikeCountAt, ShareCountAt, ReplyCountAt, QuoteCountAt *time.Time
	ReplyCount, QuoteCount                                *int64
	LikeCount                                             *int64
	ShareCount                                            *int64
	Poll                                                  string
	Emojis                                                string
	AuthorEmojis                                          string
	AudienceUpdatedAt                                     *time.Time // Body-only edits do not supersede restrictions.
	RemoteUpdatedAt                                       *time.Time // Public body revision or private display revision.
	// Public copies track omitted fields independently. Private display fields
	// are moderated as one revision, independent of audience changes.
	DisplayRevisions map[string]*time.Time `gorm:"serializer:json;type:jsonb"`
	ID               string                `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	// ObjectID is the ActivityPub id or a digest of the feed and entry key.
	// The latter is private storage metadata, never a public permalink.
	ObjectID string `gorm:"not null;uniqueIndex"`
	Kind     string `gorm:"type:varchar(16);not null"`
	// Feed provenance survives pruning without retaining subscription credentials or granting readership.
	FeedDigest string `gorm:"index"`
	FeedHost   string
	// A scoped GUID digest disambiguates entries only once a feed reuses a permalink.
	FeedGUID       string
	FeedSharedLink bool `gorm:"not null;default:false"`
	// AuthorID is the actor id of a fediverse post, empty for feeds.
	AuthorID     string `gorm:"index"`
	AuthorName   string
	AuthorHandle string
	AuthorURL    string
	AuthorIcon   string
	URL          string
	Title        string
	// Summary is the content warning of a fediverse post.
	Summary string
	// Content is sanitized HTML, ready to show.
	Content string `gorm:"type:text"`
	// Attachments is a JSON list of the post's images ({url, name}).
	Attachments string `gorm:"type:text"`
	Sensitive   bool   `gorm:"not null;default:false"`
	InReplyTo   string
	// Only Addressees can receive replies. Keep the rest of the external
	// audience separately to compare Create batches without expanding replies.
	BatchAddressees string `gorm:"type:text;not null;default:''"`
	Addressees      string `gorm:"type:text;not null;default:''"`
	QuotePolicy     string `json:"-"`
	// Visibility is the post's audience. A followers-only or direct post is
	// shown only to the members listed as its recipients.
	Visibility string `gorm:"type:varchar(16);not null;default:public"`
	// ThreadRootID groups fetched replies and incoming private messages.
	// A private child and its root each require their own recipient grant.
	ThreadRootID *string `gorm:"type:uuid;index;default:NULL"`
	// ThreadFetchPending asks the discussion fetcher to read the post's
	// replies; ThreadFetchedAt is when it last did. Only the waiting posts
	// are indexed (idx_remote_posts_thread_fetch_due, on UpdatedAt, the
	// order they are fetched in).
	ThreadFetchPending bool `gorm:"not null;default:false"`
	ThreadFetchedAt    *time.Time
	// ThreadFetchLocalFailureSince is LocalFailureSince (see FeedSource)
	// for the discussion fetch.
	ThreadFetchLocalFailureSince *time.Time
	PublishedAt                  time.Time `gorm:"not null;index"`
	// DeletedAt marks a withdrawn or locally removed post that a member had
	// answered: the reply page keeps saying what it answered.
	DeletedAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time `gorm:"index:idx_remote_posts_thread_fetch_due,where:thread_fetch_pending"`
}

// IsPrivate reports whether the post is shown only to its recipients.
func (p RemotePost) IsPrivate() bool {
	return p.Visibility == AudienceFollowers || p.Visibility == AudienceDirect
}

// RemotePostRecipient is a member a followers-only or direct post was
// delivered to: an accepted follower of its author, or a member it names.
type RemotePostRecipient struct {
	PublicMention bool `gorm:"not null;default:false"`
	// A member's private messages are read newest first through
	// idx_remote_post_recipients_messages: without it the database read
	// every followed post to find them.
	PostID    string      `gorm:"type:uuid;primaryKey;index:idx_remote_post_recipients_messages,priority:3,sort:desc,where:mentioned"`
	Post      *RemotePost `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	AccountID string      `gorm:"type:uuid;primaryKey;index;index:idx_remote_post_recipients_messages,priority:1"`
	Account   *Account    `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	// Mentioned keeps a direct message, private reply or explicit mention
	// in this member's messages while authorized. Changing the audience
	// to followers does not reset retention for remaining recipients.
	Mentioned  bool      `gorm:"not null;default:false"`
	ReceivedAt time.Time `gorm:"not null;index:idx_remote_post_recipients_messages,priority:2,sort:desc"`
	ReadAt     *time.Time
	// HeldAsSpam keeps a private post out of this member's sight until an
	// administrator releases it: the member does not follow its author,
	// and Akismet judged it spam (or could not check it). Kept on the
	// post, it hid the post from the members following its author too,
	// for a check made for someone else. Only the held rows are indexed
	// (the administrator's held list).
	HeldAsSpam bool `gorm:"not null;default:false;index:idx_remote_post_recipients_held,where:held_as_spam"`
}

// SavedRemotePost records a private bookmark, never a grant to read the post.
// The account's list is bounded. The post index also serves withdrawal and
// cleanup across all accounts.
type SavedRemotePost struct {
	AccountID string      `gorm:"type:uuid;primaryKey"`
	Account   *Account    `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	PostID    string      `gorm:"type:uuid;primaryKey;index"`
	Post      *RemotePost `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	SavedAt   time.Time   `gorm:"not null"`
}

// RemotePostOrigin records which followed source brought a post: the
// author itself, or an account that boosted it (BoostedBy, with the
// Announce id so an Undo can take it back).
type RemotePostOrigin struct {
	PostID     string      `gorm:"type:uuid;primaryKey"`
	Post       *RemotePost `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Source     string      `gorm:"primaryKey;index"`
	BoostedBy  string
	AnnounceID string // Compare the full id after the digest lookup, never index unbounded text.
	// Distinct boosts survive independent Undos. Bound the composite index
	// even when the activity ID is a long URL. Ordinary origins use ''.
	AnnounceKey string    `gorm:"primaryKey;index;size:64;not null;default:''"`
	ReceivedAt  time.Time `gorm:"not null"`
}

// Kinds of reactions a member sends to a fediverse post.
const (
	ReactionLike     = "like"
	ReactionAnnounce = "announce"
)

// RemoteReaction is a like or boost a member sent, kept to show its state
// and to name the activity in the Undo.
type RemoteReaction struct {
	ID         string      `gorm:"type:uuid;primaryKey;default:uuid_generate_v4()"`
	AccountID  string      `gorm:"type:uuid;not null;uniqueIndex:idx_remote_reaction"`
	Account    *Account    `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	PostID     string      `gorm:"type:uuid;not null;uniqueIndex:idx_remote_reaction;index"`
	Post       *RemotePost `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Kind       string      `gorm:"type:varchar(16);not null;uniqueIndex:idx_remote_reaction"`
	ActivityID string      `gorm:"not null"`
	CreatedAt  time.Time
}

// OutgoingCharge is a short-lived usage record independent of deletable content.
type OutgoingCharge struct {
	ID        int64
	AccountID string    `gorm:"type:uuid;not null;index:idx_charge_window"`
	Units     int       `gorm:"not null"`
	CreatedAt time.Time `gorm:"not null;index:idx_charge_window;index"`
}

// OriginKindSQL distinguishes subscriptions even when an actor also serves
// a feed at its URL. An adopted feed entry keeps its separate feed origin:
// only the author and explicit boosts brought the ActivityPub copy.
func OriginKindSQL(post string) string {
	return "CASE WHEN " + post + ".kind='feed' THEN 'feed' WHEN o.source=" + post + ".author_id OR o.boosted_by<>'' OR o.announce_id<>'' OR (" + post + ".kind='fediverse' AND coalesce(" + post + ".author_id,'')='') THEN 'fediverse' ELSE 'feed' END"
}

// OriginAccessSQL shares the subscription check between timeline reads and
// retention. A refused follow no longer grants access through this origin.
func OriginAccessSQL(post string) string {
	return "(f.state<>'refused' AND f.kind=" + OriginKindSQL(post) + " AND (f.kind<>'feed' OR f.state IN ('active','failing')))"
}

// PruneFollowedContent removes followed content nobody needs any more:
// origins of sources no member follows, posts older than the retention
// that no member still needs, posts left without an origin,
// and feeds without followers.
//
// It returns the number of rows removed and the posts among them (their
// content, attachments and author picture), so the caller can forget the
// pictures only they showed.
func PruneFollowedContent(ctx context.Context, db *gorm.DB, now time.Time) (int64, []RemotePost, error) {
	// Origins and poll validators must disappear together. A new first
	// import must see either the complete old subscription or none of it.
	var removed int64
	var gone []RemotePost
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('feed maintenance',3))").Error; err != nil {
			return err
		}
		var err error
		removed, gone, err = pruneFollowedRows(tx, now)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return removed, gone, nil
}

// LockFollowedContent excludes pruning while a save or import is committing.
// A post row lock alone cannot refresh an already running DELETE's snapshot.
func LockFollowedContent(tx *gorm.DB) error {
	return tx.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended('feed maintenance',3))").Error
}

// LockFeedSource serializes one subscription's writes with its polls while
// allowing unrelated imports to proceed together.
func LockFeedSource(tx *gorm.DB, source string) error {
	if err := LockFollowedContent(tx); err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,4))", source).Error
}

func pruneFollowedRows(db *gorm.DB, now time.Time) (int64, []RemotePost, error) {
	var removed int64
	var gone []RemotePost
	origins := db.Exec(`DELETE FROM remote_post_origins o USING remote_posts p WHERE p.id=o.post_id AND NOT EXISTS (SELECT 1 FROM followed_sources f WHERE f.target = o.source AND f.kind=` + OriginKindSQL("p") + `)`)
	if origins.Error != nil {
		return removed, gone, origins.Error
	}
	removed += origins.RowsAffected
	// A saved mention or private post still needs its own recipient grant.
	// Losing that grant must not pin an otherwise orphaned private copy.
	const unreferenced = `NOT EXISTS (SELECT 1 FROM comments c WHERE c.remote_post_id = p.id)
		AND NOT EXISTS (SELECT 1 FROM remote_reactions r WHERE r.post_id = p.id)
		AND NOT EXISTS (SELECT 1 FROM remote_post_recipients x WHERE x.post_id = p.id AND (
			x.mentioned OR (x.public_mention AND x.received_at > now()-interval '30 days')
			OR (p.deleted_at IS NULL AND EXISTS (
				SELECT 1 FROM saved_remote_posts s WHERE s.post_id=x.post_id AND s.account_id=x.account_id))))`
	// A post nobody's follow brought is gone, unless it is a discussion
	// reply whose post remains.
	const orphan = `NOT EXISTS (SELECT 1 FROM remote_post_origins o WHERE o.post_id = p.id)`
	// Age alone does not remove a discussion reply: it stays while its post
	// does. The removed posts are returned with what shows pictures: their
	// cached copies stayed after the posts went.
	const removedPost = ` RETURNING p.id, p.content, p.attachments, p.author_icon`
	// A saved public reply can depend on the root's subscription. Protect
	// that origin from age expiry, without making a bookmark a new origin.
	savedOrigins := `SELECT o.post_id FROM saved_remote_posts s JOIN remote_posts item ON item.id=s.post_id
		JOIN remote_post_origins o ON o.post_id IN (item.id,item.thread_root_id)
		JOIN remote_posts origin ON origin.id=o.post_id
		JOIN followed_sources f ON f.account_id=s.account_id AND f.target=o.source
		WHERE item.deleted_at IS NULL AND item.visibility IN ('public','unlisted') AND ` + OriginAccessSQL("origin")
	var posts []RemotePost
	if err := db.Raw(`DELETE FROM remote_posts p WHERE `+unreferenced+` AND (
		p.deleted_at IS NOT NULL OR (p.thread_root_id IS NULL AND (
			`+orphan+` OR (p.published_at < ? AND p.created_at < ? AND p.id NOT IN (`+savedOrigins+`)))))`+removedPost,
		now.Add(-FollowedContentRetention), now.Add(-FollowedContentRetention)).Scan(&posts).Error; err != nil {
		return removed, gone, err
	}
	removed += int64(len(posts))
	gone = append(gone, posts...)
	// A rootless reply normally becomes independent. When an intervening
	// remote comment controls a retained descendant, keep just the connecting
	// posts and their common discussion ID. The root and unrelated siblings
	// can still expire. UNION terminates cycles in external reply chains.
	const orphanedDiscussion = `WITH RECURSIVE ancestors AS (
 SELECT p.id,p.thread_root_id,p.in_reply_to,p.object_id,p.author_id,p.id AS leaf
 FROM remote_posts p WHERE p.thread_root_id IS NOT NULL AND p.visibility IN ('public','unlisted')
 AND NOT EXISTS (SELECT 1 FROM remote_posts root WHERE root.id=p.thread_root_id)
 AND (NOT (` + unreferenced + `) OR EXISTS (SELECT 1 FROM remote_post_origins o WHERE o.post_id=p.id))
 UNION
 SELECT p.id,p.thread_root_id,p.in_reply_to,p.object_id,p.author_id,a.leaf FROM ancestors a
 JOIN remote_posts p ON p.object_id=a.in_reply_to AND p.thread_root_id=a.thread_root_id
 WHERE p.visibility IN ('public','unlisted')
 ), linked AS (
 SELECT DISTINCT a.leaf, parent.id FROM ancestors a JOIN comments c ON c.remote_id=a.in_reply_to
 OR (c.remote_id=a.object_id AND c.remote_author_url=a.author_id)
 JOIN remote_posts parent ON parent.id=c.remote_post_id AND parent.thread_root_id=a.thread_root_id
 ), dependencies AS (
 SELECT a.id FROM ancestors a JOIN linked l ON l.leaf=a.leaf UNION SELECT id FROM linked
 ) `
	var replies []RemotePost
	if err := db.Raw(orphanedDiscussion + `DELETE FROM remote_posts p WHERE ` + unreferenced + ` AND NOT EXISTS (SELECT 1 FROM remote_post_origins o WHERE o.post_id=p.id) AND p.thread_root_id IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM remote_posts root WHERE root.id=p.thread_root_id)
 AND p.id NOT IN (SELECT id FROM dependencies)` + removedPost).Scan(&replies).Error; err != nil {
		return removed, gone, err
	}
	removed += int64(len(replies))
	gone = append(gone, replies...)
	if err := db.Exec(orphanedDiscussion + `UPDATE remote_posts p SET thread_root_id=NULL WHERE p.thread_root_id IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM remote_posts root WHERE root.id=p.thread_root_id)
 AND p.id NOT IN (SELECT id FROM dependencies)`).Error; err != nil {
		return removed, gone, err
	}
	// Origins, recipients, reactions and bookmarks cascade with the posts.
	feeds := db.Exec(`DELETE FROM feed_sources s WHERE NOT EXISTS (SELECT 1 FROM followed_sources f WHERE f.target = s.url AND f.kind='feed')`)
	return removed + feeds.RowsAffected, gone, feeds.Error
}
