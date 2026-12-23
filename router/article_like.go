package router

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

type articleLikes struct {
	Total                                int
	Liked                                bool
	ObjectURL                            string
	Saved, Muted, Announced, CanAnnounce bool
	QuoteMode                            string
	Shares, QuoteCount                   int
	LikedBy, SharedBy, Quotes            []interactionMember
	Page, Previous, Next                 int
}

func loadArticleLikes(db *gorm.DB, article *model.Article, viewer *model.Account, external articleWebmentions, pages ...int) (articleLikes, error) {
	var likes articleLikes
	page := 1
	if len(pages) > 0 {
		page = pages[0]
	}
	likes.Page = page
	if page > 1 {
		likes.Previous = page - 1
	}
	offset := (page - 1) * outboxPageSize
	var viewerID *string
	if viewer != nil {
		viewerID = &viewer.ID
	}
	// A private save never contributes to the public favourite count.
	var summary struct {
		Total int
		Liked bool
	}
	err := db.Model(&model.ArticleLike{}).Where("article_id=?", article.ID).
		Select("count(*) AS total, count(*) FILTER (WHERE account_id=?) > 0 AS liked", viewerID).Scan(&summary).Error
	likes.Total, likes.Liked = summary.Total, summary.Liked
	if err != nil {
		return likes, err
	}
	likes.Total += external.LikeCount
	likes.Shares = external.RepostCount
	if viewer != nil {
		var actions []string
		if err = db.Model(&model.ArticleAction{}).Where("article_id=? AND account_id=?", article.ID, viewer.ID).Pluck("kind", &actions).Error; err != nil {
			return likes, err
		}
		for _, kind := range actions {
			switch kind {
			case "save":
				likes.Saved = true
			case "mute":
				likes.Muted = true
			case "announce":
				likes.Announced = true
			}
		}
		likes.CanAnnounce = canShare(article, viewer) && (!article.DisableComment || likes.Announced)
		likes.QuoteMode, err = localQuoteMode(db, article, viewer)
		if err != nil {
			return likes, err
		}
	}
	var n int64
	if err := db.Model(&model.ArticleAction{}).Where("article_id=? AND kind='announce'", article.ID).Count(&n).Error; err != nil {
		return likes, err
	}
	likes.Shares += int(n)
	for kind, dest := range map[string]*[]interactionMember{"like": &likes.LikedBy, "repost": &likes.SharedBy} {
		if kind == "like" && likes.Total <= offset || kind == "repost" && likes.Shares <= offset {
			continue
		}
		rows, more, err := reactionPage(db, article.ID, false, kind, offset, outboxPageSize)
		if err != nil {
			return likes, err
		}
		*dest = rows
		if more {
			likes.Next = page + 1
		}
	}
	if isFederated(&article.Author) && article.Author.FederationPausedAt == nil {
		if err := likes.quotePage(db, article, offset, outboxPageSize); err != nil {
			return likes, err
		}
	}
	if likes.QuoteCount > offset+outboxPageSize {
		likes.Next = page + 1
	}
	if isFederated(&article.Author) && article.Author.FederationPausedAt == nil && !article.DisableComment {
		likes.ObjectURL = articleObjectIDOf(article)
	}
	return likes, err
}

func changeArticleLike(w http.ResponseWriter, r *http.Request) error {
	id, action := formValue(r, "id"), formValue(r, "action")
	generation, err := strconv.Atoi(formValue(r, "generation"))
	if uuid.Validate(id) != nil || err != nil || generation < 0 || (action != "like" && action != "unlike") {
		return newHTTPError(http.StatusBadRequest)
	}
	like := model.ArticleLike{ArticleID: id, AccountID: currentAccount(w, r).ID}
	location, err := saveArticleLike(solitudes.System.DB.WithContext(r.Context()), like, generation, action)
	if err != nil {
		return err
	}
	return redirectResponse(w, r, location, http.StatusSeeOther)
}

func saveArticleLike(db *gorm.DB, like model.ArticleLike, generation int, action string) (string, error) {
	var location string
	err := db.Transaction(func(tx *gorm.DB) error {
		// A stale form cannot endorse a new public generation. Serialize
		// against closing comments, edits and withdrawal from publication.
		article, err := readPreparedArticle(tx, like.ArticleID, true)
		if err != nil {
			return err
		}
		if article == nil || !federatesAsArticle(article) || article.FederationGeneration != generation {
			return newHTTPError(http.StatusNotFound)
		}
		location = articlePathOf(article) + "#article-like"
		if action == "unlike" {
			return tx.Where("article_id=? AND account_id=?", like.ArticleID, like.AccountID).Delete(&model.ArticleLike{}).Error
		}
		if article.DisableComment {
			return newHTTPError(http.StatusForbidden)
		}
		like.ArticleVersion = article.Version
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&like).Error
	})
	return location, err
}

// Batch the outbox page as well as individual objects. A public Collection
// advertises its size without disclosing local accounts or inbox addresses.
func addInteractionTotals(db *gorm.DB, objects map[string]map[string]any) error {
	if len(objects) == 0 {
		return nil
	}
	ids := make([]string, 0, len(objects))
	for id := range objects {
		ids = append(ids, id)
		// Create can precede insertion or republication in the transaction.
		obj := objects[id]
		obj["context"] = obj["id"].(string) + "/context"
		setReactionCollections(obj, 0, 0)
	}
	totals, err := readInteractionTotals(db, ids)
	if err != nil {
		return err
	}
	for _, t := range totals {
		setReactionCollections(objects[t.ID], t.Likes, t.Shares)
	}
	return nil
}

func setReactionCollections(obj map[string]any, likes, shares int64) {
	for name, n := range map[string]int64{"likes": likes, "shares": shares} {
		obj[name] = map[string]any{"id": obj["id"].(string) + "/" + name, "type": "Collection", "totalItems": n}
	}
}

// Preserve the original audience and content when refreshing a queued
// envelope. Only current public totals belong in a retry.
func addCommentCollections(db *gorm.DB, c *model.Comment, a *model.Article, obj map[string]any) error {
	if c.Private || c.DirectTo != "" {
		return nil
	}
	var likes, shares int64
	if c.ID != "" {
		if err := db.Model(&model.CommentReaction{}).Select(visibleCommentLikes+" FILTER (WHERE kind='like'),"+visibleCommentLikes+" FILTER (WHERE kind='announce')").Where("comment_id=? AND NOT held_while_closed", c.ID).Row().Scan(&likes, &shares); err != nil {
			return err
		}
	}
	setReactionCollections(obj, likes, shares)
	obj["replies"] = publishedCommentID(c, a) + "/replies"
	if a != nil && accountFederates(&a.Author) {
		obj["context"] = articleObjectIDOf(a) + "/context"
	}
	return nil
}

func loadNoteInteractions(db *gorm.DB, articles []model.Article) error {
	var ids []string
	notes := map[string]*model.Article{}
	for i := range articles {
		a := &articles[i]
		if a.IsShortPost() && federatesAsArticle(a) {
			ids = append(ids, a.ID)
			notes[a.ID] = a
		}
	}
	if len(ids) == 0 {
		return nil
	}
	totals, err := readInteractionTotals(db, ids)
	if err != nil {
		return err
	}
	for i := range totals {
		notes[totals[i].ID].InteractionTotals = &totals[i]
	}
	return nil
}

func readInteractionTotals(db *gorm.DB, ids []string) ([]model.ArticleInteractionTotals, error) {
	var totals []model.ArticleInteractionTotals
	err := db.Raw(`SELECT a.id,
  (SELECT count(*) FROM article_likes l WHERE l.article_id=a.id) + counts.likes AS likes,
  (SELECT count(*) FROM article_actions s WHERE s.article_id=a.id AND s.kind='announce') + counts.shares AS shares
  FROM articles a CROSS JOIN LATERAL (
    SELECT count(*) FILTER (WHERE type='like') AS likes,count(*) FILTER (WHERE type='repost') AS shares
    FROM webmentions WHERE article_id=a.id AND type IN ('like','repost') AND `+visibleArticleReaction+`
  ) counts WHERE a.id IN ? AND a.visibility='public' AND a.template_id=?`, ids, solitudes.ArticleTemplateID).Scan(&totals).Error
	return totals, err
}

func (l *articleLikes) quotePage(db *gorm.DB, a *model.Article, offset, limit int) error {
	return readQuotePages(db, map[string]*model.Account{articleObjectIDOf(a): &a.Author}, map[string]*articleLikes{articleObjectIDOf(a): l}, offset, limit)
}

func readQuotePages(db *gorm.DB, authors map[string]*model.Account, pages map[string]*articleLikes, offset, limit int) error {
	if len(authors) == 0 {
		return nil
	}
	refs := make([]string, 0, len(authors))
	for ref := range authors {
		refs = append(refs, ref)
	}
	// A local stamp is indexed on the quoting article. Match the current
	// generation and author before revealing the title or slug. Stream the
	// grants so the block filters affect the total as well as the sample.
	blocks, err := readFediverseBlocks(db)
	if err != nil {
		return err
	}
	local := articleObjectID("")
	rows, err := db.Table("quote_grants g").Select("g.account_id,g.target,g.actor,g.quote,p.id,p.federation_generation,p.title,p.slug,u.role,u.username").
		Joins("LEFT JOIN articles p ON p.outgoing_quote_authorization=?||g.id::text AND p.outgoing_quote=g.target AND NOT p.outgoing_rejected AND p.visibility='public' AND p.template_id=?", quoteStamp(""), solitudes.ArticleTemplateID).
		Joins("LEFT JOIN accounts u ON u.id=p.author_id AND g.actor=?||u.id::text AND u.disabled_at IS NULL AND u.federation_paused_at IS NULL", actorID("")).
		Where("g.target IN ? AND g.state='approved' AND g.public", refs).
		Order("g.created_at DESC,g.id").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var g struct {
			AccountID, Target, Actor, Quote, ID, Title, Slug string
			FederationGeneration                             int
			Role                                             model.Role
			Username                                         *string
		}
		if err := db.ScanRows(rows, &g); err != nil {
			return err
		}
		author, l := authors[g.Target], pages[g.Target]
		if author == nil || l == nil || author.ID != g.AccountID || personalBlock(author, g.Actor) || blocks.actor(g.Actor) {
			continue
		}
		var link interactionMember
		if strings.HasPrefix(g.Quote, local) {
			post := model.Article{ID: g.ID, Slug: g.Slug, FederationGeneration: g.FederationGeneration}
			if !g.Role.CanPublish() || g.Username == nil || *g.Username == "" || articleObjectIDOf(&post) != g.Quote {
				continue
			}
			link = interactionMember{ID: g.ID, Label: g.Title, URL: publicBaseURL() + articlePathOf(&post), Link: articlePathOf(&post)}
			if link.Label == "" {
				link.Label = g.Slug
			}
		} else {
			link = interactionMember{ID: g.Quote, Label: g.Quote, URL: g.Quote, Link: externalLink(g.Quote)}
		}
		l.QuoteCount++
		if l.QuoteCount > offset && len(l.Quotes) < limit {
			l.Quotes = append(l.Quotes, link)
		}
	}
	return rows.Err()
}
