package router

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func changeArticleInteraction(w http.ResponseWriter, r *http.Request) error {
	account := currentAccount(w, r)
	op, id := formValue(r, "action"), formValue(r, "id")
	generation, err := strconv.Atoi(formValue(r, "generation"))
	if uuid.Validate(id) != nil || err != nil || generation < 0 {
		return newHTTPError(400)
	}

	if op == "quote" {
		return quoteLocalArticle(w, r, account, id, generation)
	}
	location := ""
	work := &outgoingWork{}
	err = saveAndSend(work, func(tx *gorm.DB) error {
		// Follow the account-before-article lock order used by publishing.
		if op == "announce" || op == "unannounce" {
			var sender model.Account
			if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Take(&sender, "id=?", account.ID).Error; err != nil {
				return err
			}
			if !isFederated(&sender) || sender.FederationPausedAt != nil {
				return newHTTPError(403)
			}
			account = &sender
		}
		a, err := readPreparedArticle(tx, id, true)
		if err != nil {
			return err
		}
		if a == nil || !federatesAsArticle(a) || a.FederationGeneration != generation {
			return newHTTPError(404)
		}
		location = articlePathOf(a) + "#article-like"
		if op == "like_comment" || op == "unlike_comment" {
			cid := formValue(r, "comment")
			if uuid.Validate(cid) != nil {
				return newHTTPError(400)
			}
			location = articlePathOf(a) + "?thread=" + cid + "#comment-" + cid
			return changeCommentLike(tx, a, account, cid, op == "unlike_comment")
		}
		kind, undo := strings.CutPrefix(op, "un")
		action := model.ArticleAction{ArticleID: a.ID, AccountID: account.ID, Kind: kind}
		switch kind {
		case "report":
			action.Reason = strings.TrimSpace(formValue(r, "reason"))
			if undo || action.Reason == "" || !validLibraryText(action.Reason, 1000) {
				return newHTTPError(400)
			}
		case "save", "mute":
		case "announce":
			return changeArticleAnnounce(tx, work, a, account, undo)
		default:
			return newHTTPError(400)
		}
		if undo {
			if kind == "save" && formValue(r, "library") == "1" {
				location = savedPostsPath
			}
			return tx.Where("account_id=? AND article_id=? AND kind=?", account.ID, id, kind).Delete(&model.ArticleAction{}).Error
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&action).Error
	})
	if err != nil {
		return err
	}
	return redirectResponse(w, r, location, http.StatusSeeOther)
}

func resolveArticleReport(w http.ResponseWriter, r *http.Request) error {
	id := formValue(r, "id")
	if uuid.Validate(id) != nil {
		return newHTTPError(400)
	}
	if err := solitudes.System.DB.WithContext(r.Context()).Where("id=? AND kind='report'", id).Delete(&model.ArticleAction{}).Error; err != nil {
		return err
	}
	return redirectResponse(w, r, "/admin/comments", http.StatusSeeOther)
}

func changeCommentLike(tx *gorm.DB, a *model.Article, viewer *model.Account, id string, undo bool) error {
	var c model.Comment
	err := tx.Clauses(lockForUpdate).Where("article_id=? AND NOT is_spam AND NOT held_while_closed AND NOT private", a.ID).Take(&c, "id=?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(404)
	}
	if err != nil {
		return err
	}
	if visible, err := visibleCommentAncestors(tx, &c); err != nil {
		return err
	} else if !visible {
		return newHTTPError(404)
	}
	if undo {
		return tx.Where("comment_id=? AND account_id=?", id, viewer.ID).Delete(&model.CommentReaction{}).Error
	}
	if a.DisableComment {
		return newHTTPError(403)
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.CommentReaction{CommentID: id, AccountID: &viewer.ID}).Error
}

const visibleCommentLikes = "count(DISTINCT coalesce(account_id::text,remote_actor_id))"

func loadCommentLikes(db *gorm.DB, a *model.Article, viewer *model.Account) error {
	var accountID *string
	if viewer != nil {
		accountID = &viewer.ID
	}
	var ids []string
	entries := map[string]*model.Comment{}
	for _, root := range a.Comments {
		for _, cm := range append([]*model.Comment{root}, root.ChildComments...) {
			ids = append(ids, cm.ID)
			entries[cm.ID] = cm
			cm.ShowLikes = true
			cm.CanLike = viewer != nil
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var counts []struct {
		CommentID string
		Total     int64
		Liked     bool
	}
	if err := db.Model(&model.CommentReaction{}).Where("comment_id IN ? AND kind='like' AND NOT held_while_closed", ids).
		Select("comment_id,"+visibleCommentLikes+" AS total,coalesce(bool_or(account_id=?),false) AS liked", accountID).Group("comment_id").Scan(&counts).Error; err != nil {
		return err
	}
	for _, row := range counts {
		cm := entries[row.CommentID]
		cm.LikeCount = row.Total
		cm.Liked = row.Liked
	}
	return nil
}

func canShare(a *model.Article, account *model.Account) bool {
	return account != nil && isFederated(account) && account.FederationPausedAt == nil && isFederated(&a.Author) && a.Author.FederationPausedAt == nil && !personalBlock(&a.Author, actorID(account.ID)) && !personalBlock(account, actorID(a.Author.ID))
}

func changeArticleAnnounce(tx *gorm.DB, work *outgoingWork, a *model.Article, account *model.Account, undo bool) error {
	if a.AuthorID == nil {
		return newHTTPError(403)
	}
	if err := tx.Take(&a.Author, "id=?", *a.AuthorID).Error; err != nil {
		return err
	}
	if !canShare(a, account) || !undo && a.DisableComment {
		return newHTTPError(403)
	}
	var share model.ArticleAction
	err := tx.Where("article_id=? AND account_id=? AND kind='announce'", a.ID, account.ID).Take(&share).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if (share.ID == "") == undo {
		return nil
	}
	if !undo {
		if err := chargeOutgoing(tx, account, 1); err != nil {
			return err
		}
		share = model.ArticleAction{ArticleID: a.ID, AccountID: account.ID, Kind: "announce", ActivityID: newActivityID(account.ID), Target: articleObjectIDOf(a)}
		if err := tx.Create(&share).Error; err != nil {
			return err
		}
	} else if err := tx.Delete(&share).Error; err != nil {
		return err
	}
	return queueArticleAnnounce(tx, work, &share, *a.AuthorID, undo)
}

func queueArticleAnnounce(tx *gorm.DB, work *outgoingWork, share *model.ArticleAction, author string, undo bool) error {
	inboxes, err := readFollowerInboxes(tx, share.AccountID, true)
	if err != nil {
		return err
	}
	blocks, err := readFediverseBlocks(tx)
	if err != nil {
		return err
	}
	reaction := model.RemoteReaction{AccountID: share.AccountID, Kind: model.ReactionAnnounce, ActivityID: share.ActivityID, CreatedAt: share.CreatedAt}
	post := model.RemotePost{ObjectID: share.Target, AuthorID: actorID(author)}
	p := pendingDelivery{accountID: share.AccountID, inboxes: inboxes, activity: reactionEnvelope(&reaction, &post, undo)}
	delivery, err := p.prepareWithBlocks(blocks.blockedHostsAmong)
	if err != nil {
		return err
	}
	work.deliver(delivery)
	return nil
}

// Withdrawal also retires the shares of other local authors. Snapshot them
// before a hard deletion can cascade, then queue Undo in this transaction.
func withdrawArticleShares(tx *gorm.DB, work *outgoingWork, a *model.Article) error {
	var shares []model.ArticleAction
	if err := tx.Clauses(lockForUpdate).Where("kind='announce' AND target=?", articleObjectIDOf(a)).Order("account_id").Find(&shares).Error; err != nil {
		return err
	}
	for i := range shares {
		if err := queueArticleAnnounce(tx, work, &shares[i], *a.AuthorID, true); err != nil {
			return err
		}
	}
	if len(shares) > 0 {
		return tx.Delete(&shares).Error
	}
	return nil
}
