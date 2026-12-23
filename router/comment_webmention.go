package router

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// A change to the public discussion updates the article (§3.1.4). Only
// refresh current article links, never links supplied in a comment. Keep
// the first deadline and the retry budget across a burst of comments.
// A due row may already be in flight: advance its revision so the old
// worker cannot overwrite this refresh, even on the very first send.
func refreshArticleWebmentions(tx *gorm.DB, article *model.Article, cm *model.Comment) error {
	if !webmentionEnabled() || cm.ArticleID == nil || cm.Private || cm.IsSpam || cm.HeldWhileClosed {
		return nil
	}
	if article == nil {
		var err error
		article, err = readPreparedArticle(tx, *cm.ArticleID, false)
		if err != nil || article == nil {
			return err
		}
	}
	if !article.Public() {
		return nil
	}
	if visible, err := visibleCommentAncestors(tx, cm); err != nil || !visible {
		return err
	}
	now := time.Now()
	links := tx.Model(&model.SentWebmention{}).Select("target").Where("article_id=?", article.ID)
	return tx.Model(&model.OutgoingWebmention{}).
		Where("article_id=? AND source=? AND target IN (?) AND NOT withdrawn", article.ID, publicBaseURL()+articleVersionPath(article), links).
		Where("status='sent' OR (status='pending' AND next_attempt_at<=?)", now).
		Updates(map[string]any{
			"status": model.OutgoingWebmentionPending, "next_attempt_at": gorm.Expr("CASE WHEN status='sent' THEN ? ELSE next_attempt_at END", now.Add(time.Minute)),
			"attempts":            gorm.Expr("CASE WHEN status='sent' THEN 0 ELSE attempts END"),
			"error":               gorm.Expr("CASE WHEN status='sent' THEN '' ELSE error END"),
			"local_failure_since": gorm.Expr("CASE WHEN status='sent' THEN NULL ELSE local_failure_since END"),
		}).Error
}

// A reply addressed to a hidden comment must not surface through another
// view, a notification, or a verification page for a further reply.
const visibleWebmentionTarget = `(webmentions.target_comment_id IS NULL OR EXISTS (
 SELECT 1 FROM comments WHERE comments.id=webmentions.target_comment_id AND comments.article_id=webmentions.article_id
 AND comments.account_id IS NOT NULL AND comments.remote_post_id IS NULL AND comments.direct_to='' AND ` + publicCommentCondition + `))`

const replyableWebmention = visibleWebmentionTarget + " AND webmentions.status='verified' AND webmentions.type='reply' AND webmentions.remote_actor_id='' AND NOT webmentions.is_spam AND NOT webmentions.held_while_closed"

// Lock the verified response after its article. Neither the form nor a
// source page's claimed author/permalink may choose the delivery target.
func checkWebmentionReply(tx *gorm.DB, cm *model.Comment) error {
	var parent model.Webmention
	if err := tx.Clauses(lockForUpdate).Where(replyableWebmention).
		Take(&parent, "id=? AND article_id=?", cm.WebmentionID, cm.ArticleID).Error; err != nil {
		return err
	}
	u, err := url.Parse(parent.Source)
	if err != nil || validateFetchURL(parent.Source) != nil || strings.EqualFold(u.Host, siteHost()) ||
		!supportedWebmentionPair(publicBaseURL()+"/replies/"+cm.ID, parent.Source, parent.Source) {
		return gorm.ErrRecordNotFound
	}
	var blocked int64
	if err := tx.Model(&model.FediverseBlock{}).Where("kind=? AND target IN ?", model.FediverseBlockDomain, blockCandidates(u.Hostname())).Count(&blocked).Error; err != nil {
		return err
	}
	if blocked != 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// The verification page and the sender must agree, including when a
// moderator opens the URL. A local answer remains a comment if its parent
// disappears, but loses the public cross-site link.
func publicWebmentionReplies(db *gorm.DB) *gorm.DB {
	return db.Model(&model.Comment{}).
		Joins("JOIN articles ON articles.id=comments.article_id AND articles.visibility='public'").
		Joins("JOIN webmentions ON webmentions.id=comments.webmention_id AND webmentions.article_id=comments.article_id").
		Where(replyableWebmention).
		Where("comments.account_id IS NOT NULL AND comments.reply_to IS NULL AND comments.remote_id IS NULL AND NOT comments.private AND NOT comments.is_spam AND NOT comments.held_while_closed")
}

// Publication may happen on approval of the comment, its parent or the
// article, in any order. Withdraw only existing notifications, including
// while delivery is paused. Deleted comments have no remaining join key.
func syncWebmentionReplies(tx *gorm.DB, scope string, id string, publish bool) error {
	if !publish {
		ids := tx.Model(&model.Comment{}).Select("comments.id").Where(scope, id).Where("comments.webmention_id IS NOT NULL AND NOT comments.is_spam")
		return tx.Model(&model.OutgoingWebmention{}).Where("comment_id IN (?)", ids).Updates(outgoingWebmentionRestart()).Error
	}
	var replies []struct{ ID, Source string }
	if err := publicWebmentionReplies(tx).Where(scope, id).Select("comments.id, webmentions.source").Scan(&replies).Error; err != nil {
		return err
	}
	rows := make([]model.OutgoingWebmention, 0, len(replies))
	for i := range replies {
		r := &replies[i]
		rows = append(rows, model.OutgoingWebmention{Source: publicBaseURL() + "/replies/" + r.ID, Target: r.Source, CommentID: &r.ID})
	}
	return storeOutgoingWebmentions(tx, rows)
}

// A verification URL identifies a local comment, not a page of comments.
// Keep consent and moderation identical on the page and on intake, including
// the withdrawal of a direct backlink when a verified blog reply disappears.
func publicArticleCommentPages(db *gorm.DB) *gorm.DB {
	return publicCommentRows(db).
		Joins("JOIN articles ON articles.id=comments.article_id AND articles.visibility='public'").
		Joins("LEFT JOIN webmentions ON webmentions.id=comments.webmention_id AND webmentions.article_id=comments.article_id").
		Where("comments.account_id IS NOT NULL AND comments.source='' AND comments.remote_id IS NULL AND comments.remote_post_id IS NULL AND comments.direct_to=''").
		Where("comments.webmention_id IS NULL OR (comments.reply_to IS NULL AND " + replyableWebmention + ")")
}

func replyPermalinkID(u *url.URL) string {
	id, ok := strings.CutPrefix(u.EscapedPath(), "/replies/")
	if !ok || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return ""
	}
	return id
}

// A public comment fragment is meaningful even though a browser omits it
// on GET. Other article fragments remain ordinary section references.
func commentFragmentID(u *url.URL) string {
	id, ok := strings.CutPrefix(u.EscapedFragment(), "comment-")
	if !ok {
		return ""
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return ""
	}
	return id
}

func commentTargetID(target string) string {
	u, err := url.Parse(target)
	if err != nil {
		return ""
	}
	return firstNonEmpty(replyPermalinkID(u), commentFragmentID(u))
}

func articleCommentPage(writer http.ResponseWriter, req *http.Request, id string) error {
	// The route owns the target. Never let a query, a previous slug or the
	// viewer's privileges choose a different reply for verification.
	db := solitudes.System.DB.WithContext(req.Context())
	target := publicArticleCommentPages(db).Select("comments.article_id").Where("comments.id=?", id)
	var a model.Article
	err := db.Preload("Author").Preload("UpdatedBy").Where("id IN (?) AND visibility='public'", target).Take(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(http.StatusNotFound)
	}
	if err != nil {
		return err
	}
	path, err := url.Parse(siteurl.ArticlePath(a.Slug))
	if err != nil {
		return err
	}
	r := req.Clone(req.Context())
	r.URL.Path, r.URL.RawPath = path.Path, path.RawPath
	r.URL.RawQuery = url.Values{"thread": {id}}.Encode()
	r.RequestURI = r.URL.RequestURI()
	writer.Header().Set("Cache-Control", "private, no-store")
	return renderArticle(writer, r, a, id)
}

// Only this comment is the h-entry on the verification URL. Resolve the
// backlink from the very same visible page as the body, not from a request
// parameter or a source's claimed profile URL.
func markVerificationComment(a *model.Article, id string) error {
	for _, cm := range a.Comments {
		if cm.ID != id || cm.Account == nil || cm.Source != "" {
			continue
		}
		switch {
		case cm.WebmentionID != nil:
			if cm.BlogSource == "" || validateFetchURL(cm.BlogSource) != nil {
				return newHTTPError(http.StatusNotFound)
			}
			cm.VerificationTarget = cm.BlogSource
		case cm.ReplyTo != nil && cm.ReplyAccountID != "":
			cm.VerificationTarget = publicBaseURL() + "/replies/" + *cm.ReplyTo
		case cm.ReplyTo != nil:
			cm.VerificationTarget = publicBaseURL() + siteurl.ArticleVersionPath(a.Slug, cm.Version) + "#comment-" + *cm.ReplyTo
		default:
			cm.VerificationTarget = publicBaseURL() + siteurl.ArticleVersionPath(a.Slug, cm.Version)
		}
		return nil
	}
	return newHTTPError(http.StatusNotFound)
}
