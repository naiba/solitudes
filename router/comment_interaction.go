package router

import (
	"errors"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes/internal/model"
)

func commentLink(a *model.Article, id string) string {
	return focusedCommentLink(articlePathOf(a), id)
}

func focusedCommentLink(path, id string) string {
	return path + "?thread=" + id + "#comment-" + id
}

// The article is always locked first. A visible child with a moderated
// ancestor is no longer a target, even for a previously rendered form.
func interactionComment(tx *gorm.DB, a *model.Article, id string, generation int, lock bool) (*model.Comment, error) {
	q := tx
	if lock {
		q = q.Clauses(lockForUpdate)
	}
	var c model.Comment
	if err := q.Where("article_id=? AND NOT is_spam AND NOT held_while_closed AND NOT private AND direct_to='' AND remote_post_id IS NULL", a.ID).Take(&c, "id=?", id).Error; err != nil {
		return nil, err
	}
	if generation >= 0 && c.FederationGeneration != generation {
		return nil, gorm.ErrRecordNotFound
	}
	visible, err := visibleCommentAncestors(tx, &c)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, gorm.ErrRecordNotFound
	}
	return &c, nil
}

func publicCommentTarget(a *model.Article, c *model.Comment, writer *model.Account) bool {
	if !isFederated(&a.Author) || a.Author.FederationPausedAt != nil || !federatesAsArticle(a) {
		return false
	}
	if writer == nil || writer.FederationPausedAt != nil || c.Source != "" || c.Private || c.DirectTo != "" || c.RemotePostID != nil || c.IsSpam || c.HeldWhileClosed {
		return false
	}
	copy := *c
	copy.Account = writer
	return commentPublisher(&copy)
}

func canShareComment(a *model.Article, c *model.Comment, writer, viewer *model.Account) bool {
	return publicCommentTarget(a, c, writer) && canShare(a, viewer) && !personalBlock(writer, actorID(viewer.ID)) && !personalBlock(viewer, actorID(writer.ID))
}

func changeCommentInteraction(tx *gorm.DB, work *outgoingWork, a *model.Article, viewer *model.Account, id string, generation int, op string) error {
	kind, undo := strings.CutPrefix(op, "un")
	if kind != "save" && kind != "like" && kind != "announce" {
		return newHTTPError(400)
	}
	c, err := interactionComment(tx, a, id, generation, true)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newHTTPError(404)
	}
	if err != nil {
		return err
	}
	if a.DisableComment && kind != "save" && !undo {
		return newHTTPError(403)
	}
	// Private saves share the uniqueness constraint with likes and boosts.
	// Undo must only remove the selected action.
	existing := tx.Where("comment_id=? AND account_id=? AND kind=?", id, viewer.ID, kind)
	row := model.CommentReaction{Kind: kind, CommentID: id, AccountID: &viewer.ID}
	if kind != "announce" {
		if undo {
			return existing.Delete(&model.CommentReaction{}).Error
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
	}
	if c.AccountID == nil || a.AuthorID == nil {
		return newHTTPError(403)
	}
	var previous model.CommentReaction
	if err := existing.Limit(1).Find(&previous).Error; err != nil {
		return err
	}
	if undo {
		if previous.ID == "" {
			return nil
		}
		if err := tx.Delete(&previous).Error; err != nil {
			return err
		}
		return queueCommentAnnounce(tx, work, &previous, *c.AccountID, true)
	}
	if err := tx.Take(&a.Author, "id=?", *a.AuthorID).Error; err != nil {
		return err
	}
	var writer model.Account
	if err := tx.Take(&writer, "id=?", *c.AccountID).Error; err != nil {
		return err
	}
	if !canShareComment(a, c, &writer, viewer) {
		return newHTTPError(403)
	}
	if previous.ID != "" {
		return nil
	}
	if err := chargeOutgoing(tx, viewer, 1); err != nil {
		return err
	}
	source := newActivityID(viewer.ID)
	row.Target, row.Source = publishedCommentID(c, a), &source
	if err := tx.Create(&row).Error; err != nil {
		return err
	}
	return queueCommentAnnounce(tx, work, &row, writer.ID, false)
}

func queueCommentAnnounce(tx *gorm.DB, work *outgoingWork, r *model.CommentReaction, writer string, undo bool) error {
	share := model.ArticleAction{AccountID: *r.AccountID, ActivityID: *r.Source, Target: r.Target, CreatedAt: r.CreatedAt}
	return queueLocalAnnounce(tx, work, &share, writer, undo)
}

// Keep the SQL projection in step with publishedCommentID. Either counter
// can invalidate the target independently of the other one.
const commentObjectSuffix = "comments.id::text||CASE WHEN (comments.federation_generation+a.federation_generation)>0 THEN '/g'||(comments.federation_generation+a.federation_generation)::text ELSE '' END"

func withdrawCommentInteractions(tx *gorm.DB, work *outgoingWork, comments *gorm.DB) error {
	var shares []model.CommentReaction
	ids := comments.Session(&gorm.Session{}).Select("comments.id")
	if err := tx.Clauses(lockForUpdate).Preload("Comment", func(q *gorm.DB) *gorm.DB { return q.Select("id", "account_id") }).
		Where("kind='announce' AND account_id IS NOT NULL AND source IS NOT NULL AND comment_id IN (?)", ids).Order("account_id,id").Find(&shares).Error; err != nil {
		return err
	}
	for i := range shares {
		r := &shares[i]
		if r.Comment == nil || r.Comment.AccountID == nil {
			return gorm.ErrRecordNotFound
		}
		if err := queueCommentAnnounce(tx, work, r, *r.Comment.AccountID, true); err != nil {
			return err
		}
	}
	// Remote boosts also name the retired Note. Keeping them by comment UUID
	// alone would count them against the new Note after a restore. Only the
	// owners of local boosts can issue an Undo from this site.
	if err := tx.Where("kind='announce' AND comment_id IN (?)", ids).Delete(&model.CommentReaction{}).Error; err != nil {
		return err
	}
	refs := comments.Session(&gorm.Session{}).Joins("JOIN articles a ON a.id=comments.article_id").Select("?||"+commentObjectSuffix, commentObjectID(""))
	return expireQuoteGrants(tx, work, "target IN (?)", refs)
}

// The comment author controls quote consent, even under someone else's
// article. Never accept the article author's policy on their behalf.
type localSubject struct {
	article *model.Article
	comment *model.Comment
	Author  *model.Account
}

func localQuoteReference(ref string) bool {
	return strings.HasPrefix(ref, articleObjectID("")) || strings.HasPrefix(ref, commentObjectID(""))
}

func readLocalSubject(db *gorm.DB, ref string, lock bool) (*localSubject, error) {
	rest, ok := strings.CutPrefix(ref, commentObjectID(""))
	if !ok {
		a, err := quotedArticle(db, ref, lock)
		if err != nil {
			return nil, err
		}
		return &localSubject{article: a, Author: &a.Author}, nil
	}
	id, _, valid := splitObjectGeneration(rest)
	if !valid || uuid.Validate(id) != nil {
		return nil, gorm.ErrRecordNotFound
	}
	var a model.Article
	q := db.Preload("Author")
	if lock {
		q = q.Clauses(clause.Locking{Strength: "SHARE"})
	}
	if err := q.Take(&a, "id=(SELECT article_id FROM comments WHERE id=?)", id).Error; err != nil {
		return nil, err
	}
	c, err := interactionComment(db, &a, id, -1, lock)
	if err != nil {
		return nil, err
	}
	if c.AccountID == nil || publishedCommentID(c, &a) != ref {
		return nil, gorm.ErrRecordNotFound
	}
	var writer model.Account
	if err := db.Take(&writer, "id=?", *c.AccountID).Error; err != nil {
		return nil, err
	}
	if !publicCommentTarget(&a, c, &writer) {
		return nil, gorm.ErrRecordNotFound
	}
	return &localSubject{article: &a, comment: c, Author: &writer}, nil
}

func (s *localSubject) blocks(actor string) bool {
	return personalBlock(s.Author, actor) || personalBlock(&s.article.Author, actor)
}

func (s *localSubject) articleVersion() uint {
	if s.comment != nil {
		return s.comment.Version
	}
	return s.article.Version
}

const visibleCommentLikes = "count(DISTINCT coalesce(account_id::text,remote_actor_id))"

func loadCommentInteractions(db *gorm.DB, a *model.Article, viewer *model.Account) error {
	var accountID *string
	if viewer != nil {
		accountID = &viewer.ID
	}
	var ids, writers []string
	entries := map[string]*model.Comment{}
	for _, c := range a.Comments {
		if c.WebmentionReply != nil {
			continue
		}
		ids = append(ids, c.ID)
		entries[c.ID] = c
		c.ShowLikes, c.CanLike, c.CanSave = federatesAsArticle(a), viewer != nil && federatesAsArticle(a), viewer != nil
		if c.AccountID != nil && c.Source == "" && !c.LocalOnly {
			writers = append(writers, *c.AccountID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var counts []struct {
		CommentID               string
		Likes, Shares           int64
		Liked, Announced, Saved bool
	}
	if err := db.Model(&model.CommentReaction{}).Where("comment_id IN ? AND NOT held_while_closed", ids).
		Select("comment_id,"+visibleCommentLikes+" FILTER (WHERE kind='like') AS likes,"+visibleCommentLikes+" FILTER (WHERE kind='announce') AS shares,"+
			"count(*) FILTER (WHERE account_id=? AND kind='like')>0 AS liked,count(*) FILTER (WHERE account_id=? AND kind='announce')>0 AS announced,count(*) FILTER (WHERE account_id=? AND kind='save')>0 AS saved", accountID, accountID, accountID).Group("comment_id").Scan(&counts).Error; err != nil {
		return err
	}
	for _, r := range counts {
		c := entries[r.CommentID]
		c.LikeCount, c.ShareCount, c.Liked, c.Announced, c.Saved = r.Likes, r.Shares, r.Liked, r.Announced, r.Saved
	}
	if len(writers) == 0 || !federatesAsArticle(a) || !isFederated(&a.Author) {
		return nil
	}
	// Resolve authors and follower-only permissions once per page. Keep
	// private policy fields off the public account projection in each entry.
	var accounts []model.Account
	if err := db.Select("id,role,username,disabled_at,federation_paused_at,blocked_actors,quote_policy,reader_identity,email_verified_at").Where("id IN ?", writers).Find(&accounts).Error; err != nil {
		return err
	}
	byID := map[string]*model.Account{}
	var restricted []string
	for i := range accounts {
		w := &accounts[i]
		byID[w.ID] = w
		if effectiveQuotePolicy(w) == "followers" {
			restricted = append(restricted, w.ID)
		}
	}
	following := map[string]bool{}
	if len(restricted) > 0 && isFederated(viewer) {
		var followed []string
		if err := db.Model(&model.FediverseFollower{}).Where("account_id IN ? AND actor_id=? AND NOT pending", restricted, actorID(viewer.ID)).Pluck("account_id", &followed).Error; err != nil {
			return err
		}
		for _, id := range followed {
			following[id] = true
		}
	}
	authors := map[string]*model.Account{}
	pages := map[string]*articleLikes{}
	for _, c := range entries {
		w := byID[derefOrEmpty(c.AccountID)]
		if !publicCommentTarget(a, c, w) {
			continue
		}
		if canShareComment(a, c, w, viewer) {
			c.CanAnnounce = !a.DisableComment || c.Announced
			if !a.DisableComment {
				c.QuoteMode = authorQuoteMode(w, viewer, following[w.ID])
			}
		}
		ref := publishedCommentID(c, a)
		authors[ref], pages[ref] = w, &articleLikes{}
	}
	if err := readQuotePages(db, authors, pages, 0, 0); err != nil {
		return err
	}
	for _, c := range entries {
		if page := pages[publishedCommentID(c, a)]; page != nil {
			c.QuoteCount = page.QuoteCount
		}
	}
	return nil
}
