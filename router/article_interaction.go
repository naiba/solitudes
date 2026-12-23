package router

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/model"
)

func changeArticleInteraction(w http.ResponseWriter, r *http.Request) error {
	account := currentAccount(w, r)
	op, id := formValue(r, "action"), formValue(r, "id")
	generation, err := strconv.Atoi(formValue(r, "generation"))
	if uuid.Validate(id) != nil || err != nil || generation < 0 {
		return newHTTPError(400)
	}

	commentID, commentGeneration := formValue(r, "comment"), 0
	commentAction := strings.HasSuffix(op, "_comment")
	if commentAction {
		if uuid.Validate(commentID) != nil {
			return newHTTPError(400)
		}
		commentGeneration, err = strconv.Atoi(formValue(r, "comment_generation"))
		if err != nil || commentGeneration < 0 {
			return newHTTPError(400)
		}
	} else if commentID != "" {
		return newHTTPError(400)
	}
	if op == "quote" || op == "quote_comment" {
		return quoteLocalArticle(w, r, account, id, generation, commentID, commentGeneration)
	}
	location := ""
	work := &outgoingWork{}
	err = saveAndSend(work, func(tx *gorm.DB) error {
		// Follow the account-before-article lock order used by publishing.
		if op == "announce" || op == "unannounce" || op == "announce_comment" || op == "unannounce_comment" {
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
		privateSave := op == "save_comment" || op == "unsave_comment"
		if a == nil || !a.Public() || (!privateSave && !federatesAsArticle(a)) || a.FederationGeneration != generation {
			return newHTTPError(404)
		}
		location = articlePathOf(a) + "#article-like"
		if commentAction {
			location = commentLink(a, commentID)
			if op == "unsave_comment" && formValue(r, "library") == "1" {
				location = savedPostsPath
			}
			return changeCommentInteraction(tx, work, a, account, commentID, commentGeneration, strings.TrimSuffix(op, "_comment"))
		}
		kind, undo := strings.CutPrefix(op, "un")
		// Show the changed notification setting beside the discussion.
		if kind == "mute" {
			location = articlePathOf(a) + "#discussion-tools"
		}
		action := model.ArticleAction{ArticleID: a.ID, AccountID: account.ID, Kind: kind}
		switch kind {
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
		share = model.ArticleAction{ArticleID: a.ID, ArticleVersion: a.Version, AccountID: account.ID, Kind: "announce", ActivityID: newActivityID(account.ID), Target: articleObjectIDOf(a)}
		if err := tx.Create(&share).Error; err != nil {
			return err
		}
	} else if err := tx.Delete(&share).Error; err != nil {
		return err
	}
	return queueLocalAnnounce(tx, work, &share, *a.AuthorID, undo)
}

func queueLocalAnnounce(tx *gorm.DB, work *outgoingWork, share *model.ArticleAction, author string, undo bool) error {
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
	if err := withdrawCommentInteractions(tx, work, tx.Model(&model.Comment{}).Where("article_id=?", a.ID)); err != nil {
		return err
	}
	var shares []model.ArticleAction
	if err := tx.Clauses(lockForUpdate).Where("kind='announce' AND target=?", articleObjectIDOf(a)).Order("account_id").Find(&shares).Error; err != nil {
		return err
	}
	for i := range shares {
		if err := queueLocalAnnounce(tx, work, &shares[i], *a.AuthorID, true); err != nil {
			return err
		}
	}
	if len(shares) > 0 {
		return tx.Delete(&shares).Error
	}
	return nil
}
