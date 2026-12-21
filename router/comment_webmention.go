package router

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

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
		Where("article_id=? AND source=? AND target IN (?)", article.ID, publicBaseURL()+articlePathOf(article), links).
		Where("status='sent' OR (status='pending' AND next_attempt_at<=?)", now).
		Updates(map[string]any{
			"status": model.OutgoingWebmentionPending, "next_attempt_at": gorm.Expr("CASE WHEN status='sent' THEN ? ELSE next_attempt_at END", now.Add(time.Minute)),
			"attempts":            gorm.Expr("CASE WHEN status='sent' THEN 0 ELSE attempts END"),
			"error":               gorm.Expr("CASE WHEN status='sent' THEN '' ELSE error END"),
			"local_failure_since": gorm.Expr("CASE WHEN status='sent' THEN NULL ELSE local_failure_since END"),
		}).Error
}

const replyableWebmention = "webmentions.status='verified' AND webmentions.type='reply' AND webmentions.remote_actor_id='' AND NOT webmentions.is_spam AND NOT webmentions.held_while_closed"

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

func webmentionReplyPage(writer http.ResponseWriter, req *http.Request, id string) error {
	var reply struct {
		model.Comment
		ReplySource, ReplyAuthor, Slug, Title string
		GeneratedNoteTitle                    bool
	}
	err := publicWebmentionReplies(solitudes.System.DB).Where("comments.id=?", id).
		Select("comments.*, webmentions.source AS reply_source, webmentions.author_name AS reply_author, articles.slug, articles.title, articles.generated_note_title").Take(&reply).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(http.StatusNotFound)
	}
	if err != nil {
		return err
	}
	if err := loadCommentAccounts([]*model.Comment{&reply.Comment}); err != nil {
		return err
	}
	writer.Header().Set("Cache-Control", "no-store")
	return renderPage(writer, req, http.StatusOK, "site/webmention_reply", injectSiteData(writer, req, viewData{
		"title": noteTitle(reply.Title, reply.GeneratedNoteTitle, translatedOr(req, "date_format", "2006-01-02")), "noindex": true, "reply": &reply,
		"thread": siteurl.ArticlePath(reply.Slug) + "?thread=" + id + "#comment-" + id,
	}))
}
