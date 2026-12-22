package router

import (
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
)

// publicComment contains only publicly displayable fields. Never fetch comment
// emails, IP addresses, or private-article content for discovery.
type publicComment struct {
	ID                 string
	AccountID          string
	Username           *string
	Nickname           string
	Role               string
	Content            string
	Markdown           bool
	Source             string
	RemoteEmojis       string
	MentionTargets     map[string]string               `gorm:"serializer:json;type:jsonb" json:"-"`
	MentionProfiles    map[string]model.CommentMention `gorm:"-" json:"-"`
	ArticleSlug        string
	ArticleTitle       string
	GeneratedNoteTitle bool
	CreatedAt          time.Time
}

// Search and the homepage expose comments beyond their original discussion.
// Both must honor directory opt-outs and the whole thread's moderation state.
func discoverableComments(db *gorm.DB) *gorm.DB {
	return publicCommentRows(db).
		Joins("JOIN articles ON articles.id = comments.article_id").
		Joins("LEFT JOIN accounts AS a ON a.id = comments.account_id").
		Where("articles.visibility = 'public' AND comments.remote_post_id IS NULL AND comments.direct_to = ''").
		Where("(comments.account_id IS NULL OR (" + listedReaderCondition + "))").
		Order("comments.created_at DESC, comments.id DESC")
}

const commentListingColumns = `comments.id, comments.created_at, comments.content, comments.markdown, comments.mention_targets,
	COALESCE(NULLIF(a.nickname, ''), comments.nickname) AS nickname,
	articles.slug AS article_slug, articles.title AS article_title, articles.generated_note_title`

func recentPublicComments(db *gorm.DB, limit int) ([]publicComment, error) {
	var comments []publicComment
	err := discoverableComments(db).Select(commentListingColumns + `,
		COALESCE(a.id::text, '') AS account_id, a.username, comments.source, comments.remote_emojis,
		CASE WHEN comments.source = 'activitypub' THEN 'fediverse'
		     WHEN a.id IS NOT NULL THEN a.role::text
		     ELSE 'guest' END AS role`).Limit(limit).Scan(&comments).Error
	if err != nil {
		return nil, err
	}
	return comments, loadPublicExcerptMentions(db, comments)
}

func loadPublicExcerptMentions(db *gorm.DB, comments []publicComment) error {
	mentions := newCommentMentionLookup()
	for _, c := range comments {
		mentions.include(c.MentionTargets)
	}
	if err := mentions.load(db); err != nil {
		return err
	}
	for i := range comments {
		comments[i].MentionProfiles = mentions.profiles(comments[i].MentionTargets)
	}
	return nil
}
