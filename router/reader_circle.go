package router

import (
	"fmt"
	"html/template"
	"net/http"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

const readerCirclePageSize = 12

const readerCircleFeedSize = 12

type readerCircleMember struct {
	ID            string
	Nickname      string
	Bio           string
	Role          model.Role
	CreatedAt     time.Time
	ActivityCount int64
	Username      *string
}

type readerCircleActivity struct {
	AccountID          string
	Username           *string
	Nickname           string
	Role               model.Role
	Kind               string
	ArticleSlug        string
	ArticleTitle       string
	GeneratedNoteTitle bool
	CommentID          string
	Excerpt            template.HTML
	Markdown           bool
	HappenedAt         time.Time
}

func eligibleReaders(db *gorm.DB) *gorm.DB {
	return db.Model(&model.Account{}).
		Where("directory_hidden = false AND email_verified_at IS NOT NULL AND disabled_at IS NULL")
}

func latestReaders(page, limit int) ([]readerCircleMember, bool, error) {
	var readers []readerCircleMember
	err := eligibleReaders(solitudes.System.DB).
		Select("id, nickname, bio, role, created_at, username").
		Order("created_at DESC, id DESC").Offset((page - 1) * limit).
		Limit(limit + 1).Scan(&readers).Error
	if err != nil {
		return nil, false, err
	}
	more := len(readers) > limit
	if more {
		readers = readers[:limit]
	}
	return readers, more, nil
}

// The reader circle is built from public contributions: public articles,
// and clean comments on public articles by listed members. Never derive
// participation from private posts, spam, replies under spam, or guest
// comments.
//
// Only the recent activity list needs excerpts. Keep its per-table limits.

// readerEvent is one public contribution. Its fields are listed, not
// embedded: GORM does not scan into an embedded unexported struct.
type readerEvent struct {
	AccountID          string
	Username           *string
	Nickname           string
	Role               model.Role
	EventID            string
	Kind               string
	ArticleSlug        string
	ArticleTitle       string
	GeneratedNoteTitle bool
	CommentID          string
	Excerpt            string
	Markdown           bool
	HappenedAt         time.Time
}

const listedReaderCondition = "a.directory_hidden = false AND a.email_verified_at IS NOT NULL AND a.disabled_at IS NULL"

// cleanCommentCondition keeps comments with no spam above them: a reply
// under spam is hidden with it even when it is clean itself.
const cleanCommentCondition = `comments.is_spam = false AND (comments.reply_to IS NULL OR NOT EXISTS (
	WITH RECURSIVE ancestors AS (
		SELECT parent.id, parent.reply_to, parent.is_spam
		FROM comments AS parent WHERE parent.id = comments.reply_to
		UNION ALL
		SELECT parent.id, parent.reply_to, parent.is_spam
		FROM comments AS parent JOIN ancestors ON ancestors.reply_to = parent.id
	)
	SELECT 1 FROM ancestors WHERE ancestors.is_spam = true
))`

func readerEvents(limit int) ([]readerEvent, error) {
	var events []readerEvent
	err := solitudes.System.DB.Raw(`
		SELECT * FROM (
			(SELECT a.id AS account_id, a.username, a.nickname, a.role, articles.id AS event_id,
			        'article' AS kind, articles.slug AS article_slug, articles.title AS article_title, articles.generated_note_title,
			        '' AS comment_id, '' AS excerpt, false AS markdown, articles.created_at AS happened_at
			FROM articles JOIN accounts AS a ON a.id = articles.author_id
			WHERE articles.visibility = 'public' AND `+listedReaderCondition+`
			ORDER BY articles.created_at DESC, articles.id DESC LIMIT ?)
			UNION ALL
			(SELECT a.id, a.username, a.nickname, a.role, comments.id,
			        'comment', articles.slug, articles.title, articles.generated_note_title,
			        comments.id::text, comments.content, comments.markdown, comments.created_at
			FROM comments JOIN articles ON articles.id = comments.article_id JOIN accounts AS a ON a.id = comments.account_id
			WHERE articles.visibility = 'public' AND `+listedReaderCondition+` AND `+cleanCommentCondition+`
			ORDER BY comments.created_at DESC, comments.id DESC LIMIT ?)
		) AS feed
		ORDER BY feed.happened_at DESC, feed.event_id DESC
		LIMIT ?`, limit, limit, limit).Scan(&events).Error
	return events, err
}

// activeReaders are the 8 members who took part most recently, with how
// much they contributed over all time (an article counts 3, a comment 1).
// Sorted by latest participation, without an age cutoff: quiet communities
// must not lose all their members merely because the last conversation
// was long ago.
func activeReaders() ([]readerCircleMember, error) {
	// Paging through excerpts never stops early with fewer than eight
	// contributors or a large tie. Aggregate only IDs, weights and times.
	var members []readerCircleMember
	err := solitudes.System.DB.Raw(`
 SELECT a.id,a.nickname,a.bio,a.role,a.created_at,a.username,activity.activity_count
 FROM accounts a JOIN (
 SELECT account_id,sum(weight) AS activity_count,max(happened_at) AS latest FROM (
 SELECT author_id AS account_id,3 AS weight,created_at AS happened_at FROM articles WHERE author_id IS NOT NULL AND visibility='public'
 UNION ALL
 SELECT comments.account_id,1,comments.created_at FROM comments JOIN articles ON articles.id=comments.article_id
 WHERE comments.account_id IS NOT NULL AND articles.visibility='public' AND ` + cleanCommentCondition + `
 ) contributions GROUP BY account_id) activity ON activity.account_id=a.id
 WHERE ` + listedReaderCondition + ` ORDER BY activity.latest DESC,a.id DESC LIMIT 8`).Scan(&members).Error
	return members, err
}

// The feed links each public contribution to its author and the source post.
// Limit the number of events, not their age, so the latest public data stays visible.
func recentReaderActivity(limit int) ([]readerCircleActivity, error) {
	events, err := readerEvents(limit)
	activity := make([]readerCircleActivity, 0, len(events))
	for _, event := range events {
		// Reader activity is joined to a local member account.
		activity = append(activity, readerCircleActivity{AccountID: event.AccountID, Username: event.Username, Nickname: event.Nickname,
			Role: event.Role, Kind: event.Kind, ArticleSlug: event.ArticleSlug, ArticleTitle: event.ArticleTitle,
			GeneratedNoteTitle: event.GeneratedNoteTitle, CommentID: event.CommentID,
			Excerpt: commentExcerpt(event.Excerpt, event.Markdown, "", "", 160), Markdown: event.Markdown, HappenedAt: event.HappenedAt})
	}
	return activity, err
}

// The first page shows active members above the newest ones. In a small circle
// the two lists are mostly the same people, so a member already listed as
// active is not repeated among the newcomers.
func readersNotListed(members, listed []readerCircleMember) []readerCircleMember {
	seen := make(map[string]bool, len(listed))
	for _, member := range listed {
		seen[member.ID] = true
	}
	remaining := make([]readerCircleMember, 0, len(members))
	for _, member := range members {
		if !seen[member.ID] {
			remaining = append(remaining, member)
		}
	}
	return remaining
}

func readerCircle(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := profilePageNumber(writer, httpRequest, "page")
	if err != nil {
		return err
	}
	latest, _, err := latestReaders(page, readerCirclePageSize)
	if err != nil {
		return fmt.Errorf("load latest readers: %w", err)
	}
	var readerTotal int64
	if err := eligibleReaders(solitudes.System.DB).Count(&readerTotal).Error; err != nil {
		return fmt.Errorf("count readers: %w", err)
	}
	var active []readerCircleMember
	var activity []readerCircleActivity
	if page == 1 {
		active, err = activeReaders()
		if err != nil {
			return fmt.Errorf("load active readers: %w", err)
		}
		activity, err = recentReaderActivity(readerCircleFeedSize)
		if err != nil {
			return fmt.Errorf("load reader circle activity: %w", err)
		}
		latest = readersNotListed(latest, active)
	}
	// Members hidden from the newcomer list are still on the page as active ones.
	noindex := len(latest)+len(active) == 0 || page > 1
	if noindex {
		writer.Header().Set("X-Robots-Tag", "noindex, follow")
	}
	return renderPage(writer, httpRequest, http.StatusOK, "site/reader_circle", injectSiteData(writer, httpRequest, viewData{
		"title": "Reader circle", "noindex": noindex,
		"active": active, "latest": latest, "activity": activity, "page": page,
		"navigation": countedNavigation(writer, httpRequest, "page", page, readerTotal, readerCirclePageSize, ""),
	}))
}
