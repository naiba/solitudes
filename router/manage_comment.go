package router

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/akismet"
	"github.com/naiba/solitudes/pkg/pagination"
	"github.com/naiba/solitudes/pkg/siteurl"
	"github.com/naiba/solitudes/pkg/translator"
)

const (
	commentStatusAll     = "all"
	commentStatusVisible = "visible"
	commentStatusSpam    = "spam"
)

func normalizeCommentStatus(status string) string {
	switch status {
	case commentStatusVisible, commentStatusSpam:
		return status
	default:
		return commentStatusAll
	}
}

// conversationScope selects comments that belong to no article: members' replies
// to posts of other sites, the answers on their reply pages, and members'
// new private messages (direct_to).
const conversationScope = "(remote_post_id IS NOT NULL OR direct_to <> '')"

func comments(writer http.ResponseWriter, httpRequest *http.Request) error {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return err
	}
	status := normalizeCommentStatus(queryValue(httpRequest, "status"))
	// account narrows the list to one user's comments, for reviewing a user.
	counted := solitudes.System.DB.Model(&model.Comment{})
	db := solitudes.System.DB.Preload("Article").Preload("Account").Preload("RemotePost")
	// scope=replies keeps members' replies to posts of other sites (and the
	// conversations on their reply pages).
	scope := queryValue(httpRequest, "scope")
	if scope != "replies" {
		scope = ""
	}
	if scope == "replies" {
		db = db.Where(conversationScope)
		counted = counted.Where(conversationScope)
	}
	var filterAccount *model.Account
	if id := queryValue(httpRequest, "account"); id != "" {
		if _, err := uuid.Parse(id); err != nil {
			return newHTTPError(http.StatusBadRequest)
		}
		filterAccount = &model.Account{}
		if err := solitudes.System.DB.Select("id, nickname").Take(filterAccount, "id = ?", id).Error; err != nil {
			return newHTTPError(http.StatusNotFound)
		}
		db = db.Where("account_id = ?", id)
		counted = counted.Where("account_id = ?", id)
	}
	switch status {
	case commentStatusVisible:
		db = db.Where("is_spam = ?", false)
	case commentStatusSpam:
		db = db.Where("is_spam = ?", true)
	}
	// Count the destination of the replies filter, including account and
	// status, on a separate statement so the ordinary list stays unfiltered.
	var replyCount int64
	if err := db.Session(&gorm.Session{}).Model(&model.Comment{}).Where(conversationScope).Count(&replyCount).Error; err != nil {
		return fmt.Errorf("failed to count replies to other sites: %w", err)
	}
	var cs []model.Comment
	pg, err := pagination.Paging(&pagination.Param{
		DB:      db,
		Page:    int(page),
		Limit:   20,
		OrderBy: []string{"created_at DESC, id DESC"},
	}, &cs)
	if err != nil {
		return err
	}
	// Both tabs' counts in one pass over the comments.
	var tabCounts struct{ Visible, Spam int64 }
	if err := counted.Session(&gorm.Session{}).Select("count(*) FILTER (WHERE NOT is_spam) AS visible, count(*) FILTER (WHERE is_spam) AS spam").
		Scan(&tabCounts).Error; err != nil {
		return fmt.Errorf("failed to count comments: %w", err)
	}
	visibleCount, spamCount := tabCounts.Visible, tabCounts.Spam
	tr := requestValue(httpRequest, solitudes.CtxTranslator).(*translator.Translator)
	delivery, err := replyDeliveryStates(cs)
	if err != nil {
		return err
	}
	return renderPage(writer, httpRequest, http.StatusOK, "admin/comments", injectSiteData(writer, httpRequest, viewData{
		"title":             tr.T("site_comments"),
		"comments":          cs,
		"page":              pg,
		"navigation":        paginatorNavigation(writer, httpRequest, "page", pg, ""),
		"status":            status,
		"scope":             scope,
		"reply_count":       replyCount,
		"delivery":          delivery,
		"direct_recipients": directRecipients(cs),
		"total_count":       visibleCount + spamCount,
		"visible_count":     visibleCount,
		"spam_count":        spamCount,
		"filter_account":    filterAccount,
	}))
}

func deleteComment(writer http.ResponseWriter, httpRequest *http.Request) error {
	cm, err := commentForModeration(queryValue(httpRequest, "id"), queryValue(httpRequest, "aid"))
	if err != nil {
		return err
	}
	if err := deleteCommentAndWithdraw(cm, auditModeration(writer, httpRequest, "comment.delete", cm.ID, "")); err != nil {
		return err
	}
	finishModeration(httpRequest)
	return nil
}

// commentForModeration loads a comment named by the admin list. articleID
// is optional (the batch actions send only comment IDs).
func commentForModeration(id, articleID string) (model.Comment, error) {
	var cm model.Comment
	commentID, err := uuid.Parse(id)
	if err != nil {
		return cm, newHTTPError(http.StatusNotFound)
	}
	query := solitudes.System.DB.Where("id = ?", commentID)
	if articleID != "" {
		// An invalid article scope must not reach PostgreSQL as a UUID
		// (500), or be ignored and allow a change to an unrelated comment.
		scope, err := uuid.Parse(articleID)
		if err != nil {
			return cm, newHTTPError(http.StatusNotFound)
		}
		query = query.Where("article_id = ?", scope)
	}
	if err := query.Take(&cm).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return cm, newHTTPError(http.StatusNotFound)
		}
		return cm, fmt.Errorf("failed to fetch comment: %w", err)
	}
	return cm, nil
}

// deleteCommentAndWithdraw deletes a comment; one published to the
// fediverse is withdrawn there as well, built while it still exists and
// queued in the deletion's transaction: queued before, a deletion that
// failed left the comment here and took it away everywhere else; queued
// after, a queueing that failed left it everywhere else. The sites a
// reply notified by Webmention are told again (they find the page gone),
// whoever deletes it: only its author's deletion told them.
//
// The withdrawal is prepared from the comment as read (spam or shown)
// and its article, checked again, locked, in the deletion (see
// preparedState), and prepared again when they changed meanwhile:
// prepared while it was hidden, a comment restored and sent meanwhile was
// deleted here and stayed on other servers.
//
// record, when not nil, is the moderation's audit record, written with
// the removal (see moderationRecord).
func deleteCommentAndWithdraw(cm model.Comment, record moderationRecord) error {
	return untilUnchanged(withCommentReadAgain(&cm, func() error { return deleteCommentOnce(cm, record) }))
}

// withCommentReadAgain runs attempt, reading the comment again before
// every attempt after the first (see untilUnchanged); a comment gone
// meanwhile ends the attempts.
func withCommentReadAgain(cm *model.Comment, attempt func() error) func() error {
	attempts := 0
	return func() error {
		if attempts++; attempts > 1 {
			if err := solitudes.System.DB.Take(cm, "id = ?", cm.ID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return err
			}
		}
		return attempt()
	}
}

func deleteCommentOnce(cm model.Comment, record moderationRecord) error {
	state, err := commentState(&cm)
	if err != nil {
		return err
	}
	// Not prepared (a read failed), the removal waits: the comment would
	// stay where it was sent once gone from here.
	withdrawal, err := commentActivity(cm.ID, "Delete")
	if err != nil {
		return err
	}
	prepared, err := withdrawal.prepare()
	if err != nil {
		return err
	}
	work := &outgoingWork{}
	work.dependsOn(state)
	work.deliver(prepared)
	work.notify(func(tx *gorm.DB) error { return resendReplyWebmentionsIn(tx, cm.ID) })
	work.record(record)
	return removeCommentUnderLock(cm, work, nil, false)
}

// A remote withdrawal can also expose previously withdrawn member replies.
// Rebuild the branch if moderation changed it during preparation.
func removeComment(cm model.Comment, blankEdit *publicPostEdit) error {
	return untilUnchanged(withCommentReadAgain(&cm, func() error {
		return removeCommentUnderLock(cm, nil, blankEdit, false)
	}))
}

func removeCommentUnderLock(cm model.Comment, work *outgoingWork, blankEdit *publicPostEdit, withdrawObject bool) error {
	// Both local and remote deletions promote the visible branch. Its old
	// Note IDs were tombstoned when the parent was hidden.
	moderatorDelete := work != nil && cm.RemoteID != nil && blankEdit == nil
	// Every deletion reparents children, including visible middle comments.
	if !cm.HeldWhileClosed {
		if work == nil {
			state, err := commentState(&cm)
			if err != nil {
				return err
			}
			work = &outgoingWork{}
			work.dependsOn(state)
		}
		if err := prepareModeratedReplies(work, &cm, false, true); err != nil {
			return err
		}
	}
	id := cm.ID
	articleID := ""
	removed := false
	var withdrawnImages []string
	err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		// Local moderation seals only the comment copy. A separately boosted
		// post still accepts edits. Serialize with Create before locking rows.
		if moderatorDelete {
			if err := lockRemoteObject(tx, cm.RemoteAuthorURL, *cm.RemoteID); err != nil {
				return err
			}
			if cm.RemotePostID != nil {
				identity, err := lockAnswerIdentity(tx, cm.RemoteAuthorURL, *cm.RemoteID)
				if err != nil {
					return err
				}
				if identity != nil {
					if err := withdrawLockedPost(tx, *identity, nil, moderatedCopy); err != nil {
						return err
					}
				}
			}
			if err := revokeRemoteCreate(tx, cm.RemoteAuthorURL, "comment:"+*cm.RemoteID); err != nil {
				return err
			}
		}
		// The replay barrier survives a failed cleanup. Both public copies,
		// replies, counters and delivery work must roll back together.
		var withdrawn model.RemotePost
		if withdrawObject {
			if err := lockRemoteObject(tx, cm.RemoteAuthorURL, *cm.RemoteID); err != nil {
				return err
			}
			err := tx.Clauses(lockForUpdate).Take(&withdrawn, "object_id=? AND author_id=? AND kind='fediverse' AND deleted_at IS NULL", *cm.RemoteID, cm.RemoteAuthorURL).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		hasPost := false
		if blankEdit != nil {
			if blocked, err := remoteCreateBlocked(tx, cm.RemoteAuthorURL, *cm.RemoteID, false); err != nil || blocked {
				return err
			}
			var err error
			var stale bool
			hasPost, stale, withdrawnImages, err = editPublicCommentPost(tx, cm.RemoteAuthorURL, blankEdit)
			if stale {
				return err
			}
			if err != nil {
				return err
			}
		}
		// See preparedState: the article, then the comment, locked and
		// checked first.
		if work != nil {
			if err := work.confirm(tx); err != nil {
				return err
			}
		}
		// The comment is read again, locked: what the caller read may be
		// out of date. Removing a deleted account's comments one after the
		// other, an answer to a comment removed before still named it: the
		// article's count went wrong, and the answers to it were moved
		// under the removed comment, which the database refused.
		// Locked after its article (see the lock order): locked first, a
		// remote deletion and a member answering the comment, or a
		// moderator hiding it, each waited for the other.
		current, err := lockComment(tx, id, "reply_to", "is_spam", "held_while_closed", "remote_updated_at", "private")
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("failed to read comment: %w", err)
		}
		if current.IsSpam != cm.IsSpam {
			return errChangedMeanwhile
		}
		// A stale blank body edit must neither delete nor seal a newer comment.
		if blankEdit != nil {
			if staleRevision(current.RemoteUpdatedAt, remoteRevision(blankEdit.object)) {
				return nil
			}
			key := *cm.RemoteID
			if hasPost {
				key = "comment:" + key
			}
			if err := revokeRemoteCreate(tx, cm.RemoteAuthorURL, key); err != nil {
				return err
			}
		}
		cm.ArticleID, cm.ReplyTo, cm.IsSpam, cm.HeldWhileClosed = current.ArticleID, current.ReplyTo, current.IsSpam, current.HeldWhileClosed
		if cm.ArticleID != nil {
			articleID = *cm.ArticleID
			// Children are promoted on deletion and retain their own Note IDs.
			if cm.Source == "" && !cm.Private && work != nil {
				if err := withdrawCommentInteractions(tx, work, tx.Model(&model.Comment{}).Where("comments.id=?", cm.ID)); err != nil {
					return err
				}
			}
		}
		var promotedVisibleChildren int64
		if cm.ReplyTo == nil || current.IsSpam {
			// A held reply is not counted until comments open again.
			if err := tx.Model(&model.Comment{}).
				Where("reply_to = ? AND is_spam = ? AND held_while_closed = ?", id, false, false).
				Count(&promotedVisibleChildren).Error; err != nil {
				return fmt.Errorf("failed to count promoted child comments: %w", err)
			}
		}

		// Removing a hidden parent can expose a previously hidden branch.
		if promotedVisibleChildren > 0 {
			current.IsSpam = false
		}
		if err := refreshArticleWebmentions(tx, nil, &current); err != nil {
			return err
		}

		// Validate the original tree and advance generations before reparenting.
		if work != nil && work.moderatedReplies != nil {
			if err := work.moderatedReplies(tx); err != nil {
				return err
			}
			work.moderatedReplies = nil
		}
		// Capture the branch before the FK is moved, then read its new parents.
		private, err := privateDescendants(tx, &cm)
		if err != nil {
			return err
		}
		// Re-parent the replies before deleting: comments.reply_to has a
		// foreign key to comments.id, so deleting a comment that still has
		// replies fails. Deleting first broke the removal of any answered comment.
		var newReplyTo interface{}
		if cm.ReplyTo != nil {
			newReplyTo = *cm.ReplyTo
		}
		if err := tx.Model(&model.Comment{}).Where("reply_to = ?", id).Update("reply_to", newReplyTo).Error; err != nil {
			return fmt.Errorf("failed to update child comments: %w", err)
		}
		if err := tx.Delete(&model.Comment{}, "id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete comment: %w", err)
		}

		if err := refreshPrivateFollowUps(tx, private); err != nil {
			return err
		}
		// Comments of reply pages belong to no article and count nowhere.
		if cm.ReplyTo == nil && articleID != "" {
			delta := promotedVisibleChildren
			if cm.CountsTowardArticle() {
				delta--
			}
			if delta != 0 {
				if err := updateArticleCommentCount(tx, articleID, delta); err != nil {
					return err
				}
			}
		}
		if withdrawn.ID != "" {
			withdrawnImages = remotePostImages(withdrawn)
			if err := withdrawLockedPost(tx, withdrawn, nil, remoteWithdrawal); err != nil {
				return err
			}
		}
		removed = true
		if work != nil {
			return work.storeIn(tx)
		}
		return nil
	})
	if err == nil {
		forgetCachedImages(append(commentImages(cm), withdrawnImages...))
	}
	if err == nil && removed && work != nil {
		work.wake()
	}
	return err
}

func reportSpam(writer http.ResponseWriter, httpRequest *http.Request) error {
	return markCommentFromRequest(writer, httpRequest, true)
}

func restoreSpam(writer http.ResponseWriter, httpRequest *http.Request) error {
	return markCommentFromRequest(writer, httpRequest, false)
}

func markCommentFromRequest(writer http.ResponseWriter, httpRequest *http.Request, spam bool) error {
	cm, err := commentForModeration(queryValue(httpRequest, "id"), queryValue(httpRequest, "aid"))
	if err != nil {
		return err
	}
	_, err = setCommentSpam(cm, spam, httpRequest.Referer(),
		auditModeration(writer, httpRequest, map[bool]string{true: "comment.spam", false: "comment.restore"}[spam], cm.ID, ""))
	if err != nil {
		return err
	}
	finishModeration(httpRequest)
	return nil
}

// setCommentSpam hides a comment as spam or restores it, keeps the
// article's comment count, withdraws or republishes it in the fediverse and
// tells Akismet. changed is false when it already had that state.
//
// What it sends is prepared from the comment and its article as read,
// checked again, locked, in the change (see preparedState), and prepared
// again when they changed meanwhile: restored while its article left the
// public, a comment went out under ids already withdrawn.
//
// record, when not nil, is the moderation's audit record, written with
// the change (see moderationRecord).
func setCommentSpam(cm model.Comment, spam bool, referer string, record moderationRecord) (bool, error) {
	changed := false
	err := untilUnchanged(withCommentReadAgain(&cm, func() (err error) {
		changed, err = setCommentSpamOnce(cm, spam, referer, record)
		return err
	}))
	return changed, err
}

func setCommentSpamOnce(cm model.Comment, spam bool, referer string, record moderationRecord) (bool, error) {
	if cm.RemotePostID != nil || cm.DirectTo != "" {
		return setConversationCommentSpam(cm, spam, record)
	}
	if cm.ArticleID == nil {
		return false, nil
	}
	articleID := *cm.ArticleID
	var article model.Article
	if err := solitudes.System.DB.Take(&article, "id = ?", articleID).Error; err != nil {
		return false, fmt.Errorf("failed to fetch the comment's article: %w", err)
	}
	state, err := commentState(&cm)
	if err != nil {
		return false, err
	}
	// Withdrawn when hidden, sent again when restored, queued with the
	// change (see deleteCommentAndWithdraw and saveAndSend).
	work, err := spamChangeWork(cm.ID, spam)
	if err != nil {
		return false, err
	}
	work.record(record)
	work.dependsOn(state)
	changed := false
	err = solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := work.confirm(tx); err != nil {
			return err
		}
		// Counted as it is now, read again locked (as removeComment): what
		// the caller read may be out of date. A reply read before the
		// comment it answered was removed is a root comment by then, and
		// hiding it left it in the article's count. Its spam state is read
		// here too: the caller's copy said whether there was anything to do.
		current, err := lockComment(tx, cm.ID, "reply_to", "is_spam", "held_while_closed", "private", "webmention_id")
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("failed to read comment: %w", err)
		}
		if current.IsSpam == spam {
			return nil
		}
		cm.ReplyTo, cm.IsSpam, cm.HeldWhileClosed = current.ReplyTo, current.IsSpam, current.HeldWhileClosed
		result := tx.Model(&model.Comment{}).Where("id = ? AND is_spam = ?", cm.ID, !spam).Updates(map[string]any{"is_spam": spam, "federation_generation": gorm.Expr("federation_generation + CASE WHEN ? THEN 0 ELSE 1 END", spam)})
		if result.Error != nil {
			return fmt.Errorf("failed to change comment spam state: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		// On hide use the previously visible comment, on approval the
		// newly visible one. A hidden ancestor suppresses both.
		current.IsSpam = false
		if err := refreshArticleWebmentions(tx, nil, &current); err != nil {
			return err
		}
		if !spam && current.WebmentionID != nil {
			work.notify(func(tx *gorm.DB) error {
				return syncWebmentionReplies(tx, "comments.id=?", current.ID, true)
			})
		}
		changed = true
		switch {
		case spam && cm.CountsTowardArticle():
			if err := updateArticleCommentCount(tx, articleID, -1); err != nil {
				return err
			}
		// Restored, it counts as it would never have been spam: a reply
		// held while comments are closed still does not. Counting it made
		// the number wrong until comments opened again.
		case !spam && cm.ReplyTo == nil && !cm.HeldWhileClosed:
			if err := updateArticleCommentCount(tx, articleID, 1); err != nil {
				return err
			}
		}
		return work.storeIn(tx)
	})
	if err != nil || !changed {
		return changed, err
	}
	work.wake()
	submitAkismetFeedback(cm, article, referer, spam)
	return true, nil
}

// A moderation change affects the entire visible branch. Stop at separately
// hidden comments and private conversations: neither should be republished
// by releasing an ancestor. Lock the same set again before committing.
func moderationBranch(db *gorm.DB, root *model.Comment, lock bool) ([]model.Comment, error) {
	var replies []model.Comment
	branch := `WITH RECURSIVE branch AS (
 SELECT id FROM comments WHERE reply_to=? AND NOT (is_spam OR private OR held_while_closed)
 UNION SELECT c.id FROM comments c JOIN branch b ON c.reply_to=b.id WHERE NOT (c.is_spam OR c.private OR c.held_while_closed)
 ) SELECT id FROM branch`
	if root.RemotePostID != nil {
		branch = discussionBranch("c.id=?") + "SELECT id FROM branch WHERE NOT post"
	}
	q := db.Where("id<>? AND id IN ("+branch+")", root.ID, root.ID).Order("created_at,id")
	if lock {
		q = q.Clauses(lockForUpdate)
	} else {
		q = q.Preload("Account")
	}
	err := q.Find(&replies).Error
	return replies, err
}

// Prepare outside the transaction, just like the parent activity. A Delete
// tombstones the URI, so every restored member Note and its children's
// inReplyTo must use the new generation, including in nested branches.
func prepareModeratedReplies(work *outgoingWork, root *model.Comment, spam, deleting bool) error {
	if root.Private || root.HeldWhileClosed {
		return nil
	}
	db := solitudes.System.DB
	visible, err := visibleCommentAncestors(db, root)
	// Even an empty plan depends on the parent remaining hidden. A concurrent
	// restore can otherwise publish a child without ever queueing its Note.
	work.checkAncestors = func(tx *gorm.DB) error {
		current, err := visibleCommentAncestors(tx, root)
		if err != nil {
			return err
		}
		if current != visible {
			return errChangedMeanwhile
		}
		return nil
	}
	if err != nil || !visible {
		return err
	}
	replies, err := moderationBranch(db, root, false)
	if err != nil {
		return err
	}
	parents := map[string]*model.Comment{root.ID: root}
	var renew []string
	for i := range replies {
		parents[replies[i].ID] = &replies[i]
	}
	for i := range replies {
		cm := &replies[i]
		if cm.Account == nil || cm.Source != "" {
			continue
		}
		// Visible descendants keep their existing Note IDs. Only newly
		// top-level Feed replies acquire a new notification target.
		if deleting && !root.IsSpam {
			promoted := *cm
			if derefOrEmpty(cm.ReplyTo) == root.ID {
				promoted.ReplyTo = root.ReplyTo
				if err := prepareRestoredReply(work, &promoted); err != nil {
					return err
				}
			}
			if promoted.RemotePostID != nil || derefOrEmpty(cm.ReplyTo) == root.ID {
				if err := preparePromotedNote(work, &promoted, root); err != nil {
					return err
				}
			}
			continue
		}
		work.dependsOn(&preparedState{accountID: cm.Account.ID, account: accountFingerprint(cm.Account)})
		// Feed notifications have their own switch and visibility checks.
		planned := *cm
		kind := "Delete"
		if !spam {
			planned.FederationGeneration++
			if deleting && derefOrEmpty(planned.ReplyTo) == root.ID {
				planned.ReplyTo = root.ReplyTo
			}
			if err := prepareRestoredReply(work, &planned); err != nil {
				return err
			}
			kind = "Create"
		}
		article, err := commentPublication(cm, nil, spam)
		if !spam && mayWithdraw(cm.Account) {
			renew = append(renew, cm.ID)
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		pending, err := commentActivityOf(&planned, article, kind)
		if err != nil {
			return err
		}
		// The old tree is still in the database during preparation. Use
		// the promoted tree for every descendant's public URL as well.
		if !spam && planned.RemotePostID != nil {
			var removed, restored *model.Comment
			if deleting {
				removed = root
			} else {
				restored = root
			}
			member, err := conversationRootAfter(&planned, removed, restored)
			if err != nil {
				return err
			}
			pending.activity["object"].(map[string]any)["url"] = publicBaseURL() + replyPagePathAt(&planned, member)
		}
		if !spam && planned.ReplyTo != nil {
			if parent := parents[*planned.ReplyTo]; parent != nil && parent.AccountID != nil {
				note := pending.activity["object"].(map[string]any)
				if note["inReplyTo"] == publishedCommentID(parent, article) {
					restored := *parent
					restored.FederationGeneration++
					note["inReplyTo"] = publishedCommentID(&restored, article)
				}
			}
		}
		delivery, err := pending.prepare()
		if err != nil {
			return err
		}
		work.deliver(delivery)
	}
	work.moderatedReplies = func(tx *gorm.DB) error {
		current, err := moderationBranch(tx, root, true)
		if err != nil {
			return err
		}
		if len(current) != len(replies) {
			return errChangedMeanwhile
		}
		for i := range replies {
			if current[i].ID != replies[i].ID || commentFingerprint(&current[i]) != commentFingerprint(&replies[i]) || current[i].Content != replies[i].Content {
				return errChangedMeanwhile
			}
		}
		if spam && root.ArticleID != nil {
			// A hidden parent withdraws every visible descendant. Restoring the
			// branch assigns fresh IDs and must never revive previous consents.
			ids := []string{root.ID}
			for i := range current {
				ids = append(ids, current[i].ID)
			}
			return withdrawCommentInteractions(tx, work, tx.Model(&model.Comment{}).Where("comments.id IN ?", ids))
		}
		if len(renew) > 0 {
			return tx.Model(&model.Comment{}).Where("id IN ?", renew).UpdateColumn("federation_generation", gorm.Expr("federation_generation+1")).Error
		}
		return nil
	}
	return nil
}

// spamChangeWork prepares what hiding (spam) or restoring a comment
// sends: the Delete of a comment still shown, or the Create of a comment
// about to be shown again (with its Webmention, for a reply to a feed
// entry); the sites a hidden reply notified are told again. A read that
// fails is an error, and the change waits.
func spamChangeWork(commentID string, spam bool) (*outgoingWork, error) {
	work := &outgoingWork{}
	var restored model.Comment
	if err := solitudes.System.DB.Preload("Account").Take(&restored, "id=?", commentID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return work, nil
		}
		return nil, err
	}
	if spam {
		if err := prepareModeratedReplies(work, &restored, true, false); err != nil {
			return nil, err
		}
		withdrawal, err := commentActivity(commentID, "Delete")
		if err != nil {
			return nil, err
		}
		prepared, err := withdrawal.prepare()
		if err != nil {
			return nil, err
		}
		work.deliver(prepared)
		work.notify(func(tx *gorm.DB) error { return resendReplyWebmentionsIn(tx, commentID) })
		return work, nil
	}
	before := restored
	restored.IsSpam = false
	restored.FederationGeneration++
	if err := prepareRestoredReply(work, &restored); err != nil {
		return nil, err
	}
	// Explicit approval owns a new private delivery even while an ancestor
	// is hidden. The transaction below holds it until that branch is visible.
	publication := federatedCommentArticle
	if restored.Private {
		publication = eligibleCommentPublication
	}
	prepared, err := prepareCommentPublication(&restored, nil, "Create", publication)
	if err != nil {
		return nil, err
	}
	work.deliver(prepared)
	// Prepare the root first. Descendants calculate the new URI from the
	// previous generation, and the worker enforces ordering across retries.
	if err := prepareModeratedReplies(work, &before, false, false); err != nil {
		return nil, err
	}
	return work, nil
}

// A restored or promoted reply may now be a top-level Feed response.
func prepareRestoredReply(work *outgoingWork, reply *model.Comment) error {
	if reply.AccountID == nil || reply.RemotePostID == nil || reply.Private || reply.IsSpam || reply.HeldWhileClosed {
		return nil
	}
	var post model.RemotePost
	if err := solitudes.System.DB.Take(&post, "id=?", *reply.RemotePostID).Error; err != nil {
		return err
	}
	reply.RemotePost = &post
	work.dependsOn(&preparedState{replyPost: &post})
	notification, err := prepareReplyWebmention(reply, &post)
	if err != nil {
		return err
	}
	work.notify(notification)
	return nil
}

func updateArticleCommentCount(tx *gorm.DB, articleID string, delta int64) error {
	if err := tx.Model(&model.Article{}).Where("id = ?", articleID).UpdateColumn(
		"comment_num",
		gorm.Expr("CASE WHEN comment_num + ? < 0 THEN 0 ELSE comment_num + ? END", delta, delta),
	).Error; err != nil {
		return fmt.Errorf("failed to update article comment count: %w", err)
	}
	return nil
}

func submitAkismetFeedback(cm model.Comment, article model.Article, referrer string, spam bool) {
	key := solitudes.System.Config().Akismet
	if key == "" {
		return
	}
	commentType := "comment"
	if cm.ReplyTo != nil {
		commentType = "reply"
	}
	payload := &akismet.Comment{
		Blog:               "https://" + solitudes.System.Config().Site.Domain,
		UserIP:             cm.IP,
		UserAgent:          cm.UserAgent,
		CommentType:        commentType,
		Referrer:           referrer,
		Permalink:          "https://" + solitudes.System.Config().Site.Domain + siteurl.ArticlePath(article.Slug),
		CommentAuthor:      cm.Nickname,
		CommentAuthorEmail: cm.Email,
		CommentAuthorURL:   cm.Website,
		CommentContent:     cm.Content,
	}
	workAfterResponse.start(func() {
		var err error
		if spam {
			err = akismet.SubmitSpam(payload, key)
		} else {
			err = akismet.SubmitHam(payload, key)
		}
		if err != nil {
			log.Printf("failed to submit Akismet moderation feedback for comment %s: %v", cm.ID, err)
		}
	})
}

// setConversationCommentSpam hides or restores a comment of a reply page.
// A member's reply is withdrawn from the fediverse when hidden and sent
// again when restored (with its Webmention, for a feed entry). A restored
// private reply waits in the queue while an ancestor is still hidden.
func setConversationCommentSpam(cm model.Comment, spam bool, record moderationRecord) (bool, error) {
	state, err := commentState(&cm)
	if err != nil {
		return false, err
	}
	// See spamChangeWork: the change and what it sends are kept together.
	work, err := spamChangeWork(cm.ID, spam)
	if err != nil {
		return false, err
	}
	work.record(record)
	work.dependsOn(state)
	changed := false
	if err := solitudes.System.DB.Transaction(func(tx *gorm.DB) error {
		if err := work.confirm(tx); err != nil {
			return err
		}
		result := tx.Model(&model.Comment{}).Where("id = ? AND is_spam = ?", cm.ID, !spam).Updates(map[string]any{"is_spam": spam, "federation_generation": gorm.Expr("federation_generation + CASE WHEN ? THEN 0 ELSE 1 END", spam)})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		changed = true
		private, err := privateDescendants(tx, &cm)
		if err != nil {
			return err
		}
		if err := work.storeIn(tx); err != nil {
			return err
		}
		// Parent moderation locks private descendants too. Recheck the new row
		// under that same lock, including a parent republished during preparation.
		if cm.Private && !spam && cm.AccountID != nil {
			private = append(private, cm.ID)
		}
		return refreshPrivateFollowUps(tx, private)
	}); err != nil || !changed {
		return false, err
	}
	work.wake()
	return true, nil
}

// directRecipients lists whom each new private message was sent to.
func directRecipients(comments []model.Comment) map[string][]directMessageRecipient {
	names := map[string][]directMessageRecipient{}
	for i := range comments {
		if comments[i].DirectTo != "" {
			names[comments[i].ID] = directMessageRecipientsOf(&comments[i])
		}
	}
	return names
}

// replyDeliveryStates tells, for members' replies to other sites, whether
// their fediverse copy is still queued ("pending"), was refused or given up
// ("failed"), or has no remaining record. Successful sends, discards and
// expired failures all leave the queue. None proves receipt.
func replyDeliveryStates(comments []model.Comment) (map[string]string, error) {
	states := map[string]string{}
	objects := map[string]string{}
	for _, comment := range comments {
		if (comment.RemotePostID != nil || comment.DirectTo != "") && comment.AccountID != nil && !comment.IsSpam {
			objects[publishedCommentID(&comment, nil)] = comment.ID
			states[comment.ID] = "unknown"
		}
	}
	if len(objects) == 0 {
		return states, nil
	}
	ids := make([]string, 0, len(objects))
	for id := range objects {
		ids = append(ids, id)
	}
	var rows []model.FediverseDelivery
	if err := solitudes.System.DB.Select("object_id, failed").Where("object_id IN ? AND activity LIKE ?", ids, "Create%").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		id := objects[row.ObjectID]
		if row.Failed {
			states[id] = "failed"
		} else if states[id] != "failed" {
			states[id] = "pending"
		}
	}
	return states, nil
}
