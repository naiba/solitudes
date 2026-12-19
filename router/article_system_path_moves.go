package router

import (
	"errors"
	"log"
	"time"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
)

// moveArticlesOffSystemPaths gives a free slug to the articles a system
// page took over (see model.MoveArticlesOffSystemPaths) and tells other
// sites: followers get an Update with the new address, and the sites the
// article links to are told from the old address, now a system page, so
// they drop the mention, and from the new one. Moved silently, the article
// kept its old address on every other site.
func moveArticlesOffSystemPaths() {
	db := solitudes.System.DB
	moved, err := model.MoveArticlesOffSystemPaths(db, prepareArticleMove)
	if err != nil {
		log.Printf("move articles off system paths: %v", err)
	}
	for _, move := range moved {
		log.Printf("Article address taken by a system page, moved: %s -> %s", move.From, move.To)
	}
	if len(moved) > 0 {
		wakeDeliveryWorker()
		wakeOutgoingWebmentionWorker()
	}
}

// prepareArticleMove prepares what tells other sites of a move, saved with
// the move (see model.MoveArticlesOffSystemPaths): the article under its
// new address. Queued first, in their own transactions, the Update and
// the Webmentions went out for a move that then failed. The article is
// checked again, locked, in the move (see preparedState).
func prepareArticleMove(move model.ArticleMove) (func(tx *gorm.DB) error, error) {
	db := solitudes.System.DB
	var article model.Article
	if err := db.Take(&article, "id = ?", move.ID).Error; err != nil {
		return nil, err
	}
	work := &outgoingWork{}
	state, err := articleState(&article, false)
	if err != nil {
		return nil, err
	}
	work.dependsOn(state)
	// One timestamp for the stored edit and the federated Update.
	stateTime := article.UpdatedAt
	article.UpdatedAt = time.Now().Truncate(time.Microsecond)
	if !article.UpdatedAt.After(stateTime) {
		article.UpdatedAt = stateTime.Add(time.Microsecond)
	}
	store := func(tx *gorm.DB) error {
		// A new redirect can occupy the proposed slug after preparation.
		if err := lockRedirectRules(tx); err != nil {
			return err
		}
		var taken int64
		if err := tx.Model(&model.RedirectRule{}).Where("source_path=?", siteurl.ArticlePath(move.To)).Count(&taken).Error; err != nil {
			return err
		}
		if taken > 0 {
			return model.ErrMoveChangedMeanwhile
		}
		if err := work.confirm(tx); err != nil {
			// Prepared again at once (see model.MoveArticlesOffSystemPaths).
			if errors.Is(err, errChangedMeanwhile) {
				return model.ErrMoveChangedMeanwhile
			}
			return err
		}
		if err := tx.Table("articles").Where("id=?", move.ID).UpdateColumn("updated_at", article.UpdatedAt).Error; err != nil {
			return err
		}
		return work.storeIn(tx)
	}
	if !article.Public() {
		return store, nil
	}
	article.Slug = move.To
	update, err := prepareArticleDelivery(&article, "Update", false)
	if err != nil {
		return nil, err
	}
	work.deliver(update)
	// The old slug is lost after commit. Queue withdrawals even while paused.
	var sent []model.SentWebmention
	if err := db.Where("article_id = ?", article.ID).Find(&sent).Error; err != nil {
		return nil, err
	}
	targets := map[string]bool{}
	for _, previous := range sent {
		targets[previous.Target] = true
	}
	if len(targets) > 0 {
		fromOldAddress, err := prepareOutgoingWebmentions(publicBaseURL()+siteurl.ArticlePath(move.From), &article.ID, nil, targets)
		if err != nil {
			return nil, err
		}
		work.notify(fromOldAddress)
	}
	if !webmentionEnabled() {
		return store, nil
	}
	fromNewAddress, err := prepareArticleWebmentions(&article, false)
	if err != nil {
		return nil, err
	}
	work.notify(fromNewAddress)
	return store, nil
}
