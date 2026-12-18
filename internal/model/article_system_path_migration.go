package model

import (
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/naiba/solitudes/pkg/siteurl"
	"gorm.io/gorm"
)

// ArticleMove is an article given a new slug.
type ArticleMove struct{ ID, From, To string }

// MoveArticlesOffSystemPaths gives a new slug to every article whose slug a
// newer version took as a system path (such as /following or /@name). The
// system route answers first, so the article could be neither opened nor
// saved, and its old address cannot redirect either: it is the system's
// now. The new slug is "article-" and the old one, numbered when taken.
// It returns the moves made.
//
// prepare readies, before each move, what tells other sites of it, and
// returns what stores it in the move's transaction. The move and its
// announcement are saved together, or not at all. Told after the move, a
// stop in between lost the announcement for good: the next start found
// nothing left to move. Told first, in a transaction of their own, a move
// that then failed left other sites with a new address the article never
// took. A move that fails, or whose announcement cannot be prepared, is
// tried at the next start.
//
// A move whose article changed after it was prepared (the store returns
// ErrMoveChangedMeanwhile, or the slug is not the one read) is prepared
// again at once, three times at most: left to the next start, the article
// stayed under the system page until then.
func MoveArticlesOffSystemPaths(db *gorm.DB, prepare func(ArticleMove) (func(tx *gorm.DB) error, error)) ([]ArticleMove, error) {
	type articleSlug struct{ ID, Slug string }
	var articles []articleSlug
	if err := db.Table("articles").Select("id, slug").Scan(&articles).Error; err != nil {
		return nil, err
	}
	var moved []ArticleMove
	var failures []error
	for _, article := range articles {
		if !siteurl.IsSystemPath(siteurl.ArticlePath(article.Slug)) {
			continue
		}
		move, err := moveArticleOffSystemPath(db, article.ID, prepare)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if move != nil {
			moved = append(moved, *move)
		}
	}
	return moved, errors.Join(failures...)
}

// ErrMoveChangedMeanwhile is what a move's store returns when the article
// changed after the move was prepared: the move is prepared again.
var ErrMoveChangedMeanwhile = errors.New("the article was changed meanwhile")

// moveArticleOffSystemPath moves one article (see
// MoveArticlesOffSystemPaths), its slug read again at each attempt; nil
// when it no longer needs a move.
func moveArticleOffSystemPath(db *gorm.DB, id string, prepare func(ArticleMove) (func(tx *gorm.DB) error, error)) (*ArticleMove, error) {
	for range 3 {
		var slugs []string
		if err := db.Table("articles").Where("id = ?", id).Pluck("slug", &slugs).Error; err != nil {
			return nil, fmt.Errorf("move %s: %w", id, err)
		}
		if len(slugs) == 0 || !siteurl.IsSystemPath(siteurl.ArticlePath(slugs[0])) {
			return nil, nil
		}
		from := slugs[0]
		candidate, err := freeArticleSlug(db, "article-"+from)
		if err != nil {
			return nil, fmt.Errorf("move %s: %w", id, err)
		}
		move := ArticleMove{ID: id, From: from, To: candidate}
		store, err := prepare(move)
		if err != nil {
			return nil, fmt.Errorf("announce the move of %s: %w", id, err)
		}
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := store(tx); err != nil {
				return err
			}
			result := tx.Table("articles").Where("id = ? AND slug = ?", id, from).Update("slug", candidate)
			if result.Error == nil && result.RowsAffected == 0 {
				return ErrMoveChangedMeanwhile
			}
			return result.Error
		})
		if errors.Is(err, ErrMoveChangedMeanwhile) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("move %s: %w", id, err)
		}
		return &move, nil
	}
	return nil, fmt.Errorf("move %s: %w", id, ErrMoveChangedMeanwhile)
}

// freeArticleSlug is base, numbered when another article has it.
func freeArticleSlug(db *gorm.DB, base string) (string, error) {
	for n := 1; ; n++ {
		candidate := base
		if n > 1 {
			candidate = fmt.Sprintf("%s-%d", base, n)
		}
		// Prefixing or numbering a valid legacy slug can exceed the encoded path limit.
		if siteurl.ValidateArticleSlug(candidate) != nil {
			candidate = fmt.Sprintf("article-%x", sha256.Sum256([]byte(candidate)))
		}
		var taken int64
		if err := db.Table("articles").Where("slug = ?", candidate).Count(&taken).Error; err != nil {
			return "", err
		}
		// Redirect middleware runs before the article handler.
		if taken == 0 {
			if err := db.Model(&RedirectRule{}).Where("source_path=?", siteurl.ArticlePath(candidate)).Count(&taken).Error; err != nil {
				return "", err
			}
		}
		if taken == 0 {
			return candidate, nil
		}
	}
}
